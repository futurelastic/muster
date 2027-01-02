// Package service is the machine-local muster instance:
// session-abstraction.md §13's "one service per machine, proxying to
// peers." Service owns local drivers (one per runtime, §4.1) and peer
// drivers (one per configured remote machine, §4.2), and NewMux wires the
// HTTP surface of docs/spec/api-http.md over it.
//
// The package drives no runtime itself: it routes each call to a driver
// (internal/driver.Driver) and owns the deadline, idempotency, auth and
// error mapping around it, along with what the service keeps of its own, such
// as held sends and the input audit. cmd/muster registers the drivers: by
// default the terminal driver (FLEET_RUNTIME, which can also choose the stub or
// none, the default on Windows), the subprocess driver beside it when
// FLEET_RUNTIME_OPENCODE is 1, and one remote driver per configured peer.
package service

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/createpolicy"
	"github.com/futurelastic/muster/internal/delivery"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/humanproof"
	"github.com/futurelastic/muster/internal/peerkey"
	"github.com/futurelastic/muster/internal/sessioncred"
	"github.com/futurelastic/muster/internal/state"
	"github.com/futurelastic/muster/internal/telemetry"
)

// eventSequence is what §7.3 needs to survive a restart.
//
// Persisting the epoch is only honest if the cursor continues with it. An
// epoch says "this is the same sequence"; a service that kept its epoch while
// restarting its cursor at zero would hand subscribers numbers it had already
// used, which is worse than announcing a new instance.
//
// The retained event WINDOW is deliberately not persisted. A subscriber
// resuming from an old cursor therefore gets resync_required — correct, and
// announced as cursor_expired rather than epoch_changed, which is the truthful
// reason: the sequence continued, this service simply cannot replay that far
// back. Persisting the window would buy transparent restarts at the cost of
// durably storing every event, which is a much larger mechanism than the
// problem justifies. The one question a lost window leaves a consumer unable
// to answer — which sessions ended, and when — has its own small record
// instead (history.go, muster #179).
//
// Cursor is a CEILING, not the last cursor handed out: no cursor this instance
// stamped exceeds it, and a restart continues from it (#415, cursorReserveBlock).
// The field keeps its name so a file written by an older build reads as a
// ceiling that happens to be exact.
//
// A restart restores the cursor with an EMPTY window, so the restored number is
// also the oldest cursor a subscriber can resume from: one holding anything below
// it gets cursor_expired, one holding exactly it is resumed (#418). Close writes
// the exact cursor on a graceful stop, so a subscriber that was caught up then
// keeps resuming; after a crash the number is the ceiling, above the last event
// handed out, and every subscriber that held a cursor from before it resyncs.
type eventSequence struct {
	Epoch  string `json:"epoch"`
	Cursor int64  `json:"cursor"`
}

// Scope selects how far a plural query reaches (api-http.md §3.2).
type Scope string

const (
	// ScopeLocal restricts a query to this machine's own drivers only, and
	// must never recurse into peers (§13.1). This is what a peer receiving
	// a proxied call answers with — "a proxied request asks for the
	// peer's LOCAL view only."
	ScopeLocal Scope = "local"
	// ScopeFleet fans out to every configured peer, one hop deep, and
	// merges their answers (§13). The default for external clients
	// (api-http.md §3.2).
	ScopeFleet Scope = "fleet"
)

// Service is one machine's muster instance. A peer driver is, from
// this package's point of view, just another driver.Driver — the whole
// point of §4.2 is that federation needs no separate interface, only a
// second kind of registration.
type Service struct {
	self      fleet.MachineId
	epoch     string
	startedAt time.Time
	// build is read once at construction: it describes the binary, which
	// cannot change while the binary runs.
	build fleet.Build

	// peerCredential is what this service's OWN long-lived reads from peers
	// carry — specifically the event subscriptions the hub multiplexes. It
	// reaches a peer only where this machine holds no credential of its own
	// there (one shared token); otherwise the driver presents that one, as it
	// does for a relayed call (ADR 860).
	//
	// This is deliberately not the confused deputy D1 removed, and the
	// difference is worth being precise about. With one shared token a unary
	// proxied call has exactly one caller, so it forwards that caller's
	// credential, and a proxy holding its own could silently substitute it. A
	// multiplexed subscription has MANY callers at once and outlives any of
	// them: there is no single original caller whose authority it could
	// carry, so pretending otherwise would mean picking one subscriber's
	// credential and serving everyone else under it — which is worse than
	// acting openly as the service.
	//
	// So the service subscribes as itself. §6 permits reads broadly and
	// gates mutations, and a subscription is a read; nothing mutating ever
	// uses this. The residual widening is real and recorded as §14 D9: with
	// one shared token, "as itself" and "as any caller" are the same
	// authority, and only per-peer identity can separate them.
	peerCredential string

	state *state.Store

	// labels is where caller-supplied session labels live (muster
	// #153) — see labels.go for why the service stores them, not a driver.
	labels *labelStore

	// sessionCreds is where the credentials sessions act as themselves with
	// live (muster #637) — see sessioncred.go. Nil when the operator has not
	// turned the feature on, in which case no bearer carries the session
	// prefix and every request authenticates exactly as it did before.
	sessionCreds *sessioncred.Store

	// history keeps one record per ended local session for a bounded time
	// (muster #179) — see history.go.
	history *historyStore

	// inputAudit keeps one record per /input call for a bounded time (muster
	// #330) — see inputaudit.go.
	inputAudit *inputAuditStore
	// speakers is who typed each session's current turn (muster #605).
	speakers *speakerStore

	// holds keeps the sends a session could not take yet, and the loop that
	// delivers them (muster #588) — see holds.go.
	holds *holdStore
	// waiting is the queue of messages waiting for a session's next turn
	// (muster #749); waitMu serialises the pass over it with a cancel and a
	// close, so a message taken back is never staged again.
	waiting *holdStore
	waitMu  sync.Mutex
	// waitClosing counts, under waitMu, the closes now taking a session's
	// waiting messages back.
	waitClosing map[string]int
	// turnLimit bounds how often messages from other sessions may start this
	// session's turns (muster #750), and remembers an open occurrence of the
	// bound being reached — see turnlimit.go.
	turnLimit *turnLimitStore
	// relaunch holds the paced relaunch runs and the sessions they hold (muster #714).
	relaunch *relaunchRunner
	// requests keeps what a session's sends asked to have answered, and the
	// numbers the receiving sessions answer by (muster #638) — see requests.go.
	requests *requestStore
	// stops keeps the watches on inbound requests whose sender is owed a notice
	// when the receiving session stops without replying (muster #718) — see
	// stops.go.
	stops *stopStore
	// sent keeps what each session of this machine sent with its own credential,
	// and how that ended (muster #739) — see sent.go.
	sent *sentStore
	// strands finishes this service's own stranded deliveries (muster #589) — see strands.go.
	strands *strandStore
	// quotaResume sends the sessions a usage limit cut off back to work (muster
	// #623) — see quotaresume.go.
	quotaResume *quotaResumer
	// accountChanged continues past the account-changed dialog where the
	// machine is set to (muster #735) — see accountchanged.go.
	accountChanged accountChangedWatch
	// closer closes a session that is done or past its idle lease (muster #694)
	// — see closer.go.
	closer *closerState

	// humanProof verifies the Fleet-Human-Proof header on /input (muster #565).
	// Nil means no key list is trusted here, so no proof verifies.
	humanProof *humanproof.Verifier

	// humanRelayProofOnly retires every client-vouched path to human relay when
	// set (muster #566): only a valid signed proof makes an input a person's own
	// turn. Guarded by mu, set once at start.
	humanRelayProofOnly bool

	// people is the host's people file (muster #604): how many people hold
	// sessions on this machine and what each proof person id is called. Nil
	// means one person, which reads exactly as it did before the field existed.
	// Guarded by mu, set once at start.
	people *humanproof.People

	// lists keeps the last listing it built for each distinct question, so a read
	// with no change since can be answered without enumerating (muster #464) —
	// see listsnapshot.go for what "no change" is allowed to mean.
	lists *listSnapshots

	// metrics is where every route and loop records how long it took (#555).
	metrics *telemetry.Registry

	// peerKeys is the rotation overlay for principals that sign (muster #350),
	// and sigReplay the nonces of the signatures already accepted.
	peerKeys  *peerKeyStore
	sigReplay *peerkey.ReplayCache

	// sweepMu guards the background re-listing a local session.closed event
	// asks for (requestSweep).
	sweepMu    sync.Mutex
	sweeping   bool
	sweepAgain bool

	// keeperMu guards keeperCancel, which stops the state keeper (muster #993).
	keeperMu     sync.Mutex
	keeperCancel context.CancelFunc

	// reconcilingSince is the unix-nano time SetReconciling(true) was called, and
	// zero when no startup reconcile is pending (startup.go, muster #508).
	reconcilingSince atomic.Int64

	// events is the service-wide event plane: §7.3's cursor and epoch live
	// here because they are per service instance, not per driver.
	events *hub
	// quotaFeed is held while a machine.quota event is completed and published
	// (publishQuota).
	quotaFeed sync.Mutex

	// principalTable is the live principal table the mux was built over, if any
	// (muster #347); long-lived handlers bind their streams to it.
	principalTable atomic.Pointer[PrincipalTable]

	mu    sync.RWMutex
	local map[fleet.RuntimeId]driver.Driver
	peers map[fleet.MachineId]driver.Driver

	// unavailable holds the runtimes the operator enabled that have no working
	// driver right now (muster #297; runtimes.go). Guarded by mu and always
	// disjoint from local: RegisterLocalDriver moves a runtime out of here in
	// the same critical section that puts its driver in, so a reader sees the
	// runtime exactly once — never zero rows, never two.
	unavailable map[fleet.RuntimeId]unavailableRuntime

	// defaultRuntime is the machine-local tiebreak resolveSessionDriver
	// falls back to once existence-first resolution has genuinely nothing
	// to route a bare id to (muster issue #60, ⚖ ruling). Empty means
	// exactly what cmd/muster/config.go's own doc comment says an
	// absent setting always means in that file: "the older behaviour" —
	// bare-id addressing among more than one local runtime is refused
	// (ErrAmbiguousSession) rather than guessed.
	//
	// Set only through SetDefaultRuntime, which refuses a value naming a
	// runtime not already registered — guardrail 1 of #60: a typo here
	// must fail once, at startup, rather than turn into a fleet-wide
	// not_found on every bare-id call that looks exactly like sessions
	// having disappeared.
	defaultRuntime fleet.RuntimeId

	// maxInputBytes is the effective limit this machine enforces on
	// `prompt` (create) and `text` (input) — muster #130. Initialized
	// to defaultMaxInputBytes (http.go) in newService and therefore never
	// zero: an "unconfigured" instance still has an effective limit, it is
	// simply the shipped default, exactly the behaviour #130 requires an
	// unconfigured deployment to keep. Changed only through
	// SetMaxInputBytes, meant to be called at most once, at startup, the
	// same one-shot-config rule defaultRuntime above follows.
	maxInputBytes int

	// createPolicy is the operator's policy over what a create may be given
	// (muster #509), set once at startup by SetCreatePolicy (agentspec.go).
	createPolicy createpolicy.Policy

	// sleepPolicy is the operator's machine-wide sleep bounds (muster #1026),
	// set once at startup by SetSleepPolicy (sleeppolicy.go). The zero value is
	// the shipped behaviour: no default, no shortest, no longest.
	sleepPolicy createpolicy.SleepPolicy

	// deliveryModuleRoutes is the set of names a caller may write as a send's
	// `route` to force an external delivery module (#185): exactly the modules
	// this machine's operator enabled, whether or not their executables are
	// present right now. A name is a route because the caller means THAT
	// module, and an unknown name is refused as the request's own shape rather
	// than discovered per session. Nil/empty means none are enabled — the
	// route vocabulary is then exactly what it was before #185. Set once at
	// startup by SetDeliveryModuleRoutes, the same one-shot-config rule
	// defaultRuntime and maxInputBytes follow.
	deliveryModuleRoutes []string

	// deliveryModules is what GET /v1/health reports about the external
	// delivery modules (#414): which were enabled and which of those were
	// found at startup. Nil means the operator enabled none, and the health
	// body then has no `modules` key at all — byte-for-byte what it was before
	// the key existed. Set once at startup by SetDeliveryModulesStatus.
	deliveryModules *DeliveryModulesStatus

	// selfGrants evaluates this machine's own authorization model for a
	// credential — installed by NewMux, which is where the model lives. Nil
	// for a Service used without a mux, whose self standing then reads
	// assumed rather than inventing an answer (muster #154).
	selfGrants func(token string) []string

	// refuseRecord is the operator's record switch (Config.RefuseRecord), handed
	// over by NewMux like selfGrants. While it is on this machine publishes no
	// session.record event of its own: a client told to pull a route that answers
	// 501 record-off is misled, not informed (muster #444). A Service used
	// without a mux never refuses.
	refuseRecord atomic.Bool

	// verifyMu single-flights GET /v1/machines?verify=1: a caller holding
	// only read must not be able to multiply probes to every peer.
	verifyMu sync.Mutex
}

