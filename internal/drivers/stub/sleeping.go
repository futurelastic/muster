package stub

import (
	"context"
	"fmt"
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// SleepingDriver is a driver.Driver that keeps sessions and their engine state
// in memory, and can stop an engine when a session is idle and start it again on
// the next message (muster #1026). It exists so the sleep contract can be tested
// over HTTP without a real engine: the zero-value Driver above answers
// ErrUnsupported for every operation, which many service tests rely on, so this
// is a separate type and not a mode of that one.
//
// It is not a runtime. It runs no process; "the engine" is a status this driver
// moves between awake, waking and asleep. It declares `sleep` true unless
// CannotSleep is set, and records the spec every create was handed so a test can
// read what reached it.
type SleepingDriver struct {
	// Machine is stamped on the sessions and events this driver reports. Empty
	// is filled in by the service, which knows the machine it is running on.
	Machine fleet.MachineId

	// DeadlineMs is what Capabilities reports. Zero or negative falls back to
	// defaultDeadlineMs, as on the zero-value Driver.
	DeadlineMs int64

	// CannotSleep makes the driver declare `sleep: false` (muster #1026) while
	// still creating sessions: the runtime cannot be told a sleep time, and a
	// create naming one is refused before the driver is asked. Used by the
	// service tests for "every present runtime refuses".
	CannotSleep bool

	// StopsIdle makes StopsIdleEngines report true: a driver that does not
	// declare `sleep` but stops idle engines by a setting of its own (as
	// opencode's idle stop does). Used for the `never`-under-`longest` bound.
	StopsIdle bool

	mu       sync.Mutex
	now      time.Time
	sessions map[string]*sleepingSession
	order    []string
	creates  int
	lastSpec fleet.SessionSpec

	subs   map[*sleepSub]struct{}
	cursor int64
}

// sleepingSession is one in-memory session and where its engine is.
type sleepingSession struct {
	id         string
	name       string
	spec       fleet.SessionSpec
	sleepAfter fleet.SleepAfter
	engine     string
	since      time.Time

	// sleepAt is when an awake engine is due to stop (zero = nothing scheduled).
	// Set when an answer finishes, cleared when the session is woken.
	sleepAt time.Time
	// wakes counts how many times this session's engine has been started by a
	// message.
	wakes int
	// closed marks a session that has been closed; it is removed from the map.
	closed bool
}

var _ driver.Driver = (*SleepingDriver)(nil)

func (d *SleepingDriver) deadline() int64 {
	if d.DeadlineMs > 0 {
		return d.DeadlineMs
	}
	return defaultDeadlineMs
}

func (d *SleepingDriver) clock() time.Time {
	if d.now.IsZero() {
		d.now = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	return d.now
}

// Capabilities declares what a sleeping engine driver can do. It creates,
// lists, states, sends, responds, interrupts, renames and closes sessions, and
// declares `sleep` true unless CannotSleep is set.
func (d *SleepingDriver) Capabilities() fleet.DriverCapabilities {
	return fleet.DriverCapabilities{
		ObservesState:          true,
		Sleep:                  fleet.Declared(!d.CannotSleep),
		Renames:                fleet.Declared(true),
		SupportsResume:         true,
		Relaunches:             fleet.Declared(false),
		SupportsPin:            fleet.PinSupport{},
		ReadsTurns:             fleet.Declared(false),
		ReadsRecord:            fleet.Declared(false),
		ReportsConversation:    fleet.Declared(false),
		SupportsAgentSpec:      fleet.Declared(false),
		AgentSpecParts:         &fleet.AgentSpecParts{},
		Respond:                &fleet.RespondSupport{Kinds: nil, Unclassified: true},
		PermissionModeChange:   &fleet.PermissionModeChangeSupport{},
		ObservesControlChannel: false,
		DeadlineMs:             d.deadline(),
		Source:                 fleet.CapabilitiesObserved,
	}
}

// StopsIdleEngines reports whether this driver stops idle engines by a setting
// of its own (muster #1026). Implements driver.IdleStopper.
func (d *SleepingDriver) StopsIdleEngines() bool { return d.StopsIdle }

func (d *SleepingDriver) machine() fleet.MachineId {
	if d.Machine != "" {
		return d.Machine
	}
	return "stub"
}

// Create starts a session in memory, engine awake. A create naming a sleep time
// on a CannotSleep driver is refused, exactly as a real runtime would.
func (d *SleepingDriver) Create(ctx context.Context, req fleet.Request, key string, spec fleet.SessionSpec) (fleet.Session, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if spec.Cwd == "" {
		return fleet.Session{}, &fleet.Error{Kind: fleet.ErrorInvalid, Message: "create: cwd is required", Machine: d.machine()}
	}
	if d.CannotSleep && spec.SleepAfter.IsSleepTime() {
		return fleet.Session{}, &fleet.Error{Kind: fleet.ErrorUnsupported, Reason: fleet.ReasonSleepUnsupported,
			Message: "this runtime cannot stop and start its engine for idleness", Machine: d.machine()}
	}
	d.creates++
	d.lastSpec = spec
	if d.sessions == nil {
		d.sessions = map[string]*sleepingSession{}
	}
	id := fmt.Sprintf("sleepy-%d", d.creates)
	s := &sleepingSession{
		id: id, name: spec.Name, spec: spec, sleepAfter: spec.SleepAfter,
		engine: fleet.EngineAwake, since: d.clock(),
	}
	if s.name == "" {
		s.name = id
	}
	d.sessions[id] = s
	d.order = append(d.order, id)
	return d.sessionOf(s), nil
}

// SetSleep changes how long the session's engine may stay idle before it stops.
// Implements driver.Sleeper.
func (d *SleepingDriver) SetSleep(ctx context.Context, req fleet.Request, ref fleet.SessionRef, after fleet.SleepAfter) (fleet.Ack, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	s, ok := d.sessions[ref.ID]
	if !ok {
		return fleet.Ack{}, fleet.ErrNoSuchSession
	}
	s.sleepAfter = after
	if !after.IsSleepTime() {
		s.sleepAt = time.Time{}
	}
	d.publishStateLocked(s)
	return fleet.Ack{Accepted: true}, nil
}

// Send delivers a message. A sleeping session is woken: the engine goes waking,
// and awake when a test calls FinishWake. A read never does this.
func (d *SleepingDriver) Send(ctx context.Context, req fleet.Request, ref fleet.SessionRef, text string, opts driver.SendOptions) (fleet.DeliveryReceipt, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	s, ok := d.sessions[ref.ID]
	if !ok {
		return fleet.DeliveryReceipt{}, fleet.ErrNoSuchSession
	}
	switch s.engine {
	case fleet.EngineAsleep:
		s.engine = fleet.EngineWaking
		s.since = d.clock()
		s.wakes++
		s.sleepAt = time.Time{}
		d.publishStateLocked(s)
		return fleet.DeliveryReceipt{Outcome: fleet.OutcomeQueued}, nil
	case fleet.EngineWaking:
		return fleet.DeliveryReceipt{Outcome: fleet.OutcomeQueued}, nil
	default:
		return fleet.DeliveryReceipt{Outcome: fleet.OutcomeSubmitted}, nil
	}
}

// Respond answers a prompt. A session whose engine is asleep has no turn or
// question open, so this is refused; it never wakes the engine.
func (d *SleepingDriver) Respond(ctx context.Context, req fleet.Request, ref fleet.SessionRef, resp fleet.Response) (fleet.DeliveryReceipt, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	s, ok := d.sessions[ref.ID]
	if !ok {
		return fleet.DeliveryReceipt{}, fleet.ErrNoSuchSession
	}
	if s.engine != fleet.EngineAwake {
		return fleet.DeliveryReceipt{Outcome: fleet.OutcomeRefused,
			Reason: "the session's engine is asleep; it has no question open"}, nil
	}
	return fleet.DeliveryReceipt{Outcome: fleet.OutcomeSubmitted}, nil
}

// State reads a session's state. It is pure: it never wakes an engine.
func (d *SleepingDriver) State(ctx context.Context, req fleet.Request, ref fleet.SessionRef) (fleet.SessionState, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	s, ok := d.sessions[ref.ID]
	if !ok {
		return fleet.SessionState{}, fleet.ErrNoSuchSession
	}
	return d.stateOf(s), nil
}

// Interrupt is accepted and wakes nothing: a sleeping session has no turn
// running.
func (d *SleepingDriver) Interrupt(ctx context.Context, req fleet.Request, ref fleet.SessionRef) (fleet.Ack, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.sessions[ref.ID]; !ok {
		return fleet.Ack{}, fleet.ErrNoSuchSession
	}
	return fleet.Ack{Accepted: true}, nil
}

// Close removes a session and announces it closed.
func (d *SleepingDriver) Close(ctx context.Context, req fleet.Request, ref fleet.SessionRef) (fleet.Ack, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	s, ok := d.sessions[ref.ID]
	if !ok {
		return fleet.Ack{}, fleet.ErrNoSuchSession
	}
	s.closed = true
	delete(d.sessions, ref.ID)
	d.publishLocked(fleet.Event{Kind: fleet.EventSessionClosed,
		Payload: fleet.SessionStatePayload{Ref: fleet.SessionRef{Machine: d.machine(), ID: s.id}, State: d.stateOf(s)}})
	return fleet.Ack{Accepted: true}, nil
}

// Discard is unsupported: this fake has no composer.
func (d *SleepingDriver) Discard(ctx context.Context, req fleet.Request, ref fleet.SessionRef, expectDigest string, opts driver.DiscardOptions) (fleet.Ack, error) {
	return fleet.Ack{}, driver.ErrUnsupported
}

// Rename changes the session's name; its sleep time is kept with the session.
func (d *SleepingDriver) Rename(ctx context.Context, req fleet.Request, ref fleet.SessionRef, to string) (fleet.RenameAck, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	s, ok := d.sessions[ref.ID]
	if !ok {
		return fleet.RenameAck{}, fleet.ErrNoSuchSession
	}
	s.name = to
	d.publishLocked(fleet.Event{Kind: fleet.EventSessionRenamed,
		Payload: fleet.SessionRenamed{Machine: d.machine(), ID: s.id, Name: to, Corroboration: fleet.RenameAccepted}})
	return fleet.RenameAck{Accepted: true, ID: s.id}, nil
}

// List returns every session (or one, when filter.ID names it). It is pure.
func (d *SleepingDriver) List(ctx context.Context, req fleet.Request, filter driver.ListFilter) (fleet.Collection[fleet.Session], error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]fleet.Session, 0, len(d.sessions))
	for _, id := range d.order {
		s, ok := d.sessions[id]
		if !ok {
			continue
		}
		if filter.ID != "" && filter.ID != s.id {
			continue
		}
		if filter.CwdPrefix != "" && !hasPrefix(string(s.spec.Cwd), filter.CwdPrefix) {
			continue
		}
		out = append(out, d.sessionOf(s))
	}
	src := fleet.SourceStatus{Machine: d.machine(), Status: fleet.SourceOK, ObservedAt: d.clock()}
	col, err := fleet.NewCollection(out, []fleet.SourceStatus{src})
	if err != nil {
		return fleet.Collection[fleet.Session]{}, err
	}
	return col, nil
}

