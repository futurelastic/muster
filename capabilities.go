package fleet

import (
	"encoding/json"
	"errors"
	"fmt"
	"unicode"
	"unicode/utf8"
)

// PinSupport is the per-field breakdown of DriverCapabilities.SupportsPin
// (§4.3): a driver may be able to pin a model without being able to pin an
// effort level, or vice versa.
type PinSupport struct {
	Model  bool `json:"model"`
	Effort bool `json:"effort"`
	Agent  bool `json:"agent"`
}

// CapabilitySource is the provenance of a capability declaration.
//
// It exists because §5.7 — absence and failure are different answers — applies
// here too, and this is the fourth place it turned up. A DriverCapabilities
// with every flag false means "this driver supports nothing"; a peer that has
// never answered produces exactly that value, meaning "nobody has told me
// anything". Without provenance the two are one value, and a permanently
// misconfigured peer is indistinguishable from a deliberately minimal one.
//
// The shape is borrowed rather than invented: §2.3 already solved this for
// session state with status + confidence + evidence, and a design that solves
// the same problem two different ways has two things to learn instead of one.
type CapabilitySource string

const (
	// CapabilitiesObserved means the driver these describe reported them.
	// A local driver is always this: it is describing itself.
	CapabilitiesObserved CapabilitySource = "observed"
	// CapabilitiesAssumed means nobody has reported them and these are a
	// conservative floor. A remote driver whose peer has not answered is
	// this, and must never be read as the peer's real answer.
	CapabilitiesAssumed CapabilitySource = "assumed"
)

func (c CapabilitySource) valid() bool {
	return c == CapabilitiesObserved || c == CapabilitiesAssumed
}

func (c CapabilitySource) MarshalJSON() ([]byte, error) {
	if !c.valid() {
		return nil, fmt.Errorf("fleet: %q is not a valid CapabilitySource", string(c))
	}
	return json.Marshal(string(c))
}

// UnmarshalJSON rejects the empty string along with anything else outside the
// set. An absent provenance is not the same fact as "assumed" and must not be
// silently coerced into it — the same rule Status and Confidence follow.
func (c *CapabilitySource) UnmarshalJSON(b []byte) error {
	var raw string
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	v := CapabilitySource(raw)
	if !v.valid() {
		return fmt.Errorf("fleet: %q is not a valid CapabilitySource", raw)
	}
	*c = v
	return nil
}

// RemoteControlSupport is what a driver declares about turning a RUNNING
// session's remote control on or off (muster #269).
//
// It is a pointer on DriverCapabilities, absent for a driver that cannot toggle
// at all, so a client reads "is there a control to offer" as the field's
// presence and never has to interpret a pair of falses.
type RemoteControlSupport struct {
	// Toggle reports that POST …/remote-control {enabled:true} is honoured:
	// the driver can turn remote control on, and reconnect a failed channel.
	Toggle bool `json:"toggle"`
	// Off reports that {enabled:false} is honoured. A runtime that can turn
	// remote control on but has no way to turn it off declares false here, and
	// the verb refuses enabled:false as unsupported rather than emulate it.
	Off bool `json:"off"`
}

// RespondSupport is what a driver declares about the prompts POST …/respond
// answers (muster #379).
//
// A client that shows a person a prompt needs to know, before it draws a
// control, whether answering it can work. Today it learns that only by trying
// and being refused.
//
// A prompt is answerable when its Kind is listed in Kinds, or when it carries
// no kind at all and Unclassified is true. That mirrors SessionPrompt exactly,
// so a client's test is mechanical: an agent's own question with options is
// reported with no kind (§2.7), and Unclassified is the one declaration that
// covers it. Both fields are always present on a declared value; "this driver
// answers nothing" is {"kinds":[],"unclassified":false}, not an absent object,
// because absence means "not declared".
//
// Kinds is an open set. A kind a newer peer lists that this build does not
// define decodes unchanged (PromptKind has no strict decoder), so a client
// compares strings and never assumes the list is one it knows.
type RespondSupport struct {
	Kinds        []PromptKind `json:"kinds"`
	Unclassified bool         `json:"unclassified"`
}

