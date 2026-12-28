package service

import (
	"context"
	"log"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/logtext"
)

// The closer — muster #694.
//
// A client that drives many sessions used to decide by itself when a finished
// or forgotten one should be closed: scan the whole list, re-read it to verify
// each close, refuse the close when the list came back incomplete. This service
// already owns every session's state and sees each change as it happens, so the
// rule is applied here and costs no scan.
//
// # The rule
//
//   - A session carrying `done` (labels.go, LabelDone) that has been quiet for
//     doneIdle is closed, reason `done`.
//   - A session carrying `idle-close=<minutes>` that has been quiet that long is
//     closed, reason `idle-lease`. Without the label nothing changes.
//   - "Quiet" starts where one rule says (quietStart), and a time the service
//     does not know is never read as quiet:
//     1. last activity is the later of the last accepted input and the last time
//     the service saw the session working or starting (an event, or its own
//     reading);
//     2. a known turn end (state.usage.lastTurn.at) not earlier than that starts
//     the clock — a session that reports its turns is read so, restart or not;
//     3. otherwise it starts at the first moment after the last activity that the
//     service saw the session not working, and until it has seen that —
//     the current reading counts — nothing is closed;
//     4. with no turn end, input or work ever seen, it starts at the later of the
//     label's last change and the moment this process first followed the
//     session (and not before the session was seen not working);
//     5. `unknown` is neither working nor quiet and never starts the clock.
//     So a restart, or a runtime that cannot read its turn figures yet, costs at
//     most one more quiet period; it can never close a session a minute after
//     its work ended.
//   - Never closed, whatever the labels say, when at close time the session has
//     a `keep` label; input this service holds; a pending prompt, unsent text or
//     a permission dialog; work in progress; or (for `done`) a last turn that
//     ended, or that the service saw working, more than 15 minutes after the
//     `done` time — a person typing into it directly (input the service accepts
//     clears `done`, so work after it is not that).
//     That last veto belongs to `done` alone: a session that also carries
//     `idle-close` is then judged by its lease, every other veto still applying.
//
// # Why it costs nothing while idle, and little when busy
//
// The loop exists only while some session carries `done` or `idle-close`: a
// label change starts it (publishLabels) and a pass that finds no candidate ends
// it, so a machine with nothing to close runs nothing, the same shape as the
// holds loop. A pass reads the label store, which is memory, and asks a driver
// about a session only when that session is DUE by what the service already
// knows — the activity it saw go by on the event plane, and the input it
// accepted. A due session costs one single-session State read, and a session
// that read as not closable is not read again until a backed-off time. The one
// exception is a session whose turn end the service cannot read: no event lane
// runs while nobody listens, so only the closer's own reading can show such a
// session working, and it is read on every pass — a turn typed straight into
// the terminal that is running at any pass is seen, and the clock still starts
// where quietStart says. Nothing here ever lists the fleet.
//
// # Reasons on the feed
//
// The driver publishes session.closed when the session disappears and does not
// know why. The closer writes the reason down before it asks the driver to
// close, and drainStream stamps it onto the frame (Reason, Principal).

// CloserMode says what the closer does with a session it judges closable.
type CloserMode string

const (
	// CloserOff never closes anything; the loop never runs.
	CloserOff CloserMode = "off"
	// CloserOn closes.
	CloserOn CloserMode = "on"
	// CloserDryRun judges exactly as CloserOn and records what it would close
	// (GET /v1/health, the log) without closing it.
	CloserDryRun CloserMode = "dry-run"
)

// CloserPrincipal is the principal a close made by the closer is attributed to.
const CloserPrincipal = "muster"

// Closer reasons, the `reason` of the session.closed it causes.
const (
	CloseReasonDone      = "done"
	CloseReasonIdleLease = "idle-lease"
)

const (
	// DefaultDoneIdle is how long a `done` session must be quiet.
	DefaultDoneIdle = 5 * time.Minute
	// DefaultCloserTick is the coarse timer between passes.
	DefaultCloserTick = 30 * time.Second
	// doneDirectTyping is how long after the `done` time a turn may end before it
	// reads as a person typing into the session directly.
	doneDirectTyping = 15 * time.Minute
	// closerRetryMax bounds the back-off after a veto or a failed read.
	closerRetryMax = 10 * time.Minute
	// closeNoteTTL is how long a written-down reason waits for its session.closed.
	closeNoteTTL = 2 * time.Minute
)