// setSelfGrantResolver installs how this service answers "what does my own
// table grant this credential". See Service.selfGrants.
func (s *Service) setSelfGrantResolver(f func(token string) []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.selfGrants = f
}

// selfStanding is the self item's PeerStanding (muster #154): this
// machine trivially lists itself, and grantsToMe is what its own table grants
// the credential it presents to peers — so the same fact is comparable when
// read from either machine.
func (s *Service) selfStanding() fleet.PeerStanding {
	s.mu.RLock()
	resolve, tok := s.selfGrants, s.peerCredential
	s.mu.RUnlock()
	yes := true
	if resolve == nil {
		st := fleet.AssumedPeerStanding()
		st.ListsMeBack = &yes
		return st
	}
	now := time.Now()
	return fleet.PeerStanding{ListsMeBack: &yes, GrantsToMe: resolve(tok), Source: fleet.CapabilitiesObserved, ObservedAt: &now}
}

// RefreshPeers re-probes every peer that can be probed, concurrently, each
// bounded by its effective deadline — GET /v1/machines?verify=1, for an
// operator who has just edited a configuration and will not wait for the
// cached cycle (muster #154). Concurrent callers are serialized.
func (s *Service) RefreshPeers(ctx context.Context, callerDeadline time.Duration) {
	s.verifyMu.Lock()
	defer s.verifyMu.Unlock()
	req := s.peerRequest()
	var wg sync.WaitGroup
	for _, d := range s.peerDrivers() {
		refresher, ok := d.(driver.CapabilityRefresher)
		if !ok {
			continue
		}
		deadline := effectiveDeadline(d.Capabilities().DeadlineMs, callerDeadline)
		wg.Add(1)
		go func() {
			defer wg.Done()
			callCtx, cancel := context.WithTimeout(ctx, deadline)
			defer cancel()
			_ = refresher.RefreshCapabilities(callCtx, req)
		}()
	}
	wg.Wait()
}

// New constructs a Service without durable state. See NewWithState.
func New(self fleet.MachineId) *Service {
	svc, _ := NewWithState(self, nil)
	return svc
}

// NewWithState constructs a Service that remembers across restarts (§7.3,
// §10, §12). A nil store means in-memory only, which is a legitimate
// configuration and not a degraded one.
//
// self is this machine's own identity, used to stamp SourceStatus entries this
// service produces directly — as opposed to adopting a peer's own self-report
// (§13.2).
func NewWithState(self fleet.MachineId, st *state.Store) (*Service, error) {
	svc := newService(self)
	svc.state = st
	if st == nil {
		return svc, nil
	}
	if err := svc.labels.load(st); err != nil {
		return nil, err
	}
	// muster #605: before the holds, whose interrupted releases are finished
	// below; what was saved of a name was saved before the write.
	if err := svc.speakers.load(st); err != nil {
		return nil, err
	}
	if err := svc.history.load(st); err != nil {
		return nil, err
	}
	if err := svc.inputAudit.load(st); err != nil {
		return nil, err
	}
	if err := svc.peerKeys.load(st); err != nil {
		return nil, err
	}
	// Before the holds: ending an interrupted one reads and writes a request.
	if err := svc.requests.load(st); err != nil {
		return nil, err
	}
	// muster #718: the requests whose senders are told of a stop. Their loop
	// waits for StartStops.
	if err := svc.stops.load(st); err != nil {
		return nil, err
	}
	// muster #739: before the holds too, as ending an interrupted one settles
	// its entry. The loop stays held back while they are loaded: a report they
	// queue must not start it before the drivers are registered.
	if err := svc.sent.load(st); err != nil {
		return nil, err
	}
	svc.stops.restored = true
	interrupted, err := svc.holds.load(st)
	if err != nil {
		return nil, err
	}
	// A hold whose release was in flight when the last process stopped may have
	// written its text; it is told so and never sent again (muster #588).
	for _, h := range interrupted {
		svc.finishHold(h, fleet.HoldReleased, fleet.OutcomeUnknown,
			"the service stopped while this text was being delivered; it may have reached the session and is not sent again")
	}
	// muster #749: the messages waiting for a next turn. A driver is given
	// them again once it is registered; it knows the ones it already has.
	if _, err := svc.waiting.load(st); err != nil {
		return nil, err
	}
	// muster #739: a send that was under way when the last process stopped is
	// held if a queue has it, and unconfirmed otherwise.
	svc.adoptSentHolds()
	svc.stops.restored = svc.stops.workLocked()
	// muster #750: the messages counted against each session's hour, and any
	// occurrence of the bound that was open when the last process stopped. An
	// open occurrence is loaded open, so a restart does not announce it again.
	if err := svc.turnLimit.load(st); err != nil {
		return nil, err
	}
	// The rest wait for StartHolds.
	svc.holds.restored = len(svc.holds.recs) > 0 || len(svc.waiting.recs) > 0
	// muster #714: a run left by the last process. Its marks are in force from
	// here; the loop starts when ResumeRelaunches is called, after the drivers
	// are registered and reconciled.
	if err := svc.relaunch.load(st); err != nil {
		return nil, err
	}
	// muster #623: a resume left by the last process; its loop starts with
	// ResumeQuota, after the drivers are registered and reconciled.
	if err := svc.quotaResume.load(st); err != nil {
		return nil, err
	}

	var seq eventSequence
	found, err := st.Load("events", &seq)
	if err != nil {
		return nil, err
	}
	if found && seq.Epoch != "" {
		svc.epoch = seq.Epoch
		svc.events.epoch = seq.Epoch
		svc.events.cursor = seq.Cursor
		// What the file holds is a ceiling (see cursorReserveBlock), so this
		// run starts at it and the first event past it raises it.
		svc.events.reserved = seq.Cursor
		// The sequence continues, so nothing tells a resumed subscriber that the
		// drivers went unwatched while this service was stopped; the first
		// subscription of each machine says so (#454, takeRestoreGap).
		svc.events.restoredFeed = true
		svc.events.reserve = func(c int64) error {
			return st.Save("events", eventSequence{Epoch: seq.Epoch, Cursor: c})
		}
		return svc, nil
	}
	epoch := svc.epoch
	svc.events.reserve = func(c int64) error {
		return st.Save("events", eventSequence{Epoch: epoch, Cursor: c})
	}
	return svc, st.Save("events", eventSequence{Epoch: epoch})
}

func newService(self fleet.MachineId) *Service {
	now := time.Now()
	svc := &Service{
		self: self,
		// epoch identifies this service's event sequence (§7.3). A service
		// without durable state gets a new one on every start, which is what
		// a subscriber's stale epoch needs to compare against; one with
		// state keeps the epoch a previous run persisted (NewWithState), and
		// then a restart is announced as a feed_gap instead (#454). Derived
		// from startedAt rather than a random id — no dependency needed for a
		// UUID, and it is human-legible in GET /v1/health.
		epoch:      now.UTC().Format(time.RFC3339Nano),
		startedAt:  now,
		build:      fleet.SelfBuild(),
		local:      make(map[fleet.RuntimeId]driver.Driver),
		peers:      make(map[fleet.MachineId]driver.Driver),
		events:     newHub(self, now.UTC().Format(time.RFC3339Nano)),
		labels:     newLabelStore(),
		speakers:   newSpeakerStore(),
		history:    newHistoryStore(self),
		inputAudit: newInputAuditStore(),
		holds:      newHoldStore(),
		waiting:    newWaitingStore(),
		turnLimit:  newTurnLimitStore(),
		// muster #749.
		waitClosing: map[string]int{},
		relaunch:    newRelaunchRunner(),
		strands:     newStrandStore(),
		closer:      newCloserState(),
		lists:       newListSnapshots(),
		metrics:     telemetry.Default(),
		peerKeys:    newPeerKeyStore(),
		sigReplay:   peerkey.NewReplayCache(maxSignedNonces),
		// #130: every instance starts with the shipped default in force,
		// not a zero value a caller could mistake for "no limit" — see the
		// field's own doc comment.
		maxInputBytes: defaultMaxInputBytes,
	}
	svc.turnLimit.handleOf = func(rt fleet.RuntimeId, id string) (string, bool) {
		if creds := svc.sessionCredentialStore(); creds != nil {
			return creds.HandleOf(rt, id)
		}
		return "", false
	}
	svc.requests = newRequestStore()
	svc.stops = newStopStore()
	svc.sent = newSentStore()
	svc.holds.onEnd, svc.waiting.onEnd = svc.holdEnded, svc.holdEnded
	svc.quotaResume = newQuotaResumer()
	return svc
}

