package fleet

import (
	"time"

	"encoding/json"
	"errors"
	"fmt"
)

// Outcome is the result of a Send call (§2.4). Delivery is not
// fire-and-forget and not a boolean.
type Outcome string

const (
	// OutcomeSubmitted means the driver confirmed the agent received the
	// input.
	OutcomeSubmitted Outcome = "submitted"
	// OutcomeQueued means the driver accepted the input but submission is
	// unconfirmed.
	OutcomeQueued Outcome = "queued"
	// OutcomeRefused means the driver declined; Reason explains why. This
	// is the important one (§2.4): a driver is expected to protect a
	// session from input that would corrupt it, and that protection
	// belongs in the contract, not in each caller's memory of a past
	// incident.
	OutcomeRefused Outcome = "refused"
	// OutcomeUnknown means the input was sent but the outcome is
	// unverifiable.
	OutcomeUnknown Outcome = "unknown"
	// OutcomeStalled means the driver declined to send because the session
	// reads `working` and has shown no sign of life for longer than the stall
	// bound (muster #391; see Stall). Nothing was written: the runtime is not
	// going to act on the text, so a `queued` would have promised what cannot
	// happen. Reason names the stall, and the session's state carries the same
	// fact as `stalled`. A caller recovers the session (api-http.md §3.3, the
	// client guide's section on a stalled session) rather than retrying the
	// send.
	//
	// Distinct from OutcomeRefused, which protects a session from input that
	// would corrupt it and whose cause clears by waiting or by a caller's own
	// action on the composer: a stall does not clear by itself, and no
	// rewording of the send changes the answer.
	OutcomeStalled Outcome = "stalled"
	// OutcomeEnded means the session's own process exited while this delivery
	// was being confirmed (muster #411). The delivery cannot be confirmed
	// because there is nothing left to confirm it against; Reason says that the
	// session ended and, when it is known, the exit status. It does NOT say the
	// text was read: a /quit that ends the session and a runtime that crashed
	// under the paste both read `ended`, and which one it was is for the
	// session's closed-session record and transcript to answer.
	//
	// Distinct from OutcomeUnknown, whose remedy is to read the session and
	// perhaps send again: there is no session to read, and a retry — through
	// resumeIfStranded or otherwise — would land on a session that no longer
	// exists. No stranded record is kept for it. The exit itself is the
	// session's history record (api-http.md, closed sessions), not part of the
	// receipt.
	OutcomeEnded Outcome = "ended"

	// The five values below are muster #119's own: the vocabulary of a receiving
	// runtime that reports what became of a message on its own side, distinct
	// from §2.4's four terminal-surface values above rather than mapped down
	// onto them, because #119 was explicit that a richer vocabulary must not be
	// flattened just because current callers expect fewer values. OutcomeRefused
	// above IS reused for a refusal — same word, same shape (Reason explains
	// why, the decision was made rather than left unresolved) — only these five
	// have no honest existing analogue. No built-in path reports them since #600
	// removed the peer-message route that did; they remain part of the wire
	// vocabulary a receipt may carry.

	// OutcomeDelivered means the receiving runtime confirmed the message
	// reached the session as a genuine turn.
	OutcomeDelivered Outcome = "delivered"
	// OutcomeHeld means the receiving runtime is holding the message for
	// a human-approval step before it reaches the session. This is that
	// runtime's own last human checkpoint in the delivery path; a caller
	// must see it as held, never as a flattened success.
	OutcomeHeld Outcome = "held"
	// OutcomeDenied means the receiving runtime rejected the message
	// outright. Distinct from OutcomeRefused: a refusal is this driver's
	// own pre-write guard, decided before anything was sent; a denial is
	// the remote side's decision, reached after this driver already
	// attempted delivery.
	OutcomeDenied Outcome = "denied"
	// OutcomeExpired means the receiving runtime accepted the message and
	// it aged out unconsumed.
	OutcomeExpired Outcome = "expired"
	// OutcomeDropped means the receiving runtime discarded the message
	// for a reason it attributed to neither denial nor expiry.
	OutcomeDropped Outcome = "dropped"

	// OutcomeDeferred means the service accepted the text and is HOLDING it: the
	// session cannot take it right now for a cause that clears by itself (unsent
	// text in the composer, a lane send still unresolved, a session not ready
	// yet, or an earlier hold ahead of it), so the service keeps it in the
	// session's queue and delivers it when the session can. HoldID names the hold
	// and Reason the cause. Nothing has been written to the session.
	//
	// It is deliberately not OutcomeHeld. `held` is the receiving runtime keeping
	// a message for a human-approval step (ADR 119), a decision made on the
	// receiving side; `deferred` is this service's own store-and-release step, and
	// it is a promise: the sender must not resend (a repeat while the hold is open
	// is answered with the same hold). A client that predates the value reads it
	// as accepted, and the dedupe covers the one that resends anyway.
	OutcomeDeferred Outcome = "deferred"
)

