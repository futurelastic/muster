package service

import (
	"context"
	"crypto/ed25519"
	"crypto/subtle"
	"net/http"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/peerkey"
)

// Per-principal authorization (§6).
//
// # What replaced one shared token, and why
//
// A single shared secret makes three of §6's four requirements unstatable.
// Requirement 3 wants mutation grants "opt-in per peer" — impossible when
// every caller presents the same string. Requirement 4 wants an audit trail of
// "actor, verb, target, outcome" — and the best actor a shared token can name
// is an address, which answers where from and never who. And a leaked secret
// forces every machine to rotate at once, which is why the README called auth
// lifecycle the largest unaddressed surface.
//
// A principal is a name, a credential, and a set of grants. Nothing more: this
// is a small statically-configured fleet (§7.2), not a directory service.
//
// # Grants are per verb, because §6 says so
//
// Reads are one grant; each mutating verb is its own. That granularity is not
// theoretical — "may watch my sessions" and "may kill my sessions" are exactly
// the distinction an operator wants when opening a machine to a peer at all,
// and a single mutate bit forces them together.
//
// GrantRelay is the odd one out and belongs here rather than in a global flag.
// It asks whether this principal may have mutations FORWARDED to peers on its
// behalf, which is a question about what this service will do as a client for
// them — D6's distinction, now expressible per caller instead of per service.
//
// Deliberately mutations only, not reads: a peer-targeted or fleet-scoped
// read stays gated by GrantRead alone (see reading() in http.go), and never
// gets mutating()'s upgrade to this grant. A relayed mutation changes state
// on a machine the caller is not talking to; a relayed read does not — so
// requiring GrantRelay for both would treat reaching and changing as one
// act. Ruled, not defaulted into: muster #81.

// Grant is a permitted verb (§6 requirement 3).
type Grant string