// Close is the graceful end of a service: it makes the persisted cursor the
// exact one, so the next start can resume a subscriber that was caught up
// instead of announcing cursor_expired to it (#418, hub.seal), and releases the
// input-audit log's file handle. Call it once, after the drivers have stopped
// publishing; nothing else needs it, and a service that never reaches it is
// simply treated as one that crashed.
//
// An error means the file still holds the larger ceiling it had: the next start
// is crash-shaped and every subscriber resyncs, which is announced and
// recoverable. It is returned so the caller can say so, not so it can retry. A
// failure to close the audit log is logged, not returned: the cursor error is
// the one a caller acts on, and a handle that outlives Close is the OS's to
// reclaim.
func (s *Service) Close() error {
	s.StopQuotaResume()
	s.StopAccountChanged()
	s.StopRelaunches()
	s.stopCloser()
	s.stopStops()
	s.stopHolds()
	s.stopStrands()
	// muster #993: the states read since the keeper last wrote.
	s.stopStateKeeper()
	s.history.flushStates()
	var err error
	if s.state != nil {
		err = s.events.seal()
	}
	// Last, and on every path: the audit log must hold no open file once this
	// returns, even when sealing the cursor failed and even with no state store.
	if cerr := s.inputAudit.close(); cerr != nil {
		log.Printf("muster: %v", cerr)
	}
	return err
}

// Events opens a subscription on this service's event plane (§7.3, §13).
//
// from* carry what the caller last saw. A caller resuming with a cursor this
// service can no longer supply, or with another instance's epoch, is told to
// resync rather than resumed from an arbitrary point — the whole of §7.3.
//
// The returned cancel must be called; it releases the subscriber and, when the
// last one leaves, stops the driver-side stream so an idle service watches
// nothing.
func (s *Service) Events(ctx context.Context, scope Scope, filter driver.SubscribeFilter, fromCursor int64, fromEpoch string) (<-chan fleet.Event, []fleet.Event, bool, func()) {
	sub, backlog, needResync := s.events.add(scope, filter, fromCursor, fromEpoch)
	s.ensureStream(ctx)
	return sub.ch, backlog, needResync, func() {
		s.events.remove(sub.id)
		s.ensureStream(ctx)
	}
}

// SetPeerCredential supplies the authority for this service's own peer
// subscriptions. See the field comment; without it, a peer this machine holds
// no credential of its own on refuses the stream, and the event plane is
// silently local-only for that peer.
func (s *Service) SetPeerCredential(tok string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.peerCredential = tok
}

func (s *Service) peerRequest() fleet.Request {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return fleet.Request{Caller: fleet.Caller{
		Principal:  "system:" + string(s.self),
		Credential: s.peerCredential,
	}}
}

// Epoch reports this instance's epoch (§7.3).
func (s *Service) Epoch() string { return s.epoch }

// FeedPosition reports where the event sequence stands, and whether that
// number is a usable resume point.
//
// The third return is not a formality. This service's cursor advances only
// while it is actually observing a driver, so with nothing subscribed the
// sequence is frozen while the fleet keeps moving. A snapshot stamped with a
// frozen cursor looks resumable and is not: a client watching from it would
// silently skip everything that happened before the first subscription. So the
// caller is told whether the number means anything, and the wire omits it
// entirely when it does not (fleet.FeedPosition, §5.7).
func (s *Service) FeedPosition() (cursor int64, epoch string, resumable bool) {
	return s.events.currentCursor(), s.epoch, s.events.streamLive()
}

// Self reports this machine's own id. The HTTP layer needs it to tell a
// request about this machine from one destined for a peer — two different
// permissions (§6, §14 D6).
func (s *Service) Self() fleet.MachineId { return s.self }

// KnownMachine reports whether name is a machine a read at this scope can be
// narrowed to (muster #574): this machine, or — for a fleet read — one of its
// configured peers. An empty name narrows nothing and is always known.
func (s *Service) KnownMachine(name fleet.MachineId, scope Scope) bool {
	if name == "" || name == s.self {
		return true
	}
	if scope != ScopeFleet {
		return false
	}
	s.mu.RLock()
	_, ok := s.peers[name]
	s.mu.RUnlock()
	return ok
}

// RegisterLocalDriver adds a driver for one runtime on this machine. It
// rejects a driver whose declared capabilities fail Validate (§4.4) — an
// undeadlined driver is refused at registration, not discovered by a
// req blocking forever.
//
// A runtime registered while the event plane's local lane is running is pumped
// from then on (joinLocalLane, #465): the lane seats only the drivers that were
// registered when it started, so without that a watcher attached earlier would
// never hear this runtime's sessions change.
func (s *Service) RegisterLocalDriver(runtime fleet.RuntimeId, d driver.Driver) error {
	if err := d.Capabilities().Validate(); err != nil {
		return fmt.Errorf("service: registering local driver %q: %w", runtime, err)
	}
	// Before the driver can take a send: a driver that links its writes to its
	// record entries keeps the links beside this service's input audit (#738).
	if linker, ok := d.(driver.DeliveryLinker); ok {
		linker.SetDeliveryLinks(s.inputAudit)
	}
	// And one that learns a create's prompt outcome late reports it there (#751).
	if reporter, ok := d.(driver.PromptOutcomeReporter); ok {
		reporter.SetPromptOutcomes(promptOutcomes{s})
	}
	// muster #605: a write no send asked for leaves who typed the turn unknown.
	if w, ok := d.(driver.UnaskedWriter); ok {
		w.SetUnaskedWrites(func(id string) { s.speakers.wroteUnasked(labelKey{runtime, id}, s.history.now()) })
	}
	s.mu.Lock()
	s.local[runtime] = d
	delete(s.unavailable, runtime)
	s.lists.invalidate() // under mu, so a reader sees the set and the generation together
	s.mu.Unlock()
	// After the unlock, never under it: see joinLocalLane for the lock order.
	s.joinLocalLane(runtime, d)
	if _, ok := d.(driver.StrandFinisher); ok {
		s.startStrands()
	}
	return nil
}

