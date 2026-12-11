package opencode

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// muster #534: a runtime over its memory limit, or killed by the kernel for memory,
// is stopped like a park — the session kept, the next input starting it, a restart
// leaving it stopped — instead of running on, or being started again with every other
// session. The runtimes are the real stand-in processes (fakeopencode_test.go); the
// measurements are the seams.

const testLimit = int64(2) << 30

// memDriver is a driver whose measured memory is whatever the test sets: rss is the
// figure every group reads, and oom the cgroup's OOM count.
func memDriver(t *testing.T, state string, rss, oom *atomic.Int64) (*Driver, *parkLog) {
	t.Helper()
	sink := &parkLog{}
	d := newStateDriver(t, state, WithLogf(sink.logf), WithMemoryLimit(testLimit),
		withRSS(func(int) (int64, bool) { return rss.Load(), true }),
		withOOMKills(func() (int64, bool) { return oom.Load(), true }))
	t.Cleanup(func() { _ = d.Shutdown() })
	return d, sink
}

func waitPhase(t *testing.T, d *Driver, srv *server, want phase) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if d.phaseOf(srv) == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("phase = %d, want %d", d.phaseOf(srv), want)
}

func TestMemoryLimit_AServerOverTheLimitIsStoppedAndTheNextInputStartsIt(t *testing.T) {
	var rss, oom atomic.Int64
	state := t.TempDir()
	d, _ := memDriver(t, state, &rss, &oom)
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{Name: "grower"})
	known, _ := d.wasSeen(sess.ID)
	srv := known.srv

	rss.Store(testLimit - 1)
	d.checkMemory(nil)
	if got := d.phaseOf(srv); got != phaseRunning {
		t.Fatalf("phase under the limit = %d, want running", got)
	}

	rss.Store(testLimit + 1)
	d.checkMemory(nil)
	if got := d.phaseOf(srv); got != phaseParked {
		t.Fatalf("phase over the limit = %d, want parked", got)
	}
	st := parkState(t, d, sess.SessionRef)
	if !strings.HasPrefix(st.Evidence, "stopped:") || !strings.Contains(st.Evidence, "over the limit of 2.0 GiB") ||
		!strings.Contains(st.Evidence, "next input starts it again") {
		t.Errorf("evidence = %q, want a stop for the limit that says how it comes back", st.Evidence)
	}
	rec := parkedRecordOf(t, state, sess.ID)
	if rec.Parked == nil || rec.Parked.Cause != causeMemoryLimit {
		t.Fatalf("record Parked = %+v, want the memory-limit cause", rec.Parked)
	}

	// The next input starts a fresh process on the same session.
	rss.Store(1 << 20)
	if _, err := sendText(t, d, sess.SessionRef, "hello"); err != nil {
		t.Fatalf("Send after a stop for memory: %v", err)
	}
	known, _ = d.wasSeen(sess.ID)
	if known.srv == srv || d.phaseOf(known.srv) != phaseRunning {
		t.Errorf("after the input the session has srv %p (was %p), phase %d; want a new running server", known.srv, srv, d.phaseOf(known.srv))
	}
	if rec := parkedRecordOf(t, state, sess.ID); rec.Parked != nil {
		t.Errorf("record still says stopped after the session was started again: %+v", rec.Parked)
	}
}

func TestMemoryLimit_AServiceRestartLeavesAStoppedSessionStoppedWithNoIdleBound(t *testing.T) {
	var rss, oom atomic.Int64
	state := t.TempDir()
	d, _ := memDriver(t, state, &rss, &oom)
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{Name: "grower"})
	rss.Store(testLimit + 1)
	d.checkMemory(nil)
	if err := d.Shutdown(); err != nil {
		t.Fatal(err)
	}

	d2, _ := restartWith(t, state, 0) // no idle bound, no memory limit: the cause alone holds it
	known, ok := d2.wasSeen(sess.ID)
	if !ok {
		t.Fatal("the session is not known after the restart")
	}
	if got := d2.phaseOf(known.srv); got != phaseParked || known.srv.proc != nil {
		t.Fatalf("after the restart phase = %d (proc %v), want parked with nothing started", got, known.srv.proc)
	}
	if st := parkState(t, d2, sess.SessionRef); !strings.HasPrefix(st.Evidence, "stopped:") {
		t.Errorf("evidence = %q, want the stop for memory", st.Evidence)
	}
}