const (
	GrantRead      Grant = "read"      // list, state, events
	GrantCreate    Grant = "create"    // start sessions on this machine
	GrantSend      Grant = "send"      // deliver input to them
	GrantInterrupt Grant = "interrupt" // interrupt them
	GrantClose     Grant = "close"     // destroy them
	// GrantRename is its own verb rather than folded into close or send.
	//
	// It is not destructive, so lumping it with close would over-restrict; and
	// it is not delivery, so lumping it with send would under-restrict. What it
	// actually does is change the handle every other caller addresses a session
	// by — a distinct kind of power, and §6 says grants are per verb precisely
	// so a distinct power can be granted or withheld on its own.
	//
	// Absent means denied, like every other grant, so existing principals are
	// unaffected until an operator opts them in.
	GrantRename Grant = "rename"
	// GrantDiscard removes unsent composer text. Separate from send because
	// the interesting direction is the reverse of the usual one: an operator
	// may well want a janitor that can CLEAR stranded text without being able
	// to drive sessions at all.
	GrantDiscard Grant = "discard"
	// GrantKeys delivers a RAW KEY EVENT to a session's screen (POST …/keys).
	//
	// Not folded into send, though respond is. Respond shares send on a "same
	// blast radius" argument that does not survive here: respond is gated by a
	// prompt the driver RECOGNISED and answers it by index against a nonce,
	// while this one exists precisely for the screens nothing recognises. An
	// operator may quite reasonably permit a supervisor to answer known
	// questions and withhold the ability to press Enter on an unknown screen,
	// and §6 makes grants per verb so that a distinct power can be withheld on
	// its own.
	//
	// ⚠️ This grant is also the one that lets a caller ESCALATE a session
	// (muster #188, ruled option A). The vocabulary includes BTab
	// (Shift+Tab), which cycles the runtime's permission mode — toward
	// accept-edits or auto, which widen what the agent may do unattended, as
	// readily as toward plan. There is deliberately no grant of its own for
	// that, and none that separates escalating from de-escalating: any
	// principal holding `keys` can move any session it can reach into a looser
	// mode. Granting `keys` is therefore granting that, and an operator should
	// read it so.
	//
	// Absent means denied, like every other grant, so no existing principal
	// gains this by upgrading.
	GrantKeys Grant = "keys"
	// GrantLabel writes a session's labels after it exists (POST …/labels,
	// muster #153).
	//
	// Not folded into rename, though both change a session's metadata.
	// Rename changes the handle every OTHER caller addresses a session by;
	// a label changes nothing anyone addresses anything by. The practical
	// difference is who needs it: a session labelling ITSELF once it knows
	// its work would otherwise need the power to rename every session on the
	// machine, and a consumer that keeps cross-machine renames switched off
	// would have to switch them on to bind sessions to work. Labels sent IN a
	// create body need only create, the same as name and marker.
	//
	// Absent means denied, like every other grant, so no existing principal
	// gains this by upgrading.
	GrantLabel Grant = "label"
	// GrantRemoteControl turns a RUNNING session's remote control on or off
	// (POST …/remote-control, muster #269).
	//
	// Its own grant rather than folded into send or keys because turning it ON
	// makes the session drivable from off the machine: an exposure change, not
	// an input. A principal that may type into a session has not thereby been
	// trusted to publish it.
	//
	// The runtime's own slash command (/rc, /remote-control) is the same act
	// typed instead of requested. Since #272 a machine can close that door with
	// the gateRemoteControlInput setting, and since #275 the door is closed by
	// default: `input` delivers the command only to a caller holding this grant
	// or GrantHumanRelay (a person's own message).
	// ⚠️ A machine whose config sets gateRemoteControlInput to false has opted
	// back out, and there a caller holding only `send` can still do it. Absent
	// means denied, like every other grant.
	GrantRemoteControl Grant = "remote-control"
	GrantRelay         Grant = "relay" // have mutations proxied to peers
	// GrantModel and GrantEffort let a principal switch a RUNNING session's model
	// (POST …/model) or effort level (POST …/effort), muster #526. Each is its
	// own grant: switching a model changes what a session spends, and an operator
	// may want a client to pick effort and nothing else.
	//
	// They exist so a viewer client need not hold GrantHumanRelay (which also
	// delivers ANY slash command) to offer a model or effort picker. Neither
	// widens what `input` delivers: a leading "/" through `input` is still
	// refused without human-relay. The value must be one the runtime advertises
	// under capabilities.switch. Absent means denied, like every other grant, and
	// neither is in `muster service install`'s default set.
	//
	// What they reach is wider than the session named (muster #847): the terminal
	// runtime's command also saves the value as the user's default for new
	// sessions (api-http §3.3).
	GrantModel  Grant = "model"
	GrantEffort Grant = "effort"
	// GrantHumanRelay marks a principal as a HUMAN relay (muster round-3
	// #180 review fix; #184). What such a principal sends is a person's own
	// message, so:
	//
	//   - route "auto" — the default — carries it through the terminal,
	//     UNLABELLED, so it arrives as the user's own turn. Anyone else's auto
	//     send goes through the session's live lane when it has one and the
	//     terminal otherwise, and is always labelled;
	//   - route "terminal" needs no `from` label, where every other caller needs
	//     one that prints (#180 M8) — otherwise an agent could opt a delivery out
	//     of its label and have it recorded as unlabelled, human-typed input;
	//   - a leading "/" is delivered, as a human at a keyboard types slash
	//     commands.
	//
	// The fact is NEVER inferred from anything a caller sets — not a header, not
	// `from`, not relayOfHuman. It is this grant, or (across a peer relay) a
	// trusted peer's assertion of it (relayTrusted); on a machine with no
	// principal table there is no per-caller identity at all and the assertion is
	// honoured as it always was — which is safe because the assertion can only
	// pick the live lane or the terminal path.
	//
	// It is the grant that lets a message skip the label, so it is not one to
	// hand to an agent. Absent means denied, like every other grant, so no
	// existing principal gains it by upgrading.
	GrantHumanRelay Grant = "human-relay"
	// GrantActingPerson lets a principal name the person it acts for on a
	// mutating request (muster #349): the Fleet-Acting-Person and
	// Fleet-Acting-Issuer headers.
	//
	// A web client that signs several people in authenticates as ONE principal;
	// without this the audit can say which client sent a request and never which
	// person asked it. The grant is attribution only. It authorizes nothing: what
	// the request may do is still decided by the verb grants of the principal that
	// authenticated, so naming a person can neither widen nor narrow it.
	//
	// Its own grant rather than a rider on send or human-relay because the
	// assertion is the client's word about someone this service cannot check, and
	// an operator should choose which principals get to make it. Across a peer
	// relay the peer must hold it too (see actingPerson). Absent means denied, like
	// every other grant, so no existing principal gains it by upgrading.
	GrantActingPerson Grant = "acting-person"
	// GrantPushList lets a principal hand this machine a new owner-signed
	// machine list (PUT /v1/machine-list, muster #352).
	//
	// ⚠️ It is the one grant whose holder can replace this machine's peer table
	// and the machine principals in it. That is bounded: the list must verify
	// against the signer an operator pinned HERE, its sequence must be strictly
	// higher than the highest this machine has accepted, and it cannot change
	// the pins, the mode or the path. A holder can bring forward a genuine newer
	// list; it cannot forge one, or roll one back.
	//
	// Its own grant, and not implied by anything: not by send or relay, not by
	// the legacy single-token flags, not by `muster service install`'s set (see
	// supervisorGrants), and a signed list cannot give it to a machine either —
	// who may hand this machine its next list is a local decision, like the
	// pinned signer. Serving the list is GrantRead: it is signed, so reading it
	// reveals nothing a stronger grant would protect. Absent means denied, like
	// every other grant, so no existing principal gains it by upgrading.
	GrantPushList Grant = "push-list"
	// GrantDebug lets a principal read this service's own process internals
	// (GET /v1/debug/pprof/…, muster #450): a CPU profile, a trace, heap and
	// goroutine shape.
	//
	// ⚠️ It reveals how the process is built and what it is busy with — function
	// names, goroutine counts, where memory goes — and a CPU profile or trace
	// occupies the process's profiler for up to two minutes per request. It
	// changes nothing and returns no session content. That is why it is its own
	// grant, and not a rider on read: a supervisor that may watch sessions has
	// not thereby been trusted to look inside the service that serves them.
	//
	// Not implied by anything: not by read, send or relay, not by the legacy
	// single-token flags (a machine with no principal table refuses every
	// request, nobody can hold it), not by `muster service install`'s set (see
	// supervisorGrants), and not by a signed machine list — whether this machine
	// can be profiled, and by whom, is a local decision. And a grant alone is not
	// enough: the machine's config must also switch the endpoint on
	// (Config.Profiling), and it is off by default. Absent means denied, like every
	// other grant, so no existing principal gains it by upgrading.
	GrantDebug Grant = "debug"
	// GrantRecord lets a principal read a session's full record
	// (GET …/sessions/{id}/record, muster #441): what was said in it by both
	// sides, and — as later changes add the kinds — tool calls and their results,
	// reasoning, sub-task entries and images. The owner ruled it its own grant
	// (option B, 2026-11-11; docs/adr/441-a-sessions-full-record-is-read-under-its-own-grant.md).
	//
	// ⚠️ It is the widest read this API has. A record carries whatever the agent
	// printed or read — file bodies, command output, credentials in a tool result
	// — and the messages people and other sessions sent in. ADR 258 kept all of
	// that out of `turns` for that reason, and `turns` stays on `send`. Holding
	// `send` therefore does not reveal a record: a deployment that hands out
	// `send` today has not agreed to that, and gains nothing by upgrading.
	//
	// Not implied by anything: not by read, send or relay, not by the legacy
	// single-token flags' mutation set, and not by `muster service install`'s set
	// (see supervisorGrants), so nobody holds it until an operator writes it down.
	// Nor by a signed machine list: a list that names it is refused whole, like
	// push-list, debug and credentials (muster #455, the owner's ruling) — which
	// machine may read this one's session content is decided on this machine. A
	// fleet still lets one machine read another's records: the operator adds
	// record to that peer's principal on the machine that owns the sessions.
	//
	// For a peer target it does NOT additionally require relay, the ruling #81
	// made for reads (reaching is not changing). The machine that owns the session
	// applies its own table to the machine that relays, not to the caller it names
	// (ADR 860), so a read relayed through machine A needs `record` on the
	// caller's principal at A and, on the owner, on the principal A authenticates
	// as. Absent means denied, so no existing principal gains it by upgrading. The
	// operator's second lock, whatever grants are held, is Config.RefuseRecord.
	GrantRecord Grant = "record"
	// GrantCredentials lets a principal link and unlink a runtime's provider
	// credentials over HTTP (muster #498): an API key written into this service's
	// state, the subscription sign-in's start, poll and sign-out. A sign-out can
	// revoke a login, and the saved-credentials routes remove token files (muster
	// #628). Every route under /v1/runtimes/{runtime}/credentials/ and
	// …/saved-credentials needs it, reading a pending sign-in
	// attempt included (the code it shows signs this machine in to whichever
	// account approves it). Naming the default account (muster #792) needs it too.
	// Seeing which credentials or accounts exist is not this grant: that is
	// `credentials` on GET /v1/runtimes and GET …/accounts, which are `read`.
	//
	// ⚠️ It decides which provider account this machine's sessions bill and which
	// key they run with, and the key travels in a request body. It changes no
	// session, and never returns a credential: every answer is a name, a kind and a
	// state. Its own grant, and not a rider on `create` or `keys`, because who may
	// change this machine's engine credentials is a local decision, the same shape as
	// `push-list` and `debug`.
	//
	// Not implied by anything: not by read, send or relay, not by the legacy
	// single-token flags (a machine with no principal table refuses every request,
	// nobody can hold it), not by `muster service install`'s set (see
	// supervisorGrants), and not by a signed machine list — a list that names it is
	// refused whole. Not relayed to a peer: the routes name no machine. Linking a
	// credential makes a provider usable; it never allows it (the provider policy
	// still decides). Absent means denied, like every other grant, so no existing
	// principal gains it by upgrading.
	GrantCredentials Grant = "credentials"
)

