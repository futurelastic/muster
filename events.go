package fleet

// EventKind is the closed set of SSE event names (api-http.md §4).
type EventKind string

const (
	EventSessionCreated EventKind = "session.created"
	EventSessionState   EventKind = "session.state"
	EventSessionClosed  EventKind = "session.closed"
	// EventSessionRenamed carries a rename. Where the session's id is fixed only
	// its name changed (SessionRenamed). Otherwise the ID has CHANGED, and a subscriber
	// filtering by id must re-key on this or it silently stops matching a
	// session that is still very much alive — which is why a rename cannot be
	// a quiet mutation. Without the event, a rename is indistinguishable from
	// a disappearance, and that is the one thing it must not be mistaken for.
	//
	// One rename produces more than one of these (muster #103): an
	// accept-time event, always, and a later follow-up once this service has
	// something to say about whether it held — see SessionRenamed.Corroboration.
	EventSessionRenamed EventKind = "session.renamed"
	// EventSessionLabels carries a session's labels after they changed
	// (muster #153) — at create when it carried any, and after every
	// POST …/labels. The payload is the WHOLE map, not the patch, so a
	// subscriber that missed an earlier one still converges.
	//
	// It is also the guarantee for a create: a driver's own session.created
	// can be observed before the service has stored the create's labels, so
	// that event may carry `{}` for a session this one then labels.
	EventSessionLabels EventKind = "session.labels"
	// EventSessionRecord says a session's record grew (muster #444). It carries
	// the session and a cursor and NEVER content: a client that holds the record
	// route's cursor (#441) pulls from its own last cursor to read what is new.
	//
	// It is a hint, like the multiplexer driver's notifications are to its own
	// reads: it says "look", never what to see. A burst of appends inside one
	// window is one event, so two events for one session are never closer than
	// that driver's window, and a client must not rely on a number.
	EventSessionRecord EventKind = "session.record"
	// EventSessionLimited says the operator-set bound on how often messages
	// from other sessions may start this session's turns has been reached
	// (muster #750). It is sent once when an occurrence opens: a message the
	// bound stopped is kept for the session's next turn, and the event says
	// which occurrence that was and how many messages are waiting.
	//
	// It is deliberately not sent for every kept message. ReachedAt and LastAt
	// in the payload let a subscriber see that more arrived without a second
	// event, and the state field carries the same occurrence on every read.
	EventSessionLimited EventKind = "session.limited"
	EventSourceStatus   EventKind = "source.status"
	// EventMachineQuota reports that one CREDENTIAL on this machine started or
	// stopped refusing work (muster #490) — a fact about the credential, not
	// about any one session, and the only event here whose subject is not a
	// session. A machine can run sessions on several credentials, so a machine
	// with a blocked credential is not a machine that can do no work.
	//
	// It exists because of how a supervisor learned this without it. When an
	// account hit its weekly limit, 48 autopilot sessions each discovered it
	// separately, by being told to work and stalling; the supervisor recorded
	// 48 stall reasons and never formed the single conclusion that explained
	// all of them. Every one of those discoveries was a session that had
	// already been dispatched — the cost is paid before the fact is learned.
	//
	// One event, at the transition, lets a supervisor stop dispatching
	// instead of finding out N times that it should have. It is the earliest
	// honest signal available: the runtime gives no advance warning, so the
	// first refusal IS the notice (see the package findings on what was
	// searched for and not found).
	EventMachineQuota EventKind = "machine.quota"
	// EventMachineAccount reports that this machine's local credential
	// material changed — a fact about the MACHINE, not about any one
	// session, and (with EventMachineQuota) the second event here whose
	// subject is not a session (#12).
	//
	// Same subject and the same justification as EventMachineQuota: an
	// account-level fact, discovered by a session stalling or not at all,
	// outlives the moment it was learned. This one has a cheaper signal
	// than quota does — the credential store's own modification time dates
	// the change exactly, before anything has to fail for it to be
	// noticed — so it does not need a session to be dispatched first in
	// order to be learned.
	//
	// It reports WHICH generation is now locally in force. It does not
	// report, and must never be read as reporting, that any session's
	// binding to it still works: three independent local sources agreed
	// the fleet was healthy through exactly this kind of transition and
	// all three were wrong, because all three ultimately quote the
	// process's own announcement about itself. See MachineAccountPayload.
	EventMachineAccount EventKind = "machine.account"
	EventControlResync  EventKind = "control.resync"

	// EventDeliveryDeferred says the service accepted a send it cannot deliver
	// yet and is holding it (muster #588): one event per hold, on the session's
	// stream. EventDeliveryReleased says a hold's text reached the session (the
	// payload's outcome is the receipt it got: queued, submitted, delivered, or
	// whatever else the driver answered). EventDeliveryEnded says a hold ended
	// WITHOUT being delivered: the session ended, the hold expired, or it was
	// cancelled. Neither carries the text.
	EventDeliveryDeferred EventKind = "delivery.deferred"
	EventDeliveryReleased EventKind = "delivery.released"
	EventDeliveryEnded    EventKind = "delivery.ended"

	// EventSessionResumed says a usage-limit resume sent to a session (muster
	// #623). One per send that wrote or may have written.
	EventSessionResumed EventKind = "session.resumed"
)

