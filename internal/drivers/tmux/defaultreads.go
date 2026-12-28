package tmux

import (
	"context"
	"errors"
	"sync"
	"time"
)

// muster #868: a default server that stays stopped must read as "could not be
// read", never as empty.
//
// #857 gives up on a read of that server after a time and kills the client. The
// connection of a killed client stays in the stopped server's accept queue.
// When the queue is full (128), the multiplexer answers `no server running on
// <path>`; noSessionsListed counts that as "holds no session", so the default
// server latches drained and is never read again — its live sessions are given
// up for good.
//
// Two halves close it, and neither does alone:
//
//   - a read is not killed at the caller's deadline. One goroutine owns it,
//     runs it under the caller's context WITHOUT its cancel (muster #857's
//     WaitDelay still bounds its output), and hands the answer to the caller if
//     it is still there. So a stopped server accumulates at most one waiting
//     client per read the cap allows, not one per read made.
//   - a refusal (`no server running on <path>`) is not believed on its own: it
//     may be a stopped server with a full queue. defaultgone.go asks the
//     kernel's socket table whether the path is really gone. An unproven
//     refusal becomes errDefaultUnanswered, which no reader takes for "empty".
//
// The gate below is the cap and the ownership. Driver holds two, both zero
// values: defaultReads, used only beside a named server (installServerRoute),
// and ownReads, for the service's own server (ownreads.go, muster #960).

// defaultReadCap bounds the reads in flight at once on each gate, so on each
// server. A stopped server's accept queue is 128, a killed client keeps its
// place, and the service is installed so child processes outlive it
// (KillMode=process, AbandonProcessGroup); eight places per service lifetime
// leave the rest of the queue for people's commands and other changes.
const defaultReadCap = 8

// defaultReadStaleAfter is how long after its caller has left a read may still
// be in flight before new reads are answered "unread" at once and start no
// client. The wait stops one early disconnect from degrading a healthy server.
const defaultReadStaleAfter = time.Second

// defaultReadStopWait is how long StopDefaultReads waits for the waiting
// clients to be killed.
const defaultReadStopWait = time.Second

// errDefaultUnanswered says a read of the default server ended with no answer.
// It deliberately carries no *exec.ExitError, so noSessionsListed is false for
// every reader and the drained latch is not set: the server's sessions are
// unknown, not gone.
var errDefaultUnanswered = errors.New("the default multiplexer server did not answer, so its sessions are unknown")

// isDefaultUnanswered reports whether err is errDefaultUnanswered or wraps it.
func isDefaultUnanswered(err error) bool { return errors.Is(err, errDefaultUnanswered) }

// defaultReadState is one read in flight. abandoned is when its caller stopped
// waiting, and is guarded by the gate's mutex.
type defaultReadState struct {
	abandoned time.Time
}

// stale reports whether a read whose caller has left is old enough to degrade
// the gate.
func (st *defaultReadState) stale(now time.Time, after time.Duration) bool {
	return !st.abandoned.IsZero() && now.Sub(st.abandoned) >= after
}

// readGate owns every read of one server: one place in the cap per read in
// flight, and the knowledge of which of them their caller has left.
type readGate struct {
	once       sync.Once
	gateCtx    context.Context
	cancelGate context.CancelFunc
	// slots is the cap: a read holds a place for as long as its client lives,
	// so an abandoned read that is still waiting keeps holding its own.
	slots chan struct{}

	mu       sync.Mutex
	inflight []*defaultReadState
	stopped  bool
}

func (g *readGate) init() {
	g.once.Do(func() {
		g.slots = make(chan struct{}, defaultReadCap)
		g.gateCtx, g.cancelGate = context.WithCancel(context.Background())
	})
}

func (g *readGate) isStopped() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.stopped
}

// degraded reports whether a read whose caller has left is still in flight and
// old enough that new reads should be refused at once.
func (g *readGate) degraded(now time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, st := range g.inflight {
		if st.stale(now, defaultReadStaleAfter) {
			return true
		}
	}
	return false
}

// add puts a read in flight, unless the gate has stopped: then a client must
// not be started, since the service is leaving.
func (g *readGate) add() (*defaultReadState, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.stopped {
		return nil, false
	}
	st := &defaultReadState{}
	g.inflight = append(g.inflight, st)
	return st, true
}

func (g *readGate) remove(st *defaultReadState) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for i, s := range g.inflight {
		if s == st {
			g.inflight = append(g.inflight[:i], g.inflight[i+1:]...)
			return
		}
	}
}

// markAbandoned notes that the caller of st stopped waiting.
func (g *readGate) markAbandoned(st *defaultReadState, now time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if st.abandoned.IsZero() {
		st.abandoned = now
	}
}

func (g *readGate) inflightCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.inflight)
}

