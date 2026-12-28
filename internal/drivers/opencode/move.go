package opencode

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	fleet "github.com/futurelastic/muster"
)

// Moving a 1.x session's history to the runtime's 2.x store (muster #770).
//
// A session whose record names the 1.x line, started on a 2.x runtime, has its
// conversation moved by that runtime into the 2.x store: the runtime copies the
// old database into the new tables before it will answer about the session. The
// move takes as long as the history is big — measured at roughly one second per
// 4 MB, so a 1.3 GB history needs minutes — which is far past any request's
// deadline and past the driver's own `deadline`. A relaunch that ran under that
// deadline was killed in the middle of the move, and since an interrupted move
// keeps nothing, the session never came back (#770).
//
// So a move is sized and run apart:
//
//   - the budget is one second per 4 MB of `opencode.db` and `opencode.db-wal`,
//     floored at the driver's own deadline, capped at moveCap (moveBound);
//   - a start that is a move runs DETACHED from its caller (startMove): its own
//     context from context.Background(), its own budget, its own goroutine, and
//     one of a few move slots so a supervisor that revives every session at once
//     does not start them all;
//   - the caller that asked for it waits only as long as its own context allows,
//     and a caller that gives up is answered `unreachable`, retryable: the move
//     goes on and asking again joins it.
//
// A move is started only while holding the session's lifecycle lock, and its
// finish (which places the new server in the session) runs under that same lock,
// so nothing else writes the session while it is placed. Nobody waits for a move
// while holding the lifecycle lock: a caller releases it before waiting and takes
// it again after, which is also why Close cancels and waits for a move BEFORE it
// takes the lock (finish needs the lock; waiting under it would deadlock).
//
// Every path that would start a move checks moveBudget first; a relaunch that is
// not a move behaves exactly as it always did.

// defaultMoveRateBytesPerSec is the rate a move budget is sized from: one second
// of budget per this many bytes of database. It is a variable so a test can make
// small files stand for a large history.
var moveRateBytesPerSec int64 = defaultMoveRateBytesPerSec

const defaultMoveRateBytesPerSec = 4 << 20

// moveCap is the longest budget a move is given. A history that needs more than
// this never finishes; the install guide says so.
const moveCap = 10 * time.Minute

// historyBytes is the size of the history about to be moved under a session's
// directory dir: the 1.x runtime's `opencode.db` and its write-ahead log, which
// the 2.x runtime copies into its own store. Zero when there is nothing to read,
// which is the case for a fresh session and one whose directory has gone.
func historyBytes(dir string) int64 {
	if dir == "" {
		return 0
	}
	dataHome := scopedEnv(dir)["XDG_DATA_HOME"]
	if dataHome == "" {
		return 0
	}
	var total int64
	for _, name := range []string{"opencode.db", "opencode.db-wal"} {
		fi, err := os.Stat(filepath.Join(dataHome, "opencode", name))
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		total += fi.Size()
	}
	return total
}

// moveBound is the budget a history of size bytes is given: one second per
// moveRateBytesPerSec, capped at moveCap. Written so no multiplication can
// overflow: whole seconds and a fraction of a second, each from an exact division.
func moveBound(size int64) time.Duration {
	rate := moveRateBytesPerSec
	if rate <= 0 {
		rate = defaultMoveRateBytesPerSec
	}
	whole := size / rate
	frac := size % rate
	bound := time.Duration(whole)*time.Second + time.Duration(frac)*time.Second/time.Duration(rate)
	if bound > moveCap {
		bound = moveCap
	}
	return bound
}

// moveBudget decides whether relaunching rec's session is a move, and how long it
// may take. It is a move exactly when the record names the 1.x line, the runtime
// that would serve it speaks 2.x, its database is non-empty, and the sized budget
// is MORE than the driver's own deadline — a history the ordinary deadline could
// already finish is left to the ordinary path. Every other case (small, already
// 2.x, 1.x runtime, unreadable) reports moving=false and the sites behave as
// before.
func (d *Driver) moveBudget(ctx context.Context, rec *sessionRecord) (bound time.Duration, size int64, moving bool) {
	if rec == nil || wireFromRecordName(rec.Wire) != wire1 {
		return 0, 0, false
	}
	if d.runtimeWireFor(ctx) != wire2 {
		return 0, 0, false
	}
	size = historyBytes(rec.Dir)
	if size <= 0 {
		return 0, 0, false
	}
	bound = moveBound(size)
	if bound <= d.deadline {
		return 0, 0, false
	}
	return bound, size, true
}

