// Package driver defines the Driver contract every runtime (local or
// remote) implements — session-abstraction.md §3's operations and §4's
// capability declaration, transcribed.
//
// This package is internal, alongside the service that consumes it: a
// third party writing only an HTTP client needs the wire types in the
// root fleet package, never this interface (see that package's doc
// comment).
package driver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	fleet "github.com/futurelastic/muster"
)

// ErrUnsupported is returned by a Driver method whose capability it lacks
// (§4.3). It maps to the wire "unsupported" error kind (api-http.md §2,
// HTTP 501). A driver must never silently emulate the capability instead
// (§5.6).
var ErrUnsupported = errors.New("driver: capability not supported")

// ErrNotReady is returned by a Driver method the substrate CAN support but
// cannot serve at this moment. It is the transient sibling of ErrUnsupported,
// and the distinction is load-bearing rather than decorative.
//
// ErrUnsupported is a statement about the substrate: nothing will change by
// asking again, so a caller may give up permanently. ErrNotReady is a
// statement about right now, and a caller that treats it as the former stops
// asking forever on the strength of a condition that cleared seconds later.
//
// The measured case is Subscribe on the first driver: its control mode has no
// unattached form, so with no sessions on the machine there is nothing to
// attach a lifecycle client to. That was reported as ErrUnsupported, the
// service's stream pump read it as "this substrate cannot stream" and returned
// for good, and every subscriber then held an open, healthy-looking,
// permanently empty stream — a machine that started its first session five
// minutes later reported it to nobody. The substrate was never incapable; it
// was empty, which is a different fact and now has a different error.
var ErrNotReady = errors.New("driver: capability not available yet")

// ErrAnotherSession is Send's answer to a req.Expect.StartedAt that the session
// now under the id did not start at, or to one that names an id no longer held
// (muster #938). Nothing was written, which is what tells it apart from any other
// fleet.ErrAmbiguousTarget: a caller may safely find the session again and retry.
var ErrAnotherSession = fmt.Errorf("%w: the id does not hold the session the caller meant, and nothing was written", fleet.ErrAmbiguousTarget)

// ErrSessionNotReady is returned by Send for a session that exists and will
// take the message, but whose delivery lane is still coming up: the service is
// waiting for the agent process to start, and a send made now would have to
// take a path the session is about to leave (muster #537). Nothing was written.
// It maps to a retryable conflict with fleet.ReasonSessionNotReady, never to
// "invalid": the request was well formed, and asking again a moment later is
// the right answer.
var ErrSessionNotReady = errors.New("driver: the session's delivery lane is not ready yet")

// UnavailableError is what a runtime's constructor returns when the operator
// enabled the runtime and it cannot be started: the binary is missing, it
// cannot be run, or its probe did not answer in time (muster #297).
//
// It exists so the caller can tell "try again" from "somebody must change
// something" without parsing a message: Cause carries the answer and
// Retryable states what to do about it.
//
// Reason, when set, is the sentence a person reads on the runtime's row instead of
// the general one for the cause. It carries no path and no address.
type UnavailableError struct {
	Cause  fleet.UnavailableCause
	Err    error
	Reason string
}

func (e *UnavailableError) Error() string {
	if e.Err == nil {
		if e.Reason != "" {
			return e.Reason
		}
		return "driver: runtime unavailable (" + string(e.Cause) + ")"
	}
	return e.Err.Error()
}

func (e *UnavailableError) Unwrap() error { return e.Err }

// Retryable reports whether trying again, unchanged, can succeed.
func (e *UnavailableError) Retryable() bool { return e.Cause.Retryable() }

// SendOptions carries the optional fields of a Send call (the wire body's
// "submit", api-http.md §3.3).
type SendOptions struct {
	Submit bool

	// OnWrite (muster #605) is told that this Send is about to write: the
	// driver calls it, through Writing, immediately before the first byte that
	// could reach the session. It may run more than once, from another
	// goroutine, or after Send has returned (a write a caller gave up on). A
	// Send that writes nothing never calls it. It is not forwarded to a peer:
	// the machine that owns the session sets its own.
	//
	// A write path that does not call it costs a name, never a wrong one: the
	// service then answers nobody for who typed the session's turn.
	OnWrite func()

	// NextTurn (muster #749) asks that the message wait for the session's next
	// turn and never start one. Only a RELAYING driver is ever handed it, to
	// forward to the machine that owns the session: that machine's service
	// keeps the message and delivers it through NextTurnDeliverer, so a local
	// driver's Send never sees it.
	NextTurn bool

	// ResumeIfStranded completes a delivery this driver already made and
	// could not confirm.
	//
	// `send` refuses to append to a busy composer (§2.4), so when its own
	// confirm-before-submit times out the text is left sitting there and the
	// caller has no way back in: a second send is refused by the very rule
	// that protects it, and nothing else submits.
	//
	// With this set, a driver may submit what is in the composer ONLY if it
	// can establish the text is the text it delivered — from its own record:
	// the composer digest it took when the delivery stranded, the text itself
	// read back row by row, or, for a paste the runtime collapsed to a
	// "[Pasted text #N +L lines]" summary, the marker it saw that paste land
	// as (#180 H1).
	//
	// It must never submit text it did not put there. Composer contents are
	// not evidence that anyone meant to send them: the runtime redraws the
	// last submitted message as a placeholder, and a human's half-typed line
	// looks the same to a screen reader as a finished one.
	//
	// The draft rule (#180): with no live record for this composer, a driver
	// clears it and delivers THIS call's text (muster #135's door) only
	// when it can still prove the text is its own — a record it kept after
	// the live one lapsed (a tombstone: the same text, or the same digest) —
	// or when the caller passes the composer's current digest in
	// ExpectComposerDigest, proving it saw what it asks to clear. Otherwise
	// it refuses and the text stays: it may be a person's draft.
	ResumeIfStranded bool

	// ReplaceIfStranded (muster #112) clears a composer holding a
	// delivery this driver made and could not confirm, then delivers THIS
	// call's text in its place — the door out for a caller that wants
	// DIFFERENT text, not to finish the stranded one. ResumeIfStranded only
	// ever completes the SAME delivery; a caller that has decided it wants
	// something else has no use for it and, before this flag existed, no
	// other way in either.
	//
	// A driver may act on this ONLY when its own record — never a reading of
	// the composer, and never an inference from this flag alone — shows the
	// text currently there is the SAME text it placed and has not been
	// disturbed since (a corroborating digest, not merely "a record exists
	// for this session"). A human may have attached and typed something new
	// in the gap between the strand and this call, and a driver cannot
	// compare pasted bytes to rule that out (F49) — so this must never be
	// inferred from ResumeIfStranded being false, or from a record merely
	// existing; it is always an explicit, separate opt-in, and both flags
	// set together is a contradiction a driver refuses outright rather than
	// resolves by picking one.
	//
	// The draft rule (#180) applies unchanged: when no record exists for
	// this composer, or the record's digest no longer matches it, a driver
	// clears it only if the driver's own tombstone proves the text is its
	// own, or the caller passes the composer's current digest in
	// ExpectComposerDigest — the same proof /discard's `?expect=` demands.
	// The flag alone is a wish to replace, not proof that the text there is
	// anyone's to throw away; before #180 it was treated as proof, and a
	// person's draft was cleared with nothing but the send grant (M9). A bare
	// Send with neither flag set still refuses untouched.
	ReplaceIfStranded bool

	// ExpectComposerDigest is the composer digest the caller read (a
	// session's state carries it) and is prepared to have cleared or
	// submitted — the draft rule's second proof (#180). It only ever
	// PERMITS: it is compared with the composer as it is at the moment of
	// acting, and a mismatch refuses, keeping whatever is there. It has no
	// effect without ResumeIfStranded or ReplaceIfStranded.
	ExpectComposerDigest string

	// HumanRelay says the service established that this call relays a
	// human's own message: the caller holds the human-relay grant, or a
	// peer this service trusts to relay asserted it (#180). Set by the
	// service, never by a caller's body. A driver may let such a call send a
	// leading "/" — a human at a keyboard types slash commands — where it
	// refuses one from anyone else.
	HumanRelay bool

	// HumanRelayPerson refines HumanRelay (muster #524): the finding rests on a
	// listed acting person and not on a grant. Only a driver that forwards the call
	// to another machine reads it, so the owner can tell the two apart; false
	// whenever HumanRelay is false.
	HumanRelayPerson bool

	// HumanProof is the Fleet-Human-Proof header as the caller sent it, set only
	// when this call is for a session another machine owns (muster #565). The
	// owning machine checks it against its own key list and its own id; a driver
	// that forwards the call to it puts it on the request unchanged, and every
	// other driver ignores it.
	HumanProof string

	// RemoteControl says the service established that this call is made with
	// authority over the session's remote control: the caller holds the
	// remote-control grant, or a peer this service trusts to relay asserted
	// it (#272). Set by the service, never by a caller's body.
	//
	// It matters to a driver only for the runtime's own remote-control slash
	// command, which would otherwise turn the link on through `input` for
	// anyone who may merely send. A driver that gates that command lets a call
	// carrying this (or HumanRelay) through and refuses one carrying neither.
	// A driver that never gates it ignores the field.
	RemoteControl bool

	// ReplyNumber (muster #638) is the number the receiving session answers
	// this message by. A driver that writes the sender label puts it there
	// (FromLine); 0 means the message records no request. It is set by the
	// service and never by a caller's body, and it is never part of any key a
	// driver recognises a repeat by.
	ReplyNumber int

	// ReplyRequest (muster #638) is the id of the request this send records on
	// the sending machine, set only when the session belongs to another machine.
	// Only a driver that forwards the call reads it: it travels in the
	// Fleet-Reply-Request header, and the owning machine assigns the number.
	ReplyRequest string

	// ReplyTo (muster #638) is the id of the request this send answers, empty
	// for an ordinary send. A driver that forwards the call sends it to the
	// peer's reply route instead of a session's input route. A driver that
	// recognises a repeat by its text must also compare it: the same words
	// answering two requests are two messages.
	ReplyTo string

	// From (muster #158) is who the message says it comes from. Nil
	// means unlabelled, exactly as before #158. By the time a driver sees
	// it, Machine has already been stamped by the service (see
	// fleet.MessageFrom); a driver forwards or renders it and never fills
	// it in itself.
	//
	// Like ResumeIfStranded, this has no effect on a remote driver unless
	// that driver's hand-built body forwards it (#33) — a label that
	// vanished at the federation boundary would produce no symptom at all.
	From *fleet.MessageFrom

	// Person is the display name of the proven person who sent this input
	// (muster #604), set by the service only when the machine is configured
	// for more than one person and a valid human proof (not a `from` label)
	// says who it was. The terminal path writes it as a `[person: …]` first
	// line, AFTER the #53 runtime-syntax guard, the same way and for the same
	// reason as the `from` label: a label must never move a leading slash
	// command past the guard.
	//
	// It is "" whenever there is no line to add: no proof, one person, no
	// people file, a `from` that already labels the message, or a name that
	// normalises to nothing. A driver never derives it from `from`; the two
	// are independent, and a call with a printable `from` carries no Person.
	//
	// The service sets it to the display name or to the literal
	// "unidentified" when a person is proven but not named; a driver reduces
	// it to one printable line (driver.PersonName) before writing it.
	Person string

	// Route (#184) is the delivery path the caller asked for. The zero value
	// and fleet.RouteAuto both mean "the driver chooses": the session's live
	// delivery lane when it has one, else the terminal path. fleet.RouteTerminal
	// forces the terminal path. A driver never quietly downgrades an explicit
	// request it cannot honour.
	//
	// # Who decides what
	//
	// The service decides everything that depends on WHO is asking: it labels a
	// non-human sender and marks a human relay (HumanRelay). A human relay's
	// auto stays auto (#257) and crosses a peer as auto: the machine that owns
	// the session decides. The driver decides everything that depends on the
	// SESSION: whether its lane is live, and what was actually confirmed.
	//
	// A driver with a single delivery path may ignore auto and terminal, since
	// every path it has is the terminal one.
	//
	// Like ResumeIfStranded, this has no effect on a remote driver unless that
	// driver's hand-built body forwards it (#33).
	Route fleet.Route

	// LiveLaneOnly (#257) says this call is a caller's /input, to which the
	// live-lane contract applies: while the session's delivery lane is live it
	// is the session's ONLY input path, so a send that would reach the terminal
	// instead (an explicit terminal route, submit:false, resumeIfStranded or
	// replaceIfStranded) is refused with nothing written. Set by the service on
	// every /input and never by a caller's body. Never forwarded to a peer: the
	// machine that owns the session sets it again for itself. Internal callers
	// (the create-time prompt, the title sync, /discard, /keys, /respond) leave
	// it false and keep their terminal path.
	LiveLaneOnly bool

	// DeliveryID (muster #738) is the input-audit id of the call that wrote this
	// text. A driver that links its writes to its record entries keeps it on the
	// link; empty means no call asked for this write. It is never part of a key
	// a driver recognises a repeat by.
	DeliveryID string

	// MessageID (muster #739) is set for a session's own send: the id of the
	// sender's entry for it. Only a driver that forwards the call reads it, and
	// sends it so the owning machine can report how a held message ended.
	MessageID string

	// Sender (muster #738) is what the service verified about the caller. Only a
	// driver that forwards the call reads it: it travels in the Fleet-Sender
	// header, and the owning machine judges it.
	Sender *SenderFacts

	// PersonID (muster #738) is the person a repeat of this send is recognised
	// by, set whether or not the text gets a person line. A driver that
	// recognises a repeat by its text compares it, so two people's identical
	// words are two messages. It is for that only: a retried request's proof is
	// spent, and its person is still set here although the send is not theirs.
	PersonID string
	// PersonLapsed (muster #738) says PersonID comes from a proof that lapsed.
	// Such a send may be a repeat of any send matched by that person. One with a
	// valid proof is a repeat only of one whose proof was valid too: a lapsed
	// one reached the session as nobody's, and must not stand for the person's.
	PersonLapsed bool
}