func TestMemoryLimit_AKernelOOMKillIsAStopAndNotADeath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a kernel OOM kill is a SIGKILL; Windows has no such signal to read, and the cgroup count is Linux's")
	}
	var rss, oom atomic.Int64
	state := t.TempDir()
	d, sink := memDriver(t, state, &rss, &oom)
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{Name: "victim"})
	known, _ := d.wasSeen(sess.ID)
	srv := known.srv

	oom.Add(1) // the kernel counts it as it picks the victim, before the signal lands
	if err := srv.proc.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	waitPhase(t, d, srv, phaseParked)
	st := parkState(t, d, sess.SessionRef)
	if !strings.HasPrefix(st.Evidence, "stopped:") || !strings.Contains(st.Evidence, "killed the session's runtime process for memory") {
		t.Errorf("evidence = %q, want the OOM kill named", st.Evidence)
	}
	if st.LastTurn == nil || st.LastTurn.Outcome != "interrupted" {
		t.Errorf("LastTurn = %+v, want an interrupted turn", st.LastTurn)
	}
	if rec := parkedRecordOf(t, state, sess.ID); rec.Parked == nil || rec.Parked.Cause != causeOOMKill {
		t.Errorf("record Parked = %+v, want the oom-kill cause so a restart leaves it stopped", rec.Parked)
	}
	if !sink.has("oom-kill") {
		t.Error("no log line says a session was stopped after an OOM kill")
	}
}

func TestMemoryLimit_ASigkillWithNoOOMEvidenceStaysADeath(t *testing.T) {
	var rss, oom atomic.Int64
	d, _ := memDriver(t, t.TempDir(), &rss, &oom)
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{Name: "killed-by-hand"})
	known, _ := d.wasSeen(sess.ID)
	srv := known.srv

	if err := srv.proc.cmd.Process.Kill(); err != nil { // an operator's kill -9: the OOM count did not move
		t.Fatal(err)
	}
	waitPhase(t, d, srv, phaseExited)
	time.Sleep(100 * time.Millisecond) // the watcher has had its chance
	if got := d.phaseOf(srv); got != phaseExited {
		t.Errorf("phase = %d, want exited (%d): without OOM evidence it is a death", got, phaseExited)
	}
}

func TestMemoryLimit_ASessionNeedingItsCallersEnvironmentIsListedUnknown(t *testing.T) {
	var rss, oom atomic.Int64
	d, _ := memDriver(t, t.TempDir(), &rss, &oom)
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{Name: "needs-env", Env: map[string]string{"SOME_TOKEN": "x"}})
	known, _ := d.wasSeen(sess.ID)

	rss.Store(testLimit + 1)
	d.checkMemory(nil)
	k, _ := d.wasSeen(sess.ID)
	if k.srv != nil || k.recreate != recreateWedgedCallerEnv {
		t.Fatalf("session srv=%v recreate=%d, want no server and the caller-env cause a revive clears", k.srv, k.recreate)
	}
	if !known.srv.proc.exited() {
		t.Error("the runtime is still running")
	}
	if !strings.Contains(k.unknown, "over the limit") || !strings.Contains(k.unknown, "supply that environment again") {
		t.Errorf("unknown = %q, want the limit and the way back", k.unknown)
	}
}

// muster #554: all the sessions' runtimes together are held to a budget. Each session's
// group reads the figure the test gave its pid.

const (
	gib        = int64(1) << 30
	testBudget = 5 * gib
)

// budgetRig is a driver with a budget and no per-session limit, whose measured memory
// per process group is whatever the test sets.
type budgetRig struct {
	d     *Driver
	state string
	mu    sync.Mutex
	rss   map[int]int64
}

func newBudgetRig(t *testing.T, budget int64) *budgetRig {
	t.Helper()
	r := &budgetRig{state: t.TempDir(), rss: map[int]int64{}}
	r.d = newStateDriver(t, r.state, WithMemoryBudget(budget),
		withRSS(func(pgid int) (int64, bool) {
			r.mu.Lock()
			defer r.mu.Unlock()
			return r.rss[pgid], true
		}))
	t.Cleanup(func() { _ = r.d.Shutdown() })
	return r
}