// CloserConfig is the closer's server setting.
type CloserConfig struct {
	Mode     CloserMode
	DoneIdle time.Duration // default DefaultDoneIdle
	Tick     time.Duration // default DefaultCloserTick
}

// CloserWouldClose is one session a dry run judged closable.
type CloserWouldClose struct {
	Session string    `json:"session"`
	Reason  string    `json:"reason"`
	At      time.Time `json:"at"`
}

// CloserReport is what GET /v1/health says about the closer.
type CloserReport struct {
	Mode     CloserMode `json:"mode"`
	DoneIdle string     `json:"doneIdle"`
	// WouldClose is filled in dry-run only: the sessions the closer would have
	// closed, newest first, bounded.
	WouldClose []CloserWouldClose `json:"wouldClose,omitempty"`
	// Closed counts the sessions this closer has closed since the service started.
	Closed int `json:"closed"`
}

type closeNote struct {
	reason string
	at     time.Time
}

// activity is what the service knows about one session's recent life.
type activity struct {
	// firstSeen is when this process first followed the session. It is the floor
	// of the quiet clock while no turn and no input is known, and is kept across
	// passes and back-offs for as long as the session carries a closer label.
	firstSeen time.Time
	lastTurn  time.Time
	lastInput time.Time
	// lastWork is the last time this service saw the session `working` or
	// `starting`, by an event or by the closer's own reading.
	lastWork time.Time
	// read is set once a reading of the session has been folded in: until then
	// nothing is known about its turns, so it is read before it is judged due.
	read bool
	// turnEndRead says whether the closer's own latest reading carried a turn end
	// (state.usage.lastTurn). It is set only from the closer's reading, never from
	// an event frame, which need not carry usage (muster #705). A session whose
	// latest reading had no turn end is read on every pass: no event lane runs
	// while nobody listens, so only the closer's own reading can show it working.
	turnEndRead bool
	// turnEndGoneAt is the time of the first closer reading without a turn end
	// after one that had it: the stretch before it was unobserved, so the quiet
	// clock starts no earlier than here (muster #705). Zero while no such reading
	// has happened, and cleared when a reading carries a turn end again.
	turnEndGoneAt time.Time
	// idleSince is the first moment after the last activity (input or work) that
	// this service saw the session neither working nor `unknown`; zero until it
	// has. See quietStart.
	idleSince time.Time
	// retryAt and backoff throttle the driver reads for a session that was due
	// and read as not closable.
	retryAt time.Time
	backoff time.Duration
}

type closerState struct {
	mu       sync.Mutex
	mode     CloserMode
	doneIdle time.Duration
	tick     time.Duration
	now      func() time.Time

	running bool
	closed  bool
	// manual stops kickCloser from starting the loop: a test drives passes itself.
	manual bool
	done   chan struct{}
	wake   chan struct{}

	act    map[string]*activity
	notes  map[string]closeNote
	would  map[string]CloserWouldClose
	nclose int
}

func newCloserState() *closerState {
	return &closerState{
		mode:     CloserOff,
		doneIdle: DefaultDoneIdle,
		tick:     DefaultCloserTick,
		now:      time.Now,
		wake:     make(chan struct{}, 1),
		act:      map[string]*activity{},
		notes:    map[string]closeNote{},
		would:    map[string]CloserWouldClose{},
	}
}

// SetCloser configures the closer (muster #694). Call it once at startup, after
// the label store is loaded: it starts the loop when a session already carries a
// label the closer reads. A zero Mode means off.
func (s *Service) SetCloser(cfg CloserConfig) {
	c := s.closer
	c.mu.Lock()
	switch cfg.Mode {
	case CloserOn, CloserDryRun:
		c.mode = cfg.Mode
	default:
		c.mode = CloserOff
	}
	c.doneIdle = DefaultDoneIdle
	if cfg.DoneIdle > 0 {
		c.doneIdle = cfg.DoneIdle
	}
	c.tick = DefaultCloserTick
	if cfg.Tick > 0 {
		c.tick = cfg.Tick
	}
	c.mu.Unlock()
	s.kickCloser()
}