// RegisterPeerDriver adds a driver fronting one peer machine (§4.2; §7.2 —
// peers are statically configured, never discovered or announced).
func (s *Service) RegisterPeerDriver(machine fleet.MachineId, d driver.Driver) error {
	if err := d.Capabilities().Validate(); err != nil {
		return fmt.Errorf("service: registering peer driver %q: %w", machine, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.peers[machine] = d
	s.lists.invalidate()
	return nil
}

// UnregisterPeerDriver removes the driver fronting one peer machine, returning
// it (nil when there was none) so the caller can stop it (muster #347).
func (s *Service) UnregisterPeerDriver(machine fleet.MachineId) driver.Driver {
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.peers[machine]
	delete(s.peers, machine)
	s.lists.invalidate()
	return d
}

// PeersChanged tells the event plane that the set of peer drivers changed, so a
// running stream restarts its peer pumps against the new set. Subscribers stay
// connected. Call it once after a batch of Register/UnregisterPeerDriver.
func (s *Service) PeersChanged() {
	s.ensureStreamForce(context.Background(), true)
}

// SetDefaultRuntime configures this machine's tiebreak for bare-id session
// resolution once more than one local driver is registered (muster
// issue #60, ⚖ ruling). runtime must already be a REGISTERED local driver —
// refused otherwise, so an operator's typo in the config file is a startup
// failure read once, never a fleet-wide not_found that reads exactly like
// every session having disappeared (guardrail 1).
//
// Call it only after every RegisterLocalDriver this instance will ever make.
// There is no mechanism here to revalidate against a driver registered
// afterwards, the same way cmd/muster/main.go's trust-root and peer
// wiring are one-shot startup steps rather than something reconciled later.
//
// An empty runtime is accepted and clears any default previously set — the
// zero value already means "no default configured," so this is a no-op
// against a Service that has never had one, and a caller need not special-
// case that.
func (s *Service) SetDefaultRuntime(runtime fleet.RuntimeId) error {
	if runtime == "" {
		s.mu.Lock()
		s.defaultRuntime = ""
		s.mu.Unlock()
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.local[runtime]; !ok {
		// An enabled runtime that is still being retried is a valid default
		// (muster #297): refusing it would make a slow probe at startup fatal
		// to the whole service. A typo, or a runtime that needs somebody's
		// hands (not installed), is still refused — guardrail 1.
		if u, retrying := s.unavailable[runtime]; retrying && u.retrying {
			s.defaultRuntime = runtime
			return nil
		}
		known := make([]string, 0, len(s.local))
		for rt := range s.local {
			known = append(known, string(rt))
		}
		sort.Strings(known)
		return fmt.Errorf("service: default runtime %q is not a registered local driver (have: %s)",
			runtime, strings.Join(known, ", "))
	}
	s.defaultRuntime = runtime
	return nil
}

// DefaultRuntime reports the configured default, or "" when none is set.
func (s *Service) DefaultRuntime() fleet.RuntimeId {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.defaultRuntime
}

// maxInputBytesCeiling bounds a configured limit from above — muster
// #130: "a value large enough to be meaningless should be refused with a
// clear reason rather than silently honoured." A composer is for a prompt,
// not a document; #128 already established that detailed briefing material
// belongs in a file the agent reads deliberately, and #114's own rationale
// names that same case as far below any value this cap should ever need to
// allow. 1 MiB is comfortably past any legitimate prompt while still small
// enough to catch the likely mistake this validation exists for — a byte
// count where a kilobyte or megabyte count was meant.
const maxInputBytesCeiling = 1 << 20 // 1 MiB

// SetMaxInputBytes configures this machine's limit on `prompt` (create) and
// `text` (input) — muster #130. Meant to be called at most once, at
// startup, before this instance serves any request — the same one-shot rule
// SetDefaultRuntime documents above: an invalid value is a message an
// operator reads once at boot, never a refusal manufactured per request.
//
// n must be strictly positive and strictly below maxInputBytesCeiling;
// anything else is refused with a reason naming both the value and the
// bound it broke, following this repo's posture of refusing loudly rather
// than substituting a default (#114's own rationale for the limit itself).
func (s *Service) SetMaxInputBytes(n int) error {
	if err := ValidateMaxInputBytes(n); err != nil {
		return err
	}
	s.mu.Lock()
	s.maxInputBytes = n
	s.mu.Unlock()
	return nil
}

// EffectiveMaxInputBytes is the input limit a machine configured with n runs
// with: n, or the default when n is zero ("not set").
func EffectiveMaxInputBytes(n int) int {
	if n == 0 {
		return defaultMaxInputBytes
	}
	return n
}

// ValidateMaxInputBytes is the range SetMaxInputBytes enforces, on its own: what
// a file that sets maxInputBytes is checked against without a Service to set it
// on. `muster doctor` and a live reload's restart-only refusal call it so they
// say what the start will say (muster #374); SetMaxInputBytes calls it too, so
// there is one rule and not a copy of it.
func ValidateMaxInputBytes(n int) error {
	if n <= 0 {
		return fmt.Errorf("service: maxInputBytes must be positive, got %d (#130)", n)
	}
	if n >= maxInputBytesCeiling {
		return fmt.Errorf(
			"service: maxInputBytes %d is at or above the %d-byte ceiling (#130): "+
				"detailed content belongs in a file the agent reads deliberately (#128), not a composer",
			n, maxInputBytesCeiling)
	}
	return nil
}

// SetDeliveryModuleRoutes tells the service which external delivery module
// names a caller may force with a send's `route` (#185). Meant to be called at
// most once, at startup. A name outside the module-name grammar, or one that
// would shadow a fixed route ("auto", "terminal", "module"), is
// refused: a typo in an operator's list is a message read once at boot, never
// a route that silently means something else.
func (s *Service) SetDeliveryModuleRoutes(names []string) error {
	seen := map[string]bool{}
	var out []string
	for _, n := range names {
		if !delivery.ValidModuleName(n) {
			return fmt.Errorf("service: %q is not a legal delivery module name (#185): lowercase "+
				"letters, digits and hyphens, starting with a letter, at most 32 bytes, and never "+
				"one of the fixed routes", n)
		}
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	s.mu.Lock()
	s.deliveryModuleRoutes = out
	s.mu.Unlock()
	return nil
}

// DeliveryModulesStatus is the `modules` block of GET /v1/health (#414): what
// this machine's operator asked for and what startup found. It exists because a
// module that is enabled and skipped leaves the daemon healthy by every other
// measure — one log line and a delivery lane that is quietly gone — and nothing
// that polls health could tell.
//
// Enabled is every valid name the operator listed, in their order of preference.
// Loaded is the subset whose executable was found and passed the checks;
// Skipped lists the rest, each with the reason the log line carries. A name the
// operator listed that is not a legal module name is never Enabled, but is
// Skipped too: it is configured and dropped the same way. A monitor that wants
// "something I configured is not running" reads len(Skipped) > 0. All three are
// arrays, never null.
//
// "Loaded" is a statement about discovery at startup, not about whether the
// module process is answering now; that is the driver's to say on a send.
type DeliveryModulesStatus struct {
	Enabled []string                `json:"enabled"`
	Loaded  []string                `json:"loaded"`
	Skipped []SkippedDeliveryModule `json:"skipped"`
}

// SkippedDeliveryModule is one configured delivery module that was not loaded.
// Reason is a short fixed phrase naming what is wrong (no executable installed,
// modules directory absent, ...) — never a path.
type SkippedDeliveryModule struct {
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

// SetDeliveryModulesStatus records what GET /v1/health reports under `modules`
// (#414). Meant to be called at most once, at startup, with the zero value or
// not at all when no module is configured: that leaves the key out of the
// health body entirely. Nil slices in the argument are reported as empty
// arrays.
func (s *Service) SetDeliveryModulesStatus(st DeliveryModulesStatus) {
	if len(st.Enabled) == 0 && len(st.Skipped) == 0 {
		s.mu.Lock()
		s.deliveryModules = nil
		s.mu.Unlock()
		return
	}
	out := DeliveryModulesStatus{
		Enabled: append([]string{}, st.Enabled...),
		Loaded:  append([]string{}, st.Loaded...),
		Skipped: append([]SkippedDeliveryModule{}, st.Skipped...),
	}
	s.mu.Lock()
	s.deliveryModules = &out
	s.mu.Unlock()
}

// deliveryModulesStatus returns what health reports under `modules`, or nil to
// report nothing. The value is never mutated after SetDeliveryModulesStatus.
func (s *Service) deliveryModulesStatus() *DeliveryModulesStatus {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.deliveryModules
}

// deliveryModuleRouteNames returns the module names a caller may force, in the
// operator's configured order of preference. The slice is never mutated after
// SetDeliveryModuleRoutes, so it is safe to return without copying.
func (s *Service) deliveryModuleRouteNames() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.deliveryModuleRoutes
}

// isDeliveryModuleRoute reports whether name is one of this machine's enabled
// delivery modules.
func (s *Service) isDeliveryModuleRoute(name string) bool {
	for _, n := range s.deliveryModuleRouteNames() {
		if n == name {
			return true
		}
	}
	return false
}

// MaxInputBytes reports this machine's effective limit on `prompt` (create)
// and `text` (input) — muster #130. Always positive: constructed with
// defaultMaxInputBytes in force, and only ever replaced by SetMaxInputBytes
// with another positive value, so there is no unset state a caller could
// read as "no limit."
func (s *Service) MaxInputBytes() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.maxInputBytes
}

func (s *Service) localDrivers() []driver.Driver {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]driver.Driver, 0, len(s.local))
	for _, d := range s.local {
		out = append(out, d)
	}
	return out
}

// localSeat is one local driver's place in a freshly started lane: the runtime
// it serves, the driver, and the token its pump reports its health through.
type localSeat struct {
	rt  fleet.RuntimeId
	d   driver.Driver
	tok *pumpTok
}

// localSeats takes one seat per registered local driver, every one deaf until
// its pump says otherwise (see pumpTok).
func (s *Service) localSeats() []localSeat {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]localSeat, 0, len(s.local))
	for rt, d := range s.local {
		out = append(out, localSeat{rt: rt, d: d, tok: &pumpTok{rt: rt, deaf: true}})
	}
	return out
}

func (s *Service) peerDrivers() map[fleet.MachineId]driver.Driver {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[fleet.MachineId]driver.Driver, len(s.peers))
	for m, d := range s.peers {
		out[m] = d
	}
	return out
}

// effectiveDeadline is api-http.md §3.3's rule: "a req may shorten a
// driver's declared deadlineMs, never extend it."
func effectiveDeadline(driverMs int64, req time.Duration) time.Duration {
	d := time.Duration(driverMs) * time.Millisecond
	if req > 0 && req < d {
		return req
	}
	return d
}

// ListSessions answers GET /v1/sessions (api-http.md §3.2). ScopeLocal
// never touches peers (§13.1); ScopeFleet asks every local driver plus
// every peer driver and merges the results into one envelope.
func (s *Service) ListSessions(ctx context.Context, req fleet.Request, scope Scope, filter driver.ListFilter, callerDeadline time.Duration) (fleet.Collection[fleet.Session], error) {
	col, _, err := s.listSessions(ctx, req, scope, filter, callerDeadline)
	return col, err
}

// listSessions is ListSessions, and also reports whether every driver it asked
// answered ok. That is not the same as the envelope being complete: a runtime
// still being retried adds a source of its own (muster #300) that is not ok and
// that no driver could have changed, and a snapshot may keep a listing that
// carries one (see listsnapshot.go) but never one a driver failed to answer.
func (s *Service) listSessions(ctx context.Context, req fleet.Request, scope Scope, filter driver.ListFilter, callerDeadline time.Duration) (col fleet.Collection[fleet.Session], driversOK bool, err error) {
	return s.listNarrowed(ctx, req, "", scope, filter, callerDeadline)
}

// reconcileRuntime lists one local runtime, which ends or moves the credential
// records of its sessions that are gone or renamed. It returns the rows it got,
// and whether the listing was complete: only then does it say anything about a
// session that is not among them. Another runtime that cannot list has no say
// here. Nothing is listed, and nothing is known, while the startup reconcile is
// still running.
func (s *Service) reconcileRuntime(ctx context.Context, req fleet.Request, runtime fleet.RuntimeId, deadline time.Duration) (rows []fleet.Session, complete bool) {
	if reconciling, _ := s.Reconciling(); reconciling || !s.hasLocalDriver(runtime) {
		return nil, false
	}
	col, ok, err := s.listNarrowed(ctx, req, runtime, ScopeLocal, driver.ListFilter{}, deadline)
	if err != nil {
		return nil, false
	}
	return col.Items(), ok
}

// hasLocalDriver reports whether runtime has registered; "" asks for any.
func (s *Service) hasLocalDriver(runtime fleet.RuntimeId) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if runtime == "" {
		return len(s.local) > 0
	}
	_, ok := s.local[runtime]
	return ok
}