// MarshalJSON writes a nil Kinds as [] — a declared value is never
// "kinds":null, which a client would have to read as a third state.
func (r RespondSupport) MarshalJSON() ([]byte, error) {
	type plain RespondSupport
	if r.Kinds == nil {
		r.Kinds = []PromptKind{}
	}
	return json.Marshal(plain(r))
}

// ValidListedSwitchValue bounds a switch value that a runtime takes as data of
// its protocol and that nothing types (muster #936): 1 to MaxSwitchValueLen
// bytes of printable characters, no space among them. It admits what the
// plain-token rule of ValidSwitchValue refuses, such as a "provider/model" id.
// It is never enough by itself: the value must still be one the runtime lists.
func ValidListedSwitchValue(v string) bool {
	if v == "" || len(v) > MaxSwitchValueLen || !utf8.ValidString(v) {
		return false
	}
	for _, r := range v {
		if !unicode.IsGraphic(r) || unicode.IsSpace(r) {
			return false
		}
	}
	return true
}

// SwitchValues is the closed set of values one switch verb accepts (muster
// #526). Unlike RuntimeModels, whose "declared" list is advice a create may go
// beyond, this list is an allow-list: a value outside it is refused with
// ReasonSwitchValueNotOffered before anything reaches the session.
type SwitchValues struct {
	Values []string `json:"values"`
}

// MarshalJSON writes a nil Values as [] — a declared set is never null.
func (v SwitchValues) MarshalJSON() ([]byte, error) {
	type plain SwitchValues
	if v.Values == nil {
		v.Values = []string{}
	}
	return json.Marshal(plain(v))
}

// Offers reports whether v is one of the values, exactly (no case folding, no
// trimming): the string a client sends is the string that is typed.
func (v *SwitchValues) Offers(value string) bool {
	if v == nil {
		return false
	}
	for _, have := range v.Values {
		if have == value {
			return true
		}
	}
	return false
}

// SwitchSupport is what a driver declares about switching a RUNNING session's
// model and effort level (POST …/model, POST …/effort, muster #526). A field
// is absent for a setting the runtime cannot switch, so a client hides that
// picker; the whole block is absent for a runtime that can switch neither.
type SwitchSupport struct {
	Model  *SwitchValues `json:"model,omitempty"`
	Effort *SwitchValues `json:"effort,omitempty"`
}

// Clone copies the support block, values included, so a cached declaration is
// never shared with a caller that might edit it.
func (s *SwitchSupport) Clone() *SwitchSupport {
	if s == nil {
		return nil
	}
	out := &SwitchSupport{}
	if s.Model != nil {
		out.Model = &SwitchValues{Values: append([]string{}, s.Model.Values...)}
	}
	if s.Effort != nil {
		out.Effort = &SwitchValues{Values: append([]string{}, s.Effort.Values...)}
	}
	return out
}

// MaxSwitchValueLen bounds a switch value.
const MaxSwitchValueLen = 128

// ValidSwitchValue reports whether v may be a switch value that is typed into a
// session: 1 to MaxSwitchValueLen bytes of ASCII letters, digits and . _ : [ ] -, starting
// with a letter or digit. It is the one rule the config loader, the HTTP
// handler and the driver all apply, because the value is typed into a session
// as part of a slash command: no space, no newline or other control character,
// no leading "-" or "/", nothing a runtime could read as a second command or a
// flag (muster #526).
func ValidSwitchValue(v string) bool {
	if v == "" || len(v) > MaxSwitchValueLen {
		return false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		alnum := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
		if alnum {
			continue
		}
		if i > 0 && (c == '.' || c == '_' || c == ':' || c == '[' || c == ']' || c == '-') {
			continue
		}
		return false
	}
	return true
}

// PermissionModeChangeVia values name HOW a running session's permission mode
// is changed. An open set: a later verb adds a member without a wire break.
const (
	// PermissionModeChangeViaKeys: through the `keys` verb — one BTab press
	// advances the mode, and the result is read back from
	// SessionState.PermissionMode. Requires DeliversRawKeys and
	// ObservesPermissionMode.
	PermissionModeChangeViaKeys = "keys"
)

