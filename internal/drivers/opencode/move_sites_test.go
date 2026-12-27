package opencode

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/privfs"
	"github.com/futurelastic/muster/internal/sessionenv"
)

// muster #770 rework, point 2: a move the driver ends on purpose (a close, a
// shutdown) must not leave the session listed as "being moved" with no move
// running. Both finishes — a revive (revive.go) and a wake (park.go) — return at
// once on a cancelled move, and these drive them directly so the listing the
// caller sees afterwards is checked without a runtime.

// A cancelled revive restores the reason the listing had before the move said
// "being moved", and leaves the session exactly as revivable as it was.
func TestMove_CancelledReviveLeavesTheListingAsItWas(t *testing.T) {
	d := moveDriver(t)
	const id = "ses_revive_cancel"
	orig := "the runtime did not answer"
	d.markSeen(id, knownSession{name: "rev", dir: t.TempDir(), unknown: orig, recreate: recreateCallerEnv})
	// What the move's own evidence writes while it runs: the listing would read
	// this instead of the original reason.
	d.refreshSeen(id, func(k *knownSession) { k.unknown = movingEvidence(1 << 20) })

	d.finishRevive(id, nil, "", "", orig, nil, nil, context.Canceled)

	cur, ok := d.wasSeen(id)
	if !ok {
		t.Fatal("a cancelled revive forgot the session")
	}
	if cur.unknown != orig {
		t.Errorf("unknown = %q, want the original reason %q restored", cur.unknown, orig)
	}
	if cur.recreate != recreateCallerEnv {
		t.Errorf("recreate = %v, want the session still revivable as %v", cur.recreate, recreateCallerEnv)
	}
	if cur.srv != nil {
		t.Error("a cancelled revive placed a server")
	}
}

// A cancelled wake clears the "being moved" evidence from the parked server, so
// the session is listed as parked again and not as moving.
func TestMove_CancelledWakeClearsTheMovingEvidence(t *testing.T) {
	d := moveDriver(t)
	const id = "ses_wake_cancel"
	old := &server{}
	d.markSeen(id, knownSession{name: "wake", srv: old})
	d.noteMoving(old, 1<<20)
	if n := old.park.Load(); n == nil || n.moving == 0 {
		t.Fatal("noteMoving did not record the move")
	}

	d.finishWake(id, old, nil, context.Canceled)

	if n := old.park.Load(); n == nil || n.moving != 0 {
		t.Errorf("park note after a cancelled wake = %+v, want the moving evidence cleared", n)
	}
	cur, ok := d.wasSeen(id)
	if !ok || cur.srv != old {
		t.Errorf("wasSeen = %+v, %v, want the parked server kept", cur, ok)
	}
}

// A move that failed for a reason of its own (not a cancel) still records the
// failure on the parked server — the cancelled path must not swallow that.
func TestMove_FailedWakeRecordsTheFailure(t *testing.T) {
	d := moveDriver(t)
	const id = "ses_wake_fail"
	old := &server{}
	d.markSeen(id, knownSession{name: "wake", srv: old})
	d.noteMoving(old, 1<<20)

	d.finishWake(id, old, nil, context.DeadlineExceeded)

	n := old.park.Load()
	if n == nil || n.moving != 0 || n.reviveErr == "" {
		t.Errorf("park note after a failed wake = %+v, want the failure kept and moving cleared", n)
	}
	if cur, ok := d.wasSeen(id); !ok || cur.srv != old {
		t.Errorf("wasSeen = %+v, %v, want the parked server kept", cur, ok)
	}
}

// muster #770 rework, point 1: the places that start a move each have a test.
// The seam (moveStart) drives Revive, a parked wake and restartWedged, which is
// where their waiting and joining is decided; Close and Shutdown go through a
// real relaunchWith against the stand-in, because "leaves no process" and "a
// cancelled start reads as cancelled" are what the seam skips.