// Grants is every grant this service defines, in the order an operator would
// read them: reads, then the mutating verbs, then relay.
//
// It exists because there used to be a SECOND list — the config loader's
// validator — and adding a grant to one and not the other made the service
// refuse to start on a config an operator had every reason to think was valid.
// A grant that exists and cannot be granted is worse than one that does not
// exist. The comment left behind at the time said the real fix was for the
// grant set to have one definition, "worth doing the next time a grant is
// added"; GrantKeys is that time.
func Grants() []Grant {
	return []Grant{
		GrantRead, GrantCreate, GrantSend, GrantInterrupt,
		GrantClose, GrantRename, GrantDiscard, GrantKeys, GrantLabel, GrantRemoteControl,
		GrantModel, GrantEffort, GrantRelay, GrantHumanRelay, GrantActingPerson, GrantPushList, GrantDebug, GrantRecord,
		GrantCredentials,
	}
}

// ValidGrant reports whether a string names a grant. The one definition
// anything parsing configuration must go through.
func ValidGrant(g Grant) bool {
	for _, known := range Grants() {
		if g == known {
			return true
		}
	}
	return false
}

// Principal is one identity this service accepts (§6).
type Principal struct {
	// Kind says what sort of caller this is, "service" or "channel", for
	// Session.openedBy (muster #612). Empty is unknown. It grants nothing.
	Kind string
	// Name is what appears in the audit trail and in Request.Caller. It is
	// an identity, not an address — the whole point of the change.
	Name string
	// Token is the bearer credential this principal presents.
	Token string
	// PublicKey is set INSTEAD of Token for a principal that authenticates by
	// signing its requests (muster #350): the caller proves it holds the private
	// half, and no reusable secret crosses the wire. A principal has one or the
	// other; the loader refuses both.
	PublicKey ed25519.PublicKey
	// signed is set on the copy a request carries when it authenticated by
	// signature. Never configured.
	signed bool
	// signedRetired is set when the signature verified only against a retired
	// key still in its grace period.
	signedRetired bool
	// extensions holds, on a signed request, the values of the headers that
	// carry their own signature and passed it (muster #638), and
	// failedExtensions names the present ones that did not. Never configured.
	extensions       map[string]string
	failedExtensions []string
	// Grants is what it may do. Absent means read-only is not implied:
	// absent means nothing is permitted, because §6's default is denied.
	Grants []Grant
	// Scope pins the principal to this machine when it is ScopeLocal (muster
	// #395). Empty — and ScopeFleet, which says the same thing out loud — is
	// today's behaviour: a principal holding read sees the fleet.
	//
	// A field, not a grant, on purpose. Every grant ADDS a permission and
	// defaults to denied, so a grant that took reach away would read backwards
	// ("holds local-only" meaning "may do less") and would need every existing
	// principal migrated to keep what it has. A field that only ever narrows
	// leaves every principal already in a table exactly as it was.
	//
	// What it does, wherever the principal is judged (see localOnlyGate,
	// scopeFor, handleMachines):
	//
	//   - a fleet-scoped read is answered as scope=local, not refused;
	//   - a request naming any other machine is refused, reads and mutations
	//     alike, whatever the grants;
	//   - GET /v1/machines lists this machine alone;
	//   - GET /v1/whoami reports it.
	Scope Scope
	// HumanRelayFor names the acting persons ("<id>@<issuer>", as
	// fleet.Person.String writes them) whose input through this principal is
	// delivered as the user's own turn (muster #524). Policy that lives in the
	// operator's config, never in a request.
	//
	// It exists because GrantHumanRelay is all-or-nothing: granting it to a
	// session-viewer frontend that also serves scripts holding its install secret
	// would let any of them pass as the person. This list is narrower in the one
	// way that matters: it applies to a request only when the acting-person claim
	// was HONOURED (resolveActing: the principal holds GrantActingPerson, and
	// across a relay the peer does too) AND names someone listed here. A request
	// with no honoured person never takes this path, whatever it sends.
	//
	// An entry on a principal that does not hold GrantActingPerson can never
	// match; `muster doctor` says so. Empty is today's behaviour.
	HumanRelayFor []string

	// session is set on the copy a request carries when the presented bearer
	// was a session's own credential (muster #637). It is never configured: it
	// is filled by authenticated() from sessioncred.Lookup. Its presence is
	// what sessionGate, callerFor and stampSender test, so a session principal
	// is treated as one everywhere without any of them knowing the token.
	session *sessionIdentity
}