// stop refuses further reads as unread, cancels the reads in flight so their
// clients are killed, and waits up to defaultReadStopWait for them to go.
func (g *readGate) stop() {
	g.init()
	g.mu.Lock()
	if g.stopped {
		g.mu.Unlock()
		return
	}
	g.stopped = true
	g.mu.Unlock()
	g.cancelGate()
	deadline := time.Now().Add(defaultReadStopWait)
	for time.Now().Before(deadline) {
		if g.inflightCount() == 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// StopDefaultReads refuses further reads of the default server, and of the
// service's own run as their own process, as unread, and kills the clients still
// waiting on either, so a stopping service leaves no orphaned client (muster
// #868, #960). Called from the service's stop path.
func (d *Driver) StopDefaultReads() {
	d.defaultReads.stop()
	d.ownReads.stop()
}

// defaultAnswer is what one read of the default server returned.
type defaultAnswer struct {
	out []byte
	err error
}

// read runs one read through the gate, and reports false when the server did not
// answer within the caller's time or the gate has stopped.
//
// The read outlives the caller: it is run under a context without the caller's
// cancel, so a server that answers late is not a server the caller killed. The
// caller still returns by its own deadline. It is marked so that runExec sets
// WaitDelay: a stopped server that holds the killed client's pipe cannot keep
// the goroutine for good (muster #857, #868).
//
// With failFast, a read abandoned for defaultReadStaleAfter has new ones
// answered at once; without it they wait for a place until their own deadline.
func (g *readGate) read(ctx context.Context, failFast bool, now func() time.Time, args []string,
	run func(context.Context) ([]byte, error)) (defaultAnswer, bool) {
	g.init()
	if g.isStopped() || (failFast && g.degraded(now())) {
		return defaultAnswer{}, false
	}
	// One place in the cap, the caller's own time, or the gate closing.
	select {
	case g.slots <- struct{}{}:
	case <-ctx.Done():
		return defaultAnswer{}, false
	case <-g.gateCtx.Done():
		return defaultAnswer{}, false
	}
	// A deadline that passed while we waited for a place, or a stop that raced
	// the check above: start nothing.
	if ctx.Err() != nil || g.gateCtx.Err() != nil {
		<-g.slots
		return defaultAnswer{}, false
	}
	st, ok := g.add()
	if !ok {
		<-g.slots
		return defaultAnswer{}, false
	}

	answer := make(chan defaultAnswer, 1)
	go func() {
		// The entry and the place are given back before the answer is sent, so a
		// caller that has its answer holds neither (muster #915).
		release := sync.OnceFunc(func() {
			g.remove(st)
			<-g.slots
		})
		defer release()
		// Without the caller's cancel: the caller leaving must not kill a
		// client the server may yet answer. The gate's own cancel still does,
		// so a stopping service leaves nothing behind.
		runCtx, cancel := context.WithCancel(forDefaultServer(context.WithoutCancel(ctx), args))
		defer cancel()
		stop := context.AfterFunc(g.gateCtx, cancel)
		defer stop()
		out, err := run(runCtx)
		release()
		answer <- defaultAnswer{out: out, err: err}
	}()

	select {
	case a := <-answer:
		return a, true
	case <-ctx.Done():
		g.markAbandoned(st, now())
		return defaultAnswer{}, false
	case <-g.gateCtx.Done():
		g.markAbandoned(st, now())
		return defaultAnswer{}, false
	}
}

// readDefault runs one read of the default server through its gate. It returns
// errDefaultUnanswered when the server did not answer within the caller's time,
// and the answer as it was otherwise. A refusal is judged by judgeDefaultAnswer.
func (d *Driver) readDefault(ctx context.Context, name string, args ...string) ([]byte, error) {
	a, answered := d.defaultReads.read(ctx, true, d.now, args,
		func(runCtx context.Context) ([]byte, error) { return d.rawRun(runCtx, name, args...) })
	if !answered {
		return nil, errDefaultUnanswered
	}
	return d.judgeDefaultAnswer(ctx, a)
}

// judgeDefaultAnswer decides what a read's answer means. A success is an
// answer. A refusal (`no server running on <path>`) is believed only with
// evidence the server is gone (defaultgone.go); without it, the server did not
// answer. Any other failure is passed on as it was.
func (d *Driver) judgeDefaultAnswer(ctx context.Context, a defaultAnswer) ([]byte, error) {
	if a.err == nil {
		return a.out, nil
	}
	if path, ok := noServerRunningPath(a.err); ok {
		rctx, cancel := context.WithTimeout(ctx, defaultRefusalEvidenceTimeout)
		defer cancel()
		if !d.serverGone(rctx, path) {
			return nil, errDefaultUnanswered
		}
	}
	return a.out, a.err
}

// runDefault runs one invocation meant for the default server: a read through
// the gate, a command that changes something straight to the runner, its refusal
// judged as a read's is (muster #960). That is done here rather than over the
// whole chain, so the fallback in installServerRoute sees an unanswered change
// for what it is.
func (d *Driver) runDefault(ctx context.Context, name string, args []string) ([]byte, error) {
	dctx := forDefaultServer(ctx, args)
	if !onlyReads(args) {
		out, err := d.rawRun(dctx, name, args...)
		return out, d.judgeRefusedChange(dctx, err)
	}
	return d.readDefault(dctx, name, args...)
}