func (o Outcome) valid() bool {
	switch o {
	case OutcomeSubmitted, OutcomeQueued, OutcomeRefused, OutcomeUnknown, OutcomeStalled, OutcomeEnded,
		OutcomeDelivered, OutcomeHeld, OutcomeDenied, OutcomeExpired, OutcomeDropped, OutcomeDeferred:
		return true
	default:
		return false
	}
}

// Accepted reports whether an outcome means the service ACCEPTED the caller's
// input: it was submitted, queued for the runtime, delivered, or held by the
// service for later delivery (`deferred`). These are the outcomes that mean
// new work arrived, and they are exactly the set on which the service clears
// the `done` label (muster #609, api-http.md §3.3). A refusal, a stall, an
// `unknown`, an `ended` delivery or any other value accepted nothing, so it
// leaves `done` where it was.
func (o Outcome) Accepted() bool {
	switch o {
	case OutcomeSubmitted, OutcomeQueued, OutcomeDelivered, OutcomeDeferred:
		return true
	default:
		return false
	}
}

func (o Outcome) MarshalJSON() ([]byte, error) {
	if !o.valid() {
		return nil, fmt.Errorf("fleet: %q is not a valid Outcome", string(o))
	}
	return json.Marshal(string(o))
}

func (o *Outcome) UnmarshalJSON(b []byte) error {
	var raw string
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	v := Outcome(raw)
	if !v.valid() {
		return fmt.Errorf("fleet: %q is not a valid Outcome", raw)
	}
	*o = v
	return nil
}

// TypedSwitch is a model or effort command a driver typed into a session, kept
// until the runtime's own record answers it (muster #775). The service stores it
// with the run's record; it is never part of an API answer.
type TypedSwitch struct {
	// Kind is "model" or "effort"; Value what was asked for.
	Kind  string `json:"kind"`
	Value string `json:"value"`
	// StartedAt names the run the command was typed into.
	StartedAt Timestamp `json:"startedAt"`
	// TypedAt is read before the command is typed, cut to the millisecond: an
	// entry older than it is not the answer.
	TypedAt time.Time `json:"typedAt"`
	// Record and Offset are the driver's own: where the answer will be written,
	// and how far that has been read. Record is empty when the driver could not
	// name it yet.
	Record string `json:"record,omitempty"`
	Offset int64  `json:"offset,omitempty"`
}