// listNarrowed is listSessions narrowed to one local runtime when only is set.
func (s *Service) listNarrowed(ctx context.Context, req fleet.Request, only fleet.RuntimeId, scope Scope, filter driver.ListFilter, callerDeadline time.Duration) (col fleet.Collection[fleet.Session], driversOK bool, err error) {
	var items []fleet.Session
	var sources []fleet.SourceStatus

	// Local drivers are walked with their runtime, because a session's labels
	// are keyed by (runtime, id) — muster #153.
	s.mu.RLock()
	local := make(map[fleet.RuntimeId]driver.Driver, len(s.local))
	for rt, d := range s.local {
		local[rt] = d
	}
	pending := s.retryingRuntimesLocked()
	s.mu.RUnlock()
	if only != "" {
		for rt := range local {
			if rt != only {
				delete(local, rt)
			}
		}
		pending = nil
	}
	// ?machine= names the one source to read (muster #574): a machine other
	// than this one is not asked of this machine's drivers, and this machine is
	// not asked of any peer. Skipping is the point — a filter applied to what
	// was already read would still have paid for the read.
	if filter.Machine != "" && filter.Machine != s.self {
		local, pending = nil, nil
	}
	for rt, d := range local {
		// The history's clock, so "before this listing" means the same on
		// both sides.
		listedAt := s.history.now()
		its, srcs := s.callList(ctx, req, s.self, d, filter, callerDeadline)
		// Only a complete, unfiltered answer may prune: anything narrower
		// proves nothing about which sessions are gone (§5.7). Neither does a
		// complete answer taken while the service is still reconciling at
		// startup (muster #547): the listeners open before the reconcile
		// finishes (#508), so a read in that window can see the runtime before
		// it has re-observed every session, and pruning then drops durable
		// labels for sessions that never went away. The first complete read
		// after the window closes prunes as usual.
		complete := filter.IsZero() && allSourcesOK(srcs)
		reconciling, _ := s.Reconciling()
		// muster #993: nor while the service is stopping, when a session can
		// be gone only because the machine is going down.
		complete = complete && !s.history.stopping()
		if complete && !reconciling {
			s.labels.retain(rt, its, listedAt)
		}
		// muster #235: a driver capable of it already removed these
		// sessions from its runtime, in the same call that just answered —
		// an exact, positive fact that holds whether or not THIS particular
		// read was filtered, unlike absence, which only a complete read may
		// conclude (§5.7). So this drains on every call, filtered or not.
		var exits []driver.CapturedExit
		if er, ok := d.(driver.ExitReporter); ok {
			exits = er.DrainExits()
		}
		// muster #637: a captured exit is the exact time a session ended, so it
		// ends its credential outright — whether or not this read was filtered
		// — but never one that claimed the same name AFTER this exit (a later
		// session). End takes the exit's own time for exactly that reason, and
		// it runs BEFORE the Retain below, so a dead session's record is gone
		// before any move could hand it to somebody else (revision 2, order
		// note).
		// muster #750: a captured exit ends the exited session's count at the
		// exact time it ended, whatever the credential store is doing, so a
		// session that claimed the name afterwards keeps its own.
		if s.turnLimit != nil {
			for _, e := range exits {
				if s.relaunch.markedID(e.ID) {
					s.turnLimit.spare(rt, e.ID)
				} else {
					s.endTurnLimitAt(rt, e.ID, e.Exit.At)
				}
			}
		}
		// muster #605: a session that exited takes who typed to it along.
		for _, e := range exits {
			s.speakers.end(rt, e.ID, e.Exit.At)
		}
		if s.sessionCreds != nil {
			for _, e := range exits {
				s.sessionCreds.End(rt, e.ID, e.Exit.At)
			}
		}
		// muster #637: Retain reconciles the credential store against THIS
		// listing. Same rule as labels above — only a complete, unfiltered
		// answer, and never while the service is reconciling at startup. It is
		// placed after the drain so the exits applied just above are the last
		// word on a name that several records might claim.
		if complete && !reconciling {
			s.sessionCreds.Retain(rt, its, listedAt)
		}
		// Closed-session records (#179) take the same rule: only a complete
		// answer may end anything by absence, but every answer is a
		// sighting, and a captured exit ends something outright.
		// muster #485: the same drain for a session whose driver kept its final
		// usage as it removed it. Before observe, so the figure is waiting when
		// the end is recorded — by absence or by exit.
		if fr, ok := d.(driver.FinalUsageReporter); ok {
			s.history.stashFinal(rt, fr.DrainFinalUsage())
		}
		// muster #613: labels are read BEFORE observe folds this listing in, so
		// the seen record a later tombstone is built from still carries them.
		// The retain above may already have dropped the label-store record for
		// a session this very listing is about to end by absence, so the last
		// sighting observed here is the only place its labels survive.
		for i := range its {
			its[i].Labels = s.labels.get(rt, its[i].ID, its[i].StartedAt)
		}
		// muster #775: before this listing ends the sessions absent from it, so
		// that a switch answered just before one ended is in its closed record.
		s.settleSwitches(ctx, rt, d, "", its)
		// muster #611: a row can show that a session recorded as ended is
		// alive, and then its labels go back.
		revived, moved := s.history.observe(rt, its, complete, listedAt, exits)
		// muster #993: not before the reconcile is over, when a session found
		// gone may only not have been re-observed yet.
		if !reconciling {
			s.publishFoundAtStart()
		}
		for _, back := range revived {
			labels := s.restoreLabels(&back)
			for i := range its {
				if its[i].ID == back.id {
					its[i].Labels = labels
				}
			}
		}
		// muster #871: a listing that shows a run under a new id — a rename
		// this service did not see the request for — carries everything keyed
		// by the old id along with it, the way an API rename does (#638).
		for _, m := range moved {
			s.holds.rekey(m.runtime, m.from, m.to)
			s.waiting.rekey(m.runtime, m.from, m.to)
			if s.turnLimit != nil {
				s.turnLimit.rekey(m.runtime, m.from, m.to)
			}
			s.speakers.rekey(m.runtime, m.from, m.to)
		}
		// muster #605: after the moves above, so that a run listed under a new id
		// is not taken for a session that is gone.
		if complete && !reconciling {
			s.speakers.retain(rt, its, listedAt)
		}
		for i := range its {
			s.history.describe(rt, &its[i])
			s.stampMessageLimit(rt, its[i].ID, &its[i].State)
		}
		items = append(items, its...)
		sources = append(sources, srcs...)
	}

	// Every source so far came from a driver that was asked; the ones added
	// below are the service's own statements.
	driversOK = len(sources) == 0 || allSourcesOK(sources)

	// An enabled runtime still being retried has no driver, so nothing above
	// asked it — and whatever sessions it keeps are not in `items`. Saying so
	// is this service's job: a driver cannot report on a runtime that has not
	// registered, and without a source here the envelope reads as a complete
	// answer from a machine with nothing more to say (muster #300).
	sources = append(sources, pendingRuntimeSources(s.self, pending, time.Now())...)

	if scope == ScopeFleet {
		for machine, d := range s.peerDrivers() {
			if filter.Machine != "" && filter.Machine != machine {
				continue // not asked for, so not read (muster #574)
			}
			its, srcs := s.callList(ctx, req, machine, d, filter, callerDeadline)
			items = append(items, its...)
			sources = append(sources, srcs...)
			driversOK = driversOK && allSourcesOK(srcs)
		}
	}

	// Applied to EVERY item, peers' included. A peer on a build that
	// predates labels ignores the parameter and answers with everything it
	// has; the remote driver already turns that into a degraded source, and
	// filtering again here is what keeps any such answer from ever being
	// counted as a match.
	if len(filter.Labels) > 0 {
		kept := items[:0]
		for _, it := range items {
			if fleet.MatchesLabels(it.Labels, filter.Labels) {
				kept = append(kept, it)
			}
		}
		items = kept
	}

	if len(sources) == 0 {
		// No drivers registered at all for this scope. Still must not
		// return a bare, sourceless Collection (§9) — the service itself
		// is the one source, honestly answering "nothing here."
		sources = []fleet.SourceStatus{{Machine: s.self, Status: fleet.SourceOK, ObservedAt: time.Now()}}
	}

	col, err = fleet.NewCollection(items, sources)
	return col, driversOK, err
}

// allSourcesOK reports whether a listing's sources all answered ok.
func allSourcesOK(srcs []fleet.SourceStatus) bool {
	if len(srcs) == 0 {
		return false
	}
	for _, src := range srcs {
		if src.Status != fleet.SourceOK {
			return false
		}
	}
	return true
}

// restoreLabels puts a revived run's labels back into the label store, and
// returns what the session carries now. Nil in, nil out.
func (s *Service) restoreLabels(back *revivedRun) map[string]string {
	if back == nil {
		return nil
	}
	return s.labels.restore(back.runtime, back.id, back.startedAt, back.labels)
}

// publishLabels announces a session's complete label map (session.labels,
// muster #153).
func (s *Service) publishLabels(machine fleet.MachineId, sess fleet.Session) {
	ref := sess.SessionRef
	if ref.Machine == "" {
		ref.Machine = machine
	}
	// The labels frame names the session and not its directory, and can be
	// published before the driver's own session.created arrives. This is a
	// whole session, so say where it is.
	s.events.observeSessions(machine, []fleet.Session{sess})
	s.events.publish(fleet.Event{
		Machine: machine,
		Kind:    fleet.EventSessionLabels,
		Payload: fleet.SessionLabelsPayload{
			Ref: ref, StartedAt: sess.StartedAt, Labels: fleet.CopyLabels(sess.Labels),
		},
	})
	// A label the closer reads may have just appeared (muster #694).
	s.kickCloser()
}

// clearDoneOnAcceptedInput clears the `done` label when this service accepts
// new input for a session (muster #609). New input means new work, so the
// caller's own "work is finished" signal must not survive it.
//
// It is a no-op when the session carries no `done`: nothing is written and no
// event is published. A relayed send is not this machine's to clear — the
// machine that OWNS the session clears there, so the input handler only calls
// this for a send it resolved locally. It is called on the hold-release path
// too (muster #683, from attemptRelease via finishHold): a held send that is
// released with an accepted outcome is accepted input — one path, one rule.
// Driver-internal sends (title sync, finishing a stranded delivery, remote
// control) still never pass through here.
func (s *Service) clearDoneOnAcceptedInput(machine fleet.MachineId, runtime fleet.RuntimeId, id string, startedAt *fleet.Timestamp) {
	// Accepted input is also what restarts the closer's quiet clock (muster #694).
	s.noteInput(id)
	// muster #611: read before the label record is, so a close completing from
	// here on is newer than what this writes back.
	began := s.history.now()
	labels, recordedAt, changed := s.labels.clear(runtime, id, startedAt, fleet.LabelDone)
	if !changed {
		return
	}
	// muster #683: the clear event carries the record's own start time when it
	// is known (it came back from clear because a record holding only `done` is
	// deleted), and the caller's whenever the record never knew one. The input
	// handler passes nil, so before this the event always omitted the field.
	if recordedAt == nil {
		recordedAt = startedAt
	}
	// muster #613/#683: a closed session keeps the labels of its last sighting,
	// so the seen record a tombstone is built from must be refreshed here too —
	// on both the input path and the hold-release path — or the closed record
	// keeps a `done` this clear just removed.
	s.history.relabel(runtime, fleet.Session{
		SessionRef: fleet.SessionRef{Machine: machine, ID: id},
		StartedAt:  recordedAt,
		Labels:     labels,
	}, began)
	s.publishLabels(machine, fleet.Session{
		SessionRef: fleet.SessionRef{Machine: machine, ID: id},
		StartedAt:  recordedAt,
		Labels:     labels,
	})
}