// RelaysPerson reports whether input this principal sends for the given honoured
// acting person is a human's own message by its HumanRelayFor list.
func (p Principal) RelaysPerson(person *fleet.Person) bool {
	if person == nil {
		return false
	}
	want := person.String()
	for _, have := range p.HumanRelayFor {
		if have == want {
			return true
		}
	}
	return false
}

// LocalOnly reports whether this principal is pinned to this machine.
func (p Principal) LocalOnly() bool { return p.Scope == ScopeLocal }

// Allows reports whether this principal holds a grant.
func (p Principal) Allows(g Grant) bool {
	for _, have := range p.Grants {
		if have == g {
			return true
		}
	}
	return false
}

// principalFor resolves a presented bearer token to a principal.
//
// Comparison is constant-time. A token is a secret compared against attacker
// supplied input, and an early-exit compare leaks its prefix through timing —
// cheap to avoid, embarrassing to explain.
func (c Config) principalFor(r *http.Request) (Principal, bool) {
	presented := bearerOf(r)
	if presented == "" {
		return Principal{}, false
	}
	for _, p := range c.principals() {
		if p.Token == "" {
			continue
		}
		if subtle.ConstantTimeCompare([]byte(p.Token), []byte(presented)) == 1 {
			return p, true
		}
	}
	return Principal{}, false
}