// closerReport is the health block, nil when the closer is off.
func (s *Service) closerReport() *CloserReport {
	c := s.closer
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.mode == CloserOff {
		return nil
	}
	r := &CloserReport{Mode: c.mode, DoneIdle: c.doneIdle.String(), Closed: c.nclose}
	for _, w := range c.would {
		r.WouldClose = append(r.WouldClose, w)
	}
	sort.Slice(r.WouldClose, func(i, j int) bool { return r.WouldClose[i].At.After(r.WouldClose[j].At) })
	if len(r.WouldClose) > 50 {
		r.WouldClose = r.WouldClose[:50]
	}
	return r
}

// kickCloser starts the loop, or wakes it. Cheap enough to call on every label
// change; it does nothing while the closer is off.
func (s *Service) kickCloser() {
	c := s.closer
	c.mu.Lock()
	if c.closed || c.manual || c.mode == CloserOff {
		c.mu.Unlock()
		return
	}
	select {
	case c.wake <- struct{}{}:
	default:
	}
	if c.running {
		c.mu.Unlock()
		return
	}
	c.running = true
	c.done = make(chan struct{})
	c.mu.Unlock()
	go s.closerLoop()
}

// stopCloser ends the loop and waits for it, so Close is a real end.
func (s *Service) stopCloser() {
	c := s.closer
	c.mu.Lock()
	c.closed = true
	done := c.done
	c.mu.Unlock()
	select {
	case c.wake <- struct{}{}:
	default:
	}
	if done != nil {
		<-done
	}
}

func (s *Service) closerLoop() {
	c := s.closer
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		n := s.closerPass(context.Background())
		c.mu.Lock()
		if c.closed || c.mode == CloserOff || n == 0 {
			c.running = false
			if c.done != nil {
				close(c.done)
			}
			c.mu.Unlock()
			return
		}
		tick := c.tick
		c.mu.Unlock()
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(tick)
		select {
		case <-timer.C:
		case <-c.wake:
		}
	}
}

// closerObserve is fed every event this service stamps. It keeps the activity of
// sessions that carry a closer label current, at the cost of one map lookup, and
// forgets a session that closed.
func (s *Service) closerObserve(ev fleet.Event) {
	c := s.closer
	if ev.Machine != "" && ev.Machine != s.self {
		return
	}
	switch p := ev.Payload.(type) {
	case fleet.SessionStatePayload:
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.mode == CloserOff {
			return
		}
		switch ev.Kind {
		case fleet.EventSessionClosed:
			delete(c.act, p.Ref.ID)
			delete(c.would, p.Ref.ID)
		case fleet.EventSessionState:
			a := c.act[p.Ref.ID]
			if a == nil {
				return // not a session the closer follows
			}
			c.apply(a, p.State, c.now())
		}
	}
}

// apply folds a state reading, taken at now, into an activity record. Callers
// hold c.mu.
func (c *closerState) apply(a *activity, st fleet.SessionState, now time.Time) {
	a.read = true
	if st.Usage != nil && st.Usage.LastTurn != nil && st.Usage.LastTurn.At.After(a.lastTurn) {
		a.lastTurn = st.Usage.LastTurn.At
	}
	switch st.Status {
	case fleet.StatusWorking, fleet.StatusStarting:
		a.lastWork = now
		a.idleSince = time.Time{}
	case fleet.StatusUnknown:
		// Neither working nor quiet: it never starts the clock.
	default:
		if a.idleSince.IsZero() {
			a.idleSince = now
		}
	}
}