// session creates one and sets what its runtime holds; busy puts a turn in progress.
func (r *budgetRig) session(t *testing.T, key string, held int64, busy bool, env map[string]string) (fleet.Session, *server) {
	t.Helper()
	cwd := t.TempDir()
	if busy {
		if err := os.WriteFile(filepath.Join(cwd, ".fake-busy"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	sess := mustCreate(t, r.d, key, fleet.SessionSpec{Name: key, Cwd: fleet.AbsolutePath(cwd), Env: env})
	known, _ := r.d.wasSeen(sess.ID)
	r.mu.Lock()
	r.rss[known.srv.proc.cmd.Process.Pid] = held
	r.mu.Unlock()
	return sess, known.srv
}

func TestMemoryBudget_UnderTheBudgetNothingStops(t *testing.T) {
	r := newBudgetRig(t, testBudget)
	_, a := r.session(t, "a", 2*gib, false, nil)
	_, b := r.session(t, "b", 3*gib, false, nil)
	r.d.checkMemory(nil)
	if r.d.phaseOf(a) != phaseRunning || r.d.phaseOf(b) != phaseRunning {
		t.Fatalf("phases = %d, %d at exactly the budget, want both running", r.d.phaseOf(a), r.d.phaseOf(b))
	}
}

func TestMemoryBudget_OffWithZero(t *testing.T) {
	r := newBudgetRig(t, 0)
	_, a := r.session(t, "a", 40*gib, false, nil)
	r.d.checkMemory(nil)
	if r.d.phaseOf(a) != phaseRunning {
		t.Fatal("a session was stopped with no budget set")
	}
}

func TestMemoryBudget_OverTheBudgetStopsTheLargestIdleSessionFirst(t *testing.T) {
	r := newBudgetRig(t, testBudget)
	_, small := r.session(t, "small", 1*gib, false, nil)
	bigSess, big := r.session(t, "big", 3*gib, false, nil)
	_, mid := r.session(t, "mid", 2*gib, false, nil)

	r.d.checkMemory(nil)
	if got := r.d.phaseOf(big); got != phaseParked {
		t.Fatalf("largest idle session phase = %d, want parked", got)
	}
	if r.d.phaseOf(small) != phaseRunning || r.d.phaseOf(mid) != phaseRunning {
		t.Error("a smaller session was stopped as well")
	}
	st := parkState(t, r.d, bigSess.SessionRef)
	if !strings.HasPrefix(st.Evidence, "stopped:") || !strings.Contains(st.Evidence, "over the budget of 5.0 GiB") ||
		!strings.Contains(st.Evidence, "next input starts it again") {
		t.Errorf("evidence = %q, want a stop for the budget that says how it comes back", st.Evidence)
	}
	if rec := parkedRecordOf(t, r.state, bigSess.ID); rec.Parked == nil || rec.Parked.Cause != causeMemoryBudget {
		t.Fatalf("record Parked = %+v, want the memory-budget cause", rec.Parked)
	}
	// An idle session's last turn ended normally; it is not reported as cut short.
	if st.LastTurn != nil && st.LastTurn.Outcome == "interrupted" {
		t.Errorf("LastTurn = %+v, an idle session's stop must not read as interrupted", st.LastTurn)
	}
}

func TestMemoryBudget_StopsOnlyOnePerPass(t *testing.T) {
	r := newBudgetRig(t, testBudget)
	var srvs []*server
	for _, k := range []string{"a", "b", "c"} {
		_, s := r.session(t, k, 4*gib, false, nil)
		srvs = append(srvs, s)
	}
	running := func() int {
		n := 0
		for _, s := range srvs {
			if r.d.phaseOf(s) == phaseRunning {
				n++
			}
		}
		return n
	}
	r.d.checkMemory(nil)
	if got := running(); got != 2 {
		t.Fatalf("running after the first pass = %d, want 2", got)
	}
	r.d.checkMemory(nil) // 8 GiB still held: one more
	if got := running(); got != 1 {
		t.Fatalf("running after the second pass = %d, want 1", got)
	}
	r.d.checkMemory(nil) // 4 GiB: under the budget
	if got := running(); got != 1 {
		t.Fatalf("running after the third pass = %d, want 1 (under the budget)", got)
	}
}

func TestMemoryBudget_ABusySessionIsStoppedOnlyWhenNoIdleOneIsLeft(t *testing.T) {
	r := newBudgetRig(t, testBudget)
	busySess, busy := r.session(t, "busy", 4*gib, true, nil)
	_, idle := r.session(t, "idle", 2*gib, false, nil)

	r.d.checkMemory(nil)
	if r.d.phaseOf(idle) != phaseParked || r.d.phaseOf(busy) != phaseRunning {
		t.Fatalf("phases busy=%d idle=%d, want the idle one stopped though the busy one is larger",
			r.d.phaseOf(busy), r.d.phaseOf(idle))
	}

	r.mu.Lock()
	r.rss[busy.proc.cmd.Process.Pid] = 6 * gib // alone over the budget now, and busy
	r.mu.Unlock()
	r.d.checkMemory(nil)
	if got := r.d.phaseOf(busy); got != phaseParked {
		t.Fatalf("busy session phase = %d, want parked when nothing idle is left", got)
	}
	st := parkState(t, r.d, busySess.SessionRef)
	if st.LastTurn == nil || st.LastTurn.Outcome != "interrupted" || !st.LastTurn.Retryable {
		t.Errorf("LastTurn = %+v, want an interrupted, retryable turn", st.LastTurn)
	}
}

func TestMemoryBudget_ASessionNeedingItsCallersEnvironmentIsNeverTheVictim(t *testing.T) {
	r := newBudgetRig(t, testBudget)
	_, needsEnv := r.session(t, "needs-env", 4*gib, false, map[string]string{"SOME_TOKEN": "x"})
	_, plain := r.session(t, "plain", 2*gib, false, nil)

	r.d.checkMemory(nil)
	if r.d.phaseOf(needsEnv) != phaseRunning {
		t.Error("the session that cannot be started again from its record was stopped for the budget")
	}
	if r.d.phaseOf(plain) != phaseParked {
		t.Errorf("the other session phase = %d, want it stopped in its place", r.d.phaseOf(plain))
	}
}

func TestMemoryBudget_NoEligibleSessionSaysSo(t *testing.T) {
	r := newBudgetRig(t, testBudget)
	sink := &parkLog{}
	r.d.logf = sink.logf
	_, only := r.session(t, "needs-env", 6*gib, false, map[string]string{"SOME_TOKEN": "x"})
	r.d.checkMemory(nil)
	if r.d.phaseOf(only) != phaseRunning {
		t.Fatal("the only session was stopped though it cannot be started again")
	}
	if !sink.has("over the budget") {
		t.Error("no log line says the budget is exceeded and nothing could be stopped")
	}
}

func TestMemoryBudget_AStoppedSessionStaysStoppedAcrossARestartAndTheNextInputStartsIt(t *testing.T) {
	r := newBudgetRig(t, testBudget)
	sess, _ := r.session(t, "big", 6*gib, false, nil)
	r.d.checkMemory(nil)
	if err := r.d.Shutdown(); err != nil {
		t.Fatal(err)
	}

	d2, _ := restartWith(t, r.state, 0)
	known, ok := d2.wasSeen(sess.ID)
	if !ok {
		t.Fatal("the session is not known after the restart")
	}
	if got := d2.phaseOf(known.srv); got != phaseParked || known.srv.proc != nil {
		t.Fatalf("after the restart phase = %d (proc %v), want parked with nothing started", got, known.srv.proc)
	}
	if _, err := sendText(t, d2, sess.SessionRef, "hello"); err != nil {
		t.Fatalf("Send after a stop for the budget: %v", err)
	}
	known, _ = d2.wasSeen(sess.ID)
	if d2.phaseOf(known.srv) != phaseRunning {
		t.Errorf("phase after the next input = %d, want running", d2.phaseOf(known.srv))
	}
}

func TestByteSize(t *testing.T) {
	for in, want := range map[int64]string{512: "512 B", 2048: "2.0 KiB", 3 << 20: "3.0 MiB", 21<<30 + 400<<20: "21.4 GiB"} {
		if got := byteSize(in); got != want {
			t.Errorf("byteSize(%d) = %q, want %q", in, got, want)
		}
	}
}