// Subscribe opens an event stream that carries a session.state on each engine
// change and each rename, and a session.closed on a close.
func (d *SleepingDriver) Subscribe(ctx context.Context, req fleet.Request, filter driver.SubscribeFilter) (driver.EventStream, error) {
	sub := &sleepSub{d: d, filter: filter, out: make(chan fleet.Event, 64), done: make(chan struct{})}
	d.mu.Lock()
	if d.subs == nil {
		d.subs = map[*sleepSub]struct{}{}
	}
	d.subs[sub] = struct{}{}
	d.mu.Unlock()
	return sub, nil
}

// ---------------------------------------------------------------------------
// Test controls
// ---------------------------------------------------------------------------

// FinishAnswer records that the session's current answer has finished (muster
// #1026): the idle clock starts. A sleep time of "0s" stops the engine at once;
// a longer one stops it when Advance reaches it. `never` and an absent value
// leave it awake.
func (d *SleepingDriver) FinishAnswer(id string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	s, ok := d.sessions[id]
	if !ok || s.engine != fleet.EngineAwake {
		return
	}
	dur, isTime := s.sleepAfter.Duration()
	if !isTime {
		return
	}
	if dur == 0 {
		s.engine = fleet.EngineAsleep
		s.since = d.clock()
		s.sleepAt = time.Time{}
		d.publishStateLocked(s)
		return
	}
	s.sleepAt = d.clock().Add(dur)
}