// PermissionModeChangeSupport is what a driver declares about changing the
// permission mode of a session that is already running (muster #379).
//
// Live false means the mode is fixed at create: choose it from
// CreatePermissionModes and recreate to change it. Live true names the
// mechanism in Via. Via is present exactly when Live is.
type PermissionModeChangeSupport struct {
	Live bool   `json:"live"`
	Via  string `json:"via,omitempty"`
}

// Declared returns a pointer to v, for the tri-state flags on
// DriverCapabilities whose absence means "not declared" (muster #379).
func Declared(v bool) *bool { return &v }

// DeclaredInt is Declared for a number whose absence means "not declared"
// (muster #444: DriverCapabilities.RecordFormat).
func DeclaredInt(v int) *int { return &v }

// DriverCapabilities is what a driver declares about itself (§4.3). Callers
// must consult this (GET /v1/runtimes, api-http.md §3.1) and degrade rather
// than assume (§5.6) — a driver never silently emulates a capability it
// lacks.
type DriverCapabilities struct {
	// ObservesState reports whether the driver can report status without
	// inference.
	ObservesState bool `json:"observesState"`
	// DeliversRawKeys reports whether the driver can deliver a raw key event
	// to a session's screen (§3 `keys`) and populate
	// SessionState.ScreenDigest (§2.3) to corroborate it.
	//
	// Mirrors ObservesState in shape, not in kind. `keys` is the one
	// operation §5.1 asks every operation not to be — it delivers a literal
	// keystroke, not a question — and muster issue #59 ruled that the
	// honest fix is not to hide the mechanism but to make every driver
	// declare it. A driver over a runtime with no screen to capture reports
	// false and answers driver.ErrUnsupported (§5.6) rather than emulate a
	// screen that does not exist. See docs/spec/session-abstraction.md §3 for
	// why this is a declared, bounded asymmetry and not a resolved one.
	DeliversRawKeys bool `json:"deliversRawKeys"`
	// ObservesControlChannel reports whether the driver can say anything about
	// a session's remote-control channel (SessionState.ControlChannel).
	//
	// It exists so a nil ControlChannel is answerable rather than ambiguous.
	// Without it, "this runtime has no control channel", "this driver never
	// looks" and "it looked and the channel is fine" are one indistinguishable
	// absence — §5.7 at the capability level, and the same argument
	// DeliversRawKeys settled: an escape hatch or an observation every driver
	// is silently assumed to make is a fork; one that must be DECLARED is a
	// documented asymmetry.
	//
	// Like every flag here it inherits `source: assumed` from an unreached
	// peer, so a temporarily unreachable machine can never report a bare false
	// and become permanently incapable in a caller's cache (§4.3, D3).
	ObservesControlChannel bool `json:"observesControlChannel"`
	// ObservesPermissionMode reports whether the driver can read the session's
	// current permission mode (SessionState.PermissionMode, muster #194).
	//
	// It exists so an absent PermissionMode is answerable rather than
	// ambiguous: without it, "this driver never looks" and "it looked and a
	// dialog owned the screen" are one indistinguishable absence, and a client
	// that loops on the field cannot tell "read again" from "this will never
	// arrive". The same argument ObservesControlChannel settled one field above.
	//
	// Like every flag here it inherits `source: assumed` from an unreached peer,
	// so a temporarily unreachable machine can never report a bare false and
	// become permanently incapable in a caller's cache (§4.3, D3).
	ObservesPermissionMode bool `json:"observesPermissionMode"`
	// ObservesStall reports whether the driver judges a `working` session
	// stalled (SessionState.Stalled, muster #391) and answers a send to one with
	// OutcomeStalled.
	//
	// It exists so an absent Stalled is answerable: on a driver declaring this it
	// means "not judged stalled" — which is not "healthy" (see Stall) — and on one
	// that does not it means "this driver never looks", so a caller that needs to
	// know whether a long `working` is a hang falls back to SessionState.Since
	// and its own bound. Like every flag here it inherits `source: assumed` from
	// an unreached peer, so a temporarily unreachable machine can never report a
	// bare false and become permanently incapable in a caller's cache (§4.3, D3).
	ObservesStall bool `json:"observesStall"`
	// CreatePermissionModes lists the values of SessionSpec.PermissionMode this
	// driver accepts at create (muster #329), a subset of
	// fleet.CreatePermissionModes. A caller offering its users a choice of mode
	// greys out what is not listed instead of failing the create.
	//
	// Absent (omitted) means the driver did not say — a peer on a build that
	// predates the field, or one not reached — which is "unknown" (§5.7), never
	// "none". A driver that says anything lists at least "default", which every
	// service has accepted since #256, so a present list is never empty.
	CreatePermissionModes []string `json:"createPermissionModes,omitempty"`
	// ReportsUsage reports whether the driver can read a session's token usage
	// from its runtime (SessionState.Usage, muster #285).
	//
	// It exists so an absent Usage is answerable: on a driver declaring this it
	// means "not yet known", on one that does not it means "this will never
	// arrive" — and neither is ever zero. A driver that does not declare it may
	// still send a Usage block carrying Context and no sums (muster #891). Like
	// every flag here it inherits
	// `source: assumed` from an unreached peer, so a temporarily unreachable
	// machine can never report a bare false and become permanently incapable in
	// a caller's cache (§4.3, D3).
	ReportsUsage bool `json:"reportsUsage"`
	// ReportsContext reports whether the driver can read the size of the
	// context a session's newest request carried (Usage.Context, muster #313).
	//
	// It is separate from ReportsUsage because the two are different facts: a
	// runtime can report what a session spent, summed, without recording each
	// request's own figures, and then an absent Usage.Context would read as
	// "not yet known" when it will never arrive. On a driver declaring this an
	// absent context means not yet known; on one that does not, never. Like
	// every flag here it inherits `source: assumed` from an unreached peer
	// (§4.3, D3).
	ReportsContext bool `json:"reportsContext"`
	// ReportsOpenTasks reports whether the driver can tell which background
	// tasks a session has not heard back from (SessionState.OpenTasks, muster
	// #963). On a driver declaring this an absent list means not known at this
	// read; on one that does not, never. Like every flag here it inherits
	// `source: assumed` from an unreached peer (§4.3, D3).
	ReportsOpenTasks bool `json:"reportsOpenTasks"`
	// ReportsMemory reports whether the driver measures the resident memory of
	// a session's runtime processes (SessionState.Memory, muster #535).
	//
	// It exists so an absent Memory is answerable: on a driver declaring this it
	// means there is no process of the session's own to measure (the session is
	// parked or dead), or nothing has been measured yet; on one that does not it
	// means the figure will never arrive — a non-Linux host has no /proc, and a
	// shared-mode driver serves every session from one process. Like every flag
	// here it inherits `source: assumed` from an unreached peer, so a temporarily
	// unreachable machine can never report a bare false and become permanently
	// incapable in a caller's cache (§4.3, D3).
	ReportsMemory bool `json:"reportsMemory"`
	// ReportsAgent reports whether the driver can read the agent a session's
	// runtime was started with (Session.Agent, muster #301), for any session
	// it lists — not only one it created itself.
	//
	// It exists so an absent Session.Agent is answerable: on a driver
	// declaring this it means the runtime was started without one (or, when
	// the listing's source is degraded, that the read failed); on one that
	// does not it means the driver never says, and an `agent` list filter will
	// match nothing there however many sessions run that agent. Like every
	// flag here it inherits `source: assumed` from an unreached peer, so a
	// temporarily unreachable machine can never report a bare false and
	// become permanently incapable in a caller's cache (§4.3, D3).
	ReportsAgent bool `json:"reportsAgent"`
	// ReportsModelFacts reports whether the driver reads, for each model in the
	// runtime's list, the input modalities it takes (RuntimeModels.Input) and
	// the largest input it takes in tokens (RuntimeModels.Context), muster #665.
	//
	// It exists so an absent Input/Context entry is answerable: on a driver
	// declaring this it means the runtime named none for that model, which is
	// "not known" — never "takes no image" or "unbounded"; on one that does not
	// it means the driver never reads the two facts at all, so their absence is
	// expected and says nothing. Without it the two would be one
	// indistinguishable absence, the same argument ObservesControlChannel and
	// ObservesPermissionMode settled. Like every flag here it inherits
	// `source: assumed` from an unreached peer, so a temporarily unreachable
	// machine can never report a bare false and become permanently incapable in
	// a caller's cache (§4.3, D3).
	ReportsModelFacts bool `json:"reportsModelFacts"`
	// ReportsRuntimeSurface reports whether this driver can say anything
	// about a session's runtime-operated surface (Session.RuntimeSurface,
	// muster #85).
	//
	// It exists so a nil RuntimeSurface is answerable rather than
	// ambiguous. Without it, "this runtime operates no such surface",
	// "this driver never looks" and "it looked and there is none" are one
	// indistinguishable absence — §5.7 at the capability level, the same
	// argument ObservesControlChannel settled one field above. Like every
	// flag here it inherits `source: assumed` from an unreached peer, so a
	// temporarily unreachable machine can never report a bare false and
	// become permanently incapable in a caller's cache (§4.3, D3).
	ReportsRuntimeSurface bool `json:"reportsRuntimeSurface"`
	// IsolatesEnvironment reports whether the driver starts a session's process
	// with a BUILT environment — a small documented base, the machine's
	// sessionEnv entries and the create's env, and nothing inherited from the
	// service (muster #280). A caller that needs it sets
	// SessionSpec.IsolateEnvironment and a driver reporting false refuses that
	// create as unsupported; a caller can also read this flag first. Like every
	// flag here it inherits `source: assumed` from an unreached peer.
	IsolatesEnvironment bool `json:"isolatesEnvironment"`
	// IsolatesConfiguration reports whether the driver can start a session whose
	// configuration is only what the create names — no user-level settings, no
	// tool server the create did not list (muster #392). A caller that needs it
	// sets SessionSpec.IsolateConfiguration and a driver reporting false refuses
	// that create as unsupported; a caller can also read this flag first. Like
	// every flag here it inherits `source: assumed` from an unreached peer.
	IsolatesConfiguration bool `json:"isolatesConfiguration"`
	// Sandbox declares that the driver can wrap a session in an operating-system
	// sandbox (muster #281): SessionSpec.Sandbox is honoured, and every session
	// created with it reports the profile in force (SessionState.Sandbox). Absent
	// means it cannot, and a create asking for one is refused as unsupported —
	// a platform that cannot deny every class in SandboxSupport.Denies leaves it
	// absent rather than offering a weaker profile under the same name. Like
	// every flag here it inherits `source: assumed` from an unreached peer.
	Sandbox *SandboxSupport `json:"sandbox,omitempty"`
	// SandboxUnavailable says, in a sentence a refused create can quote, why
	// Sandbox is absent on a driver that could in principle offer one (muster
	// #345): the host has no mechanism, the service already runs inside a
	// profile, or the runtime's own CLI would not start and authenticate under
	// the profile when it was measured on this host. Empty when Sandbox is
	// present, and empty on a driver that never offers one. Informational: the
	// refusal itself is decided by Sandbox alone.
	SandboxUnavailable string `json:"sandboxUnavailable,omitempty"`
	// ConfirmsDelivery reports whether the driver can distinguish
	// "submitted" from "queued".
	ConfirmsDelivery bool `json:"confirmsDelivery"`
	// DeliversNextTurn (muster #749) reports whether the driver can hand a
	// session a message inside a turn something else starts, without starting
	// one. Absent means it cannot, and a send asking to wait is refused. One
	// session may still be refused, with the reason (it was started before the
	// driver could do this).
	DeliversNextTurn bool `json:"deliversNextTurn,omitempty"`
	// SupportsResume reports whether sessions survive a service restart.
	SupportsResume bool `json:"supportsResume"`

	// Sleep reports whether this runtime can stop its engine when the session is
	// idle and start it again on the next message (muster #1026, the `sleep`
	// capability of docs/adr/engine-sleep.md decision 7).
	//
	// It is a tri-state like the #379 flags below: absent means NOT DECLARED (an
	// older peer, or a machine not reached), declared false means the driver says
	// it cannot, declared true means it can. A create that names a sleep time on a
	// runtime that has not declared true is refused `sleep-unsupported`; `never`
	// and an absent value are not tested against it, because a driver that never
	// stops an idle engine keeps `never` by doing nothing.
	//
	// A driver may stop idle engines by a setting of its own without declaring
	// `sleep` (opencode's idle stop, driver.IdleStopper); such a driver declares
	// false here and still honours a `never` it is handed.
	Sleep *bool `json:"sleep,omitempty"`

	SupportsPin PinSupport `json:"supportsPin"`

	// ValidatesModel reports whether the driver checks SessionSpec.Model
	// against the runtime's own list of models at create and refuses an
	// unknown id as invalid, naming it (muster #287). It is separate from
	// SupportsPin.Model, which says the hint is passed on: false here means a
	// wrong id is accepted at create and fails only at the first turn. Like
	// every flag here it inherits `source: assumed` from an unreached peer.
	ValidatesModel bool `json:"validatesModel"`

	// RemoteControl declares whether a running session's remote control can be
	// turned on and off through the API (muster #269). Absent means the driver
	// cannot — and, like every flag in this block, an unreached peer reports it
	// under source: assumed rather than as that peer's confirmed answer.
	RemoteControl *RemoteControlSupport `json:"remoteControl,omitempty"`

	// Switch declares which settings of a RUNNING session can be switched
	// through POST …/model and POST …/effort, and the closed set of values each
	// accepts (muster #526). Absent means neither; a field inside is absent for
	// the setting this runtime cannot switch.
	Switch *SwitchSupport `json:"switch,omitempty"`

	// The next four fields are what a person-facing client — one that shows a
	// session and lets a person type into it — needs to know before it offers a
	// control (muster #379). They follow a rule the plain booleans above cannot:
	//
	//	absent        NOT DECLARED. A peer built before these fields, an
	//	              unreached peer's floor, a driver that did not say. A client
	//	              offers nothing on this and does not read it as "cannot".
	//	declared no   the driver SAID it cannot. A client does not offer the
	//	              control, and need not try.
	//	declared yes  the driver can.
	//
	// A plain bool cannot carry that: it decodes to false from a peer that never
	// sent the key, under source: observed, and "never asked" becomes "cannot" —
	// §5.7 one level down from the place Source solved it. These are therefore
	// pointers with omitempty. The booleans above keep their meaning (they
	// predate the rule); remoteControl and sandbox are absent-means-cannot for
	// the same reason.
	//
	// All four are per RUNTIME, not per session: nothing differs between the
	// sessions of one runtime on one machine, and where one session cannot take
	// part its own state and conversation already say so.

	// ReadsTurns reports whether GET …/turns reads this runtime's assistant
	// turns (muster #258, #369). false means every call is unsupported; true
	// does not promise any one session can be read (404 retryable, 409).
	//
	// It is declared, not derived from driver.TurnReader: a remote driver always
	// implements that interface as a relay, and a terminal driver implements it
	// even where no record root is configured and every call would fail.
	ReadsTurns *bool `json:"readsTurns,omitempty"`
	// ReadsRecord reports whether GET …/record reads this runtime's record
	// (muster #441). false means every call is unsupported; true does not
	// promise any one session can be read (404 retryable, 409), and does not say
	// this machine serves the route: an operator who set "refuseRecordReads"
	// answers 501 with the reason "record-off" whatever a runtime can do. The
	// flag is the runtime's, the switch is the operator's.
	//
	// Declared, not derived from driver.RecordReader, for the reason ReadsTurns
	// gives.
	ReadsRecord *bool `json:"readsRecord,omitempty"`
	// RecordFormat is the RecordPage.Format this runtime's record is read in
	// (muster #444): the highest version it emits, so a client that holds a table
	// of the formats it can render knows before it reads whether it can render
	// this one. Present exactly when ReadsRecord is true, and then it is the
	// RecordFormat the driver was built with.
	//
	// Absent means NOT DECLARED — a peer built before the field, an unreached
	// peer's floor, a runtime that cannot read a record at all (ReadsRecord says
	// which). It is a number and not a bool, so the pointer is what keeps "never
	// asked" from reading as a format 0 that nothing speaks.
	RecordFormat *int `json:"recordFormat,omitempty"`
	// ReportsConversation reports whether this driver looks for the record the
	// runtime keeps of a session's conversation (Session.Conversation, §2.9).
	// false means an absent conversation will never arrive; true means the
	// driver looks, so an absent one is "not yet", and a present one — known or
	// not — is an answer.
	ReportsConversation *bool `json:"reportsConversation,omitempty"`
	// Revives reports whether POST …/revive can bring a session a restart left
	// `unknown` ("needs re-creation") back, given the environment its create
	// carried (muster #427). false means every call is unsupported; true does not
	// promise any one session can be revived: only one listed `unknown` for that
	// reason can, and the call says so when it is not (409 `not-revivable`).
	//
	// Declared, not derived from driver.Reviver, for the reason ReadsTurns gives: a
	// remote driver always implements the interface as a relay, and a driver with no
	// state directory implements it where nothing is ever left to revive.
	Revives *bool `json:"revives,omitempty"`
	// Relaunches reports whether a paced relaunch (POST …/relaunch, muster #714)
	// can close this runtime's sessions and resume their conversations. Only a
	// declared true is acted on: absent means NOT DECLARED, and a run is refused
	// rather than close a session it may not be able to bring back.
	//
	// A runtime that cannot resume a conversation declares false, since a relaunch
	// would delete what it meant to keep.
	Relaunches *bool `json:"relaunches,omitempty"`
	// Renames reports whether POST …/rename is served on this runtime (muster
	// #872). A client reads it to decide whether to offer rename. true: the call
	// changes the session's name; whether the id moves with it is said by the
	// form of session.renamed, not here. false: every call is unsupported. Absent
	// means NOT DECLARED (§5.7) — a peer on a build that predates the field, or
	// one not reached — never "no".
	Renames *bool `json:"renames,omitempty"`
	// Respond declares which prompts POST …/respond answers.
	Respond *RespondSupport `json:"respond,omitempty"`
	// PermissionModeChange declares whether a RUNNING session's permission mode
	// can be changed, and how.
	PermissionModeChange *PermissionModeChangeSupport `json:"permissionModeChange,omitempty"`

	// DeliveryModules reports the optional external delivery modules this
	// machine's driver has enabled and how each is wired (#185; see
	// DeliveryModuleStatus). Absent means none are enabled — the built-in
	// terminal path is the only lane, which is a first-class state and not a
	// fault.
	DeliveryModules []DeliveryModuleStatus `json:"deliveryModules,omitempty"`

	// SupportsAgentSpec reports whether this runtime translates a portable agent
	// definition (SessionSpec.AgentSpec, muster #509) into its own form for one
	// session. Declared, not derived, for the reason ReadsTurns is: absent means
	// NOT DECLARED (an older peer, or one not reached), never "cannot", so a
	// client falls back to `agent` by name only on a declared false and on an
	// answer of `unsupported` with ReasonAgentSpecUnsupported, never on silence.
	// A refusal of a definition that names a plugin carries no reason, so no such
	// client drops the plugin (AgentSpec.UnsupportedRefusal).
	// A create carrying an agentSpec to a runtime that has not declared true is
	// refused `unsupported`.
	SupportsAgentSpec *bool `json:"supportsAgentSpec,omitempty"`

	// AgentSpecParts says which of the optional parts of a portable agent
	// definition this runtime translates (muster #631). Absent means NOT DECLARED (a
	// runtime or peer built before the parts), and a create that uses a part is sent
	// only to a runtime that declares that part true: an older build ignores a field
	// it does not know and would start a session without it.
	AgentSpecParts *AgentSpecParts `json:"agentSpecParts,omitempty"`

	// ServerContext reports the macOS security-session context this machine's
	// terminal-multiplexer driver runs in and the context of the multiplexer
	// server it talks to (muster #336). Absent on every other platform and on
	// every other runtime: nothing was measured, which is not a clean bill.
	ServerContext *ServerContext `json:"serverContext,omitempty"`

	// DeadlineMs is mandatory (§4.4): "a driver that can block without a
	// bound is a specification violation, not a slow driver." Measured
	// directly against a stopped peer, an undeadlined call was still
	// blocked with no result after seven seconds. Zero or negative fails
	// Validate.
	DeadlineMs int64 `json:"deadlineMs"`

	// Source is where this declaration came from (§4.3). Callers that act
	// on a capability must consult it: "assumed" means the values below are
	// a floor nobody confirmed, not an answer.
	Source CapabilitySource `json:"source"`

	// ObservedAt is when the declaration was obtained, or nil if it never
	// was. Freshness is deliberately left to the caller to judge rather
	// than collapsed into a boolean here — the same reasoning as §11, which
	// reports clocks and lets callers compute skew instead of pretending to
	// have decided for them.
	ObservedAt *Timestamp `json:"observedAt,omitempty"`
}