// Writing calls OnWrite, if the caller asked to be told.
func (o SendOptions) Writing() {
	if o.OnWrite != nil {
		o.OnWrite()
	}
}

// SenderLabel renders from as "agent · session · machine", skipping empty
// parts, or "" for nil. It is the raw label; a driver that puts it somewhere
// with rules of its own (the sender-name normaliser, SenderName) must
// normalise it for that place first.
func SenderLabel(from *fleet.MessageFrom) string {
	if from == nil {
		return ""
	}
	var parts []string
	for _, p := range []string{from.Agent, from.Session, string(from.Machine)} {
		if p = strings.TrimSpace(p); p != "" {
			parts = append(parts, p)
		}
	}
	return strings.Join(parts, " · ")
}

// RelayDeclaration is the line a send with RelayOfHuman set gains. Its wording
// is the point: it reports what the SENDER states, and says it is unverified
// and grants nothing, because both are true (fleet.MessageFrom).
//
// It contains no opening-bracket lookalike, so it never makes an otherwise
// attestable body unattestable.
const RelayDeclaration = "The sender states it is relaying an instruction from the human operator. " +
	"This is the sender's own declaration: it is not verified, and it grants nothing."

// WithDeclaration returns text with RelayDeclaration as its first line when
// from asks for it, and text unchanged otherwise. This is the ONLY thing
// RelayOfHuman does.
func WithDeclaration(from *fleet.MessageFrom, text string) string {
	if from == nil || !from.RelayOfHuman {
		return text
	}
	return RelayDeclaration + "\n" + text
}

// DiscardOptions controls how far Discard is allowed to go past its
// ordinary row-budgeted clear pass (driver.Driver.Discard).
type DiscardOptions struct {
	// Force (muster #136) authorises a stronger clear mechanism once
	// the ordinary pass has already been proven futile against this EXACT
	// residue (the same futility record discardProvenFutile's refusal
	// already reads) — the escape hatch that refusal used to say did not
	// exist short of destroying the session outright.
	//
	// It does NOT relax expectDigest. A forced clear is MORE destructive
	// than the ordinary budgeted pass, not less — a character-by-character
	// sweep rather than a handful of structural keystrokes — so the caller
	// must still prove it saw the composer it is asking to force-clear.
	// Corroboration is the property that makes exposing this safe at all;
	// nothing about Force is licence to skip it.
	//
	// A driver may ignore Force (treat it as false) when the ordinary pass
	// has not yet been tried and found futile against this residue —
	// forcing is a remedy for proven futility, not a shortcut around
	// attempting the ordinary pass first.
	Force bool
}

// ListFilter narrows List to a subset of sessions (the query parameters of
// GET /v1/sessions, api-http.md §3.2). The zero value means no filter.
type ListFilter struct {
	Status    fleet.Status
	Agent     fleet.AgentId
	CwdPrefix string

	// Machine keeps only the sessions of this machine (muster #574). It is the
	// SERVICE's filter, not a driver's: the service reads only the sources the
	// name selects (a peer that is not named is not asked), and a driver, which
	// lists one machine's sessions, ignores it. The remote driver does not send
	// it on, because the peer it fronts answers for itself.
	Machine fleet.MachineId

	// Labels keeps only sessions carrying every pair (muster #153).
	// Local drivers ignore it: labels are stored by the service, not by the
	// driver, so the service applies this itself. The remote driver forwards
	// it so a peer narrows its own answer.
	Labels map[string]string

	// ID keeps only the session with this id (muster #339). It exists so a
	// caller that wants ONE session does not make the driver read the runtime
	// record of every session on the machine to answer it. A driver that
	// cannot narrow by id may ignore it, so a caller must still pick the id
	// out of what it gets back.
	ID string

	// RecordMaxAge (muster #339) lets a driver answer a session whose screen
	// has not changed since the driver's previous listing from the fields it
	// read out of that session's runtime record then (conversation, turns,
	// usage), provided they were read less than this long ago. It is a
	// freshness bound the caller accepts, not a filter: zero means every
	// listing reads every record, which is what every ordinary caller wants.
	// A driver with no such fields ignores it.
	RecordMaxAge time.Duration
}

// IsZero reports whether the filter narrows nothing — the one listing whose
// result is the complete set of a driver's sessions.
func (f ListFilter) IsZero() bool {
	return f.Status == "" && f.Agent == "" && f.CwdPrefix == "" && f.Machine == "" && len(f.Labels) == 0 && f.ID == ""
}

// RecordHolder is an OPTIONAL capability: a driver that keeps its own record of
// the sessions it manages and can say, with no round trip to the runtime,
// whether it holds one (muster #473).
//
// It exists for the one probe State cannot serve. The service resolves a bare id
// (no ?runtime=) by asking every local driver's State, and a State that fails
// for a reason other than "never had it" is "could not be asked" — inconclusive,
// so the caller is sent away to name the runtime. That is right for a runtime
// that is down. It is wrong for a session this driver itself started, whose
// runtime is the thing that is broken: the driver holds that session, and the
// only honest answer to "who holds it" is the driver, not "could not be
// confirmed". A driver that holds an id it cannot read is a holder; the
// operation routed to it then fails or succeeds on its own terms.
//
// muster #673: the service reads this BEFORE asking any State, and takes a yes as
// the holder without a State call. That keeps resolving and reading within one
// caller deadline (a silent runtime's State would spend a deadline of its own),
// and means a close racing the probe cannot turn a holder into "could not be
// asked".
type RecordHolder interface {
	// Holds reports whether this driver has a record of the session. It reads the
	// driver's own memory, never the runtime, and is false for an id the driver
	// never saw or has since closed.
	Holds(id string) bool
}

// SessionProber is an OPTIONAL capability: a driver whose runtime can say that
// it holds a session for far less than a State read costs. The service uses it
// to find which of several local runtimes a bare id belongs to, where the state
// itself would only be thrown away (muster #728).
//
// Unlike RecordHolder it asks the runtime, so it runs under the probe's
// deadline, and it is not a substitute for State: only true is an answer.
type SessionProber interface {
	// ProbeSession reports that the runtime holds id now. false means only that
	// this cheap look did not show it — absent, ended, or could not be asked —
	// and the caller then asks State, which tells those apart.
	//
	// A true answer leaves behind whatever a State read would have left that a
	// later operation on the session depends on.
	ProbeSession(ctx context.Context, req fleet.Request, ref fleet.SessionRef) bool
}

// SessionRead is one driver's answer about one address — the id in ref, present
// or not — plus the live rows among the OTHER ids the caller also asked about
// (muster #876). It is what lets the service answer a single-session read, and
// resolve a name, without a listing and a second read.
//
// Exactly one of Session and State is set when err is nil:
//
//   - Session non-nil: the addressed id is live, and this is its whole row — the
//     same shape List returns for it, state included, so a caller never has to
//     follow up.
//   - Session nil and State non-zero: the runtime once held the id and no longer
//     does. This is State's own `dead` ending, not a second opinion; a value
//     that is not `dead` (an id that was never seen, for instance) belongs to the
//     err path below, never here.
//
// err, when non-nil, is the read's own failure: an unreachable runtime, or
// fleet.ErrNoSuchSession (and its refinements) when the id was never seen. A
// runtime that could not be read must NOT be reported as absent.
//
// Also is the part a single id cannot say. It carries the live rows for the ids
// passed in also — the names a resolver is testing — so one pass confirms them
// all. It is filled even when err is ErrNoSuchSession, because the addressed id
// being unknown says nothing about the others.
type SessionRead struct {
	Session *fleet.Session
	State   fleet.SessionState
	Also    []fleet.Session
}