// movingEvidence is what a listing says about a session whose history is being
// moved: the size, so a person knows why it is not ready.
func movingEvidence(size int64) string {
	return "its history is being moved to the runtime's 2.x store (" + byteSize(size) + ")"
}

// beingMovedError is the answer a caller gets when its own context ended while a
// move it was waiting for is still running: nothing was done, the move goes on,
// and asking again joins it.
func (d *Driver) beingMovedError(size int64) error {
	return &fleet.Error{
		Kind:      fleet.ErrorUnreachable,
		Retryable: true,
		Machine:   d.machine,
		Message: "opencode: this session's history is being moved to the runtime's 2.x store (" +
			byteSize(size) + "); nothing was done; the move goes on; ask again",
	}
}

// relaunchContext is the context a relaunch runs under at a site that waits for
// it inline (resumeOne): the move budget when this relaunch is a move, the
// driver's own deadline otherwise. It logs the move before it starts.
func (d *Driver) relaunchContext(ctx context.Context, rec *sessionRecord) (context.Context, context.CancelFunc) {
	bound, size, moving := d.moveBudget(ctx, rec)
	if !moving {
		return d.bounded(ctx)
	}
	d.announceMove(rec.ID, size, bound)
	own := d.now().Add(bound)
	if dl, ok := ctx.Deadline(); ok && dl.Before(own) {
		return context.WithCancel(ctx)
	}
	return context.WithDeadline(ctx, own)
}

// announceMove is the one line a move logs before it starts: the session, the
// size and the bound.
func (d *Driver) announceMove(id string, size int64, bound time.Duration) {
	d.say("opencode: moving session %s's history to the runtime's 2.x store (%s, up to %s)",
		id, byteSize(size), bound.Round(time.Second))
}

// move is one detached relaunch: a 1.x history being moved to the runtime's 2.x
// store, longer than any caller's own deadline can wait. Its fields other than the
// immutable ones are written once by the goroutine and read only after done is
// closed, so a waiter that receives from done sees them without a lock.
type move struct {
	id     string
	size   int64
	bound  time.Duration
	done   chan struct{}
	cancel context.CancelFunc

	srv         *server
	interrupted *fleet.TurnEnd
	err         error
}

// moveFinish is the code a move runs, under the session's lifecycle lock, when it
// settles: srv and interrupted are the relaunch's answer and err is its failure.
// It always runs, including for a move cancelled before it took a slot.
type moveFinish func(srv *server, interrupted *fleet.TurnEnd, err error)

// moveCancelled reports whether err is a move this driver ended on purpose (a
// close, a shutdown), as opposed to a move that failed or timed out.
func moveCancelled(err error) bool {
	return errors.Is(err, context.Canceled)
}

// moveSlots bounds how many moves run at once, made once. A supervisor that
// revives every session at once must not start them all.
func (d *Driver) moveSlots() chan struct{} {
	d.moveSemOnce.Do(func() {
		n := d.resumeSlots()
		if n < 1 {
			n = 1
		}
		d.moveSem = make(chan struct{}, n)
	})
	return d.moveSem
}

// moveFor is the move under way for id, or nil.
func (d *Driver) moveFor(id string) *move {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.moves[id]
}

// startMove registers a move for rec's session and runs it in a goroutine of its
// own. The caller holds the session's lifecycle lock. It returns the move, which
// may be one already running for this session (a repeat joins it, keeping the
// first call's environment), or nil when the driver is shutting down.
func (d *Driver) startMove(rec *sessionRecord, env map[string]string, bound time.Duration, size int64, finish moveFinish) *move {
	base, cancel := context.WithCancel(context.Background())
	m := &move{id: rec.ID, size: size, bound: bound, done: make(chan struct{}), cancel: cancel}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		cancel()
		return nil
	}
	if existing := d.moves[rec.ID]; existing != nil {
		d.mu.Unlock()
		cancel()
		return existing
	}
	if d.moves == nil {
		d.moves = map[string]*move{}
	}
	d.moves[rec.ID] = m
	d.mu.Unlock()
	d.announceMove(rec.ID, size, bound)
	go d.runMove(m, rec, env, base, finish)
	return m
}

