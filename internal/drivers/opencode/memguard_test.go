package opencode

import (
	"runtime"
	"strings"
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

func TestByteSize(t *testing.T) {
	for in, want := range map[int64]string{512: "512 B", 2048: "2.0 KiB", 3 << 20: "3.0 MiB", 21<<30 + 400<<20: "21.4 GiB"} {
		if got := byteSize(in); got != want {
			t.Errorf("byteSize(%d) = %q, want %q", in, got, want)
		}
	}
}