// DeliveryReceipt is the result of send() (§2.4). Reason is populated on
// OutcomeRefused explaining why (e.g. "prompt holds unsent input") and is
// otherwise informational.
//
// A refusal is carried as an ordinary 200 response on the wire
// (api-http.md §3.3), never an HTTP error: it is an expected domain outcome
// carrying structured information, not a fault. Mapping it to 4xx would
// train clients to treat it as an exception and retry — exactly the
// behaviour the refusal exists to prevent.
type DeliveryReceipt struct {
	Outcome Outcome `json:"outcome"`
	Reason  string  `json:"reason,omitempty"`

	// SwitchedRun is set by a driver on a model or effort switch it CONFIRMED:
	// the start time of the session the switch was confirmed on (muster #611).
	// The service records the new value against that run and no other. Nil when
	// nothing was confirmed. Never serialised: a relayed switch is recorded by
	// the machine that holds the session.
	SwitchedRun *Timestamp `json:"-"`

	// TypedSwitch is set by a driver on a model or effort switch whose command
	// it typed, confirmed or not (muster #775). With SwitchedRun nil, the
	// service keeps it and asks the driver later what the runtime answered. Never
	// serialised, for the same reason as SwitchedRun.
	TypedSwitch *TypedSwitch `json:"-"`

	// EffortDropped is set by a driver on a model switch it CONFIRMED that left
	// the run with no effort level of its own: the new model does not take the
	// one the run was switched to (muster #936). The service stops reporting that
	// level. Never serialised, for the same reason as SwitchedRun.
	EffortDropped bool `json:"-"`

	// Delivery names the path that made this receipt (#184). Nil means the
	// receipt names no path — an early refusal that never reached one, a
	// respond, a driver with a single path, or a peer built before the field
	// existed. It is never a guess: a consumer that needs to know which path
	// delivered reads it, and treats nil as "not stated".
	Delivery *DeliveryPath `json:"delivery,omitempty"`

	// SessionIds is set on a refusal whose address was not a session id but
	// the conversation id of live sessions (muster #268): the ids of those
	// sessions, so a caller retries with one of them instead of parsing
	// Reason. Absent on every other receipt, including the refusal for an id
	// that matches nothing at all.
	SessionIds []string `json:"sessionIds,omitempty"`

	// HoldID names the hold on an OutcomeDeferred receipt (muster #588): the
	// handle `GET …/holds` lists and `DELETE …/holds/{holdId}` cancels. Absent on
	// every other receipt.
	HoldID string `json:"holdId,omitempty"`

	// Limited is set on an OutcomeDeferred receipt when the reason this
	// message is waiting is the receiver's session-message bound (muster
	// #750), not a passing session state. The message is kept for the
	// receiving session's next turn like any other waiting message; this says
	// which cause held it, so a sender learns the limit was reached rather than
	// reading it as a transient refusal.
	Limited bool `json:"limited,omitempty"`

	// Reply says how the receiving session can answer this message (muster
	// #638). Set only on a send a session made with its own credential that was
	// meant to be answered: it names the request recorded and the number the
	// receiver was given, or why there is none. Absent on every other receipt,
	// and on the receipt of a reply.
	Reply *ReplyReceipt `json:"reply,omitempty"`

	// Message (muster #739) is what the machine that owns the session adds to
	// the receipt of a message a peer's session sent. It crosses between the two
	// machines only: the sending one takes it off before it answers its caller.
	Message *MessageReceipt `json:"message,omitempty"`

	// ClearsByItself is a DRIVER's statement to its own service, never to a
	// caller: this refusal's only cause is a session state that clears without
	// anyone acting on this send, so the service may hold the text and deliver it
	// later (muster #588). It is not on the wire: a receipt that crossed a peer
	// hop reads as an ordinary refusal here, because the machine that owns the
	// session is the one that holds.
	ClearsByItself bool `json:"-"`

	// NothingWritten is a DRIVER's statement to its own service, never to a
	// caller: this call wrote nothing into the session, although its outcome
	// reads as if the text is there — it was answered from an earlier send of
	// the same text (muster #605). Not on the wire, like ClearsByItself.
	NothingWritten bool `json:"-"`
}

// ReplyReceipt is what a send's receipt says about being answered (muster
// #638): either Request and Number, or Reason.
type ReplyReceipt struct {
	// Request is the id of the request the sending machine recorded.
	Request string `json:"request,omitempty"`

	// Number is the number the receiving session answers it by. It is what that
	// session's label shows, and it is valid only in that session.
	Number int `json:"number,omitempty"`

	// Reason says why the message carries no number, so no reply by number can
	// come back. The message itself is delivered all the same.
	Reason string `json:"reason,omitempty"`

	// Notice is set by the RECEIVING machine (muster #718) when it armed a
	// watch for this request: the sender will be told, once per reason, if that
	// session stops without replying. It is absent when no watch was armed — a
	// refusal, or an older peer — and read as "no notice".
	Notice bool `json:"notice,omitempty"`

	// NoticeReason qualifies Notice: it is why no turn fact can be read, in
	// words a client can show (muster #718). The watch is armed either way — a
	// session whose turn cannot be read can still be told when it closes — so
	// Notice may be set while this is set too. Empty when the driver can read
	// the session's turn facts. Bounded by the receiving machine before it is
	// written, and copied field by field across a peer hop, so an old peer that
	// leaves both absent reads as "no notice".
	NoticeReason string `json:"noticeReason,omitempty"`
}

// Clearing returns r marked as a refusal whose cause clears by itself.
func (r DeliveryReceipt) Clearing() DeliveryReceipt {
	r.ClearsByItself = true
	return r
}