// callList invokes one driver's List and folds its result into the
// aggregate envelope ListSessions is building.
//
// A local driver's own Collection already carries a SourceStatus (see
// driver.Driver.List's doc comment); for a peer's remote driver, that
// inner SourceStatus is the peer's own self-report and is adopted
// verbatim here — never re-synthesized as a fresh "ok" (§13.2). This
// function only manufactures a SourceStatus itself for the case a driver
// returns a bare Go error instead of ever reaching a Collection: deadline
// exceeded, unsupported, or anything else that short-circuited before
// building an envelope of its own.
func (s *Service) callList(ctx context.Context, req fleet.Request, machine fleet.MachineId, d driver.Driver, filter driver.ListFilter, callerDeadline time.Duration) ([]fleet.Session, []fleet.SourceStatus) {
	deadline := effectiveDeadline(d.Capabilities().DeadlineMs, callerDeadline)
	callCtx, cancel := context.WithTimeout(ctx, deadline)
	defer cancel()

	// One driver's answer to a listing, local or a peer's: the part of a list read
	// that is not the service's own (#555).
	endList := s.metrics.Loop("driver.list " + string(machine))
	col, err := d.List(callCtx, req, filter)
	endList()
	now := time.Now()

	if err == nil {
		// Every listing is a sighting of (machine, id, cwd), whatever filter it
		// was asked with; the event plane needs the directory to apply a
		// cwdPrefix to frames that do not carry one (cwdindex.go).
		s.events.observeSessions(machine, col.Items())
		if len(col.Sources()) > 0 {
			return col.Items(), col.Sources()
		}
		// Belt-and-braces: NewCollection already makes a sourceless
		// Collection hard to construct, but a driver could still return
		// one out of Collection[T]{}'s zero value without going through
		// it. Treat that as this driver's own report rather than
		// silently dropping it.
		return col.Items(), []fleet.SourceStatus{{Machine: machine, Status: fleet.SourceOK, ObservedAt: now}}
	}

	if errors.Is(err, context.DeadlineExceeded) {
		return nil, []fleet.SourceStatus{{
			Machine:    machine,
			Status:     fleet.SourceUnreachable,
			Error:      fmt.Sprintf("no answer within %s", deadline),
			ObservedAt: now,
		}}
	}

	// Anything else — including driver.ErrUnsupported — means this source
	// answered, just not usefully. SourceState's closed set (§9) has no
	// member for "reachable but this operation isn't supported"; degraded
	// is the nearest honest fit. Recorded as a finding (see the root
	// package's doc comment), not silently decided.
	return nil, []fleet.SourceStatus{{
		Machine:    machine,
		Status:     fleet.SourceDegraded,
		Error:      err.Error(),
		ObservedAt: now,
	}}
}

// ListMachines answers GET /v1/machines (api-http.md §3.1).
//
// The Driver interface (§3) has no health/ping operation — List is the
// cheapest existing operation to reuse as a liveness probe: if a driver
// answers within its deadline at all, whether with sessions or with
// ErrUnsupported, the machine it fronts is reachable. This is a real,
// working mechanism (not a fabricated one) built from an operation the
// interface already has, and it is a genuine limitation: a driver that
// always errs fast still reads as reachable here, because reachability and
// capability are different facts and this endpoint only ever asks about
// the first. See the root package's doc comment findings list.
func (s *Service) ListMachines(ctx context.Context, req fleet.Request, callerDeadline time.Duration) (fleet.Collection[fleet.MachineInfo], error) {
	now := time.Now()
	items := []fleet.MachineInfo{s.selfMachineInfo(now)}
	sources := []fleet.SourceStatus{{Machine: s.self, Status: fleet.SourceOK, ObservedAt: now}}

	for machine, d := range s.peerDrivers() {
		status := fleet.SourceOK
		errText := ""
		// A peer that has already stopped answering is reported from what
		// its driver remembers, never dialled again on this request's path
		// (muster #237): the answer is already known, and asking would
		// cost the full deadline to learn it a second time.
		if down, ok := peerDownOf(d); ok {
			status = fleet.SourceUnreachable
			errText = down
		} else {
			deadline := effectiveDeadline(d.Capabilities().DeadlineMs, callerDeadline)
			callCtx, cancel := context.WithTimeout(ctx, deadline)
			col, err := d.List(callCtx, req, driver.ListFilter{})
			cancel()
			switch {
			case err != nil && errors.Is(err, context.DeadlineExceeded):
				status = fleet.SourceUnreachable
				errText = fmt.Sprintf("no answer within %s", deadline)
			case err == nil:
				// A remote driver folds "the peer did not answer" into the
				// envelope's own sources rather than returning an error, so
				// a nil error is not proof of contact. Reading the sources is
				// what keeps an unreachable peer from being listed as ok.
				for _, src := range col.Sources() {
					if src.Machine == machine && src.Status == fleet.SourceUnreachable {
						status, errText = fleet.SourceUnreachable, src.Error
						break
					}
				}
			}
		}
		observed := time.Now()
		// A peer's build is whatever the last successful probe learned —
		// driver.BuildReporter, not a fresh call on this request's path — and
		// says itself when it was learned (muster #592): `observed` above
		// dates only the status. A driver that states no time gets none here.
		// A driver that never implements it — every local driver, and any peer
		// this service has never reached — reports the zero value, which is
		// Known: false: muster #121 requires this read as unknown, never as a
		// default that looks like an answer.
		build := fleet.Build{}
		if reporter, ok := d.(driver.BuildReporter); ok {
			build = reporter.Build()
		}
		// A peer's effective input limit, learned the same way and stale in
		// the same manner as its build (muster #130): a driver that
		// has never implemented or never probed this reports the zero
		// value, which — unlike Build's Known flag — needs no separate
		// marker, because a real effective limit is never zero (see
		// MachineInfo.MaxInputBytes).
		var maxInputBytes int
		var maxInputBytesAt *fleet.Timestamp
		if reporter, ok := d.(driver.MaxInputBytesReporter); ok {
			maxInputBytes, maxInputBytesAt = reporter.MaxInputBytes()
		}
		// This service's own standing there, learned on the same probe
		// (muster #154). A driver that cannot report one reads as the
		// floor — assumed, never "not listed".
		peer := fleet.AssumedPeerStanding()
		if reporter, ok := d.(driver.PeerStandingReporter); ok {
			peer = reporter.PeerStanding()
		}
		address := ""
		if reporter, ok := d.(driver.AddressReporter); ok {
			if a, ok := reporter.Address(); ok {
				address = a
			}
		}
		items = append(items, fleet.MachineInfo{
			Machine: machine, Self: false, Status: status, ObservedAt: observed,
			Build: build, MaxInputBytes: maxInputBytes, MaxInputBytesObservedAt: maxInputBytesAt,
			Address: address, Peer: peer,
		})
		sources = append(sources, fleet.SourceStatus{Machine: machine, Status: status, Error: errText, ObservedAt: observed})
	}

	return fleet.NewCollection(items, sources)
}

// selfMachineInfo is this machine's own item in GET /v1/machines. Its build and
// limit are this process's own, so they are observed now (muster #592); the
// stamp goes on a copy, because GET /v1/health states s.build without one.
func (s *Service) selfMachineInfo(now time.Time) fleet.MachineInfo {
	build, limitAt := s.build, now
	build.ObservedAt = &now
	return fleet.MachineInfo{
		Machine: s.self, Self: true, Status: fleet.SourceOK, ObservedAt: now,
		Build: build, MaxInputBytes: s.MaxInputBytes(), MaxInputBytesObservedAt: &limitAt,
		Peer: s.selfStanding(),
	}
}

// ListThisMachine is GET /v1/machines for a principal pinned to this machine
// (muster #395): the `self` item alone, with this machine as the one source.
// It never touches a peer driver, so unlike ListMachines it cannot be slow or
// fail because of one, and a pinned principal learns nothing about the fleet —
// not a name, not an address, not that a peer is down.
func (s *Service) ListThisMachine() (fleet.Collection[fleet.MachineInfo], error) {
	now := time.Now()
	return fleet.NewCollection(
		[]fleet.MachineInfo{s.selfMachineInfo(now)},
		[]fleet.SourceStatus{{Machine: s.self, Status: fleet.SourceOK, ObservedAt: now}},
	)
}

// peerDownOf reports, from a driver's own memory and without a network call,
// whether the peer it fronts is marked down, with the text to show for it.
func peerDownOf(d driver.Driver) (string, bool) {
	r, ok := d.(driver.PeerDownReporter)
	if !ok {
		return "", false
	}
	down, since, failures := r.PeerDown()
	if !down {
		return "", false
	}
	return fmt.Sprintf("marked down: no answer since %s (%d consecutive failures); re-probing in the background",
		since.UTC().Format(time.RFC3339), failures), true
}

// ListRuntimes answers GET /v1/runtimes (api-http.md §3.1), local drivers
// only — the wire example does not show a scope parameter for this
// endpoint, and this skeleton does not invent fanning it out to peers.
func (s *Service) ListRuntimes(ctx context.Context) (fleet.Collection[fleet.RuntimeInfo], error) {
	return s.listRuntimes(ctx, true)
}

// ListLocalRuntimes is ListRuntimes without the peers' rows: this machine's
// own runtimes and nothing else. It is what a principal pinned to this machine
// is answered with (muster #395), since a peer's row names the peer.
func (s *Service) ListLocalRuntimes(ctx context.Context) (fleet.Collection[fleet.RuntimeInfo], error) {
	return s.listRuntimes(ctx, false)
}