// ResyncReason is control.resync's payload discriminant (api-http.md §4,
// session-abstraction.md §7.3).
type ResyncReason string

const (
	ResyncEpochChanged  ResyncReason = "epoch_changed"
	ResyncCursorExpired ResyncReason = "cursor_expired"
	// ResyncFeedGap means the sequence is intact and continuous, and the
	// OBSERVER of it was not: this service's subscription to a driver stopped
	// and was re-established, so changes during the interval were never
	// stamped into the sequence at all.
	//
	// It is a third reason rather than a reuse of ResyncCursorExpired because
	// the two are opposite statements about where the fault lies. A cursor
	// expires when the caller has fallen behind what is retained; a feed gap
	// is this service admitting it stopped watching. Telling a caller its
	// cursor is too old, when the cursor is perfectly current and the hole is
	// ours, sends it looking for a slowness problem it does not have.
	//
	// The action is the same as for the other two — refetch and resubscribe —
	// which is why it can be added without changing what a client DOES on
	// control.resync, only what it can say about why.
	ResyncFeedGap ResyncReason = "feed_gap"
)

// SessionStatePayload is session.state's and session.closed's payload shape
// (api-http.md §4: "ref + SessionState", "ref + final state").
type SessionStatePayload struct {
	Ref   SessionRef   `json:"ref"`
	State SessionState `json:"state"`

	// FinalUsage is what the session had spent when it ended (muster #485):
	// the same figures ClosedSession.Usage keeps, delivered on the feed so a
	// consumer summing spend off the stream does not wait for a listing. Set
	// only on session.closed, and only when the driver read a figure; absent
	// is "not known", never zero. A separate key from State.Usage on purpose:
	// that block is a live sample, and this one is the last word.
	FinalUsage *ClosedUsage `json:"finalUsage,omitempty"`

	// Agent and Pins are the session's APPLIED agent and its pin outcomes at
	// the moment a session.state was sent because the agent was first observed
	// or changed (muster #573). The agent is read from the runtime's own
	// process some moments after the session appears, and nothing in `state`
	// moves when it is — without these a client that listed once and follows
	// the feed would not learn it until the next unrelated state change.
	//
	// Present means "this is the session's agent now" and absent means "not
	// stated by this frame", never "none": a frame sent for a state change
	// leaves them out. Same values and meaning as Session.agent and
	// Session.pins; the agent is still only ever the observed one.
	Agent AgentId     `json:"agent,omitempty"`
	Pins  *PinOutcome `json:"pins,omitempty"`

	// Reason and Principal say WHY a session.closed was sent, when this service
	// ended the session itself (muster #694): Reason is `done` or `idle-lease`
	// and Principal is `muster`. Both are absent on every other frame, and on a
	// close somebody else asked for — the API's close names its caller in the
	// audit line, not here — so a client reads absence as "not closed by the
	// service's own closer", never as a claim about who closed it.
	Reason    string `json:"reason,omitempty"`
	Principal string `json:"principal,omitempty"`

	// LastState, FoundAtStart and ClosedFor are the three fields of the same
	// name on ClosedSession (muster #993), set only on session.closed and only
	// by the machine that owns the session. Each is absent when not known.
	// ClosedFor.Reason is the caller's reason and is not the Reason above.
	LastState    *LastState `json:"lastState,omitempty"`
	FoundAtStart *bool      `json:"foundAtStart,omitempty"`
	ClosedFor    *ClosedFor `json:"closedFor,omitempty"`
}