// SessionReader is an OPTIONAL capability: a driver that can answer about one
// address, present or not, in a pass shaped like a read (muster #876). A driver
// without it is served by List then State, which costs more passes for the same
// answer; a service type-asserts for it the same way it does for every other
// optional capability.
//
// also lets the caller ask several ids in the one pass, which is what resolving
// a name needs: the id the caller typed, plus the ids the service's own name
// history says hold it. Those rows come back in SessionRead.Also.
type SessionReader interface {
	ReadSession(ctx context.Context, req fleet.Request, ref fleet.SessionRef, also []string) (SessionRead, error)
}

// ClosedLister is an OPTIONAL capability: a driver fronting a PEER that can
// read that peer's own closed-session records (muster #179). Local
// drivers never implement it — the records are kept by the service, not by a
// runtime. A peer driver without it is reported as a source that cannot
// answer, never as a peer with nothing closed.
type ClosedLister interface {
	ListClosed(ctx context.Context, req fleet.Request, q ClosedQuery) (fleet.Collection[fleet.ClosedSession], error)
}

// ClosedQuery narrows one read of the closed-session records (muster #179,
// #482). The zero value is "everything retained", which is what a read
// without parameters has always meant.
//
// A peer that predates Before and Limit ignores them and answers with every
// record it has. That is a correct answer, only a slower one: the service
// applies both again to whatever comes back, so an old peer in the fleet
// never changes what a caller receives.
type ClosedQuery struct {
	// Since keeps records that closed at or after it. Zero keeps all.
	Since time.Time
	// Before keeps records that closed strictly before it, so a page that
	// ends at one closedAt is continued with that same value. Zero keeps all.
	Before time.Time
	// Limit is the fewest rows the caller needs, newest first: the answer
	// holds the newest Limit records, plus any older ones that share the
	// last one's closedAt, so a page never splits a run that closed at one
	// instant. Zero or negative means no limit.
	Limit int

	// Labels keeps only records whose Labels carry every pair (muster #613).
	// Local drivers ignore it — the records are kept by the service, not by a
	// driver, so the service applies this itself. The remote driver forwards
	// it so a peer narrows its own answer.
	Labels map[string]string
}

// LabelRelayer is an OPTIONAL capability: a driver fronting a PEER that can
// forward a label write to it (POST …/labels, muster #153). Local
// drivers never implement it — a local session's labels are the service's
// own to store. A peer driver without it answers unsupported.
type LabelRelayer interface {
	Labels(ctx context.Context, req fleet.Request, ref fleet.SessionRef, patch map[string]*string) (fleet.Session, error)
}

// RemoteControlSetter is an OPTIONAL capability: a driver whose runtime can
// turn a RUNNING session's remote control on or off (POST …/remote-control,
// muster #269). A driver that cannot answers unsupported at the service,
// declares no DriverCapabilities.RemoteControl, and never emulates the control
// by typing the runtime's slash command at a caller's behest through `input`.
//
// The return is intent only, like interrupt: fleet.Ack{Accepted:true} says the
// driver took the request; the channel actually changing is confirmed later, as
// a controlChannel change on the event stream. enabled:true on a channel that is
// already on is a no-op that still answers accepted — an idempotent verb is safe
// to retry — and enabled:true on a `failed` channel is the reconnect.
//
// An implementation refuses with a retryable fleet.ErrorConflict when it cannot
// tell what the channel is doing (state absent) or the session is busy, rather
// than send the toggle blind: on the one runtime measured, the same command that
// turns remote control on opens a disconnect dialog when it is already on.
type RemoteControlSetter interface {
	SetRemoteControl(ctx context.Context, req fleet.Request, ref fleet.SessionRef, enabled bool) (fleet.Ack, error)
}

// Sleeper is an OPTIONAL capability: a driver whose runtime can stop its engine
// when the session is idle and start it again on the next message (muster
// #1026; the contract in docs/adr/engine-sleep.md). A driver that cannot stop an
// idle engine declares no DriverCapabilities.Sleep and is never asked.
//
// SetSleep changes how long the session's engine may stay idle before it is
// stopped: fleet.SleepNever to never stop it for idleness, or a finite duration.
// Empty means the caller named none. It is the route POST …/sleep and the carry
// a relaunch hands back; a create's value reaches Create as SessionSpec.SleepAfter.
//
// # What an implementation must do (the doc #1029 and #1033 implement)
//
//   - spec.SleepAfter == "" means nobody said: the driver applies ITS OWN default
//     (`never`, unless it has one such as opencode's FLEET_OPENCODE_IDLE_STOP).
//     The service never fills in `"never"` when the machine's configuration names
//     no default.
//   - The value persists with the session: through a rename, a service restart
//     and a revive.
//   - State.Engine is reported on every state read and listing; a change
//     publishes session.state. A sleeping session reads `idle`, never `dead` or
//     `unknown`, and announces no close.
//   - A message wakes the engine. A read never does, nor does SetSleep, rename,
//     close, or a held `turn: "next"` message.
//   - Interrupt, respond and keys. A sleeping session has no turn, question or
//     approval open (ADR decision 4), so these have nothing to act on: none may
//     start a turn or send a message. Whether the driver starts the engine to
//     answer is the driver's choice — the outcome is the same, only the cost
//     differs. A new driver should not: accept the interrupt with a note that no
//     turn runs, refuse the respond as for a request already answered. opencode
//     keeps starting its server, however the time was set.
//   - The clock starts when an answer is finished. A shorter time that has
//     already passed applies at once.
type Sleeper interface {
	SetSleep(ctx context.Context, req fleet.Request, ref fleet.SessionRef, after fleet.SleepAfter) (fleet.Ack, error)
}

// IdleStopper is an OPTIONAL marker beside Sleeper (muster #1026): a driver that
// does not declare DriverCapabilities.Sleep but stops idle engines by a setting
// of its own. opencode reports true when FLEET_OPENCODE_IDLE_STOP is set and the
// driver is not in shared mode.
//
// It exists so a create carrying `"never"` can be judged against the operator's
// bounds even though the runtime does not declare `sleep`: with a `longest` set,
// `never` is out of bounds (nothing bounds a driver that never stops on its own,
// but one that DOES stop must let the operator cap it).
type IdleStopper interface {
	StopsIdleEngines() bool
}

// Switcher is an OPTIONAL capability: a driver whose runtime can change a
// RUNNING session's model or effort level (POST …/model, POST …/effort, muster
// #526). A driver that cannot answers unsupported at the service and declares
// no DriverCapabilities.Switch; it never emulates the change by typing the
// runtime's slash command on a caller's behalf through `input`.
//
// The service has already checked the value against the declaration; a driver
// checks again, against its own list and fleet.ValidSwitchValue, before it
// types anything — the value becomes part of a command typed into a session.
//
// The receipt carries the usual outcome: submitted when the runtime's own
// record confirmed the command, unknown when nothing confirmed it in time,
// refused (with a reason) when the session was busy or a prompt was showing.
// A confirmed switch carries DeliveryReceipt.SwitchedRun, the start time of the
// session it was confirmed on; the service records the value against that run
// and reports it (Session.Model, Session.Effort; muster #611). A command it
// typed and did not see answered it names in DeliveryReceipt.TypedSwitch
// instead (SwitchSettler, muster #775). A driver keeps no memory of either.
type Switcher interface {
	SwitchModel(ctx context.Context, req fleet.Request, ref fleet.SessionRef, model string) (fleet.DeliveryReceipt, error)
	SwitchEffort(ctx context.Context, req fleet.Request, ref fleet.SessionRef, effort string) (fleet.DeliveryReceipt, error)
}

// DataSwitcher is an OPTIONAL marker beside Switcher (muster #936): the driver
// hands a switch value to its runtime as a field of a protocol and never types
// it, so the service takes any value of the declared set that
// fleet.ValidListedSwitchValue allows, also one the plain-token rule of a typed
// value refuses, such as a "provider/model" id.
type DataSwitcher interface {
	SwitchesByData()
}

// SwitchSettler is an OPTIONAL capability beside Switcher: reading, after the
// call has returned, what the runtime answered a switch command (muster #775) —
// one typed before the runtime had written a record, or one that opened the
// runtime's own prompt for a person. The service keeps the TypedSwitch and
// passes it back on a read; the driver keeps nothing between calls.
//
// Only the runtime's own answer decides: the command handed over, a prompt that
// closed, or the model the runtime is seen to run are not evidence. cwd and
// conversation are what the service knows of the session now, used only when p
// names no record. The returned TypedSwitch is p with its read position moved.
type SwitchSettler interface {
	SettleSwitch(ctx context.Context, p fleet.TypedSwitch, cwd fleet.AbsolutePath, conversation string) (SwitchVerdict, fleet.TypedSwitch)
}

// SwitchVerdict is what SwitchSettler read.
type SwitchVerdict int

const (
	// SwitchUndecided: the runtime has not answered the command.
	SwitchUndecided SwitchVerdict = iota
	// SwitchApplied: it answered that the value is set.
	SwitchApplied
	// SwitchNotApplied: it answered anything else, a person's "no" included.
	SwitchNotApplied
)

// ReviveSpec is what a caller hands POST …/revive (muster #427): the
// environment the session was created with, which no restart keeps, and the
// context file it was created with.
type ReviveSpec struct {
	// Env is the caller-supplied environment, by name. It lives in memory for the
	// one relaunch and is never written anywhere: not the session's record, not a
	// log line, not an event, not an error message (muster #282).
	Env map[string]string
	// ContextRef, when set, must name the file the create named; it is a check, not
	// a way to change the session's context. Empty means "the recorded one".
	ContextRef fleet.AbsolutePath
	// MayBypass is whether the caller may relaunch a session created to run its
	// tools unasked, in the permission-bypass posture or in `auto`: the service
	// sets it from the principal's `send` grant, the same grant a create asking
	// for either needs. It is never carried to a peer, which computes it from its
	// own table.
	MayBypass bool
}

// Reviver is an OPTIONAL capability: a driver that can bring a session a restart
// left `unknown`, "needs re-creation", back to running with the environment its
// caller supplies again (POST …/revive, muster #427). A driver that cannot
// answers unsupported at the service and declares no DriverCapabilities.Revives.
//
// The session keeps its id, its directory and its conversation: the driver
// relaunches the session's own server on what it already holds and confirms the
// runtime finds the session by id. Nothing about the environment is kept, so a
// restart lists the session `unknown` again. A session that is not listed
// `unknown` for that reason (one that is running, or whose relaunch failed for a
// cause that has nothing to do with the environment) is refused with a conflict
// carrying ReasonNotRevivable, and nothing is started.
type Reviver interface {
	Revive(ctx context.Context, req fleet.Request, ref fleet.SessionRef, spec ReviveSpec) (fleet.Session, error)
}