func (s *Service) listRuntimes(ctx context.Context, withPeers bool) (fleet.Collection[fleet.RuntimeInfo], error) {
	now := time.Now()
	var items []fleet.RuntimeInfo
	sources := []fleet.SourceStatus{{Machine: s.self, Status: fleet.SourceOK, ObservedAt: now}}

	// A registered driver whose agent program is missing is listed after the
	// ones that work, with its cause (muster #342).
	// Enabled runtimes with no driver follow the registered ones (muster
	// #297); localRuntimeRows owns that order.
	items = append(items, s.localRuntimeRows(ctx)...)
	s.mu.RLock()
	peers := make(map[fleet.MachineId]driver.Driver, len(s.peers))
	for m, d := range s.peers {
		peers[m] = d
	}
	s.mu.RUnlock()
	if !withPeers {
		peers = nil
	}

	// Peers are included, and they are the whole reason this endpoint
	// matters. api-http.md §3.1 tells clients they MUST consult this before
	// relying on a capability — a rule that was unfollowable for peer
	// runtimes while this listed only local ones, which is exactly the case
	// where a caller cannot simply know.
	//
	// No network call is made. A peer driver answers from whatever it has
	// cached, and says so: §4.3's `source` reports `assumed` when nobody has
	// told it anything and `observed` when the peer has. That distinction is
	// what makes reporting a cache honest rather than misleading, and it is
	// why this endpoint can stay cheap.
	for m, d := range peers {
		st := fleet.SourceOK
		for _, pr := range peerRuntimesOf(d) {
			caps, rt := pr.Capabilities, pr.Runtime
			if caps.Source != fleet.CapabilitiesObserved {
				// Nothing was reached to produce this row. §5.7: that is not
				// the same as a peer that answered, and the envelope must not
				// present it as one.
				st = fleet.SourceDegraded
			}
			// muster #67: the fallback row for a peer nobody has heard
			// from — `source: assumed` with no runtime learned yet — used to be
			// reported anyway, empty runtime id and all, as a placeholder
			// nobody removed. That is the one option that misleads a client
			// keying its capability table by (machine, runtime): it reads as a
			// runtime literally named "" on that machine, rather than as "no
			// runtime known there yet". The degraded SourceStatus below already
			// says "nothing is known" about this peer; omitting the item row
			// instead of naming a runtime that was never learned is the option
			// that does not invent a fact. A peer that HAS answered but
			// happens to report an empty runtime id is a different, genuine
			// case this endpoint has no basis to hide.
			if rt != "" || caps.Source == fleet.CapabilitiesObserved {
				// muster #400: a peer's list comes from the cache its capabilities
				// came from, so no network call is made here either.
				models := pr.Models.Normalized()
				row := fleet.RuntimeInfo{Machine: m, Runtime: rt, Engine: pr.Engine, Capabilities: caps, Status: fleet.RuntimeAvailable, Models: &models}
				if caps.Source != fleet.CapabilitiesAssumed {
					ps := fleet.PostureSupportFrom(caps)
					row.Posture = &ps
				}
				items = append(items, row)
			}
		}
		sources = append(sources, fleet.SourceStatus{
			Machine: m, Status: st, ObservedAt: now,
			Error: map[bool]string{true: "", false: "capabilities not yet obtained from this peer"}[st == fleet.SourceOK],
		})
	}
	return fleet.NewCollection(items, sources)
}

// peerRuntimesOf is the runtimes a peer driver answers for, from what it already
// holds and without a network call (muster #459): one entry per runtime the peer
// reported for itself, in runtime-id order, from a driver that keeps a table of
// them. A driver that does not, or one that has learned none yet, answers as one
// runtime — Capabilities(), a Runtime() method if it has one, and its models —
// which for a peer nobody has heard from is the assumed floor with no runtime id.
func peerRuntimesOf(d driver.Driver) []driver.PeerRuntime {
	if r, ok := d.(driver.PeerRuntimesReporter); ok {
		if rows := r.PeerRuntimes(); len(rows) > 0 {
			return rows
		}
	}
	var rt fleet.RuntimeId
	if r, ok := d.(interface{ Runtime() fleet.RuntimeId }); ok {
		rt = r.Runtime()
	}
	return []driver.PeerRuntime{{Runtime: rt, Capabilities: d.Capabilities(), Models: *modelsOf(d), Engine: engineOf(d)}}
}

// peerRuntimeCapabilities is what a peer driver holds about the ONE runtime a
// create names (muster #460): the row of its table (peerRuntimesOf) for that
// runtime id, from what the driver already holds and without a network call.
//
// Capabilities() on a peer driver is the first row of the peer's table, not the
// runtime a body names, so a check that wants "what can the runtime this create
// is for do" must come here instead.
//
// A runtime the table does not list answers as one nobody has reached: the
// assumed floor, which says "unknown", never "incapable" (§4.3, D3), so the
// check passes through and the peer — which resolves the runtime itself and is
// the only party that knows whether it has it, up, right now — makes the call.
// The table lists only what the peer could use when it last answered, and a
// refusal made on a cache that has since moved would put this machine between
// the caller and a runtime that works.
func peerRuntimeCapabilities(d driver.Driver, rt fleet.RuntimeId) fleet.DriverCapabilities {
	for _, row := range peerRuntimesOf(d) {
		if row.Runtime == rt {
			return row.Capabilities
		}
	}
	var floor fleet.DriverCapabilities
	floor.DeadlineMs = d.Capabilities().DeadlineMs
	return floor.Assumed()
}

// driverSummary is one row of GET /v1/health's `drivers`: an enabled runtime
// on this machine. Status, Cause and Reason mean what they mean on a
// GET /v1/runtimes row (muster #297, #300): an enabled runtime with no working
// driver is listed too, with its cause, rather than being absent — absence on
// this surface reads as "never enabled".
type driverSummary struct {
	Machine      fleet.MachineId          `json:"machine"`
	Runtime      fleet.RuntimeId          `json:"runtime"`
	Capabilities fleet.DriverCapabilities `json:"capabilities"`
	Status       fleet.RuntimeStatus      `json:"status,omitempty"`
	Cause        fleet.UnavailableCause   `json:"cause,omitempty"`
	Reason       string                   `json:"reason,omitempty"`
}

// driverSummaries lists registered drivers first, then enabled runtimes with
// no driver, each group in runtime-id order — the order GET /v1/runtimes uses,
// so a reader that takes the first row never takes an unavailable one.
func (s *Service) driverSummaries(ctx context.Context) []driverSummary {
	rows := s.localRuntimeRows(ctx)
	out := make([]driverSummary, 0, len(rows))
	for _, row := range rows {
		out = append(out, driverSummary{
			Machine: row.Machine, Runtime: row.Runtime, Capabilities: row.Capabilities,
			Status: row.Status, Cause: row.Cause, Reason: row.Reason,
		})
	}
	return out
}

// counterSnapshot answers #9: a driver's own counters, read through
// driver.CounterReporter, keyed by runtime rather than merged into one flat
// map. Two local drivers are already possible (RegisterLocalDriver has no
// limit of one), and a name collision between them silently merging two
// different facts into one count would be a worse bug than the one this
// registry exists to prevent — see counters.go's own reasoning for why a
// count that cannot be told apart from another is not a count.
//
// A driver that does not implement the interface is left out entirely,
// never given a zeroed entry: an empty map would claim "nothing happened"
// about a driver that was never asked, which is not the same statement as
// #9's own distinction between "not measured" and "cannot be measured".
func (s *Service) counterSnapshot() map[fleet.RuntimeId]map[string]int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[fleet.RuntimeId]map[string]int64, len(s.local))
	for rt, d := range s.local {
		reporter, ok := d.(driver.CounterReporter)
		if !ok {
			continue
		}
		out[rt] = reporter.Counters()
	}
	return out
}

// recreationHealth is one runtime's entry under `needsRecreation` on GET /v1/health
// (muster #510): what the last start of the service cost in sessions that could not
// be relaunched for want of their callers' environment. Two counts and nothing that
// names a session, a directory or a variable.
type recreationHealth struct {
	// LeftAtStart is how many sessions the start left listed `unknown`, needing
	// re-creation. Fixed until the next start.
	LeftAtStart int `json:"leftAtStart"`
	// StillWaiting is how many of those are still so: a revive or a close takes a
	// session out of it, so it falls from LeftAtStart towards zero.
	StillWaiting int `json:"stillWaiting"`
}

// recreationSnapshot answers #510: what each local driver's last start left needing
// re-creation, read through driver.RecreationReporter and keyed by runtime like
// counterSnapshot.
//
// A driver that does not implement the interface is left out, and so is one whose
// last start left nothing: "nothing to count" is reported as absence, the same as a
// machine that never used a feature, so a monitor that polls health and finds the key
// knows something was left. It is nil, not an empty map, when no driver has anything,
// so the key is absent from the response and a build with a runtime that never
// restarts anything answers exactly as it did before. Zero is never reported as a
// reading: a session revived or closed after the start leaves LeftAtStart above zero
// and StillWaiting at zero, which is the entry a monitor wants to see go quiet.
func (s *Service) recreationSnapshot() map[fleet.RuntimeId]recreationHealth {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out map[fleet.RuntimeId]recreationHealth
	for rt, d := range s.local {
		reporter, ok := d.(driver.RecreationReporter)
		if !ok {
			continue
		}
		left, waiting := reporter.NeedingRecreation()
		if left <= 0 {
			continue
		}
		if waiting < 0 {
			waiting = 0
		}
		if waiting > left {
			waiting = left
		}
		if out == nil {
			out = map[fleet.RuntimeId]recreationHealth{}
		}
		out[rt] = recreationHealth{LeftAtStart: left, StillWaiting: waiting}
	}
	return out
}

// ErrAmbiguousSession documents the finding recorded in the root package's
// doc comment: the single-session URL shape (api-http.md §3.3) carries no
// runtime segment, but SessionRef.ID is scoped to (machine, runtime), not
// machine alone (session-abstraction.md §2.2). Two runtimes on one machine
// can legally reuse the same id.
//
// It is also the OLDER behaviour a configured default runtime exists to
// relieve callers of (muster issue #60): absent a default, this is
// still exactly what a caller gets whenever resolution genuinely cannot
// name one driver — the config file's own "nothing here has a default; an
// absent value means the older behaviour" carried one level down.
var ErrAmbiguousSession = errors.New("service: more than one local runtime is registered; pass ?runtime= to disambiguate (api-http.md §3.3)")

// runtimeResolution records HOW resolveSessionDriver picked a driver, so a
// caller that named its own runtime and a caller that got the machine's
// configured default are not rendered alike (§5.7; muster issue #60
// guardrail 2). Only resolvedDefault is a genuine guess wearing a
// configuration's authority — the other three are exactly as trustworthy as
// a caller naming its own runtime, because each is either the caller's own
// word or a fact this machine just confirmed.
type runtimeResolution string

const (
	resolvedExplicit  runtimeResolution = "explicit"  // caller passed ?runtime=
	resolvedSole      runtimeResolution = "sole"      // exactly one local driver is registered at all
	resolvedExistence runtimeResolution = "existence" // exactly one registered driver affirmed it holds this id
	resolvedDefault   runtimeResolution = "default"   // configured default, used only as a genuine-miss tiebreak
	resolvedPeer      runtimeResolution = "peer"      // routed to a peer machine — the default never applies (§13.1)
)