// newMoveStateDriver is an isolated driver over stateDir whose runtime speaks
// 2.x: the test binary re-executes itself as the stand-in, reporting 2.6.6 both
// on the probe's `--version` (FAKE_OPENCODE_VERSION, which the probe inherits)
// and in a spawned session's own environment (the WithSessionEnv entry, which
// the built session environment applies). The 2 s deadline keeps a fabricated
// history a move while still leaving room for the HTTP round trips some paths
// make. It registers a shutdown, so a test that drives a real relaunch leaves no
// process behind.
func newMoveStateDriver(t *testing.T, state string, extra ...Option) *Driver {
	t.Helper()
	t.Setenv("FAKE_OPENCODE_VERSION", "2.6.6")
	versionFile := filepath.Join(t.TempDir(), "opencode-version")
	if err := os.WriteFile(versionFile, []byte("2.6.6\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	opts := append([]Option{
		WithDeadline(2000),
		WithSessionEnv([]sessionenv.Entry{{Name: "FAKE_OPENCODE_VERSION", FromFile: versionFile}}),
	}, extra...)
	d := newStateDriver(t, state, opts...)
	t.Cleanup(func() { _ = d.Shutdown() })
	return d
}

// warmWire2 makes the driver hold its verdict on the runtime's line before a test
// drives a path that reads it, so the first read is not itself the probe.
func warmWire2(t *testing.T, d *Driver) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if w := d.runtimeWireFor(ctx); w != wire2 {
		t.Fatalf("the runtime reads as %v, want the 2.x line", w)
	}
}

// retryableErr reports whether err is the retryable answer a caller gets when a
// move outlives its own context.
func retryableErr(err error) bool {
	var fe *fleet.Error
	return errors.As(err, &fe) && fe.Retryable
}

// waitMoveFor waits until no move is under way for id, so a test reads the
// listing only after the move settled.
func waitMoveFor(t *testing.T, d *Driver, id string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if d.moveFor(id) == nil {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("the move for %s never settled", id)
}

// servePid waits for the stand-in serving in dir to write the pid its
// `.fake-pidfile` marker asked for, and returns it. It is how a test watches the
// real process a move started.
func servePid(t *testing.T, dir string) int {
	t.Helper()
	path := filepath.Join(dir, ".fake-serving-pid")
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(path)
		// The stand-in's write creates the file empty and then fills it, so an
		// empty one is not written yet (muster #949).
		if text := strings.TrimSpace(string(raw)); err == nil && text != "" {
			pid, err := strconv.Atoi(text)
			if err != nil {
				t.Fatalf("reading %s: %v", path, err)
			}
			return pid
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("the stand-in never wrote its pid in %s", dir)
	return 0
}

// muster #949: a pid file read between its creation and its first write is
// empty, and servePid waits for the pid rather than failing on it.
func TestServePidWaitsForThePidNotOnlyTheFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".fake-serving-pid")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	written := make(chan error, 1)
	go func() {
		time.Sleep(50 * time.Millisecond)
		written <- os.WriteFile(path, []byte("4321"), 0o600)
	}()
	if got := servePid(t, dir); got != 4321 {
		t.Errorf("servePid = %d, want 4321", got)
	}
	if err := <-written; err != nil {
		t.Fatal(err)
	}
}