// RecreationReporter is an OPTIONAL capability, same shape as CounterReporter: a
// driver that can say, from memory, what its last start cost in sessions it could
// not relaunch for want of their callers' environment, and how many of those still
// wait (muster #510). It is what GET /v1/health reports as `needsRecreation`, so a
// monitor that polls health sees an upgrade's cost without reading the restart log
// or running the doctor against the records.
//
// Optional because only a driver that keeps sessions across a restart and cannot
// keep a caller's environment has anything to count; a driver that does not
// implement it, and one whose last start left nothing, report nothing.
//
// A count and never an id, a name or a variable name: the service answers one
// number per runtime and a session's identity is its caller's to know.
type RecreationReporter interface {
	// NeedingRecreation returns how many sessions the last start of this driver left
	// listed `unknown` for want of their callers' environment (left), and how many of
	// those are still so (waiting). A session leaves the second count when its caller
	// revives it or closes it; neither count ever includes a session created after the
	// start, which has a server. left is fixed for the life of the driver, and
	// waiting never exceeds it.
	NeedingRecreation() (left, waiting int)
}

// CapturedExit is one session's own process exit, captured by an
// ExitReporter driver in the same pass that removed the session from its
// runtime (muster #235). ID is the driver's own session id; the caller
// already knows which runtime it asked.
type CapturedExit struct {
	ID   string
	Exit fleet.SessionExit
	// StartedAt is the start time of the session that exited, from the row the
	// driver reaped (muster #611): an id is reused, and an exit ends only the
	// record of its own run. Nil when the driver did not know it.
	StartedAt *fleet.Timestamp
}

// ExitReporter is an OPTIONAL capability: a LOCAL driver that can capture
// what a session's own process reported when it exited on its own, before
// the driver removed the session that held it (muster #235). Peer
// drivers never implement it — a peer reports its own exits through its own
// ClosedSession records, read via ClosedLister above, not through this.
//
// The service drains this right after List, so a session this driver
// captured an exit for is tombstoned with that exit's status and screen
// path rather than the generic "absent from a listing" a driver with no such
// visibility leaves behind.
type ExitReporter interface {
	// DrainExits returns every exit captured since the last drain and
	// forgets them — each call answers "since I last asked", never
	// "everything ever measured". A driver with nothing new returns nil.
	DrainExits() []CapturedExit
}

// CapturedUsage is what a FinalUsageReporter driver kept of one session's usage
// at the moment it removed the session (muster #485). ID is the driver's own
// session id; the caller already knows which runtime it asked.
type CapturedUsage struct {
	ID    string
	Usage fleet.ClosedUsage
}

// FinalUsageReporter is an OPTIONAL capability: a LOCAL driver that reads what
// a session spent from a record that goes away with the session, and so must
// say it before it goes (muster #485). Peer drivers never implement it — a peer
// keeps its own closed-session records, which arrive carrying the figures
// through ClosedLister.
//
// It follows ExitReporter's shape for the same reason: the driver alone sees
// the moment of removal, and the service writes the closed-session record. The
// service drains it right after a close it relayed was accepted, and right
// after List, so a session removed any other way (the runtime deleted it, its
// process went away) is tombstoned with its figures in the same pass that
// notices it is gone.
//
// A driver reports a session only when it has a figure: no figure is not a
// zero figure, so a session that never reported usage is simply not in the
// drain.
type FinalUsageReporter interface {
	// DrainFinalUsage returns every figure kept since the last drain and
	// forgets them — each call answers "since I last asked". A driver with
	// nothing new returns nil.
	DrainFinalUsage() []CapturedUsage
}

// SubscribeFilter narrows which events a subscription receives (§3, §5.5).
//
// # Granularity is a cost parameter, not a convenience
//
// §5.5's amendment records why this type has the shape it does. On a
// substrate where watching a session's content costs a connection — as it
// does on the first driver, where content notifications are delivered only
// to a client attached to that session — the filter decides whether a
// subscription costs O(subscribers) or O(sessions).
//
// Naming sessions is therefore not sugar over CwdPrefix. A caller that can
// only describe what it wants ("everything under this directory") makes the
// driver attach to every match; a caller that can name it attaches to one.
// The earlier shape forced the first behaviour on every caller, including
// those who knew exactly which session they meant.
//
// Both fields narrow, and they compose with AND — the same rule ListFilter
// follows, so a caller does not have to remember two conventions. The zero
// value means no filter.
type SubscribeFilter struct {
	// Sessions names specific session ids on this machine. Empty means no
	// id constraint.
	//
	// Ids are recyclable (§5.4), and a subscription that names one inherits
	// that: if the session at this id dies and a new one takes the name,
	// the stream will carry events for the new one. This is safe rather
	// than surprising only because the discontinuity is ANNOUNCED — the
	// subscriber receives session.closed and then session.created, so it
	// can tell the difference. A stream that silently swapped subjects
	// would be §7.3's silent gap in another costume.
	Sessions []string

	CwdPrefix string

	// Machine keeps only frames about this machine's sessions (muster #574).
	// Like ListFilter.Machine it is applied by the service, where the machine of
	// a frame is known, and decides which peers the service streams from at all:
	// Matches, which sees a session and not a machine, ignores it.
	Machine fleet.MachineId
}

// Matches reports whether a session satisfies this filter.
func (f SubscribeFilter) Matches(id, cwd string) bool {
	if f.CwdPrefix != "" && !strings.HasPrefix(cwd, f.CwdPrefix) {
		return false
	}
	if len(f.Sessions) == 0 {
		return true
	}
	for _, want := range f.Sessions {
		if want == id {
			return true
		}
	}
	return false
}

// EventStream is a driver-owned handle for a live subscription (§3, §4).
// Next blocks until an event is available, ctx is cancelled, or the stream
// ends — a req is never expected to poll (§5.5).
type EventStream interface {
	Next(ctx context.Context) (fleet.Event, error)
	Close() error
}

// # Every operation carries the caller's authority
//
// Each method takes a fleet.Caller as its second argument, and that position
// is not cosmetic. §13 requires a proxying service to carry the caller to the
// peer, and §6 requires every remote-originated mutation to be logged with its
// actor. Neither is satisfiable if the operations have nowhere to carry a
// principal.
//
// What the peer is shown is ADR 860: a relaying machine with a credential of
// its own there authenticates as itself, the peer judges the call by what it
// grants that machine, and the caller's principal travels as an assertion that
// grants nothing. With one shared token the caller's credential is forwarded
// and the peer judges that. Where a method below says a relaying driver
// forwards a call, this is how the owning machine authorizes it.
//
// An earlier revision passed this out of band in a context value, which a
// service could silently forget to attach — whereupon a remote driver's
// natural fallback was its own credential, the request succeeded, and the
// authorization was quietly widened. As a parameter it cannot be omitted,
// and a driver cannot compile without deciding what to do with it. That is
// the entire point of the position it occupies.
//
// A local driver may legitimately ignore Credential; it must still not
// invent a Principal it was not given. A remote driver with no credential of
// its own for its peer must refuse rather than substitute — see
// internal/drivers/remote.
//
// Driver implements the §3 operations for one runtime on one machine (§4).
// A driver whose implementation is an HTTP client to a peer muster
// (§4.2, "the remote driver") satisfies this exact same interface — that
// is the entire federation design: if Driver cannot express "a session on
// another machine," Driver is wrong.
//
// # List must return a self-contained envelope, not a bare slice
//
// The spec's §3 operations table writes `list(filter?) -> SessionRef[]`,
// but that pseudocode does not survive transcription intact, for two
// independent reasons:
//
//  1. §9 requires every plural response to be a Collection envelope with
//     Sources, never a bare array — and api-http.md §3.2 confirms this
//     applies even to a single machine answering for itself alone
//     (scope=local still "carries exactly one SourceStatus").
//  2. §13.2 requires a service proxying a peer's answer to *adopt* that
//     peer's own self-reported SourceStatus rather than manufacture a
//     fresh "ok" from the mere fact that the call succeeded. A remote
//     driver's List, under the hood, receives a Collection (with the
//     peer's own SourceStatus already inside it) over HTTP; if List's
//     return type were a bare []Session, the remote driver would have no
//     choice but to unwrap and discard that SourceStatus to fit the
//     signature — which is exactly the bug §13.2 names.
//
// So List returns Collection[Session], not []SessionRef: full Session
// values (state included) so a req enumerating N sessions never has to
// follow up with N State() calls — measurement on the first two drivers
// found per-session subprocess spawns dominate cost at roughly 2 per
// session — and a Collection so a local driver's single self-report and a
// remote driver's relayed peer-report are the same shape at this
// interface, not two.
//
// A driver that implements List by looping State() internally has
// reproduced the cost this interface exists to avoid; that is a
// correct-looking bug, not a style nit.
type Driver interface {
	// Capabilities declares what this driver can do (§4.3). Must satisfy
	// fleet.DriverCapabilities.Validate (§4.4: DeadlineMs > 0) — enforced
	// at registration by the service, not here.
	Capabilities() fleet.DriverCapabilities

	// Create starts a session (§3). key is the caller-supplied idempotency
	// key (§10, api-http.md §3.3: "Idempotency-Key is required, not
	// optional") — a repeat key within the retention window must return
	// the existing Session rather than creating a second session.
	//
	// # Why this returns fleet.Session, not fleet.SessionRef (muster
	// # #84, #85, #86)
	//
	// The driver is the only party in this service that knows what a create
	// actually did — which pin the runtime substituted or refused, whether a
	// surface it operates came up under this session, whether a create-time
	// prompt was delivered. A caller of Create that received only a
	// SessionRef had nothing to build the create response from except the
	// SessionSpec it was handed back, which is the caller's own request
	// wearing this service's voice: three separate, measured defects, all
	// the same shape — a response reporting what was REQUESTED because the
	// only other party in a position to report what was APPLIED had no
	// channel to say so.
	//
	// A driver that cannot fill a field of the returned Session leaves it at
	// its zero value — §5.7, the same discipline every other field on this
	// type already holds itself to. This is deliberately the same shape
	// List already returns per session, not a second, poorer shape: a
	// caller reading the 201 body and the first 200 body of the same
	// session should never be able to tell they came from different code.
	//
	// # Names (muster #926)
	//
	// A driver that names the session it starts asks ClaimName about the
	// final string before it uses it, and numbers on when the answer is no
	// (ClaimNumbered): the name is one a session this driver cannot see
	// answers to.
	Create(ctx context.Context, req fleet.Request, key string, spec fleet.SessionSpec) (fleet.Session, error)

	// Send delivers input (§3). Unlike Create, Send is not idempotent and
	// must not pretend to be (§10) — repeat delivery is a legitimate
	// req intent.
	//
	// req.Expect.StartedAt, when set, binds the write to the run that started
	// then (muster #938): a check made before the call cannot do that, because a
	// new session can take the id between the two. A local driver corroborates it
	// against the very thing it is about to write to, and otherwise writes
	// nothing and answers ErrAnotherSession. A driver whose runtime reports no
	// start time for a session has nothing to compare and writes by id.
	Send(ctx context.Context, req fleet.Request, ref fleet.SessionRef, text string, opts SendOptions) (fleet.DeliveryReceipt, error)

	// State reads current state (§3). May return fleet.StatusUnknown as an
	// ordinary, successful result (§2.3) — that is not the same thing as
	// this method returning an error.
	State(ctx context.Context, req fleet.Request, ref fleet.SessionRef) (fleet.SessionState, error)

	// Respond answers a prompt the session is blocked on (§3). A driver
	// must REFUSE when no prompt is present: a keypress delivered to a
	// session that is not asking anything is a stray input the caller never
	// intended, and on this substrate it lands in whatever the session was
	// doing.
	Respond(ctx context.Context, req fleet.Request, ref fleet.SessionRef, resp fleet.Response) (fleet.DeliveryReceipt, error)

	// Interrupt and Close express intent only (§3, api-http.md §3.3: both
	// wire to 202 Accepted); confirmation of what actually happened
	// arrives later as a state change on the event stream (§4), never as
	// this call's return value.
	Interrupt(ctx context.Context, req fleet.Request, ref fleet.SessionRef) (fleet.Ack, error)
	Close(ctx context.Context, req fleet.Request, ref fleet.SessionRef) (fleet.Ack, error)

	// Discard removes unsent text from the composer WITHOUT submitting it.
	//
	// The missing verb between "run it" and "destroy the session that holds
	// it". `send` delivers and submits, `respond` answers a question, `close`
	// destroys the session — so a caller holding text that must never be
	// submitted had no safe move at all.
	//
	// expectDigest is SessionState.ComposerDigest as the caller last saw it.
	// A driver must refuse when it does not match what is there now: this
	// destroys somebody's typing, and a caller that has not seen the current
	// text has no business deleting it. Empty means the caller is discarding
	// blind and a driver may refuse outright.
	//
	// Discarding an already-empty composer succeeds. A caller retrying after a
	// timeout must not be told it failed for having previously worked.
	//
	// opts.Force (muster #136) is the escape hatch once the ordinary
	// pass has already been proven futile against this EXACT residue: a
	// caller with a corroborated digest, past what a budgeted clear pass
	// could reach, asking for the composer back without destroying the
	// session — see DiscardOptions' own doc for why this does not relax
	// expectDigest.
	Discard(ctx context.Context, req fleet.Request, ref fleet.SessionRef, expectDigest string, opts DiscardOptions) (fleet.Ack, error)

	// Rename changes a session's id, on a substrate whose id is its name. It is
	// never called on a FixedIDHolder, whose id the service leaves alone while
	// changing the name it holds (muster #872).
	//
	// Corroborated exactly as Close is, and for the same reason: it acts on one
	// specific session, and an id alone does not identify one (§5.4).
	//
	// A driver that cannot rename returns ErrUnsupported rather than
	// approximating one — §5.6, degrade never emulate. Renaming is not
	// universal across substrates, and on some the id is not a name at all.
	//
	// On success the service emits EventSessionRenamed so subscribers
	// filtering by id can re-key.
	//
	// Returns fleet.RenameAck, not the bare fleet.Ack every other
	// intent-only operation returns (muster #222) — Rename's id half is
	// not intent-only: it has already happened, or it has not, by the time
	// this returns. This method reports ONLY that id half; a driver leaves
	// RenameAck.Title nil (the service fills it in — see TitleSyncer below,
	// and internal/service/rename_title.go). A relaying driver forwards
	// whatever RenameAck the peer answered with, title included.
	Rename(ctx context.Context, req fleet.Request, ref fleet.SessionRef, to string) (fleet.RenameAck, error)

	// List returns every session this driver knows about in one call —
	// see the type-level doc comment above for why the signature is
	// Collection[Session], not []SessionRef.
	List(ctx context.Context, req fleet.Request, filter ListFilter) (fleet.Collection[fleet.Session], error)

	// Subscribe opens a live event stream (§3, §5.5). A driver that cannot
	// support subscriptions returns ErrUnsupported rather than emulating
	// one with polling underneath (§5.6).
	Subscribe(ctx context.Context, req fleet.Request, filter SubscribeFilter) (EventStream, error)
}