// Advance moves the fake clock forward, stopping any awake engine whose sleep
// time has passed.
func (d *SleepingDriver) Advance(by time.Duration) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.now = d.clock().Add(by)
	for _, s := range d.sessions {
		if s.engine == fleet.EngineAwake && !s.sleepAt.IsZero() && !d.clock().Before(s.sleepAt) {
			s.engine = fleet.EngineAsleep
			s.since = d.clock()
			s.sleepAt = time.Time{}
			d.publishStateLocked(s)
		}
	}
}

// FinishWake completes a wake: a waking engine becomes awake. Returns whether
// the session was waking.
func (d *SleepingDriver) FinishWake(id string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	s, ok := d.sessions[id]
	if !ok || s.engine != fleet.EngineWaking {
		return false
	}
	s.engine = fleet.EngineAwake
	s.since = d.clock()
	d.publishStateLocked(s)
	return true
}

// Engine reports a session's engine status, for a test.
func (d *SleepingDriver) Engine(id string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if s, ok := d.sessions[id]; ok {
		return s.engine
	}
	return ""
}

// Wakes reports how many times a session's engine has been started by a message.
func (d *SleepingDriver) Wakes(id string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	if s, ok := d.sessions[id]; ok {
		return s.wakes
	}
	return 0
}

// Creates reports how many creates reached this driver, so a test can prove a
// refused create never got here.
func (d *SleepingDriver) Creates() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.creates
}