// resolveSessionDriver finds the Driver responsible for an existing or
// about-to-be-created session addressed by (machine, id, runtimeHint).
//
// id is the session's id when one is already being addressed — every
// endpoint but create. It is empty for create, where nothing exists yet to
// search local drivers FOR. Threading it through is what makes
// existence-first resolution possible at all: a version of this function
// that never saw the id (the shape this had before muster issue #60)
// had nothing to check registered drivers against, and could only guess or
// refuse.
//
//   - machine == a configured peer: that peer's single remote driver
//     handles it — the peer resolves its own runtimes locally, and this
//     service never recurses into asking the peer to disambiguate (§13.1).
//     The machine-local default configured here NEVER reaches this branch:
//     applying it to a peer would make one bare id mean different sessions
//     depending on which machine answered, exactly the fork §7.1's
//     (machine, id) addressing exists to prevent.
//
//   - machine == self, runtimeHint given: routes directly to that local
//     driver. The caller named its runtime; nothing here second-guesses it.
//
//   - machine == self, runtimeHint empty, exactly one local driver
//     registered: that driver, unambiguously — the case that held for this
//     whole repository's life before a second local driver existed to
//     register.
//
//   - machine == self, runtimeHint empty, more than one local driver
//     registered: EXISTENCE FIRST, DEFAULT AS TIEBREAK (muster #60).
//     A nonempty id is probed against every registered local driver
//     (probeHolders: the driver's cheap driver.SessionProber answer where it
//     has one, else its State()) — ErrNoSuchSession is a driver's
//     affirmative "I have never had this id" (errors.go) — and:
//
//     exactly one driver affirms it     -> that driver, full stop,
//     REGARDLESS of the configured
//     default (guardrail 3: a default
//     naming runtime A must never
//     steer a bare id that plainly
//     belongs to runtime B into a
//     false not_found).
//     more than one driver affirms it   -> refused, naming every runtime
//     that claims the id. §5.4
//     already requires consensus
//     before acting on a recycled id;
//     two runtimes claiming the same
//     one is exactly that case, and it
//     is surfaced rather than
//     silently resolved.
//     any driver's probe is inconclusive
//     (fails for a reason other than
//     "never had this id") and nothing
//     else affirms it                   -> refused rather than guessed. An
//     inconclusive driver might be the
//     one actually holding the id, and
//     defaulting past it is the same
//     false-absence guardrail 3
//     forbids.
//     every driver affirmatively
//     confirms absence                  -> a genuine miss, the same shape
//     create's own ambiguous case has
//     (there is equally nothing here
//     to route TO) — falls to the
//     configured default, or
//     ErrAmbiguousSession absent one.
//
//     id == "" (create) skips the probe outright and goes straight to that
//     same genuine-miss handling: the configured default when ambiguous, or
//     ErrAmbiguousSession absent one.
func (s *Service) resolveSessionDriver(ctx context.Context, req fleet.Request, machine fleet.MachineId, id string, runtimeHint fleet.RuntimeId, callerDeadline time.Duration) (driver.Driver, fleet.RuntimeId, runtimeResolution, *fleet.Error) {
	target, ferr := s.resolveSession(ctx, req, addressQuery{
		Machine:  machine,
		Address:  id,
		Runtime:  runtimeHint,
		Deadline: callerDeadline,
		// Names off: this is the exact-id entry point create and the
		// internal callers (holds, waiting, closer, relaunch) keep. A hold
		// must never be re-pointed by an earlier name (muster #871).
	})
	if ferr != nil {
		return nil, "", "", ferr
	}
	return target.Driver, target.Runtime, target.Via, nil
}

// probeHolders asks every candidate local driver, individually, whether it
// has ever had id — the affirmative signal ErrNoSuchSession's own doc
// comment names ("a read whose id the machine has never had"). Run with the
// service lock already released by the caller; a probe may reach a real
// substrate.
//
// Returns two disjoint sets. holders affirmatively HAVE the id — their
// State() succeeded, or a driver.SessionProber said so without a state read
// (muster #728). inconclusive could not be asked at all: State() failed
// for a reason OTHER than "never had it" AND other than "can never have it"
// (unreachable, past its deadline, or any other transient failure).
// resolveSessionDriver treats those very differently — see its own doc
// comment — because an inconclusive driver is not evidence of absence,
// only evidence that this probe could not reach a verdict.
//
// A driver answering driver.ErrUnsupported is neither: it is not affirming
// the id (it has no notion of "having" anything), and it is not merely
// unreachable right now — ErrUnsupported's own doc comment (internal/driver)
// says this is a statement about the SUBSTRATE, permanent, true again on
// retry. muster issue #63 measured what conflating the two costs: one
// runtime being temporarily unreachable poisoned resolution for every
// runtime on the machine, including ones that structurally never held
// anything and never will. Such a driver is folded into the same "not this
// one" outcome as ErrNoSuchSession, leaving inconclusive to mean only what
// #60 built it to mean.
//
// A driver that holds the id in its own record (driver.RecordHolder) is a
// holder, and is taken as one WITHOUT being asked (muster #473, #673). Its
// runtime is the thing that is broken, so "inconclusive" would send the caller
// away from the one driver that knows the session — most visibly for a close,
// which is the way a broken session is removed. Reading the record before asking
// any runtime also keeps resolving and reading within one caller deadline: a
// silent driver's State would spend a deadline of its own, and a bare-id read on
// a machine with several runtimes would then answer a plain `unreachable` that
// names the machine instead of the runtime (#673). A close racing this probe
// cannot turn such a driver into "could not be asked": its record is read first,
// and the read that follows answers not_found.
//
// This is read from the returned sentinel rather than from
// fleet.DriverCapabilities, and that is a real gap rather than a
// preference: DriverCapabilities has no field for "this driver can never
// hold a session". ObservesState looks like a candidate but is not one — it
// is false for the tmux driver too, where it describes fidelity (inferred
// vs. observed) on a driver whose State() answers plenty of ids, never
// "this operation always fails here". Nothing on DriverCapabilities
// currently distinguishes a driver that answers from one that cannot
// participate in this operation at all, so there is no honest way to know
// this before the call. Adding such a field is future work, out of #63's
// scope, and would let this branch be removed at that call site instead of
// only at this comment.
func (s *Service) probeHolders(ctx context.Context, req fleet.Request, local map[fleet.RuntimeId]driver.Driver, id string, also []string, callerDeadline time.Duration) (holders, inconclusive map[fleet.RuntimeId]driver.Driver, reads map[fleet.RuntimeId]sessionAnswer) {
	holders = make(map[fleet.RuntimeId]driver.Driver)
	inconclusive = make(map[fleet.RuntimeId]driver.Driver)
	reads = make(map[fleet.RuntimeId]sessionAnswer)
	ref := fleet.SessionRef{Machine: s.self, ID: id}
	// #730: a probe's state read is counted as a probe, unless a loop of the
	// service's own is the one resolving.
	ctx = driver.WithPassReason(ctx, driver.PassProbe)
	// muster #673: first pass, no runtime asked. A driver whose own record holds
	// id is the holder; the read probe below runs for the other drivers only.
	for rt, d := range local {
		if h, ok := d.(driver.RecordHolder); ok && h.Holds(id) {
			holders[rt] = d
		}
	}
	for rt, d := range local {
		if _, known := holders[rt]; known {
			continue
		}
		deadline := effectiveDeadline(d.Capabilities().DeadlineMs, callerDeadline)
		callCtx, cancel := context.WithTimeout(ctx, deadline)
		// muster #728: a driver that can say "held" cheaply is asked that first.
		// Without that yes, the read below answers as before, on the same
		// deadline, so a silent runtime costs one deadline and not two.
		if p, ok := d.(driver.SessionProber); ok && p.ProbeSession(callCtx, req, ref) {
			cancel()
			holders[rt] = d
			continue
		}
		// muster #876: a driver that can answer about one address in one pass
		// (and confirm the names asked for in also) is read that way; the
		// reads it leaves behind are what resolveSession confirms a name with.
		if r, ok := d.(driver.SessionReader); ok {
			read, err := r.ReadSession(callCtx, req, ref, also)
			cancel()
			reads[rt] = sessionAnswer{Read: read, Err: err}
			switch {
			case err == nil && read.Session != nil:
				holders[rt] = d
			case err == nil:
				// Session nil, err nil: the id has ended (`dead`) on this
				// runtime, so the runtime is still the one that holds its
				// record (muster #871). A `State` that answers `dead` makes a
				// holder the same way; leaving it out here made an ended id on
				// a non-default runtime resolve as ambiguous or as the wrong
				// runtime. resolveByName filters the dead ones back out with
				// deadAnswer.
				holders[rt] = d
			case errors.Is(err, fleet.ErrNoSuchSession):
				// Affirmatively absent from this driver — belongs to neither
				// set; §5.7's "absence and failure are different answers"
				// applied to a routing decision instead of a read.
			case errors.Is(err, driver.ErrUnsupported):
				// Structurally incapable of ever holding a session (see the
				// doc comment above) — the firm "not mine" ErrNoSuchSession
				// would have meant, had this driver a notion of sessions to
				// have never had one of. Belongs to neither set, same as the
				// case above and for the same reason.
			default:
				// muster #473: a driver that answers with a transient failure
				// is "could not be asked", not evidence of absence.
				inconclusive[rt] = d
			}
			continue
		}
		st, err := d.State(callCtx, req, ref)
		cancel()
		reads[rt] = sessionAnswer{Read: driver.SessionRead{State: st}, Err: err, FromState: true}
		switch {
		case err == nil:
			holders[rt] = d
		case errors.Is(err, fleet.ErrNoSuchSession):
			// Affirmatively absent from this driver — belongs to neither
			// set; §5.7's "absence and failure are different answers"
			// applied to a routing decision instead of a read.
		case errors.Is(err, driver.ErrUnsupported):
			// Structurally incapable of ever holding a session (see the
			// doc comment above) — the firm "not mine" ErrNoSuchSession
			// would have meant, had this driver a notion of sessions to
			// have never had one of. Belongs to neither set, same as the
			// case above and for the same reason.
		default:
			// muster #473: a driver that answers with a transient failure is
			// "could not be asked", not evidence of absence.
			inconclusive[rt] = d
		}
	}
	return holders, inconclusive, reads
}

// runtimeNames returns the sorted runtime ids of m, for an error message a
// caller can act on without depending on Go map iteration order.
func runtimeNames(m map[fleet.RuntimeId]driver.Driver) []string {
	out := make([]string, 0, len(m))
	for rt := range m {
		out = append(out, string(rt))
	}
	sort.Strings(out)
	return out
}