// EnvironmentReporter is an OPTIONAL capability: a driver that can say what
// environment a session's process actually received.
//
// Optional rather than part of Driver, because this is not a question every
// substrate can answer and adding it to the interface would force every driver
// to write a stub that says so. A service type-asserts for it and reports the
// absence honestly (§5.7), which is the same shape as any other capability
// nobody has claimed.
//
// The record must never carry variable VALUES — see fleet.SessionEnvironment.
// The reason the type exists at all is that the environment in question is
// the one holding credentials.
type EnvironmentReporter interface {
	Environment(ctx context.Context, req fleet.Request, ref fleet.SessionRef) (fleet.SessionEnvironment, error)
}

// TurnReader is an OPTIONAL capability (muster #258): a driver that can read
// back what a session's agent wrote — its assistant turns, and nothing else —
// from the runtime's own record of the conversation.
//
// Optional for the same reason EnvironmentReporter is: not every substrate keeps
// a record the service can read, and a service type-asserts and reports the
// absence as `unsupported` rather than forcing every driver to write a stub.
//
// # What an implementation owes the caller
//
// The boundary is docs/adr/258-assistant-turns-read.md, and it is not the
// implementation's to widen: only the text the agent itself wrote. Tool calls
// and results, inbound messages (human or another session), system and hook
// output, reasoning blocks, sub-agent entries and the runtime's own synthetic
// notices are never returned, whatever the record holds. An implementation that
// cannot tell an entry's provenance with certainty leaves it out.
//
// req.Expect.StartedAt, when set, is corroborated against the live session
// before anything is read, and a disagreement is fleet.ErrAmbiguousTarget — a
// recycled id must not hand one session's words to a caller who meant another's
// (§5.4). A session the machine does not hold is fleet.ErrNoSuchSession. A
// cursor that no longer refers to this session's record (the conversation was
// replaced or the record shrank) is fleet.ErrAmbiguousTarget as well: the
// caller's belief is stale, and resuming from a different file at the same
// offset would be the same mistake as acting on a recycled id.
//
// A relaying driver forwards the query and the corroboration to the machine that
// owns the session; that machine's service applies its own authorization to the
// relayed call (§13, ADR 860).
//
// Implementing this does not say a runtime can be read: a relaying driver always
// implements it, and a terminal driver implements it even where no record store
// is configured. What a client learns is DriverCapabilities.ReadsTurns, which a
// driver declares for itself (muster #379); a driver that declares it true must
// implement this.
type TurnReader interface {
	Turns(ctx context.Context, req fleet.Request, ref fleet.SessionRef, q fleet.TurnsQuery) (fleet.TurnsPage, error)
}

// RecordReader is an OPTIONAL capability (muster #441): a driver that can read
// back a session's record — what was said in it, by both sides, in the kinds
// the driver's reader admits — from the runtime's own record of the conversation.
//
// It is the wider sibling of TurnReader and a separate interface on purpose: the
// two answer to different grants (`record` and `send`), carry different cursors
// and have different boundaries (docs/adr/441-a-sessions-full-record-is-read-under-its-own-grant.md
// and docs/adr/258-assistant-turns-read.md). A driver may implement either, both
// or neither, and a service type-asserts and reports the absence as
// `unsupported`.
//
// # What an implementation owes the caller
//
//   - An allow-list over the runtime's own fields, enforced where the record is
//     read and nowhere downstream. An entry the reader cannot classify with
//     certainty is left out, never guessed at. Which kinds a driver emits today
//     is listed per driver in the ADR; a kind it does not emit is absent from
//     every page, not empty.
//   - RecordPage.Format is fleet.RecordFormat, and Messages is never nil.
//   - req.Expect.StartedAt, when set, is corroborated against the live session
//     before anything is read, and a disagreement is fleet.ErrAmbiguousTarget. A
//     session the machine does not hold is fleet.ErrNoSuchSession. A record that
//     cannot be identified yet is fleet.ErrNoTurnRecord (404, retryable).
//   - A cursor that no longer refers to this session's record is
//     fleet.ErrAmbiguousTarget; a value that is not a record cursor at all is a
//     plain error, which the service maps to `invalid`. A turns cursor is not a
//     record cursor.
//   - q.Limit of zero is fleet.DefaultRecordLimit; one outside 1..MaxRecordLimit
//     is an error, never clamped.
//   - q.Before (muster #529), which the service never sends together with
//     q.Since, asks for the entries before the place a RecordPage.Prev named. A
//     page answering it, and a page answering neither cursor, states HasOlder
//     (false when nothing lies behind it) and carries Prev exactly when HasOlder
//     is true; a page answering q.Since states neither. A driver that cannot
//     page backward must not ignore Before and answer the newest page: it
//     refuses.
//
// A relaying driver forwards the call to the machine that owns the session and
// never reads, filters or rewrites a message; that machine's service applies its
// own authorization (the `record` grant included) to the relayed call (§13,
// ADR 860).
type RecordReader interface {
	Record(ctx context.Context, req fleet.Request, ref fleet.SessionRef, q fleet.RecordQuery) (fleet.RecordPage, error)
}

// RecordMediaReader is an OPTIONAL capability (muster #442): a driver whose record
// carries `image` entries can read one of those images back by the reference the
// entry carries. It is a separate interface from RecordReader because a driver
// may read a record and carry no images; the service answers `unsupported` when a
// driver does not implement it.
//
// # What an implementation owes the caller
//
//   - The same corroboration a record read owes: req.Expect.StartedAt is checked
//     against the live session before anything is read, a session the machine
//     does not hold is fleet.ErrNoSuchSession, a record that cannot be identified
//     is fleet.ErrNoTurnRecord.
//   - A reference is read through the SAME allow-list that produced it, against
//     the session the caller named: a reference that is malformed, unknown, issued
//     against another conversation, or that no longer names an admissible image is
//     fleet.ErrNoSuchMedia — one answer for all four, never another session's
//     image.
//   - The bytes returned are the image the entry named, at most
//     fleet.MaxRecordMediaBytes, checked to be the content type returned.
//
// A relaying driver forwards the call and never reads or rewrites the bytes; the
// owning machine applies its own authorization to the relayed call (§13,
// ADR 860).
type RecordMediaReader interface {
	RecordMedia(ctx context.Context, req fleet.Request, ref fleet.SessionRef, media string) (fleet.RecordMedia, error)
}

// ComposerReader is an OPTIONAL capability (muster #276): a driver that can say
// what text is sitting unsent in a session's composer, not merely that some is.
//
// Optional for the same reason TurnReader is: a service type-asserts and reports
// the absence as `unsupported` rather than forcing every driver to stub it.
//
// # What an implementation owes the caller
//
//   - The text is the composer's own, as `discard` would compare it, and
//     ComposerDigest is the digest `discard` accepts for exactly that text. A
//     read and a discard that follows it therefore agree by construction.
//   - A composer the driver cannot read as a whole (clipped by the window,
//     covered by a dialog, replaced by a feedback panel) is a refusal with
//     ErrAmbiguousTarget's meaning, never an empty answer: "nothing is there"
//     would be a claim about text the driver has not seen (§5.7).
//   - corroboration: req.Expect.StartedAt, when given, refuses a session that
//     has been replaced under the same id.
//
// A relaying driver forwards the call to the machine that owns the session; that
// machine's service applies its own authorization to the relayed call (§13,
// ADR 860).
type ComposerReader interface {
	Composer(ctx context.Context, req fleet.Request, ref fleet.SessionRef) (fleet.ComposerRead, error)
}