// LastCreateSpec is the spec of the most recent create, so a test can read what
// sleepAfter value reached the driver.
func (d *SleepingDriver) LastCreateSpec() fleet.SessionSpec {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.lastSpec
}

// SleepAfterOf reports the value in effect for a session.
func (d *SleepingDriver) SleepAfterOf(id string) fleet.SleepAfter {
	d.mu.Lock()
	defer d.mu.Unlock()
	if s, ok := d.sessions[id]; ok {
		return s.sleepAfter
	}
	return ""
}

// IDs lists the open session ids, in creation order.
func (d *SleepingDriver) IDs() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]string, 0, len(d.sessions))
	for _, id := range d.order {
		if _, ok := d.sessions[id]; ok {
			out = append(out, id)
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// Internals
// ---------------------------------------------------------------------------

func (d *SleepingDriver) sessionOf(s *sleepingSession) fleet.Session {
	at := s.since
	sess := fleet.Session{
		SessionRef: fleet.SessionRef{Machine: d.machine(), ID: s.id, Name: s.name},
		Runtime:    s.spec.Runtime,
		Cwd:        s.spec.Cwd,
		StartedAt:  &at,
		State:      d.stateOf(s),
		// This driver can sleep, so it reports the sleep time in effect — a
		// duration or `never` — and only empty when nobody has named one. A
		// driver that CANNOT sleep reports `never` alone (see opencode).
		SleepAfter: s.sleepAfter,
	}
	return sess
}

func (d *SleepingDriver) stateOf(s *sleepingSession) fleet.SessionState {
	since := s.since
	st := fleet.SessionState{
		Status:     fleet.StatusIdle,
		Confidence: fleet.ConfidenceObserved,
		Since:      &since,
		Engine:     &fleet.EngineState{Status: s.engine, Since: &since},
	}
	switch s.engine {
	case fleet.EngineAsleep:
		st.Evidence = "the session's engine is stopped; a message starts it again (#1026)"
	case fleet.EngineWaking:
		st.Evidence = "the session's engine is starting to take a message (#1026)"
	default:
		st.Evidence = "the session's engine is running (#1026)"
	}
	return st
}

// publishStateLocked announces a session.state for s. The caller holds d.mu.
func (d *SleepingDriver) publishStateLocked(s *sleepingSession) {
	d.publishLocked(fleet.Event{Kind: fleet.EventSessionState,
		Payload: fleet.SessionStatePayload{Ref: fleet.SessionRef{Machine: d.machine(), ID: s.id}, State: d.stateOf(s)}})
}

// publishLocked hands ev to every subscription whose filter admits it. The
// caller holds d.mu.
func (d *SleepingDriver) publishLocked(ev fleet.Event) {
	d.cursor++
	ev.Cursor = d.cursor
	ev.Epoch = "stub"
	ev.Machine = d.machine()
	for sub := range d.subs {
		ref, _ := ev.Payload.(fleet.SessionStatePayload)
		if ref.Ref.ID != "" && !sub.filter.Matches(ref.Ref.ID, "") {
			continue
		}
		if rn, ok := ev.Payload.(fleet.SessionRenamed); ok && !sub.filter.Matches(rn.ID, "") {
			continue
		}
		sub.push(ev)
	}
}

// sleepSub is one open subscription. It buffers a bounded number of events and
// drops the oldest when a caller is not reading, so a wedged test cannot block a
// publish.
type sleepSub struct {
	d      *SleepingDriver
	filter driver.SubscribeFilter
	out    chan fleet.Event
	done   chan struct{}
	once   sync.Once
}

func (s *sleepSub) push(ev fleet.Event) {
	select {
	case s.out <- ev:
	case <-s.done:
	default:
		select {
		case <-s.out:
		default:
		}
		select {
		case s.out <- ev:
		default:
		}
	}
}

func (s *sleepSub) Next(ctx context.Context) (fleet.Event, error) {
	select {
	case ev := <-s.out:
		return ev, nil
	case <-s.done:
		return fleet.Event{}, driver.ErrUnsupported
	case <-ctx.Done():
		return fleet.Event{}, ctx.Err()
	}
}

func (s *sleepSub) Close() error {
	s.once.Do(func() {
		s.d.mu.Lock()
		delete(s.d.subs, s)
		s.d.mu.Unlock()
		close(s.done)
	})
	return nil
}

func hasPrefix(s, prefix string) bool {
	return len(s) >= len(prefix) && s[:len(prefix)] == prefix
}