// grantForVerb maps an HTTP request to the grant it requires.
//
// Reads are not enumerated: everything that is not a known mutating route is a
// read, which is the safe direction only because the mutating routes are a
// closed set this file lists explicitly. A new mutating endpoint that forgets
// to appear here would be treated as a read, so the list and the mux belong in
// the same review.
func grantForVerb(r *http.Request) Grant {
	path := r.URL.Path
	switch {
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/sessions"):
		return GrantCreate
	case r.Method == http.MethodPost && strings.HasPrefix(path, "/v1/runtimes/") && strings.HasSuffix(path, "/relaunch"):
		// It closes sessions, which no other grant may stand in for; the handler
		// asks for create and send as well (muster #714). An unlisted route would
		// read as a read.
		return GrantClose
	case r.Method == http.MethodPost && strings.HasPrefix(path, "/v1/runtimes/") && strings.HasSuffix(path, "/quota/resume"):
		// It sends to sessions (muster #623). An unlisted route would read as a
		// read.
		return GrantSend
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/input"):
		return GrantSend
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/stop"),
		r.Method == http.MethodGet && strings.HasSuffix(path, "/final-message"):
		// The two ends of a request a session sent (muster #718): a notice is
		// written into that session, and what its receiver last wrote is read, which
		// is less than the turns the same grant reveals. Unlisted, either would read
		// as a read.
		return GrantSend
	case r.Method == http.MethodPost && isSentOutcomePath(path):
		// A peer saying how a message it held ended (muster #739): it is about a
		// send, so it takes that grant. An unlisted route would read as a read.
		return GrantSend
	case r.Method == http.MethodGet && isSentPath(path):
		// What a session sent carries its text (muster #739): the record grant,
		// which recordGate checks, and never plain read.
		return GrantRecord
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/respond"):
		// Answering a prompt drives the session, same blast radius as
		// delivering input, so it shares that grant rather than inventing a
		// seventh one nobody would configure separately.
		return GrantSend
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/interrupt"):
		return GrantInterrupt
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/rename"):
		return GrantRename
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/discard"):
		return GrantDiscard
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/keys"):
		return GrantKeys
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/labels"):
		return GrantLabel
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/remote-control"):
		return GrantRemoteControl
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/sleep"):
		// Changing when the engine sleeps decides when it wakes and stays busy,
		// which is the same authority as sending to it, so it takes that grant
		// (muster #1026). It is bounded by the operator's sleep policy. An
		// unlisted route would read as a read.
		return GrantSend
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/model"):
		return GrantModel
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/effort"):
		return GrantEffort
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/revive"):
		// Starts a process on this machine, which is what the create grant means: a
		// revive is a create of the same session, handed its environment again
		// (muster #427). The environment takes `send` on top, which handleRevive
		// checks (muster #858). Not a read, which is what an unlisted route would be.
		return GrantCreate
	case r.Method == http.MethodPut && path == "/v1/machine-list":
		// Not routed through mutating() (it would let any caller in when the
		// legacy FLEET_ALLOW_MUTATIONS flag is set); pushListGate checks this
		// grant itself. Listed here so every route a principal needs a grant for
		// answers the same question in one place.
		return GrantPushList
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/v1/debug/"):
		// Not routed through reading() or mutating(): debugGate (debug.go) checks
		// this grant itself, and a debug holder need not hold read. Listed here so
		// every route a principal needs a grant for answers the same question in
		// one place (muster #450).
		return GrantDebug
	case r.Method == http.MethodGet && (isRecordPath(path) || isRecordMediaPath(path)):
		// Not routed through reading(): recordGate (record.go) checks this grant
		// itself, and a record holder need not hold read. Listed here so every
		// route a principal needs a grant for answers the same question in one
		// place (muster #441). The media route (muster #442) rides the same grant.
		return GrantRecord
	case isCredentialsPath(path):
		// Not routed through reading() or mutating(): credentialsGate (credentialadmin.go)
		// checks this grant itself, for every method on these routes — and before the
		// DELETE case below, which would otherwise call an unlink a session close. Listed
		// here so every route a principal needs a grant for answers the same question in
		// one place (muster #498).
		return GrantCredentials
	case isAccountLoginPath(path):
		// Adding an account (muster #794), checked by credentialsGate, the read of
		// an attempt included: it carries the address that approves the sign-in.
		return GrantCredentials
	case r.Method != http.MethodGet && r.Method != http.MethodHead && isAccountsPath(path):
		// Naming the default account (muster #792), checked by credentialsGate.
		// Reading the list is a read.
		return GrantCredentials
	case r.Method == http.MethodDelete && isHoldPath(path):
		// Cancelling a deferred send is withdrawing a send: the send grant, the
		// same one that made it (muster #588).
		return GrantSend
	case r.Method == http.MethodDelete:
		return GrantClose
	}
	return GrantRead
}