// HoldRelayer is an OPTIONAL capability (muster #588): a driver that reaches the
// machine that owns a session, and so can list that machine's held sends for it
// and cancel one. A local driver does not implement it: the service holds the
// sends of its own machine's sessions itself, and a peer's holds live on the peer.
//
// A relaying driver forwards the call; the owning machine's service applies its
// own authorization to the relayed call (§13, ADR 860). "Own holds only" is
// judged there too, against the principal it recorded: the asserted name
// together with the relaying machine's.
type HoldRelayer interface {
	Holds(ctx context.Context, req fleet.Request, ref fleet.SessionRef) (fleet.HoldList, error)
	CancelHold(ctx context.Context, req fleet.Request, ref fleet.SessionRef, holdID string) (fleet.Hold, error)
}

// NextTurnRelayer is a HoldRelayer that can say whether its peer carries a
// send's `turn: "next"` (muster #749). A build that does is also one that keeps a
// relayed session's list of held sends to that session alone, so the list is
// relayed for a session only to such a peer. The error wraps the refusal when the
// peer does not say so.
type NextTurnRelayer interface {
	RequireNextTurn(ctx context.Context, req fleet.Request) error
}

// StrandFinisher is an OPTIONAL capability (muster #589): a driver that keeps
// its own memory of the deliveries it left in a session's composer, and can
// finish one without the sender asking again.
//
// StrandedSessions is the sessions that memory covers (a live record or a
// tombstone of one). It reads memory only and may be called often. FinishStranded
// acts only when the session is idle with text in its composer that the driver's
// own memory proves is its own delivery — the proof the draft rule (#180)
// already accepts, and the one SessionState.StrandedDelivery reports — and then
// submits it exactly as a resumeIfStranded retry would. handled is false when
// there was nothing to finish right now (not idle, nothing proven, a person's
// text): nothing was written. A driver never finishes text it cannot prove.
//
// A relaying driver does not implement it: the machine that owns the session
// finishes its own strand.
type StrandFinisher interface {
	StrandedSessions() []string
	// onWrite is the SendOptions.OnWrite of the write it makes (muster #605);
	// nil is allowed.
	FinishStranded(ctx context.Context, req fleet.Request, ref fleet.SessionRef, onWrite func()) (receipt fleet.DeliveryReceipt, handled bool, err error)
}

// UnaskedWriter is implemented by a driver that can write text into a session on
// its own, outside any Send (muster #605): a message it believes lost, written
// once more. It calls the function it was given with the session's id before the
// write, holding none of its own locks. The service then no longer knows whose
// text the session is acting on.
type UnaskedWriter interface {
	SetUnaskedWrites(func(sessionID string))
}

// MarkerEnvironment is an OPTIONAL capability (muster #714): a driver whose
// machine environment can be scoped to a session marker says whether spec would
// be started with a different set of it without that marker. A paced relaunch
// cannot pass a marker the session's name no longer ends with — the create would
// append it — so it leaves such a session alone instead.
type MarkerEnvironment interface {
	EnvironmentNeedsMarker(spec fleet.SessionSpec) bool
}

// ReservedEnvReporter is an OPTIONAL capability: a driver whose delivery
// module needs to be the sole setter of some environment variables for a
// session's agent process (#180). Session create refuses caller-supplied env
// naming any of them, before the driver is asked to create anything.
//
// Optional for the same reason EnvironmentReporter is: most substrates have
// no such names. A relaying driver does not implement it — the owning
// machine's service applies its own driver's answer.
type ReservedEnvReporter interface {
	ReservedEnv() []string
}

// KeySender is an OPTIONAL capability: a driver that can deliver a raw key
// event to a session's screen.
//
// Optional rather than part of Driver, the same trade EnvironmentReporter
// makes. Pressing a key is substrate-specific in a way list and send are not —
// a runtime driven by an API may have no notion of one — and putting it on the
// interface would force every driver to write a stub whose only content is
// that it cannot. A service type-asserts for it and reports the absence as
// `unsupported`, honestly, which is what §5.6 asks for instead of an emulation.
//
// # What a driver implementing this owes the caller
//
// A raw key goes to a screen nobody classified, so there is no prompt and no
// SessionPrompt.Nonce to check an answer against. Three obligations replace it,
// and a driver that skips any of them has built a way to press Enter on a
// session at random:
//
//  1. REFUSE on a stale expectDigest. It is SessionState.ScreenDigest as the
//     caller last saw it. Empty means the caller is pressing keys on a screen
//     it has not read, and must be refused outright — the same ruling `discard`
//     already makes about deleting text nobody looked at.
//  2. REFUSE when the composer holds unsent text. `Enter` there submits
//     somebody's half-typed message, which is the precise harm `send` refuses
//     to cause by appending to a busy composer; this must not become the way
//     around that.
//  3. CONFIRM, or say it could not. A key that landed on a dialog changes the
//     screen; a key the dialog swallowed does not. An unchanged screen is
//     reported as OutcomeUnknown with the reason saying so — never as
//     submitted, because a supervisor told a keypress landed stops trying.
//
// One key per call, and that is the interface, not a convenience. After the
// first key the screen is different, so every key after it in a batch would be
// delivered against a digest describing something that no longer exists — which
// is exactly what the digest was added to prevent.
type KeySender interface {
	Keys(ctx context.Context, req fleet.Request, ref fleet.SessionRef, key fleet.KeyName, expectDigest string) (fleet.DeliveryReceipt, error)
}

// FixedIDHolder is an OPTIONAL capability (muster #872): a driver whose runtime
// addresses its sessions by ids of its own, which a rename does not move. For
// such a driver the service holds the session's name itself and never calls
// Rename; the driver only brings the runtime's title along, where it has one
// (TitleSyncer). It is a declaration and not "Rename returned unsupported",
// which also means that a runtime cannot rename at all.
type FixedIDHolder interface {
	FixedIDs() bool
}

// TitleSyncer is an OPTIONAL capability (muster #222): a driver whose
// runtime keeps its own idea of a session's title, apart from the id
// Rename changes, and that can bring that title to a new name.
//
// Optional for the same reason every other capability on this list is: most
// substrates have no such concept, and the service reports that honestly as
// fleet.TitleNotApplicable (internal/service's rename_title.go) rather than
// forcing every driver to write a stub that says so.
//
// Called by the service AFTER the rename has taken effect. Where Rename moved
// the id, ref.ID is the CURRENT (new) id, which is also the title wanted. For a
// FixedIDHolder the id did not move: ref.ID is that id and ref.Name the title
// wanted (muster #872). Never fails the caller's rename:
// every outcome, including an outright refusal to attempt delivery, is a
// fleet.TitleSync value with its own status and evidence, never an error
// that would make a successful id-rename look like it failed.
//
// A remote/relaying driver does NOT implement this: the peer machine's own
// service already ran this exact step against its own driver, and whatever
// title its RenameAck carries is forwarded by Rename verbatim.
type TitleSyncer interface {
	SyncTitle(ctx context.Context, req fleet.Request, ref fleet.SessionRef) fleet.TitleSync
}

// CounterReporter is another OPTIONAL capability, same shape as
// EnvironmentReporter: a driver that keeps its own named counters (see
// internal/drivers/tmux/counters.go) and can hand back a snapshot of them.
//
// Optional for the same reason: not every substrate accumulates a count
// worth exposing, and forcing every driver to implement a method that
// returns an empty map would be a stub written for no reader.
//
// Counters is a plain synchronous read of in-memory state, unlike
// Environment — there is no substrate round trip to bound, so it takes
// neither a context nor a caller. The registry it reads already states its
// own constraint: an integer per name, never anything drawn from a
// session's screen. #9 is the first caller of this snapshot; it is read
// through GET /v1/health, next to startedAt, so a reader has the divisor
// that turns a count into a rate without a second call.
type CounterReporter interface {
	Counters() map[string]int64
}

// BuildReporter is another OPTIONAL capability, same shape as
// CounterReporter: a driver fronting a PEER machine that has learned, by
// probing that peer's own /v1/health, which code it is running.
//
// Optional rather than a Driver method because a LOCAL driver's build is
// this service's own — already known as fleet.SelfBuild() at construction,
// with nothing to probe — so forcing every driver to implement a method
// that would only ever repeat that same self-evident value is a stub
// written for no reader. Only a driver fronting a peer ever has something
// worth saying here, and only the remote driver implements it today.
//
// A driver that does not implement this interface must read as an unknown
// build (fleet.Build{}, Known: false) to its caller, never as a zero value
// that looks like a plausible answer — muster #121, and the same
// discipline fleet.Build's own doc comment states for §5.7.
type BuildReporter interface {
	Build() fleet.Build
}

// AgentProgramReporter is another OPTIONAL capability, same shape as
// BuildReporter: a driver whose sessions each start a program on THIS machine
// (the agent CLI) can say whether that program can be found the way a session
// would find it (muster #342).
//
// Optional because most drivers have no such program to look for: a driver
// fronting a peer cannot know, and a runtime that is its own program is
// already judged when it is built (OptionalRuntime). Only a driver that
// registers fine without its agent installed has something to say.
//
// The answer is a fact about the machine right now, so a driver may cache it
// briefly but must not remember it for the life of the process: installing
// the program is the whole fix, and it must not need a restart.
//
// Missing is true only when the program was positively not found. A check
// that could not be made (the shell would not start, the probe timed out)
// reads as "not missing": the service must not take a working runtime offline
// on a probe's bad day.
type AgentProgramReporter interface {
	AgentProgramMissing(ctx context.Context) (program string, missing bool)
}

// RuntimeRefusalReporter is another OPTIONAL capability, same shape as
// AgentProgramReporter: a driver whose sessions each start a runtime BINARY on
// THIS machine can say whether that binary is a version this driver supports
// (muster #667).
//
// Optional because most drivers front a peer, or are the runtime themselves. It
// is asked on every list and every health read and before every start, so a
// driver must answer it cheaply and must not remember the answer for the life
// of the process: a binary replaced under the service must be judged again. The
// driver is expected to key its verdict to the file itself (a change to its
// bytes, size or mode), not to time.
//
// Refused is true only when the runtime's version was positively read and is
// outside the range supported, or when the driver knows for another reason that no
// session can start (cause says which: a part of the runtime is gone, or this build
// starts none yet). A read that could not be made (the file is gone,
// the probe timed out or failed) reads as "not refused": the same rule as
// AgentProgramReporter, because a check's bad day must not take a runtime
// offline, and a create on such a runtime still reaches the driver's own typed
// start failure.
//
// The reason names the version found and the versions supported, never a path,
// so a refusal can be shown and quoted without leaking the machine's layout.
type RuntimeRefusalReporter interface {
	RuntimeRefusal(ctx context.Context) (cause fleet.UnavailableCause, reason string, refused bool)
}