// quietStart is the one rule for where a session's quiet clock starts; ok is
// false while it cannot be said yet. A time the service does not know is never
// read as quiet.
//
//  1. Last activity is the later of the last accepted input and the last time
//     the service saw the session working or starting.
//  2. A known turn end that is not earlier than the last activity starts the
//     clock. A session that reports its turns is read exactly so, restart or not.
//     A turn end the closer's latest reading did not carry is not a fact it can
//     read any more and is ignored (muster #705).
//  3. Otherwise the clock starts at the first moment after the last activity
//     that the service saw the session not working (`unknown` is not that);
//     until it has, ok is false and nothing is closed.
//  4. With no turn end, no input and no work ever seen, it starts at the later of
//     the label's last change and the moment this process first followed the
//     session — and not before the session has been seen not working.
//  5. `unknown` is neither working nor quiet: it never starts the clock.
func (a *activity) quietStart(cand closerCandidate) (start time.Time, ok bool) {
	// A turn end the closer can no longer read must not start the clock: the
	// session could be working with nobody looking (muster #705).
	lastTurn := a.lastTurn
	if !a.turnEndRead {
		lastTurn = time.Time{}
	}
	lastActivity := latest(a.lastInput, a.lastWork)
	if lastActivity.IsZero() {
		if !lastTurn.IsZero() {
			return a.clampQuiet(lastTurn), true
		}
		if a.idleSince.IsZero() {
			return time.Time{}, false // only `unknown` so far: it never starts the clock
		}
		return a.clampQuiet(latest(latest(cand.updatedAt, a.firstSeen), a.idleSince)), true
	}
	if !lastTurn.IsZero() && !lastTurn.Before(lastActivity) {
		return a.clampQuiet(lastTurn), true
	}
	if !a.idleSince.IsZero() {
		return a.clampQuiet(a.idleSince), true
	}
	return time.Time{}, false
}

// clampQuiet raises a quiet start to the reading that lost the turn end: the
// stretch before that reading was unobserved, so it cannot be read as quiet
// (muster #705).
func (a *activity) clampQuiet(t time.Time) time.Time {
	if !a.turnEndGoneAt.IsZero() && t.Before(a.turnEndGoneAt) {
		return a.turnEndGoneAt
	}
	return t
}

// noteInput records that this service accepted input for a session: new work,
// so the quiet clock restarts.
func (s *Service) noteInput(id string) {
	c := s.closer
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.mode == CloserOff {
		return
	}
	a := c.act[id]
	if a == nil {
		a = &activity{firstSeen: c.now()}
		c.act[id] = a
	}
	a.lastInput = c.now()
	a.idleSince = time.Time{}
	a.retryAt = time.Time{}
	a.backoff = 0
}

// takeCloseNote returns the reason the closer wrote down for a session, once.
func (s *Service) takeCloseNote(id string) (string, bool) {
	c := s.closer
	c.mu.Lock()
	defer c.mu.Unlock()
	n, ok := c.notes[id]
	if !ok {
		return "", false
	}
	delete(c.notes, id)
	return n.reason, true
}

// annotateClosed stamps the reason onto a local session.closed frame the closer
// caused. Any other frame passes unchanged.
func (s *Service) annotateClosed(ev fleet.Event) fleet.Event {
	if ev.Kind != fleet.EventSessionClosed || (ev.Machine != "" && ev.Machine != s.self) {
		return ev
	}
	p, ok := ev.Payload.(fleet.SessionStatePayload)
	if !ok {
		return ev
	}
	reason, ok := s.takeCloseNote(p.Ref.ID)
	if !ok {
		return ev
	}
	p.Reason = reason
	p.Principal = CloserPrincipal
	ev.Payload = p
	return ev
}

// closerCandidate is one session the closer follows this pass.
type closerCandidate struct {
	labelled
	reason string
	idle   time.Duration
	// doneAt is the time the `done` label's value carries, when it parses.
	doneAt time.Time
	// lease is the session's `idle-close` lease when it carries one as well as
	// `done`, else zero. The direct-typing veto belongs to `done` alone, so a
	// session it stops is judged by this lease instead.
	lease time.Duration
}

// vetoDirectTyping is closerVeto's answer for the one veto that belongs to
// `done` and not to the session: a turn ended after the done time plus 15 min.
const vetoDirectTyping = "turn ended after done: someone is typing"