// Route names a delivery path, and — on the request side — the caller's choice
// of one (POST …/input's `route`, #184).
//
// Two of the values name a path a delivery can actually take. RouteAuto is
// only ever a REQUEST: it asks for the session's live delivery lane when it
// has one and the terminal otherwise, and a receipt never carries it, because
// a receipt reports what happened.
type Route string

const (
	// RouteAuto asks the service to choose. It is the default — the zero
	// value of the Go field and an absent or empty `route` on the wire.
	RouteAuto Route = "auto"
	// RouteTerminal is the terminal module: the text is typed into the
	// session's composer and arrives as the user's own turn (labelled, unless
	// the sender is a human relay). Asked for by name on a session with a live
	// delivery lane it is refused (#257).
	RouteTerminal Route = "terminal"
	// RouteModule is the RECEIPT's name for a delivery an optional external
	// delivery module carried (#185): the text arrived as the user's own turn,
	// like RouteTerminal, over a lane the module holds instead of the
	// composer. It is only ever a receipt value, and it is always paired with
	// DeliveryPath.Module, which names WHICH module — the module's own name is
	// what a caller writes in a request's `route` to force it, so the request
	// side has no fixed spelling and is validated against the machine's
	// enabled list, not against this constant.
	RouteModule Route = "module"
)

// Valid reports whether r is a route a caller may request from the fixed set.
// The zero value is not one: callers treat empty as auto before asking. An
// enabled delivery module's name is also a route a caller may request; that
// set is per-machine configuration, so the service checks it (#185), and
// RouteModule itself is a receipt value and is not requestable.
func (r Route) Valid() bool {
	return r == RouteAuto || r == RouteTerminal
}

// IsPath reports whether r names a path a delivery can take — the values a
// receipt may carry.
func (r Route) IsPath() bool {
	return r == RouteTerminal || r == RouteModule
}

// DeliveryPath is the receipt's account of how a send was carried out. It is
// an object, not a bare string, so a later field (a delivery module's name,
// #185) can join it without breaking a consumer.
type DeliveryPath struct {
	Route Route `json:"route"`

	// Module names the delivery module that carried the send (#185). It is
	// present exactly when Route is RouteModule and absent otherwise.
	Module string `json:"module,omitempty"`
}

// MarshalJSON refuses a path it cannot name, the same discipline Outcome
// applies: a receipt that claimed a route outside the set would decode on the
// other end as an unnamed fourth state. A module route with no module name,
// or a module name on any other route, is the same kind of incoherence.
func (p DeliveryPath) MarshalJSON() ([]byte, error) {
	if !p.Route.IsPath() {
		return nil, fmt.Errorf("fleet: %q is not a route a delivery can take", string(p.Route))
	}
	if p.Route == RouteModule && p.Module == "" {
		return nil, fmt.Errorf("fleet: a %q delivery path must name its module", string(RouteModule))
	}
	if p.Route != RouteModule && p.Module != "" {
		return nil, fmt.Errorf("fleet: only a %q delivery path may name a module", string(RouteModule))
	}
	type wire DeliveryPath
	return json.Marshal(wire(p))
}

// UnmarshalJSON on the RECEIPT is lenient about the route: a value this build
// does not know is dropped to "the receipt names no path" rather than failing
// the whole receipt. A newer peer adding a route (#185) must not make an older
// machine unable to read the outcome of a send that already happened — the
// outcome is the part that matters, and refusing it would invite a retry of a
// send that may have delivered.
func (r *DeliveryReceipt) UnmarshalJSON(b []byte) error {
	// Every serialised field of the receipt is listed here too, or a relayed
	// receipt loses it (#756).
	type wire struct {
		Outcome    Outcome  `json:"outcome"`
		Reason     string   `json:"reason,omitempty"`
		SessionIds []string `json:"sessionIds,omitempty"`
		HoldID     string   `json:"holdId,omitempty"`
		Limited    bool     `json:"limited,omitempty"`
		Delivery   *struct {
			Route  Route  `json:"route"`
			Module string `json:"module,omitempty"`
		} `json:"delivery,omitempty"`
		Reply   *ReplyReceipt   `json:"reply,omitempty"`
		Message *MessageReceipt `json:"message,omitempty"`
	}
	var w wire
	if err := json.Unmarshal(b, &w); err != nil {
		return err
	}
	*r = DeliveryReceipt{Outcome: w.Outcome, Reason: w.Reason, SessionIds: w.SessionIds, HoldID: w.HoldID, Limited: w.Limited, Reply: w.Reply, Message: w.Message}
	if w.Delivery != nil && w.Delivery.Route.IsPath() {
		switch {
		case w.Delivery.Route == RouteModule && w.Delivery.Module != "":
			r.Delivery = &DeliveryPath{Route: RouteModule, Module: w.Delivery.Module}
		case w.Delivery.Route != RouteModule:
			r.Delivery = &DeliveryPath{Route: w.Delivery.Route}
		}
		// A module route naming no module is a path nobody could act on; it
		// reads as "not stated", like a value this build does not know.
	}
	return nil
}