// SessionLimitedPayload is session.limited's payload (muster #750): the
// session whose turn the bound is keeping messages from, and the occurrence
// as it stood when the event was sent.
type SessionLimitedPayload struct {
	Ref          SessionRef        `json:"ref"`
	MessageLimit MessageLimitState `json:"messageLimit"`
}

// SessionLabelsPayload is session.labels' payload (muster #153): the
// session, when it started (so a subscriber can tell a recycled id apart,
// §5.4), and its complete label map after the change.
type SessionLabelsPayload struct {
	Ref       SessionRef        `json:"ref"`
	StartedAt *Timestamp        `json:"startedAt,omitempty"`
	Labels    map[string]string `json:"labels"`
}

// SessionRecordPayload is session.record's payload (muster #444): the session,
// when it started, and where its record has reached.
//
// These are the only keys, and a test holds it so: the event exists so a client
// can learn that a record grew WITHOUT the record travelling on the feed, which
// is readable under the `read` grant while the record itself is readable only
// under `record` (docs/adr/441-…). A field added here is a field of content
// risk, and needs its own ruling.
//
// Cursor is the cursor GET …/record would return as `next` at that moment: pass
// it as `since` and the route answers what is recorded AFTER this event, which
// is empty until the next append. To read what the event announced, a client
// reads from the cursor of ITS last read, not from this one. The cursor is
// opaque, exactly as RecordPage.Next is, and is not comparable with one.
type SessionRecordPayload struct {
	Ref SessionRef `json:"ref"`
	// StartedAt is when the session started, so a subscriber can tell a recycled
	// id apart (§5.4), as session.labels carries it. Absent when the driver does
	// not know it.
	StartedAt *Timestamp `json:"startedAt,omitempty"`
	Cursor    string     `json:"cursor"`
}

// MachineQuotaPayload is machine.quota's payload.
//
// One event reports ONE credential (muster #490): a machine can run sessions on
// several, and a limit on one says nothing about the others. Credential names
// it, Blocked says whether it is refusing work now, and Quota is its block
// while it is. The credential that clears is announced by its own event, so a
// machine with two blocked credentials whose first recovers carries
// {credential: first, blocked: false} and stays blocked on the second.
//
// Quotas is every credential on the machine that is blocked once this change
// has been applied, whichever one the event is about, so a subscriber that
// missed an event, or joined between two, is never wrong for longer than one
// event: it need not accumulate state to know what is blocked. It is always
// present, and empty when nothing is.
//
// Blocked is explicit rather than implied by Quota being nil, so a recovery
// event is a positive statement ("this credential works again") and not an
// absence a subscriber has to interpret — §5.7's rule applied to the event
// plane.
type MachineQuotaPayload struct {
	Machine    MachineId    `json:"machine"`
	Credential string       `json:"credential"`
	Blocked    bool         `json:"blocked"`
	Quota      *QuotaBlock  `json:"quota,omitempty"`
	Quotas     []QuotaBlock `json:"quotas"`
}