// ErrNoDeadline is returned by Validate when DeadlineMs is not a positive
// number — §4.4's rule made mechanically checkable rather than only stated
// in prose.
var ErrNoDeadline = errors.New("fleet: DriverCapabilities.DeadlineMs must be > 0 (§4.4: every driver declares a deadline)")

// Assumed marks a declaration as an unconfirmed floor. A driver reporting
// values nobody gave it uses this, so a caller can tell the difference between
// a minimal peer and an unreached one.
func (c DriverCapabilities) Assumed() DriverCapabilities {
	c.Source = CapabilitiesAssumed
	c.ObservedAt = nil
	return c
}

// Observed marks a declaration as reported by the driver it describes.
func (c DriverCapabilities) Observed(at Timestamp) DriverCapabilities {
	c.Source = CapabilitiesObserved
	c.ObservedAt = &at
	return c
}

// Validate enforces §4.4. Intended to run once, at driver registration
// (see internal/service.Service.RegisterLocalDriver /
// RegisterPeerDriver), so an undeadlined driver is rejected before it ever
// serves a request rather than discovered by a caller blocking forever.
func (c DriverCapabilities) Validate() error {
	if c.DeadlineMs <= 0 {
		return ErrNoDeadline
	}
	return nil
}

// ServerContext is what a macOS host's multiplexer driver knows about the
// security-session context its sessions run in (muster #336).
//
// Every process in a multiplexer server inherits the security session of
// whoever started the server. A server started from the desktop (Aqua)
// context hands that context to every agent session in it, and an agent
// runtime that stores its login in the login Keychain then loses it the day
// the same sessions are reached from the Background context. The context is
// invisible from outside, so it is reported here.
type ServerContext struct {
	// Service is the context of this service process (`launchctl
	// managername`): "Background" for a service loaded into the user's
	// Background domain, "Aqua" for one started from a desktop login, or
	// "unknown" when it could not be read.
	Service string `json:"service"`
	// Server is the running multiplexer server's own context. Absent when no
	// server is running (the next create starts one, in Service's context) or
	// when it could not be asked.
	Server *ServerProcessContext `json:"server,omitempty"`
	// Warning is set when a desktop (or unreadable) context is in play. A
	// server already running in a desktop context is a warning even when this
	// service is fine: the service attaches to an existing server and cannot
	// change its context.
	Warning string `json:"warning,omitempty"`
}