// WithRoute returns r stating the path that made it. A route that is not one a
// delivery can take leaves the receipt unchanged, so a caller cannot stamp
// "auto" onto a receipt by accident. Naming a module is WithModule's job.
func (r DeliveryReceipt) WithRoute(route Route) DeliveryReceipt {
	// RouteModule is not stampable here: it is meaningless without the
	// module's name, and WithModule is the one place that supplies both.
	if route.IsPath() && route != RouteModule {
		r.Delivery = &DeliveryPath{Route: route}
	}
	return r
}

// WithModule returns r stating that the delivery module named module carried
// it (#185). An empty name leaves the receipt unchanged.
func (r DeliveryReceipt) WithModule(module string) DeliveryReceipt {
	if module != "" {
		r.Delivery = &DeliveryPath{Route: RouteModule, Module: module}
	}
	return r
}

// ModuleOf reports the delivery module r names, or "" when it names none.
func (r DeliveryReceipt) ModuleOf() string {
	if r.Delivery == nil || r.Delivery.Route != RouteModule {
		return ""
	}
	return r.Delivery.Module
}

// RouteOf reports the path r names, or "" when it names none.
func (r DeliveryReceipt) RouteOf() Route {
	if r.Delivery == nil {
		return ""
	}
	return r.Delivery.Route
}

// PromptDelivery is what became of a prompt a create carried (§2.1's initial
// prompt), reported on the session rather than in the create's own response
// because it cannot be known when that response is written.
//
// # Why the create response could not carry a DeliveryReceipt
//
// send() returns one synchronously because delivery has finished by the time
// it answers. A create's prompt is delivered AFTER the process starts and
// after the runtime has painted a composer to receive it — Create returns
// 201 while that is still ahead of it. So the receipt has to resolve later,
// which is the shape ConversationRef and ResumeOutcome already exist for.
//
// # The ambiguity this closes, which was measured
//
// A session created with a prompt, polled about twelve seconds later, read
// `status: idle, evidence: "interface painted, composer empty, no turn
// yet"`. That classification is exactly right for "up and waiting for work
// with nothing sent" — and indistinguishable from "up and waiting, and an
// accepted prompt has not been delivered yet". The caller concluded the
// prompt was lost and re-sent it four times. `starting` does not help; it
// names an earlier shape, a session too young to have painted a composer at
// all. And the natural client loop — create, then poll until idle or
// waiting_input — returns on exactly this window by construction
// (muster #86).
//
// # Three states (§5.7)
//
//	the field absent       this create carried no prompt. Never a claim that
//	                       one was carried and delivered.
//	Outcome nil + Evidence a prompt was accepted at creation and its delivery
//	                       has not resolved. A real, temporary answer — while
//	                       this state holds, `idle` is not evidence of loss
//	                       and a caller must not re-send. See SessionState.Turns
//	                       (muster #111): a turn observed to complete
//	                       AFTER this delivery is independent, driver-side
//	                       corroboration that it was received, on a substrate
//	                       where Outcome would otherwise sit here forever.
//	Outcome set + Evidence resolved, in the same closed set send() answers
//	                       with.
//
// # Why no Reason field beside Outcome
//
// DeliveryReceipt carries Outcome + Reason because a refusal needs
// explaining and a success does not. This type needs prose in every state —
// including the unresolved one, which has no receipt to draw a Reason from —
// so it carries the family's Evidence instead, and a driver holding a
// DeliveryReceipt copies that receipt's Reason into it. One prose field, not
// two.
//
// # WaitingOn: muster #126's machine-readable half of the pending diagnosis
//
// Evidence is prose no caller may parse (§2.3). #125 made that prose LIVE —
// it changes as the reason a prompt has not landed yet changes — and #126 is
// the finding that prose was, until this field existed, the ONLY answer:
// seven distinct causes measured on a live fleet all read identically
// through this API as "the session did not start", tellable apart only by a
// human reading a dialog, a transcript, or a config file by hand.
//
// WaitingOn carries the same closed vocabulary WaitingReason already gives
// SessionState.WaitingOn: a dialog is on screen (WaitingPrompt — Prompt still
// carries the specific question, exactly as it already does for an ordinary
// waiting_input session), the composer already holds text nobody has
// submitted (WaitingUnsentInput), or the interface has not painted a
// composer at all yet (WaitingStarting). It is set from the SAME
// classification that produces Evidence, in the SAME call
// (notePromptPending on the tmux driver), so the two can never drift into
// disagreeing about the same wait.
//
// Deliberately its OWN field rather than a reuse of SessionState.WaitingOn:
// that field is documented to mean something only when Status is
// waiting_input, and the measured harm this type's own doc already states —
// a session correctly reading `idle` while its prompt is still pending — is
// exactly the shape where writing SessionState.WaitingOn would misrepresent
// the present status. The same reasoning gave TurnEnd its own field rather
// than folding it into Status.
//
// Empty means unclassified (§5.7) — before the very first readiness poll has
// run, or a wait a driver has not taught this field about yet — never a
// guess. Meaningful only while Outcome is nil; once delivery resolves this
// driver leaves it at its zero value, the same way Evidence itself changes
// meaning from live diagnosis to terminal receipt without a separate field
// marking the switch.
type PromptDelivery struct {
	// Outcome is nil until delivery resolves. Once set it is the same value
	// send() would have returned for the same delivery.
	Outcome *Outcome `json:"outcome"`

	// Evidence is prose for humans, present in every state. Do not parse it
	// (§2.3); branch on Outcome being nil or set.
	Evidence string `json:"evidence"`

	// WaitingOn is #126's machine-readable class for Evidence, meaningful
	// only while Outcome is nil — see this type's own doc above.
	WaitingOn WaitingReason `json:"waitingOn,omitempty"`
}