// ControlResyncPayload is control.resync's payload.
type ControlResyncPayload struct {
	Reason ResyncReason `json:"reason"`
}

// MachineAccountPayload is machine.account's payload (#12).
//
// It fires only where the generation is read from a sign-in file. Where the
// runtime keeps no sign-in file, the store is a state file it also writes in
// ordinary use; its time still travels as CredentialGeneration, but a move
// there alone raises neither machine.account nor session.state (muster #1017).
//
// Generation is the credential store's new modification time — an identity
// marker, not a willingness or health claim. It names WHICH generation is
// now locally in force for the machine's own sign-in. A session on an account
// folder signs in from that folder and reports the folder's generation
// (muster #833), so this value says nothing about it: "did this session start
// under the sign-in now in force" is asked of the session's own
// SessionState.CredentialGeneration against its Session.StartedAt — and never
// means "is this session's binding to it still good". The measured failure this event
// exists to avoid is the same shape as machine.quota's: a supervisor
// learning an account-level fact one stalled session at a time instead of
// once, at the transition.
type MachineAccountPayload struct {
	Machine    MachineId `json:"machine"`
	Generation Timestamp `json:"generation"`
}

// Event is one entry on the stream subscribe() opens (§3, §7.3). Every
// event carries a monotonic Cursor and the Epoch of the service instance
// that assigned it (§7.3) — a subscriber reconnecting with a stale Cursor
// or a changed Epoch gets EventControlResync instead of a silent gap.
//
// Payload's Go type varies by Kind:
//   - EventSessionCreated -> Session
//   - EventSessionState, EventSessionClosed -> SessionStatePayload
//   - EventSessionLabels -> SessionLabelsPayload
//   - EventSessionRecord -> SessionRecordPayload
//   - EventSessionLimited -> SessionLimitedPayload
//   - EventSourceStatus -> SourceStatus
//   - EventMachineQuota -> MachineQuotaPayload
//   - EventMachineAccount -> MachineAccountPayload
//   - EventControlResync -> ControlResyncPayload
//   - EventSessionResumed -> SessionResumedPayload
//   - EventDeliveryDeferred, EventDeliveryReleased, EventDeliveryEnded ->
//     DeliveryHoldPayload
//
// The spec does not pin down the exact SSE line framing — whether Kind
// travels as the SSE "event:" field, a JSON "kind" property inside "data:",
// or both (see the package doc's findings list). This type is the
// Go-native shape a driver or the service works with in memory;
// internal/service would own translating it to and from the wire if this
// skeleton implemented streaming, which it does not (see NewMux's
// /v1/events handler).
type Event struct {
	Cursor  int64     `json:"cursor"`
	Epoch   string    `json:"epoch"`
	Machine MachineId `json:"machine"`
	Kind    EventKind `json:"kind"`
	Payload any       `json:"payload"`

	// Origin carries the sequence coordinates the ORIGINATING service gave
	// this event, when it reached the caller through a proxy. Nil for
	// events a service produced itself.
	//
	// Cursor and Epoch above always belong to the service the caller is
	// talking to, so "resume from cursor N" is never ambiguous about whose
	// N. Origin preserves what the peer said about its own sequence, so a
	// caller that later talks to that peer directly can resume there
	// instead of refetching.
	//
	// This is the same split §13.2 uses for source status and F20 for error
	// kinds: adopt what the peer said about itself, add only what the
	// relaying service is uniquely positioned to know — here, the ordering
	// of this event against everything else the caller is receiving.
	//
	// The originating machine is Event.Machine and is not repeated here.
	Origin *EventOrigin `json:"origin,omitempty"`
}

// EventOrigin is a relayed event's coordinates in its originating service's
// own sequence (§7.3, §13).
type EventOrigin struct {
	Cursor int64  `json:"cursor"`
	Epoch  string `json:"epoch"`
}