// plantMarker writes an empty marker file in dir, so the stand-in sees it.
func plantMarker(t *testing.T, dir, name string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

// plantHistoryIn makes a 1.x-store database of size bytes (sparse) under dir.
func plantHistoryIn(t *testing.T, dir string, size int64) {
	t.Helper()
	dst := filepath.Join(scopedEnv(dir)["XDG_DATA_HOME"], "opencode")
	if err := os.MkdirAll(dst, 0o700); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(filepath.Join(dst, "opencode.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(size); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
}

// newMoveRecord fabricates a session as a restart would find it: a directory
// this driver made under its session root, holding a 1.x history of size bytes,
// and a record naming the 1.x line. A relaunch does not create the scoped
// subdirectories (only a fresh create does), so the fabricated directory makes
// them itself.
func newMoveRecord(t *testing.T, d *Driver, id string, size int64, cwd string) *sessionRecord {
	t.Helper()
	if err := privfs.MkdirAll(d.sessionRoot); err != nil {
		t.Fatal(err)
	}
	dir, err := privfs.MkdirTemp(d.sessionRoot, "muster-opencode-")
	if err != nil {
		t.Fatal(err)
	}
	for _, sub := range sessionSubdirs() {
		if err := privfs.MkdirAll(filepath.Join(dir, sub)); err != nil {
			t.Fatal(err)
		}
	}
	plantHistoryIn(t, dir, size)
	return &sessionRecord{ID: id, Cwd: cwd, Dir: dir, Wire: wire1RecordName}
}

// The first place: Revive (revive.go). A revive whose start is a move waits only
// as long as its own context, answers retryable, and leaves the move running; a
// repeat joins it; when the move settles the session is back and only one start
// ran.
func TestMove_ReviveWaitsOnlyItsDeadlineThenJoinsTheMove(t *testing.T) {
	d := newMoveStateDriver(t, t.TempDir())
	warmWire2(t, d)
	const id = "ses_revive_move"
	rec := newMoveRecord(t, d, id, 64<<20, t.TempDir())
	rec.EnvNames = []string{"MODEL_KEY"}
	if err := d.store.write(rec); err != nil {
		t.Fatal(err)
	}
	orig := "its runtime did not come back"
	d.markSeen(id, knownSession{name: "rev", dir: rec.Dir, recreate: recreateCallerEnv, unknown: orig})

	started, release := make(chan struct{}), make(chan struct{})
	var starts atomic.Int32
	d.moveStart = func(ctx context.Context, _ *sessionRecord, _ map[string]string) (*server, *fleet.TurnEnd, error) {
		if starts.Add(1) == 1 {
			close(started)
		}
		select {
		case <-release:
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
		return &server{}, nil, nil
	}

	spec := driver.ReviveSpec{Env: map[string]string{"MODEL_KEY": "x"}}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := d.Revive(ctx, testReq, fleet.SessionRef{ID: id}, spec); !retryableErr(err) {
		t.Fatalf("Revive = %v, want a retryable error while the move runs", err)
	}
	<-started
	if cur, _ := d.wasSeen(id); !strings.Contains(cur.unknown, "being moved") {
		t.Errorf("the listing says %q, want it to say the history is being moved", cur.unknown)
	}
	if d.moveFor(id) == nil {
		t.Fatal("the move was not registered")
	}
	// A repeat joins the move under way rather than starting a second.
	ctx2, cancel2 := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel2()
	if _, err := d.Revive(ctx2, testReq, fleet.SessionRef{ID: id}, spec); !retryableErr(err) {
		t.Fatalf("a repeat Revive = %v, want the same retryable answer", err)
	}
	if got := starts.Load(); got != 1 {
		t.Errorf("the start ran %d times, want 1 (the repeat joined the move)", got)
	}
	close(release)
	waitMoveFor(t, d, id)
	cur, ok := d.wasSeen(id)
	if !ok || cur.srv == nil || cur.unknown != "" || cur.recreate != recreateNone {
		t.Errorf("after the move: %+v, want a server, no reason, and no recreate cause", cur)
	}
}

// The second place: a parked wake (park.go), reached through Interrupt. A wake
// whose start is a move answers retryable and the move goes on without it; when
// it settles the parked server is replaced, and the next Interrupt reaches the
// runtime the move started.
func TestMove_ParkedWakeWaitsOnlyItsDeadlineThenReachesTheRuntime(t *testing.T) {
	d := newMoveStateDriver(t, t.TempDir())
	warmWire2(t, d)
	const id = "ses_wake_move"
	rec := newMoveRecord(t, d, id, 64<<20, t.TempDir())
	if err := d.store.write(rec); err != nil {
		t.Fatal(err)
	}
	old := &server{dir: rec.Dir}
	old.park.Store(&parkNote{})
	d.markSeen(id, knownSession{name: "wake", srv: old, dir: rec.Dir, cwd: fleet.AbsolutePath(rec.Cwd)})

	f := newFakeServer(t)
	f.sessions[id] = wireSession{ID: id}

	started, release := make(chan struct{}), make(chan struct{})
	d.moveStart = func(ctx context.Context, _ *sessionRecord, _ map[string]string) (*server, *fleet.TurnEnd, error) {
		close(started)
		select {
		case <-release:
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
		return &server{baseURL: f.baseURL(), username: f.username, password: f.password}, nil, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := d.Interrupt(ctx, testReq, fleet.SessionRef{ID: id}); !retryableErr(err) {
		t.Fatalf("Interrupt = %v, want a retryable error while the move runs", err)
	}
	<-started
	close(release)
	waitMoveFor(t, d, id)
	if cur, ok := d.wasSeen(id); !ok || cur.srv == nil || cur.srv == old {
		t.Fatalf("after the move: %+v, %v, want the parked server replaced", cur, ok)
	}
	// The next Interrupt reaches the runtime the move started.
	if _, err := d.Interrupt(context.Background(), testReq, fleet.SessionRef{ID: id}); err != nil {
		t.Fatalf("the second Interrupt = %v, want it to reach the runtime", err)
	}
	reached := false
	for _, r := range f.requestsSnapshot() {
		if r.method == "POST" && r.path == "/session/"+id+"/abort" {
			reached = true
		}
	}
	if !reached {
		t.Error("the second Interrupt never reached the runtime's abort route")
	}
}

// The third place: restartWedged (wedge.go). A wedged session whose history is
// being moved is restarted through a detached move; restartWedged returns and
// releases the session's lock while the move runs, and the move outlives the
// driver's own deadline.
func TestMove_RestartWedgedFinishesPastTheDeadlineAndFreesTheLock(t *testing.T) {
	d := newMoveStateDriver(t, t.TempDir(), WithDeadline(1))
	warmWire2(t, d)
	const id = "ses_wedged_move"
	rec := newMoveRecord(t, d, id, 64<<20, t.TempDir())
	if err := d.store.write(rec); err != nil {
		t.Fatal(err)
	}
	// A session found after a restart has a persisted server: its directory must
	// survive the stop a restart makes (process.go stop keeps a persisted dir).
	srv := &server{dir: rec.Dir}
	srv.persisted.Store(true)
	d.markSeen(id, knownSession{name: "w", srv: srv, dir: rec.Dir, cwd: fleet.AbsolutePath(rec.Cwd)})

	started, release := make(chan struct{}), make(chan struct{})
	d.moveStart = func(ctx context.Context, _ *sessionRecord, _ map[string]string) (*server, *fleet.TurnEnd, error) {
		close(started)
		select {
		case <-release:
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
		return &server{}, nil, nil
	}

	d.restartWedged(srv, "the runtime stopped answering")
	<-started
	if d.moveFor(id) == nil {
		t.Fatal("restartWedged did not leave a move running")
	}
	// The session's lifecycle lock is free while the move runs: nobody waits for
	// a move while holding it.
	locked := make(chan struct{})
	go func() {
		unlock := d.lockLifecycle(id)
		close(locked)
		unlock()
	}()
	select {
	case <-locked:
	case <-time.After(2 * time.Second):
		t.Fatal("the session's lifecycle lock was held while the move ran")
	}
	// The move outlives the driver's own deadline (1 ms): it is not bounded by it.
	time.Sleep(50 * time.Millisecond)
	if d.moveFor(id) == nil {
		t.Fatal("the move did not outlive the driver's deadline")
	}
	close(release)
	waitMoveFor(t, d, id)
	if cur, ok := d.wasSeen(id); !ok || cur.srv == nil || cur.srv == srv {
		t.Errorf("after the move: %+v, %v, want the wedged server replaced", cur, ok)
	}
}

// The fourth place: Close (ops.go), through a real relaunchWith: a move under way
// is cancelled and waited for, the process it started is gone, and the session's
// directory is removed.
func TestMove_CloseDuringAMoveReturnsAndLeavesNothing(t *testing.T) {
	d := newMoveStateDriver(t, t.TempDir())
	warmWire2(t, d)
	const id = "ses_close_move"
	cwd := t.TempDir()
	rec := newMoveRecord(t, d, id, 64<<20, cwd)
	if err := d.store.write(rec); err != nil {
		t.Fatal(err)
	}
	old := &server{dir: rec.Dir}
	old.park.Store(&parkNote{})
	d.markSeen(id, knownSession{name: "parked", srv: old, dir: rec.Dir, cwd: fleet.AbsolutePath(rec.Cwd)})

	workdir := string(wire2Workdir(wire2, fleet.AbsolutePath(cwd)))
	if err := os.MkdirAll(workdir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{cwd, workdir} {
		plantMarker(t, dir, ".fake-migrating")
		plantMarker(t, dir, ".fake-pidfile")
	}

	// The move starts, is held in the readiness wait, and this caller gives up.
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := d.Interrupt(ctx, testReq, fleet.SessionRef{ID: id}); !retryableErr(err) {
		t.Fatalf("Interrupt = %v, want a retryable error while the move runs", err)
	}
	pid := servePid(t, workdir)

	closeCtx, cancelClose := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelClose()
	ack, err := d.Close(closeCtx, testReq, fleet.SessionRef{ID: id})
	if err != nil {
		t.Fatalf("Close = %v, want it to cancel the move and close", err)
	}
	if !ack.Accepted {
		t.Errorf("Close ack = %+v, want accepted", ack)
	}
	if _, err := os.Stat(rec.Dir); !os.IsNotExist(err) {
		t.Errorf("the session directory survives a close: stat err = %v", err)
	}
	waitGone(t, "the runtime the cancelled move started", pid)
	if d.moveFor(id) != nil {
		t.Error("a move outlived the close")
	}
	if _, ok := d.wasSeen(id); ok {
		t.Error("the closed session is still listed")
	}
}

// The fifth place: Shutdown (opencode.go), through a real relaunchWith: the move
// under way is cancelled and waited for, its process is gone, and the record
// carries no "relaunch failed" mark.
func TestMove_ShutdownDuringAMoveLeavesNothing(t *testing.T) {
	d := newMoveStateDriver(t, t.TempDir())
	warmWire2(t, d)
	const id = "ses_shutdown_move"
	cwd := t.TempDir()
	rec := newMoveRecord(t, d, id, 64<<20, cwd)
	if err := d.store.write(rec); err != nil {
		t.Fatal(err)
	}
	srv := &server{dir: rec.Dir}
	srv.persisted.Store(true)
	d.markSeen(id, knownSession{name: "w", srv: srv, dir: rec.Dir, cwd: fleet.AbsolutePath(rec.Cwd)})

	workdir := string(wire2Workdir(wire2, fleet.AbsolutePath(cwd)))
	if err := os.MkdirAll(workdir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{cwd, workdir} {
		plantMarker(t, dir, ".fake-migrating")
		plantMarker(t, dir, ".fake-pidfile")
	}

	d.restartWedged(srv, "test cause")
	pid := servePid(t, workdir)
	if d.moveFor(id) == nil {
		t.Fatal("restartWedged did not leave a move running")
	}

	if err := d.Shutdown(); err != nil {
		t.Errorf("Shutdown = %v, want nil", err)
	}
	waitGone(t, "the runtime the shutdown cancelled", pid)
	if d.moveFor(id) != nil {
		t.Error("a move outlived the shutdown")
	}
	if got := d.store.load(id).RelaunchFailedAtMs; got != 0 {
		t.Errorf("RelaunchFailedAtMs = %d, want 0: a cancelled move is not a failed relaunch", got)
	}
}

// No more moves run at once than there are slots, even when a supervisor asks for
// more: a move that cannot take a slot waits for one, it does not run.
func TestMove_NoMoreRunsAtOnceThanThereAreSlots(t *testing.T) {
	d := moveDriver(t)
	slots := d.resumeSlots()
	if slots < 1 {
		slots = 1
	}
	total := slots + 3
	release := make(chan struct{})
	var running, maxRunning atomic.Int32
	d.moveStart = func(ctx context.Context, _ *sessionRecord, _ map[string]string) (*server, *fleet.TurnEnd, error) {
		cur := running.Add(1)
		for {
			peak := maxRunning.Load()
			if cur <= peak || maxRunning.CompareAndSwap(peak, cur) {
				break
			}
		}
		select {
		case <-release:
		case <-ctx.Done():
		}
		running.Add(-1)
		return &server{}, nil, nil
	}
	var moves []*move
	for i := 0; i < total; i++ {
		id := "ses_slot_" + strconv.Itoa(i)
		d.markSeen(id, knownSession{name: id, recreate: recreateCallerEnv})
		m := d.startMove(&sessionRecord{ID: id}, nil, time.Minute, 4096, func(*server, *fleet.TurnEnd, error) {})
		if m == nil {
			t.Fatalf("startMove %d returned nil", i)
		}
		moves = append(moves, m)
	}
	// Wait until the slots are full, then confirm no more started.
	deadline := time.Now().Add(5 * time.Second)
	for running.Load() < int32(slots) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := running.Load(); got != int32(slots) {
		t.Fatalf("running = %d, want the %d slots full", got, slots)
	}
	time.Sleep(100 * time.Millisecond)
	if got := running.Load(); got != int32(slots) {
		t.Errorf("running = %d after a wait, want no more than the %d slots", got, slots)
	}
	if got := maxRunning.Load(); got != int32(slots) {
		t.Errorf("the most moves at once was %d, want %d", got, slots)
	}
	close(release)
	for _, m := range moves {
		<-m.done
	}
	if got := maxRunning.Load(); got != int32(slots) {
		t.Errorf("the most moves at once ended at %d, want %d", got, slots)
	}
}