// ServerProcessContext is one multiplexer server's pid and security-session
// context.
type ServerProcessContext struct {
	PID int `json:"pid,omitempty"`
	// Context is "Background", "Aqua", another launchd session name, or
	// "unknown" when the server did not say.
	Context string `json:"context"`
}

// AgentSpecParts is which optional parts of a portable agent definition a runtime
// translates (muster #631). Each is a separate answer: a runtime may carry
// commands and tool server names and load no plugin.
type AgentSpecParts struct {
	Commands   bool `json:"commands"`
	McpServers bool `json:"mcpServers"`
	Plugins    bool `json:"plugins"`
}

// Missing names the parts a definition uses that p does not declare, as they are
// written in the request (`agentSpec.commands`). A nil p declares none of them.
func (p *AgentSpecParts) Missing(a AgentSpec) []string {
	var declared AgentSpecParts
	if p != nil {
		declared = *p
	}
	var missing []string
	if len(a.Commands) > 0 && !declared.Commands {
		missing = append(missing, "agentSpec.commands")
	}
	if len(a.McpServers) > 0 && !declared.McpServers {
		missing = append(missing, "agentSpec.mcpServers")
	}
	if len(a.Plugins) > 0 && !declared.Plugins {
		missing = append(missing, "agentSpec.plugins")
	}
	return missing
}