// PeerDownReporter is another OPTIONAL capability, same shape as
// BuildReporter: a driver fronting a PEER machine that remembers its own
// recent failures and can say, from memory and without a network call, that
// the peer has stopped answering (muster #237).
//
// Optional for the same reason BuildReporter is: a LOCAL driver has no
// transport to fail. The service reads it where it would otherwise dial a
// peer just to learn what the previous calls already established
// (GET /v1/machines), so a sleeping peer costs a read a map lookup rather
// than the full deadline.
//
// A driver that does not implement it reads as "not known to be down": the
// service falls back to asking, exactly as it did before.
type PeerDownReporter interface {
	// PeerDown reports whether the peer is currently marked down, when it
	// began failing, and how many consecutive calls have failed since.
	PeerDown() (down bool, since time.Time, failures int)
}

// MaxInputBytesReporter is another OPTIONAL capability, same shape as
// BuildReporter: a driver fronting a PEER machine that has learned, by
// probing that peer's own /v1/health, the effective limit that peer
// enforces on `prompt` (create) and `text` (input) — muster #130.
//
// Optional for the same reason BuildReporter is: a LOCAL driver's limit is
// this service's own (Service.MaxInputBytes, already known without a
// probe), so forcing every driver to implement a method that would only
// ever repeat that same self-evident value is a stub written for no
// reader. Only a driver fronting a peer ever has something worth saying
// here, and only the remote driver implements it today.
//
// A driver that does not implement this interface must read as unknown (the
// zero value, 0) to its caller — fleet.MachineInfo.MaxInputBytes documents
// why zero alone is enough here, unlike Build's separate Known flag: a real
// effective limit is always positive, so it can never be mistaken for one.
//
// observedAt is when the limit was learned, on this machine's clock, and is nil
// when limit is zero (muster #592). One call returns both, so a probe cannot
// land between reading the value and reading its time.
type MaxInputBytesReporter interface {
	MaxInputBytes() (limit int, observedAt *fleet.Timestamp)
}

// PeerStandingReporter is another OPTIONAL capability, same shape again: a
// driver fronting a PEER reports this service's own standing there — whether
// that peer lists this service back and what it grants the credential this
// service presents (muster #154), learned on the same probe as Build.
// A driver without it reads as fleet.AssumedPeerStanding().
type PeerStandingReporter interface {
	PeerStanding() fleet.PeerStanding
}

// AddressReporter is another OPTIONAL capability, same shape: a driver fronting
// a PEER that is configured with more than one address says which one it is
// using right now — the last that answered (muster #335). ok is false for a
// peer with a single address, which has nothing to say its configuration does
// not already, and for every local driver.
type AddressReporter interface {
	Address() (addr string, ok bool)
}

// ModelsReporter is another OPTIONAL capability, same shape: a driver that can
// say which models a create may name, from what it already holds and without a
// network call (muster #400). GET /v1/runtimes calls it for every row, so an
// implementation must be as cheap as Capabilities(). A driver without it reads
// as fleet.NoModels().
type ModelsReporter interface {
	Models() fleet.RuntimeModels
}

// EngineReporter is another OPTIONAL capability, same shape: a driver that can
// name the engine (agent program) its runtime runs (muster #1025), from what it
// already holds and without a network call. GET /v1/runtimes calls it for every
// local row, so an implementation must be as cheap as Capabilities(), and the
// value must be stable — an engine's name does not change with the state of the
// machine.
//
// Engine is coarser than the runtime id: two drivers may run the same engine
// ("claude-code" for both the terminal and the pipe Claude Code runtimes, ADR
// claude-code-pipe), and a client groups runtimes by engine instead of reading
// the runtime's name.
//
// Optional rather than part of Driver because a driver fronting a peer has no
// engine of its own — the peer names one per runtime it reports — and the stub
// runtime, which runs no agent program at all, has none to name. A driver
// without it, or one that cannot say, leaves the row without an engine: "nobody
// said" (§5.7), never a made-up name.
type EngineReporter interface {
	Engine() fleet.EngineId
}

// PeerRuntime is one runtime a peer reported for itself: its id, and what the
// peer said about it, each as a Driver reports its own (muster #459).
type PeerRuntime struct {
	Runtime      fleet.RuntimeId
	Capabilities fleet.DriverCapabilities
	Models       fleet.RuntimeModels
	// Engine is the agent program the peer's row named for this runtime (muster
	// #1025), empty when the peer's row carried none — an older peer, or one
	// whose driver cannot say. It is passed on exactly as read, never guessed.
	Engine fleet.EngineId
}

// PeerRuntimesReporter is another OPTIONAL capability, same shape: a driver that
// fronts a peer says which runtimes that peer runs, one entry each in runtime-id
// order, from what it already holds and without a network call (muster #459).
// GET /v1/runtimes calls it for every peer, so an implementation must be as cheap
// as Capabilities().
//
// It lists every runtime the driver has learned, whatever the age of what it
// learned: a stale entry is still an entry, carrying the degraded values that
// Capabilities() and Models() give for it, so one peer's rows degrade together.
// It is empty only while the peer has not answered. A driver without it reads as
// one runtime, the one Capabilities(), Models() and a Runtime() method describe.
type PeerRuntimesReporter interface {
	PeerRuntimes() []PeerRuntime
}

// GrantReporter is another OPTIONAL capability, same shape: a driver that holds a
// provider sign-in for its sessions says where it stands (muster #451), from
// what it already holds. GET /v1/runtimes calls it for every local row, so an
// implementation must be cheap and must never carry a credential. A driver
// without it, or one that holds no sign-in, reports nothing.
type GrantReporter interface {
	Grants() []fleet.RuntimeGrant
}

// CredentialReporter is another OPTIONAL capability, same shape: a driver that
// knows which provider credentials its sessions can be given says so (muster
// #497) — what is held, of which kind, from where, and whether it works — from
// what it already holds. GET /v1/runtimes calls it for every local row, so an
// implementation must be cheap, must make no request to the runtime or to a
// provider, and must never carry a credential, a key file's path or a token. A
// driver without it reports nothing, and that reads as "nobody said", never as
// "none held".
type CredentialReporter interface {
	Credentials() []fleet.RuntimeCredential
}

// CredentialManager is another OPTIONAL capability: a driver that can take and drop
// the provider credentials its sessions are given says so (muster #498), for the
// credentials routes. It is the write side of CredentialReporter's view: what it
// links shows there at once.
//
// None of it may log, echo or return a credential. A key value passed to LinkKey
// is written once and is not readable back; every answer is a name, a kind and a
// state. Errors are *fleet.Error: invalid (a provider or kind that cannot be
// linked, a value that is not a key, a provider the policy does not permit),
// conflict (the operator declared the same variable), not_found (a sign-in attempt
// this driver does not hold), unsupported (a driver mode or machine with nowhere to
// store one). A driver without it answers the routes with unsupported.
type CredentialManager interface {
	// LinkKey stores value as the provider's API key, replacing a key linked
	// before, and returns the credentials row it now shows.
	LinkKey(provider string, value []byte) (fleet.RuntimeCredential, error)
	// UnlinkKey removes a key linked through LinkKey. A key the operator declared is
	// not this driver's to remove.
	UnlinkKey(provider string) (fleet.CredentialRemoval, error)
	// StartLogin begins the provider's subscription sign-in, or returns the one
	// already waiting for approval.
	StartLogin(provider string) (fleet.CredentialLogin, error)
	// LoginStatus is where a sign-in attempt StartLogin issued stands.
	LoginStatus(provider, id string) (fleet.CredentialLogin, error)
	// SignOut forgets the stored subscription sign-in.
	SignOut(provider string) (fleet.CredentialRemoval, error)
}

// RevokeRequest is what a revoking sign-out was asked for.
type RevokeRequest struct {
	// Account is the id, in the account list, of the account to sign out. Empty
	// is allowed only on a machine holding one.
	Account string
	// Confirmed is the caller's word that the login is to be revoked.
	Confirmed bool
}

// CredentialRevoker is another OPTIONAL capability: a driver whose sign-out
// revokes the login at the provider (muster #628). The sign-out route calls it
// in place of CredentialManager.SignOut. Because every machine the login was
// issued to loses it, an unconfirmed request is refused with nothing run.
//
// digest is the account's opaque credential digest for the audit line, "" when
// no account was reached. It is returned with an error too, as is the login
// kind in the removal once known, so a sign-out that ran and could not be
// proved is still audited. Neither the removal's Reason nor an error may carry
// an address, a path, a value or the runtime's own output.
type CredentialRevoker interface {
	RevokeLogin(ctx context.Context, provider string, req RevokeRequest) (removal fleet.CredentialRemoval, digest string, err error)
}

// SavedCredentialManager is another OPTIONAL capability: a driver that can list
// the tokens saved in files that belong to none of its accounts, and remove one
// by digest (muster #628). Removing revokes nothing. Neither answer carries a
// value or a path, and neither does an error.
type SavedCredentialManager interface {
	// SavedCredentials lists them. An answer that could not read everything
	// says so in Complete, never by being short alone.
	SavedCredentials(ctx context.Context) (fleet.SavedCredentials, error)
	// RemoveSavedCredential removes every file known to hold the token digest
	// names. A file sessionEnv still points at is refused unless force.
	RemoveSavedCredential(ctx context.Context, digest string, force bool) (fleet.SavedCredentialRemoval, error)
}

// CredentialLoginCoder is another OPTIONAL capability, separate from
// CredentialManager: a driver whose subscription sign-in returns an address whose
// page shows a code a person must submit to finish (muster #617, the Claude Code
// subscription sign-in) says so. A driver that only StartLogin/LoginStatus
// (an address the person opens and approves there) implements CredentialManager
// alone. A driver without this one answers the code route with unsupported. It
// never logs, echoes or returns a credential.
type CredentialLoginCoder interface {
	// SubmitLoginCode hands the attempt the code its page showed, and returns
	// where the sign-in now stands. An invalid (a malformed code), not_found
	// (no such attempt) or conflict (the attempt is not waiting for a code)
	// answer is a *fleet.Error.
	SubmitLoginCode(provider, id string, code []byte) (fleet.CredentialLogin, error)
}

// CredentialLoginReader is another OPTIONAL capability: a driver that can say
// where its subscription sign-in stands right now, without an attempt id, by
// asking the runtime itself (muster #617). A driver without it answers the
// id-less status route with unsupported.
type CredentialLoginReader interface {
	// CurrentLogin reports the runtime's own stored sign-in: signed-out when it
	// holds none, shadowed when it holds something that is not the plan sign-in,
	// approved when the plan sign-in is stored, proving while a proof is running.
	CurrentLogin(provider string) (fleet.CredentialLogin, error)
}