// onBehalfOfHeader carries the principal a relaying service is acting for.
//
// # Why an assertion and not a forwarded credential
//
// §13 first said a proxy presents the original caller's authority, never its
// own. With one shared token that was literal: forward the caller's credential
// and the peer accepts it, because it is the peer's credential too. What holds
// now is ADR 860
// (docs/adr/860-a-relayed-call-is-judged-by-what-the-peer-grants-the-relaying-machine.md).
//
// Per-peer credentials remove that coincidence. A caller's token is meaningless
// on another machine, so there is nothing to forward. The authority a proxied
// request carries therefore splits in two:
//
//   - the relaying machine authenticates as ITSELF, with the credential that
//     machine holds on the peer — this is what the peer authorizes against;
//   - the original principal travels as an assertion, and the peer records it.
//
// The peer trusts the assertion exactly as far as it trusts the relay, which is
// the honest bound: a relay can never obtain more than it was granted, and
// cannot manufacture authority by naming a principal. What the assertion buys
// is the audit trail §6 requirement 4 asks for — "actor, verb, target,
// outcome" — which a bare machine-to-machine credential loses entirely.
//
// Recorded as a finding rather than assumed: D1's fix was right about WHERE
// authority must travel and its mechanism only worked because every machine
// shared a secret.
const onBehalfOfHeader = "Fleet-On-Behalf-Of"

// humanRelayHeader carries, across a peer relay, the entering machine's
// finding that the call relays a human's own message (#180 L3). On the
// entering machine that is a grant (GrantHumanRelay); on the owning machine
// the request authenticates as the relaying PEER, which holds no such grant,
// so the fact has to travel as an assertion — trusted exactly as far as an
// on-behalf-of assertion is (relayTrusted).
const humanRelayHeader = "Fleet-Human-Relay"

// relayTrusted reports whether this request's relay assertions — the
// on-behalf-of principal, the human-relay fact — may be honoured (#180 M8).
// With no principal table every caller presents the one shared token and
// nothing tells a relay from anyone else, so the assertion is honoured as it
// always was — and it can only ever pick the live lane or the terminal path.
// With a table, only a principal that is one of this service's
// configured peers relays: any other caller setting these headers is
// asserting authority it was never given, and the headers are ignored.
func (svc *Service) relayTrusted(r *http.Request) bool {
	p, ok := principalOf(r)
	if !ok {
		return true
	}
	_, isPeer := svc.peerDrivers()[fleet.MachineId(p.Name)]
	return isPeer
}

// humanRelayPerson is the value of humanRelayHeader that says the entering
// machine found the call to be a human's own message because the acting person
// it names is listed in the caller's HumanRelayFor (muster #524), as opposed to
// "1", which says the caller holds GrantHumanRelay.
//
// The two are asserted apart so the owning machine can ask more of the first: it
// is honoured only when the acting-person claim that travels with it is itself
// honoured here (the relaying peer is a configured peer AND holds
// GrantActingPerson on this machine). A peer built before #524 does not know the
// value and ignores it, so the input arrives labelled — the safe direction.
const humanRelayPerson = "person"