// runMove is the move's goroutine: it runs the start, then takes the session's
// lifecycle lock and runs finish, then removes the entry and closes done. finish
// always runs; the entry is removed and done closed whatever finish did, so a
// waiter is never left hanging.
func (d *Driver) runMove(m *move, rec *sessionRecord, env map[string]string, base context.Context, finish moveFinish) {
	defer close(m.done)
	srv, interrupted, err := d.runMoveStart(m, rec, env, base)
	m.srv, m.interrupted, m.err = srv, interrupted, err
	unlock := d.lockLifecycle(m.id)
	defer unlock()
	// muster #816: finish runs under the lock; a panic in it must still free the
	// lock and the entry.
	d.contained("finishing the move of session "+m.id, func() { finish(srv, interrupted, err) })
	d.mu.Lock()
	delete(d.moves, m.id)
	d.mu.Unlock()
}

// runMoveStart takes a move slot, then runs the start under a context bounded by
// the move's budget, timed from the slot so waiting for a slot does not eat it.
// A move cancelled before it took a slot returns context.Canceled without
// starting anything.
func (d *Driver) runMoveStart(m *move, rec *sessionRecord, env map[string]string, base context.Context) (srv *server, interrupted *fleet.TurnEnd, err error) {
	// muster #816: a panic is a move that failed, which finish and every waiter
	// already handle.
	defer func() {
		if p := recover(); p != nil {
			d.sayPanic("moving session "+m.id, p)
			srv, interrupted, err = nil, nil, errPanicked("moving this session")
		}
	}()
	select {
	case d.moveSlots() <- struct{}{}:
		defer func() { <-d.moveSlots() }()
	case <-base.Done():
		return nil, nil, context.Canceled
	}
	ctx, cancel := context.WithTimeout(base, m.bound)
	defer cancel()
	return d.startMoveServer(ctx, rec, env)
}

// startMoveServer is the start a move runs: the test seam when one is set,
// relaunchWith otherwise.
func (d *Driver) startMoveServer(ctx context.Context, rec *sessionRecord, env map[string]string) (*server, *fleet.TurnEnd, error) {
	if d.moveStart != nil {
		return d.moveStart(ctx, rec, env)
	}
	return d.relaunchWith(ctx, rec, env)
}

// moveOutcome is what waitMove reports: the move's answer, or timedOut when the
// waiter's own context ended first (in which case nothing else is read — the move
// is still running and owns its fields).
type moveOutcome struct {
	srv         *server
	interrupted *fleet.TurnEnd
	err         error
	timedOut    bool
}

// waitMove waits for m to settle or ctx to end. It checks done first without
// blocking, so a move that has already settled is always seen, even on a context
// that ended in the same instant.
func waitMove(ctx context.Context, m *move) moveOutcome {
	select {
	case <-m.done:
		return moveOutcome{srv: m.srv, interrupted: m.interrupted, err: m.err}
	default:
	}
	select {
	case <-m.done:
		return moveOutcome{srv: m.srv, interrupted: m.interrupted, err: m.err}
	case <-ctx.Done():
		return moveOutcome{timedOut: true}
	}
}

// cancelMoves cancels every move under way and waits for each to settle, so no
// move outlives a shutdown.
func (d *Driver) cancelMoves() {
	d.mu.RLock()
	moves := make([]*move, 0, len(d.moves))
	for _, m := range d.moves {
		moves = append(moves, m)
	}
	d.mu.RUnlock()
	for _, m := range moves {
		m.cancel()
	}
	for _, m := range moves {
		<-m.done
	}
}

// closeNamesMove reports whether a close of ref should end the move under way for
// it. A caller that named a start time cancels nothing when the session it names
// is not the one being moved; a caller that named none, or whose session this
// driver has no start time for, cancels it.
func (d *Driver) closeNamesMove(req fleet.Request, ref fleet.SessionRef) bool {
	want := req.Expect.StartedAt
	if want == nil {
		return true
	}
	known, ok := d.wasSeen(ref.ID)
	if !ok || known.startedAt.IsZero() {
		return true
	}
	return known.startedAt.Equal(*want)
}

// noteMoving records on a parked server that its history is being moved, keeping
// the rest of its note. The evidence a state read gives while it runs.
func (d *Driver) noteMoving(srv *server, size int64) {
	if srv == nil {
		return
	}
	prev := srv.park.Load()
	next := parkNote{}
	if prev != nil {
		next = *prev
	}
	next.moving = size
	srv.park.Store(&next)
}

// clearMoving takes the "being moved" evidence off a parked server, keeping the
// rest of its note. The driver ends a move on purpose when a close or a shutdown
// cancels it, and that must not leave a parked session listed as moving with no
// move running.
func (d *Driver) clearMoving(srv *server) {
	if srv == nil {
		return
	}
	prev := srv.park.Load()
	if prev == nil || prev.moving == 0 {
		return
	}
	next := *prev
	next.moving = 0
	srv.park.Store(&next)
}