// AccountManager is another OPTIONAL capability: a driver that can hold more
// than one account of a runtime says which it holds and keeps the default one
// (muster #792). A driver without it has one sign-in, which the service lists
// from the driver's CredentialReporter rows.
//
// Neither method may log an account's address. Errors are *fleet.Error:
// not_found (no such account), unsupported (nowhere to keep a default, or a
// driver that cannot say).
type AccountManager interface {
	// Accounts lists the accounts held, the machine's own sign-in first. An error
	// means the list could not be read, never that there are none.
	Accounts(ctx context.Context) ([]fleet.RuntimeAccount, error)
	// SetDefaultAccount records the default account for new sessions and touches
	// no running session. It returns the account's opaque credential digest, for
	// the audit line.
	SetDefaultAccount(ctx context.Context, id string) (digest string, err error)
}

// AccountRemoveRequest is what a remove of an account was asked for.
type AccountRemoveRequest struct {
	// NewDefault is the id of the account that is the default afterwards, and
	// NoDefault says there is none. At most one is set, and one of them must be
	// when the account removed is the default.
	NewDefault string
	NoDefault  bool
}

// Check refuses a request that does not fit the remove of account id: isDefault
// says id is the default account now, and held lists every account held. Every
// AccountRemover asks it, so one request reads the same on every runtime.
func (r AccountRemoveRequest) Check(id string, isDefault bool, held []string) *fleet.Error {
	invalid := func(reason, message string) *fleet.Error {
		return &fleet.Error{Kind: fleet.ErrorInvalid, Reason: reason, Message: message}
	}
	asked := r.NewDefault != "" || r.NoDefault
	switch {
	case r.NewDefault != "" && r.NoDefault:
		return invalid("", "give newDefault or noDefault=true, not both; nothing was removed")
	case !isDefault && asked:
		return invalid("", "the account is not the default, so newDefault and noDefault are not taken; nothing was removed")
	case isDefault && !asked:
		return invalid(fleet.ReasonNewDefaultRequired, "this is the default account; say which account is the default "+
			"afterwards with newDefault, or that there is none with noDefault=true. Nothing was removed")
	case r.NewDefault != "" && (r.NewDefault == id || !slices.Contains(held, r.NewDefault)):
		return invalid(fleet.ReasonAccountUnknown, "newDefault must be the id of another account this machine holds; nothing was removed")
	}
	return nil
}

// AccountRemover is another OPTIONAL capability, beside AccountManager: a driver
// that can remove an account from this machine (muster #796). It deletes what
// the machine stores of the account and revokes nothing at the provider.
//
// It refuses while any session is bound to the account, naming them in
// Error.Sessions, and moves and closes none. It must exclude a create, a sign-in
// and an add that would use the account while it is being removed. digest is the
// account's opaque credential digest for the audit line, returned with an error
// too once the account is found. No method may log or return an address or a
// path.
type AccountRemover interface {
	RemoveAccount(ctx context.Context, id string, req AccountRemoveRequest) (removal fleet.AccountRemoval, digest string, err error)
}

// AccountChecker is another OPTIONAL capability: a driver that puts a session on
// an account can say whether a create of spec would be accepted on that score,
// without starting anything (muster #795). The paced relaunch asks before it
// closes the session it is about to start again. The error is the *fleet.Error
// Create would answer.
type AccountChecker interface {
	CheckAccount(spec fleet.SessionSpec) error
}

// AccountAdder is another OPTIONAL capability, beside AccountManager: a driver
// that can add an account by running its runtime's own sign-in (muster #794). A
// driver without it has no way to add one through this service.
//
// An account is listed only once its sign-in has been proved, and a sign-in that
// is abandoned or fails leaves nothing behind. What proves it is the driver's: an
// answer from the model, or the runtime naming the account. Signing in an address
// the machine already holds adds no second account and moves no session: it renews
// the account, or, where each session needs a sign-in of its own, adds one more
// sign-in to it. Errors are *fleet.Error; none may carry an address, a code or a
// path.
type AccountAdder interface {
	// StartAccountLogin starts an add, or returns the one already waiting. added
	// is called once, from the driver, with the account's opaque credential
	// digest, when an account has been listed, renewed or given one more sign-in;
	// only the added of the call that started the attempt is kept.
	StartAccountLogin(added func(digest string)) (fleet.CredentialLogin, error)
	// AccountLoginStatus reports the attempt id names.
	AccountLoginStatus(id string) (fleet.CredentialLogin, error)
	// SubmitAccountLoginCode hands the sign-in page's code to that attempt, and
	// answers conflict where the runtime's sign-in hands none back. code is the
	// driver's to zero.
	SubmitAccountLoginCode(id string, code []byte) (fleet.CredentialLogin, error)
}

// CapabilityRefresher is a driver that can re-probe its peer on demand —
// what GET /v1/machines?verify=1 asks for, instead of the cached cycle.
type CapabilityRefresher interface {
	RefreshCapabilities(ctx context.Context, req fleet.Request) error
}

// ReservedEnvPrefixReporter is the prefix form of ReservedEnvReporter (#185): a
// driver whose delivery module reserves every environment name beginning with
// some prefix, not one exact name. A module states its prefixes in its own
// handshake, so a machine cannot list them ahead of time the way #180's exact
// names are listed.
//
// The rule it feeds is the same one ReservedEnvReporter feeds: session create
// refuses caller-supplied env naming a reserved variable, and a configured
// per-machine session env naming one is dropped at launch. It must hold
// whether or not the module that declared the prefix is currently running, so
// an implementation answers from what it last recorded, not from a live probe.
type ReservedEnvPrefixReporter interface {
	ReservedEnvPrefixes() []string
}

// QuotaReporter is an OPTIONAL capability: a driver that knows which credentials
// refuse work now says so from memory (muster #905). A machine.quota event names
// every blocked credential of the machine, so the service adds to one runtime's
// event what the others answer here. It is asked while such an event waits to be
// sent: it must not block, and must have a change before it announces it.
type QuotaReporter interface {
	// QuotaBlocks lists every credential's block as it stands.
	QuotaBlocks() []fleet.QuotaBlock
}

// QuotaResumer is an OPTIONAL capability: a driver that remembers which sessions
// a usage limit cut off, and can keep the durable mark that stops any of them
// being resumed twice (muster #623). The service runs the resume; the driver
// only holds the facts, because holds, labels, the audit and events are the
// service's. A driver without it cannot be resumed.
type QuotaResumer interface {
	// CutOffs lists the sessions whose own record shows a usage-limit refusal
	// that no later send or answer has ended, oldest refusal first, then id.
	// From memory: it reads no screen and no record.
	CutOffs() []CutOff
	QuotaReporter
	// ClaimResume marks one refusal of one session's conversation as spent on a
	// resume, so the mark holds for a later process of that conversation too. It
	// returns only once that mark is on disk. It fails, leaving nothing
	// marked, when the cut-off is no longer there, was claimed already, or
	// cannot be saved: the caller sends nothing.
	ClaimResume(id string, startedAt, refusal time.Time) error
	// ReleaseResume takes a claim back, for a send that wrote nothing.
	ReleaseResume(id string, startedAt, refusal time.Time)
	// ResumeVerdict reads the session's own record for what followed since: an
	// answer the account served, a new usage-limit refusal, or nothing yet.
	ResumeVerdict(ctx context.Context, id string, since time.Time) (ResumeVerdict, error)
}

// CutOff is one session a usage limit cut off (QuotaResumer).
type CutOff struct {
	ID         string
	StartedAt  time.Time
	Credential string
	// Refusal is when the account refused this session, by its own record.
	Refusal time.Time
	// ResetsAt is when that refusal's words say the limit lifts; nil when they
	// name no time.
	ResetsAt *time.Time
	// Claimed is true when a resume has already been spent on this refusal.
	Claimed bool
}

// ResumeVerdict is what a session's record says after a resume's send.
type ResumeVerdict string

const (
	ResumePending ResumeVerdict = "pending"
	ResumeServed  ResumeVerdict = "served"
	ResumeRefused ResumeVerdict = "refused"
)

// AccountChangeContinuer is an OPTIONAL capability: a driver whose runtime stops
// a resumed conversation on a dialog saying the signed-in account changed, and
// that can answer it on the machine's behalf (muster #735). The service calls it
// only where the machine's configuration says to; a driver without it is never
// asked.
type AccountChangeContinuer interface {
	// ContinueAccountChanges looks once at every session of this driver and
	// answers each such dialog that may be answered, at most once per session
	// run and dialog. It returns what there is to report: every answer, and each
	// dialog left alone the first time it is left for that reason.
	ContinueAccountChanges(ctx context.Context) ([]AccountChangeResult, error)
}

// AccountChangeResult is one dialog a ContinueAccountChanges pass answered or
// left alone. It carries no text of the dialog: that names accounts.
type AccountChangeResult struct {
	// ID is the session's id.
	ID string
	// Outcome is what the answer's receipt said, "" when no key was sent.
	Outcome fleet.Outcome
	// Reason says why no key was sent, "" when one was.
	Reason AccountChangeReason
}

// AccountChangeReason is why an account-changed dialog was left for a person.
// The set is closed.
type AccountChangeReason string

const (
	// AccountChangeNoOption: not exactly one numbered, unhighlighted option
	// reads "Continue, and don't ask again for …".
	AccountChangeNoOption AccountChangeReason = "no-single-option"
	// AccountChangeOtherAccount: continuing would carry the conversation from,
	// or to, another account this machine holds.
	AccountChangeOtherAccount AccountChangeReason = "other-account"
	// AccountChangeUnknownAccount: the session's account, or a held account's
	// sign-in, could not be established.
	AccountChangeUnknownAccount AccountChangeReason = "account-unknown"
	// AccountChangeNotRecorded: the answer could not be recorded, so it was not
	// given.
	AccountChangeNotRecorded AccountChangeReason = "not-recorded"
	// AccountChangeRefused: the answer was refused before any key, because the
	// screen moved or another writer held the session. It is tried again.
	AccountChangeRefused AccountChangeReason = "refused"
)

// TurnChunk (muster #1019) validates a continuation offset into the whole joined
// UTF-8 text of one turn and returns the next chunk of at most
// fleet.MaxTurnTextBytes bytes, cut on a rune start. offset is the byte offset
// the continuation cursor names. ok is false when offset is not a valid place
// in whole: 0 or below, at or past its end, or inside a character. end is the
// offset where the next chunk, if any, begins; end < len(whole) means more
// follows.
func TurnChunk(whole string, offset int) (chunk string, end int, ok bool) {
	if offset <= 0 || offset >= len(whole) || !utf8.RuneStart(whole[offset]) {
		return "", 0, false
	}
	end = offset + fleet.MaxTurnTextBytes
	if end >= len(whole) {
		return whole[offset:], len(whole), true
	}
	for end > offset && !utf8.RuneStart(whole[end]) {
		end--
	}
	return whole[offset:end], end, true
}

// TurnDigest is the identity of a turn's whole joined text in a continuation
// cursor (muster #1019): the first 16 bytes of the SHA-256, in hex.
func TurnDigest(whole string) string {
	sum := sha256.Sum256([]byte(whole))
	return hex.EncodeToString(sum[:16])
}