// humanRelay reports whether this /input call relays a human's own message, and
// through which path (muster #524, #566):
//
//   - the caller holds GrantHumanRelay here (via "grant");
//   - the caller entered here directly, its acting-person claim was honoured and
//     names someone in the principal's HumanRelayFor (via "list");
//   - a trusted relay asserted either of the above where the request entered the
//     fleet (via "peer"). The person form is honoured only when the claim is
//     honoured here too.
//
// Under humanRelay: "proof-only" all of them are retired: the answer is false
// and only a valid Fleet-Human-Proof makes the input human (humanproof.go).
//
// Nothing the caller sends decides it: a raw header on a principal that holds no
// acting-person grant is dropped by resolveActing before it gets here.
func (svc *Service) humanRelay(r *http.Request) (relay, byPerson bool, via string) {
	if svc.relayProofOnly() {
		return false, false, ""
	}
	p, ok := principalOf(r)
	if ok && p.Allows(GrantHumanRelay) {
		return true, false, inputViaGrant
	}
	if r.Header.Get(onBehalfOfHeader) == "" {
		if ok && p.RelaysPerson(actingOf(r).Person) {
			return true, true, inputViaList
		}
		return false, false, ""
	}
	if !svc.relayTrusted(r) {
		return false, false, ""
	}
	switch r.Header.Get(humanRelayHeader) {
	case "1":
		return true, false, inputViaPeer
	case humanRelayPerson:
		if actingOf(r).Person != nil {
			// byPerson is preserved across another hop: the "person" form asks
			// more of the next owner (the claim must be honoured there too), and
			// downgrading it to "1" would drop that check (#524).
			return true, true, inputViaPeer
		}
	}
	return false, false, ""
}

// remoteControlHeader carries, across a peer relay, the entering machine's
// finding that the original caller held the remote-control grant there (#272).
// Same shape and the same trust as humanRelayHeader.
const remoteControlHeader = "Fleet-Remote-Control"

// remoteControl reports whether this /input call is made with authority over
// the session's remote control (#272): the caller holds GrantRemoteControl
// here, or a trusted relay asserted that the original caller held it where the
// request entered the fleet.
//
// A relayed call is judged by the assertion alone, and only when the relaying
// peer itself holds the grant on this machine — the same per-peer grant the
// remote-control verb needs. The peer's own grant is NOT enough on its own:
// that would let any caller who may send through that peer turn remote control
// on with the peer's credential, which is the door this exists to close.
//
// With no principal table there is no per-caller identity: whoever holds the
// shared token is trusted with every verb the host permits, the remote-control
// verb included, so the fact holds for them.
func (svc *Service) remoteControl(r *http.Request) bool {
	p, ok := principalOf(r)
	if !ok {
		return true
	}
	if r.Header.Get(onBehalfOfHeader) != "" && svc.relayTrusted(r) {
		return r.Header.Get(remoteControlHeader) == "1" && p.Allows(GrantRemoteControl)
	}
	return p.Allows(GrantRemoteControl)
}

// extensionState says what became of a self-signed relay header (muster #638).
type extensionState int

const (
	extensionAbsent extensionState = iota
	extensionHonoured
	extensionUnverified
)

// relayExtension reads a header that carries its own signature, and is the only
// way a handler reads one. A signed request yields only the value that passed
// the check in authenticateSigned, never the raw header. A peer with a bearer
// token signs nothing, and its value is read as its other relay headers are:
// the caller decides whether this request's relay is trusted (relayTrusted).
func relayExtension(r *http.Request, name string) (string, extensionState) {
	if p, ok := principalOf(r); ok && p.signed {
		if v, ok := p.extensions[name]; ok {
			return v, extensionHonoured
		}
		if slices.Contains(p.failedExtensions, name) {
			return "", extensionUnverified
		}
		return "", extensionAbsent
	}
	present := r.Header.Values(name)
	if len(present) == 0 {
		return "", extensionAbsent
	}
	if len(present) == 1 {
		if v, err := peerkey.ParseExtension(present[0]); err == nil {
			return string(v), extensionHonoured
		}
	}
	return "", extensionUnverified
}

// The acting person (muster #349) travels as two headers: an opaque id and the
// issuer that minted it. Headers rather than a body field because the verbs
// that need it have no common body (a DELETE has none), and because a relaying
// service forwards them exactly as it forwards the other assertions here.
const (
	actingPersonHeader = "Fleet-Acting-Person"
	actingIssuerHeader = "Fleet-Acting-Issuer"
	// maxActingPartBytes bounds each half; both end up in a log line and a
	// durable record, so a caller cannot make either arbitrarily large.
	maxActingPartBytes = 128
)