// parseDoneAt reads `<signal>@<RFC3339 time>`.
func parseDoneAt(v string) (time.Time, bool) {
	i := strings.LastIndex(v, "@")
	if i < 0 {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339, strings.TrimSpace(v[i+1:]))
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

// leaseOf reads the `idle-close` label: whole minutes, positive.
func leaseOf(v string) (time.Duration, bool) {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n <= 0 {
		return 0, false
	}
	return time.Duration(n) * time.Minute, true
}

// closerCandidates picks, from the label store, the sessions the closer follows.
// A session with `keep` is not followed at all.
func (s *Service) closerCandidates(doneIdle time.Duration) []closerCandidate {
	var out []closerCandidate
	for _, l := range s.labels.carrying(fleet.LabelDone, fleet.LabelIdleClose) {
		if _, kept := l.labels[fleet.LabelKeep]; kept {
			continue
		}
		cand := closerCandidate{labelled: l}
		if v, ok := l.labels[fleet.LabelDone]; ok {
			cand.reason, cand.idle = CloseReasonDone, doneIdle
			cand.doneAt, _ = parseDoneAt(v)
			cand.lease, _ = leaseOf(l.labels[fleet.LabelIdleClose])
		} else if d, ok := leaseOf(l.labels[fleet.LabelIdleClose]); ok {
			cand.reason, cand.idle = CloseReasonIdleLease, d
		} else {
			continue
		}
		out = append(out, cand)
	}
	return out
}

// closerPass makes one pass and returns how many sessions it still follows.
func (s *Service) closerPass(ctx context.Context) int {
	ctx = driver.WithPassReason(ctx, driver.PassCloser) // #730
	c := s.closer
	c.mu.Lock()
	doneIdle, now := c.doneIdle, c.now()
	for id, n := range c.notes {
		if now.Sub(n.at) > closeNoteTTL {
			delete(c.notes, id)
		}
	}
	c.mu.Unlock()

	cands := s.closerCandidates(doneIdle)
	following := map[string]bool{}
	for _, cand := range cands {
		following[cand.id] = true
	}
	// A session that no longer carries a closer label is forgotten.
	c.mu.Lock()
	for id := range c.act {
		if !following[id] {
			delete(c.act, id)
		}
	}
	for id := range c.would {
		if !following[id] {
			delete(c.would, id)
		}
	}
	c.mu.Unlock()

	for _, cand := range cands {
		if ctx.Err() != nil {
			break
		}
		s.closerConsider(ctx, cand)
	}
	return len(cands)
}

// closerConsider decides about one session. It reads a driver only when the
// session is due by what the service already knows: a session whose last turn or
// input is known and recent is skipped without a read.
func (s *Service) closerConsider(ctx context.Context, cand closerCandidate) {
	c := s.closer
	c.mu.Lock()
	now := c.now()
	a := c.act[cand.id]
	if a == nil {
		a = &activity{firstSeen: now}
		c.act[cand.id] = a
	}
	if now.Before(a.retryAt) {
		c.mu.Unlock()
		return
	}
	if !a.read || !a.turnEndRead {
		// Nothing is known about its turns yet, or the closer's own latest reading
		// carried no turn end (muster #705). Either way only a reading can show the
		// session working, and no event lane runs while nobody listens, so it is
		// read every pass: a turn typed straight into the terminal that is running
		// at a pass is seen. A session whose reading reports its turn end keeps the
		// due-gated cost.
	} else if start, ok := a.quietStart(cand); ok {
		if now.Sub(start) < cand.idle {
			c.mu.Unlock()
			return
		}
	} else if now.Sub(latest(a.lastInput, a.lastWork)) < cand.idle {
		// The clock cannot start before the last activity, so it cannot be due.
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()
	s.closerClose(ctx, cand)
}

func latest(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// closerRequest is the request a close made by the closer is performed under.
func (s *Service) closerRequest(cand closerCandidate) fleet.Request {
	return fleet.Request{
		Caller: fleet.Caller{Principal: CloserPrincipal},
		Expect: fleet.Expectation{StartedAt: cand.startedAt},
	}
}

// closerRead reads one session's state through its driver. A session that is
// not resolvable here, or a read that fails, is not closable: absence of an
// answer is never read as quiet. A read that fails backs the session off and
// restarts the quiet clock, so the time nobody looked is not counted as quiet
// (muster #705).
func (s *Service) closerRead(ctx context.Context, cand closerCandidate) (fleet.SessionState, bool) {
	req := s.closerRequest(cand)
	d, runtime, via, rerr := s.resolveSessionDriver(ctx, req, s.self, cand.id, cand.runtime, 0)
	if rerr != nil || via == resolvedPeer {
		s.closerBackoff(cand.id)
		return fleet.SessionState{}, false
	}
	cctx, cancel := context.WithTimeout(ctx, effectiveDeadline(d.Capabilities().DeadlineMs, 0))
	defer cancel()
	st, err := d.State(cctx, req, fleet.SessionRef{Machine: s.self, ID: cand.id})
	if err != nil {
		s.closerBackoff(cand.id)
		return fleet.SessionState{}, false
	}
	s.history.noteState(runtime, cand.id, st.Status)
	return st, true
}

// closerBackoff grows the wait before the closer reads a session again. The time
// nobody looked must not count as quiet, so the quiet clock is restarted: the next
// quiet reading starts it (muster #705).
func (s *Service) closerBackoff(id string) {
	c := s.closer
	c.mu.Lock()
	defer c.mu.Unlock()
	a := c.act[id]
	if a == nil {
		return
	}
	a.idleSince = time.Time{}
	switch {
	case a.backoff == 0:
		a.backoff = c.tick
	case a.backoff < closerRetryMax:
		a.backoff *= 2
		if a.backoff > closerRetryMax {
			a.backoff = closerRetryMax
		}
	}
	a.retryAt = c.now().Add(a.backoff)
}

// closerVeto reports why a session may not be closed right now, or "".
func (s *Service) closerVeto(cand closerCandidate, st fleet.SessionState, a activity) string {
	// Labels are read again: a `keep` or a cleared `done` that arrived since the
	// pass began wins.
	// A paced relaunch is closing and resuming this session itself (muster #714).
	if s.relaunch.marked(cand.runtime, cand.id) {
		return "relaunching"
	}
	cur := s.labels.get(cand.runtime, cand.id, cand.startedAt)
	if _, kept := cur[fleet.LabelKeep]; kept {
		return "keep"
	}
	switch cand.reason {
	case CloseReasonDone:
		if _, ok := cur[fleet.LabelDone]; !ok {
			return "done cleared"
		}
	default:
		if _, ok := cur[fleet.LabelIdleClose]; !ok {
			return "lease removed"
		}
	}
	// A waiting message (muster #749) is deliberately not asked about here: it
	// starts nothing, so it is no work the session still has. The close ends it
	// `ended`, which its sender can read.
	if s.holds.openFor(cand.id) {
		return "deferred input"
	}
	if st.Prompt != nil || st.WaitingOn == fleet.WaitingPrompt || st.WaitingOn == fleet.WaitingUnsentInput {
		return "pending prompt or unsent input"
	}
	switch st.Status {
	case fleet.StatusWorking, fleet.StatusStarting, fleet.StatusUnknown:
		return "not quiet: " + string(st.Status)
	}
	// Someone typing into the session directly: a turn ended, or the service saw
	// it working, more than 15 minutes after the done time. Input the service
	// accepted clears `done`, so work after it was not that. A restart alone
	// never triggers this: it needs a turn end or a sighting of work.
	if cand.reason == CloseReasonDone && !cand.doneAt.IsZero() &&
		latest(a.lastTurn, a.lastWork).After(cand.doneAt.Add(doneDirectTyping)) {
		return vetoDirectTyping
	}
	return ""
}

// closerClose applies the vetoes against a fresh single-session reading and
// closes, or records the dry run.
func (s *Service) closerClose(ctx context.Context, cand closerCandidate) {
	c := s.closer
	st, ok := s.closerRead(ctx, cand)
	if !ok {
		return
	}
	c.mu.Lock()
	a := c.act[cand.id]
	if a == nil {
		a = &activity{firstSeen: c.now()}
		c.act[cand.id] = a
	}
	now := c.now()
	c.apply(a, st, now)
	// What the closer's own reading said about the turn end, this pass (muster
	// #705). An event frame need not carry usage, so only this is trusted: a
	// session whose latest reading had no turn end is read on every pass, and the
	// reading that lost it is where its quiet clock starts.
	if st.Usage != nil && st.Usage.LastTurn != nil {
		a.turnEndRead = true
		a.turnEndGoneAt = time.Time{}
	} else {
		if a.turnEndRead && a.turnEndGoneAt.IsZero() {
			a.turnEndGoneAt = now
		}
		a.turnEndRead = false
	}
	// The reading may show a turn that ended after what the service had seen, or
	// work: the clock follows quietStart's one rule.
	quietSince, known := a.quietStart(cand)
	snap := *a
	// A session whose turn end the closer cannot read is read again on the next
	// pass, so a turn typed straight into the terminal that is running at a pass
	// is seen (muster #705). It gets no long retry at all: it is not backed off
	// after a veto, a dry run or a failed close, only after a read that failed.
	// A session that reports its turn end keeps today's timing and cost.
	unreadable := !a.turnEndRead
	mode := c.mode
	if !known {
		// Work seen, and no moment since it at which the session was seen not
		// working: nothing is closed on this pass.
		c.mu.Unlock()
		if !unreadable {
			s.closerBackoff(cand.id)
		}
		return
	}
	if now.Sub(quietSince) < cand.idle {
		if !unreadable {
			a.retryAt = quietSince.Add(cand.idle)
		}
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()

	veto := s.closerVeto(cand, st, snap)
	if veto == vetoDirectTyping && cand.lease > 0 {
		// Only `done` is stopped by someone typing; the lease still stands, so the
		// session is judged by it, with every other veto applying as before.
		cand.reason, cand.idle = CloseReasonIdleLease, cand.lease
		if now.Sub(quietSince) < cand.idle {
			c.mu.Lock()
			if a := c.act[cand.id]; a != nil && a.turnEndRead {
				a.retryAt = quietSince.Add(cand.idle)
			}
			c.mu.Unlock()
			return
		}
		veto = s.closerVeto(cand, st, snap)
	}
	if veto != "" {
		// A veto must not end the read-on-every-pass promise: only a session whose
		// turn end the closer can read is backed off (muster #705).
		if !unreadable {
			s.closerBackoff(cand.id)
		}
		return
	}

	if mode == CloserDryRun {
		c.mu.Lock()
		if _, seen := c.would[cand.id]; !seen {
			log.Printf("muster: closer (dry run) would close session %q, reason %s (#694)", cand.id, cand.reason)
		}
		c.would[cand.id] = CloserWouldClose{Session: cand.id, Reason: cand.reason, At: now}
		c.mu.Unlock()
		if !unreadable {
			s.closerBackoff(cand.id)
		}
		return
	}

	// Written down before the driver is asked, so the session.closed it causes
	// carries it.
	c.mu.Lock()
	c.notes[cand.id] = closeNote{reason: cand.reason, at: now}
	c.mu.Unlock()
	// Counted like a request that changes the session, so a relaunch cannot take
	// it between the veto above and the close (muster #714).
	release, free := s.relaunch.admit(cand.id, cand.runtime)
	if !free {
		c.mu.Lock()
		delete(c.notes, cand.id)
		c.mu.Unlock()
		return
	}
	defer release()
	by := fleet.ClosedFor{Kind: fleet.OpenerService, ID: CloserPrincipal, Machine: s.self, Reason: cand.reason}
	if err := s.closeLocalSession(ctx, s.closerRequest(cand), cand.id, cand.runtime, by); err != nil {
		c.mu.Lock()
		delete(c.notes, cand.id)
		c.mu.Unlock()
		log.Printf("muster: closer could not close session %q (%s): %s (#694)",
			cand.id, cand.reason, logtext.Text(err.Error(), auditErrorMax))
		if !unreadable {
			s.closerBackoff(cand.id)
		}
		return
	}
	c.mu.Lock()
	c.nclose++
	delete(c.act, cand.id)
	c.mu.Unlock()
	log.Printf("muster: closer closed session %q, reason %s (#694)", cand.id, cand.reason)
}