// PromptDelivered states a definite answer: delivery has resolved to
// outcome.
func PromptDelivered(outcome Outcome, evidence string) *PromptDelivery {
	return &PromptDelivery{Outcome: &outcome, Evidence: evidence}
}

// PromptPending records that a prompt was accepted at creation and its
// delivery has not resolved yet — a real, temporary answer, never a
// stand-in for "no prompt was sent" (the absent field) or for a loss.
// waitingOn is #126's machine-readable class for evidence; empty is a
// legitimate "unclassified" (see PromptDelivery.WaitingOn), never a guess.
func PromptPending(waitingOn WaitingReason, evidence string) *PromptDelivery {
	return &PromptDelivery{WaitingOn: waitingOn, Evidence: evidence}
}

// ErrPromptDeliveryIncoherent is returned when a PromptDelivery would state
// something it cannot support — an outcome outside the closed set, or no
// evidence at all.
var ErrPromptDeliveryIncoherent = errors.New(
	"fleet: a PromptDelivery must carry evidence in every state, and a valid outcome when one is set")

func (p PromptDelivery) coherent() bool {
	if p.Evidence == "" {
		return false
	}
	return p.Outcome == nil || p.Outcome.valid()
}

type promptDeliveryWire PromptDelivery

// MarshalJSON refuses an incoherent value rather than emitting one — the
// same reasoning ConversationRef and ResumeOutcome both give: an outcome
// outside the closed set would silently decode as a fourth, unnamed state on
// the other end.
func (p PromptDelivery) MarshalJSON() ([]byte, error) {
	if !p.coherent() {
		return nil, ErrPromptDeliveryIncoherent
	}
	return json.Marshal(promptDeliveryWire(p))
}

// UnmarshalJSON applies the same rule to what a peer sends. A federated read
// is not a more trustworthy source than our own encoder.
func (p *PromptDelivery) UnmarshalJSON(b []byte) error {
	var wire promptDeliveryWire
	if err := json.Unmarshal(b, &wire); err != nil {
		return err
	}
	got := PromptDelivery(wire)
	if !got.coherent() {
		return ErrPromptDeliveryIncoherent
	}
	*p = got
	return nil
}