// actingResult is what this service decided about a request's acting-person
// claim. The zero value means the request made none.
type actingResult struct {
	// Person is the honoured claim, or nil.
	Person *fleet.Person
	// Dropped is why a claim that WAS made is not honoured, in words an
	// operator reads in a log; empty when there was no claim or it was honoured.
	// A drop is never silent: it is recorded wherever the person would have been.
	Dropped string
	// Claimed is the claim as made, for the record of a drop. Empty when the
	// claim was too malformed to echo safely.
	Claimed string
}

type actingKey struct{}

func withActing(ctx context.Context, a actingResult) context.Context {
	return context.WithValue(ctx, actingKey{}, a)
}

// actingOf returns the decision resolveActing made for this request.
func actingOf(r *http.Request) actingResult {
	a, _ := r.Context().Value(actingKey{}).(actingResult)
	return a
}

// resolveActing decides whether a request's acting-person claim is trusted.
//
// The rule is the human-relay rule with its own grant. Locally, the
// authenticated principal must hold GrantActingPerson. From a relaying peer
// (a request carrying an on-behalf-of assertion), that peer must be one of this
// service's configured peers (relayTrusted) AND hold the grant here: the
// entering machine already checked the original caller, and this machine trusts
// that check exactly as far as it trusts the peer — no further.
//
// On a machine with no principal table nobody holds a grant, so the claim is
// dropped: a shared token names no one, and attribution that anyone holding it
// could forge is not attribution.
func (svc *Service) resolveActing(r *http.Request) actingResult {
	id, issuer := r.Header.Get(actingPersonHeader), r.Header.Get(actingIssuerHeader)
	if id == "" && issuer == "" {
		return actingResult{}
	}
	if reason := actingMalformed(id, issuer); reason != "" {
		return actingResult{Dropped: reason}
	}
	person := fleet.Person{ID: id, Issuer: issuer}
	drop := func(reason string) actingResult {
		return actingResult{Dropped: reason, Claimed: person.String()}
	}
	p, ok := principalOf(r)
	if !ok {
		return drop("this machine has no principal table, so no caller holds the " + string(GrantActingPerson) + " grant")
	}
	if r.Header.Get(onBehalfOfHeader) != "" && !svc.relayTrusted(r) {
		return drop("the request was relayed by " + p.Name + ", which is not a configured peer")
	}
	if !p.Allows(GrantActingPerson) {
		return drop("principal " + p.Name + " does not hold the " + string(GrantActingPerson) + " grant")
	}
	return actingResult{Person: &person}
}

// PersonRefMalformed reports why a HumanRelayFor entry cannot name a person
// ("" when it can). The form is "<id>@<issuer>", the one fleet.Person.String
// writes and the audit records; the split is at the LAST '@', since an id may be
// an address and an issuer may not hold one. Each half passes the same checks a
// claim's does, so an entry that a request could never carry is refused at load
// and not left to match nothing.
func PersonRefMalformed(ref string) string {
	i := strings.LastIndex(ref, "@")
	if i < 0 {
		return `must read "<id>@<issuer>"`
	}
	if reason := actingMalformed(ref[:i], ref[i+1:]); reason != "" {
		return reason
	}
	return ""
}

// actingMalformed reports why an acting-person claim cannot be recorded at all
// ("" when it can). Both halves are required: an id means something only to its
// issuer, and an id with no issuer would be read as meaning something it does
// not.
func actingMalformed(id, issuer string) string {
	switch {
	case id == "" || issuer == "":
		return "the claim must carry both " + actingPersonHeader + " and " + actingIssuerHeader
	case len(id) > maxActingPartBytes || len(issuer) > maxActingPartBytes:
		return "the claim is longer than 128 bytes in one of its parts"
	case !utf8.ValidString(id) || !utf8.ValidString(issuer):
		return "the claim is not valid UTF-8"
	case strings.IndexFunc(id+issuer, unicode.IsControl) >= 0:
		return "the claim contains a control character"
	}
	return ""
}

// callerFor builds the Request a resolved principal makes.
func callerFor(p Principal, r *http.Request) fleet.Caller {
	name := p.Name
	// A relayed request names the original principal, with the relaying
	// machine recorded alongside it — an audit line that says only "the
	// peer did it" cannot answer who asked the peer.
	//
	// A session never receives this treatment (muster #637): it acts only as
	// itself, so an inbound Fleet-On-Behalf-Of must not be allowed to put
	// another name in its audit line. The session's own name is authoritative.
	if behalf := r.Header.Get(onBehalfOfHeader); behalf != "" && !p.isSession() {
		name = behalf + " via " + p.Name
	}
	return fleet.Caller{Principal: name, Credential: p.Token, Person: actingOf(r).Person}
}
