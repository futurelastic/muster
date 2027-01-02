//go:build unix

package opencode

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// muster #398: a server process must not outlive the session it served. These
// tests start REAL processes (the test binary as a stand-in opencode, or a
// shell wearing a server's command line), because what they assert is whether
// the operating system still has one.

// A record the new service does not relaunch is still a session whose server the
// previous service left running. The caller-supplied environment is the common
// reason a session is not relaunched, and before #398 it was exactly the case
// whose server nothing ever stopped. The start-up sweep is off so it is the reap
// of the RECORDED server that acts.
func TestResume_ANonRelaunchableRecordsServerIsStoppedAtStart(t *testing.T) {
	state := t.TempDir()
	d1 := newStateDriver(t, state)
	t.Cleanup(func() { _ = d1.Shutdown() })
	sess := mustCreate(t, d1, "k1", fleet.SessionSpec{Name: "withenv", Env: map[string]string{"MODEL_KEY": "a-value"}})
	oldPid := inside(t, d1, sess.ID).Pid
	if !alive(oldPid) {
		t.Fatal("the first service's server is not running")
	}
	// No Shutdown: the service "crashed", and its server is still running.
	simulateCrash(d1)
	t.Cleanup(func() { killGroupOf(oldPid) })

	var logged logLines
	d2 := newStateDriver(t, state, withoutStartSweep(), WithLogf(logged.add))
	t.Cleanup(func() { _ = d2.Shutdown() })
	got, ok := listed(t, d2)[sess.ID]
	if !ok || got.State.Status != fleet.StatusUnknown {
		t.Fatalf("the session after the restart = %+v (listed: %v); want it listed unknown", got.State, ok)
	}
	if k, _ := d2.wasSeen(sess.ID); k.srv != nil {
		t.Fatal("a process was started for a session that cannot be relaunched faithfully")
	}
	waitGone(t, "the previous service's server of a session that was not relaunched", oldPid)
	if !logged.has("stopped a server left running", "pid "+strconv.Itoa(oldPid)) {
		t.Errorf("no log line says the server was stopped: %q", logged.all())
	}
}

// unknownSessionWithStray builds the state the close of an unknown session must
// cope with: a session listed unknown and a server the start-up reap did not
// stop, started by hand with its pid, port and binary written into the session's
// record the way a service's own start writes them. portShift moves the recorded
// port off the server's real one.
func unknownSessionWithStray(t *testing.T, portShift int) (d *Driver, state, id string, stray *server) {
	t.Helper()
	state = t.TempDir()
	d1 := newStateDriver(t, state)
	sess := mustCreate(t, d1, "k1", fleet.SessionSpec{Name: "withenv", Env: map[string]string{"MODEL_KEY": "a-value"}})
	if err := d1.Shutdown(); err != nil {
		t.Fatal(err)
	}
	d = newStateDriver(t, state, withoutStartSweep())
	t.Cleanup(func() { _ = d.Shutdown() })
	if k, ok := d.wasSeen(sess.ID); !ok || k.srv != nil {
		t.Fatalf("seen = %v, srv = %v; want an unknown session with no server of this service", ok, k.srv)
	}
	rec := d.store.load(sess.ID)
	if rec == nil {
		t.Fatal("the record of the unknown session cannot be read")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	stray, err = startServer(ctx, exe, t.TempDir(), "muster", d.buildEnv(rec.Dir, nil), nil)
	if err != nil {
		t.Fatalf("starting the stand-in server: %v", err)
	}
	t.Cleanup(stray.teardown)
	d.stampProcess(rec, stray)
	rec.Port += portShift
	if err := d.store.write(rec); err != nil {
		t.Fatal(err)
	}
	if !alive(rec.Pid) {
		t.Fatal("the stand-in server is not running")
	}
	return d, state, sess.ID, stray
}

// Closing a session that was listed unknown stops the server its record still
// names, whatever stopped the start-up reap from seeing it.
func TestClose_AnUnknownSessionStopsTheServerItsRecordNames(t *testing.T) {
	d, state, id, stray := unknownSessionWithStray(t, 0)
	pid := stray.proc.cmd.Process.Pid

	if _, err := d.Close(context.Background(), testReq, fleet.SessionRef{Machine: "test-machine", ID: id}); err != nil {
		t.Fatalf("Close: %v", err)
	}
	waitGone(t, "the server an unknown session's record named", pid)
	if len(recordFiles(t, state)) != 0 {
		t.Error("the record outlived Close")
	}
}

// The record is only a pointer: a process that is not the server it names — here
// a server on another port than the recorded one — is not touched by a close.
func TestClose_AnUnknownSessionLeavesAProcessItsRecordDoesNotDescribe(t *testing.T) {
	d, state, id, stray := unknownSessionWithStray(t, 1)
	pid := stray.proc.cmd.Process.Pid

	if _, err := d.Close(context.Background(), testReq, fleet.SessionRef{Machine: "test-machine", ID: id}); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !alive(pid) {
		t.Error("Close stopped a process whose port is not the recorded one")
	}
	if len(recordFiles(t, state)) != 0 {
		t.Error("the record outlived Close")
	}
}

// A close the caller's own expectation refuses stops nothing.
func TestClose_ARefusedCloseOfAnUnknownSessionStopsNothing(t *testing.T) {
	d, _, id, stray := unknownSessionWithStray(t, 0)
	pid := stray.proc.cmd.Process.Pid
	wrong := time.Unix(1, 0)
	req := fleet.RequestFrom(fleet.Caller{Principal: "isolation-test"})
	req.Expect.StartedAt = &wrong

	_, err := d.Close(context.Background(), req, fleet.SessionRef{Machine: "test-machine", ID: id})
	if err == nil {
		t.Fatal("Close succeeded against a start time that is not the session's")
	}
	if !alive(pid) {
		t.Error("a refused Close stopped the server")
	}
}

// reapStale answers for a pid only when the process there is the recorded
// server; a stranger holding a recorded pid is not touched.
func TestReapStale_AStrangerOnTheRecordedPidIsLeftAlone(t *testing.T) {
	stranger := spawnStandIn(t, standIn{tmpdir: "/tmp", leader: true})
	rec := &sessionRecord{ID: "ses_x", Pid: stranger.pid, Port: stranger.port + 1, Bin: "/no/such/opencode"}
	if stopped, _, _ := reapStale(rec, false); stopped {
		t.Error("reapStale stopped a process that is not the recorded server")
	}
	if !alive(stranger.pid) {
		t.Error("an unrelated process was stopped")
	}
}

// Any pid can be reused between listing a process and signalling it. The start
// time is what tells the two apart: a process whose start time is not the listed
// one is never signalled, however its pid was listed.
func TestStopListed_AnotherStartTimeIsNotSignalled(t *testing.T) {
	needsProcessScan(t)
	pid := spawnStray(t, strayAt{tmpdir: os.TempDir()})
	real, ok := entryOf(pid)
	if !ok {
		t.Skip("the process table cannot be read for this pid")
	}
	listed := []listedProc{{pid: pid, start: real.start + "-other", dir: "muster-opencode-1"}}

	stopped, left := stopListed("muster-opencode-1", listed)
	if len(stopped) != 0 || len(left) != 0 {
		t.Errorf("stopped = %+v, left = %+v; want nothing: the start time is not the listed one", stopped, left)
	}
	if !alive(pid) {
		t.Error("a process whose start time differs from the listed one was signalled")
	}
}

// muster #763 rework 1: only a RECORDED process is ever a root of the walk. The
// engine's own pid is never handed to stopListed — its group has already been
// stopped, so the pid may by now name a stranger — and a live process standing in
// for such a reused engine keeps its child. Before this, the engine was a root
// with no identity check, so this child would have been listed and signalled.
func TestStopListed_ALiveProcessIsNotWalkedFromAsAnEngine(t *testing.T) {
	needsProcessScan(t)

	// A live process with a child of its own, at the pid a reused engine would
	// hold. It is deliberately not in the list.
	pidfile := filepath.Join(t.TempDir(), "grand.pid")
	reused := descendantStray(pidfile)
	if err := reused.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = reused.Wait() }()
	t.Cleanup(func() {
		_ = killProc(reused.Process.Pid)
		killGroupOf(reused.Process.Pid)
	})
	child := waitPidfile(t, pidfile)
	t.Cleanup(func() { _ = killProc(child) })

	// A process the list DOES record, so stopListed has work to do and really runs.
	victim := spawnStray(t, strayAt{tmpdir: os.TempDir()})
	de, ok := entryOf(victim)
	if !ok {
		t.Skip("the process table cannot be read for this pid")
	}
	listed := []listedProc{{pid: victim, start: de.start, dir: "muster-opencode-1"}}

	stopped, left := stopListed("muster-opencode-1", listed)
	waitGone(t, "the process the list named", victim)

	if !alive(reused.Process.Pid) {
		t.Error("a live process at the engine's old pid was signalled")
	}
	if !alive(child) {
		t.Error("the child of a live process at the engine's old pid was signalled")
	}
	if len(stopped) != 1 || stopped[0].pid != victim {
		t.Errorf("stopped = %+v; want only the listed process (%d)", stopped, victim)
	}
	if len(left) != 0 {
		t.Errorf("left = %+v; want nothing", left)
	}
}

// ---- the start-up sweep ------------------------------------------------------

func needsProcessScan(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("the process scan reads the environment of another process, which only macOS and Linux offer")
	}
}

// logLines collects what a driver says, for the tests that assert on it.
type logLines struct {
	mu    sync.Mutex
	lines []string
}

func (l *logLines) add(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func (l *logLines) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.lines...)
}

func (l *logLines) has(parts ...string) bool {
	for _, line := range l.all() {
		ok := true
		for _, p := range parts {
			ok = ok && strings.Contains(line, p)
		}
		if ok {
			return true
		}
	}
	return false
}

// standIn is a process wearing a server's command line and environment: the
// test binary acting as the stand-in runtime (fakeopencode_test.go), started with
// `serve --port N --hostname 127.0.0.1` and the TMPDIR a scoped directory gives
// it. It has to be such a binary: macOS prints no environment for a protected
// system one (a shell, say), and the scan would then rightly see nothing.
type standIn struct {
	tmpdir string // its TMPDIR
	leader bool   // the leader of its own process group
	secret string // a value in its environment that must never be read back out
}

type runningStandIn struct {
	pid, port int
}

func spawnStandIn(t *testing.T, s standIn) runningStandIn {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	port, err := freePort()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "serve", "--port", strconv.Itoa(port), "--hostname", "127.0.0.1")
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + s.tmpdir, "TMPDIR=" + s.tmpdir, "OPENCODE_SERVER_USERNAME=muster", "OPENCODE_SERVER_PASSWORD=" + s.secret}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: s.leader}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	noteEngine(pid, port) // muster #941: it goes with the test process
	// Waited on, so a stopped stand-in is gone and not a zombie that still answers
	// signal 0.
	go func() { _ = cmd.Wait() }()
	t.Cleanup(func() {
		if s.leader {
			killGroupOf(pid)
		} else {
			_ = killProc(pid)
		}
	})
	waitStandInVisible(t, pid)
	return runningStandIn{pid: pid, port: port}
}

// waitStandInVisible waits, with a bound, until the process scan can see the
// stand-in's command line and environment (muster #1060). Start returns once
// the child's exec has closed its inherited descriptors, which can be a moment
// before /proc (Linux) or ps -E (macOS) shows the new program: a scan run right
// after Start read an empty command line and skipped the process.
func waitStandInVisible(t *testing.T, pid int) {
	t.Helper()
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		return
	}
	const bound = 5 * time.Second
	deadline := time.Now().Add(bound)
	for time.Now().Before(deadline) {
		if standInVisible(pid) {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("the stand-in (pid %d) is not visible to the process scan after %s", pid, bound)
}

// standInVisible reports whether what the scan reads of pid already carries
// the stand-in's serve command line and its scoped TMPDIR.
func standInVisible(pid int) bool {
	if runtime.GOOS == "darwin" {
		out, err := exec.Command("ps", "-ww", "-E", "-p", strconv.Itoa(pid), "-o", "command=").Output()
		if err != nil {
			return false
		}
		line := string(out)
		_, isServe := servePort(line)
		return isServe && strings.Contains(line, "TMPDIR=")
	}
	dir := filepath.Join("/proc", strconv.Itoa(pid))
	cmd, err := os.ReadFile(filepath.Join(dir, "cmdline"))
	if err != nil {
		return false
	}
	if _, isServe := servePort(nulToSpace(cmd)); !isServe {
		return false
	}
	env, err := os.ReadFile(filepath.Join(dir, "environ"))
	if err != nil {
		return false
	}
	return strings.Contains(nulToSpace(env), "TMPDIR=")
}

func scopedTmp(root string, n int) string {
	return filepath.Join(root, "muster-opencode-"+strconv.Itoa(n), "tmp")
}

// muster #1060: spawnStandIn now waits for the stand-in to be visible to the
// process scan, so the first read after it returns always finds the command
// line and environment. Before the wait, a constrained machine read an empty
// command line in about a quarter of starts and the scan skipped the process.
func TestSpawnStandIn_CommandLineAndEnvironmentAreReadableWhenItReturns(t *testing.T) {
	needsProcessScan(t)
	root := t.TempDir()
	const starts = 50
	empty := 0
	for i := 0; i < starts; i++ {
		p := spawnStandIn(t, standIn{tmpdir: scopedTmp(root, i), leader: true})
		if !standInVisible(p.pid) {
			empty++
		}
		killGroupOf(p.pid)
		waitGone(t, "stand-in "+strconv.Itoa(i), p.pid)
	}
	if empty != 0 {
		t.Fatalf("%d of %d first reads after spawnStandIn were empty; want 0", empty, starts)
	}
}

// What this asserts is the SERVER sweep. The sweep for the other processes of a
// session (muster #405) is off in this helper; strays_unix_test.go turns it on, and
// a process that is not a group's leader but carries a session's TMPDIR is stopped
// there.
func TestSweep_StopsOnlyServersUnderItsRootThatAreLeadersOfTheirGroup(t *testing.T) {
	needsProcessScan(t)
	const secret = "planted-credential-6f1c2a"
	state := t.TempDir()
	_, root := stateLayout(state)
	other := filepath.Join(t.TempDir(), "opencode", "dirs")

	orphan := spawnStandIn(t, standIn{tmpdir: scopedTmp(root, 111), leader: true, secret: secret})
	otherRoot := spawnStandIn(t, standIn{tmpdir: scopedTmp(other, 222), leader: true})
	unscoped := spawnStandIn(t, standIn{tmpdir: "/tmp", leader: true})
	notLeader := spawnStandIn(t, standIn{tmpdir: scopedTmp(root, 333), leader: false})

	var logged logLines
	d := newStateDriver(t, state, WithLogf(logged.add))
	t.Cleanup(func() { _ = d.Shutdown() })

	waitGone(t, "a server under the root with no session", orphan.pid)
	for name, p := range map[string]runningStandIn{
		"a server under another root":              otherRoot,
		"a process with no scoped environment":     unscoped,
		"a process that is not its group's leader": notLeader,
	} {
		if !alive(p.pid) {
			t.Errorf("%s was stopped", name)
		}
	}
	if !logged.has("stopped a server left running", "pid "+strconv.Itoa(orphan.pid), "port "+strconv.Itoa(orphan.port), "dir muster-opencode-111") {
		t.Errorf("no line names the stopped server: %q", logged.all())
	}
	if n := len(logged.all()); n != 1 {
		t.Errorf("%d log lines for one stopped server: %q", n, logged.all())
	}
	for _, line := range logged.all() {
		if strings.Contains(line, secret) || strings.Contains(line, "PASSWORD") {
			t.Errorf("a log line carries the environment: %q", line)
		}
	}
}

// Without a state directory the root is the OS temp directory, which is not the
// driver's alone: nothing is swept.
func TestSweep_DoesNotRunWithoutAStateDirectory(t *testing.T) {
	needsProcessScan(t)
	root := t.TempDir()
	p := spawnStandIn(t, standIn{tmpdir: scopedTmp(root, 1), leader: true})
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	d, err := New(context.Background(), "test-machine", WithBinary(exe), WithSessionRoot(root))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Shutdown() })
	if !alive(p.pid) {
		t.Error("a driver with no state directory stopped a server")
	}
}

// The measured case: a session closed while it was unknown leaves a server with
// no record and no directory. A restart finds it by its own environment.
func TestSweep_StopsAServerWhoseRecordAndDirectoryAreGone(t *testing.T) {
	needsProcessScan(t)
	state := t.TempDir()
	d1 := newStateDriver(t, state)
	t.Cleanup(func() { _ = d1.Shutdown() })
	sess := mustCreate(t, d1, "k1", fleet.SessionSpec{Name: "closed-while-unknown"})
	oldPid := inside(t, d1, sess.ID).Pid
	k, _ := d1.wasSeen(sess.ID)
	simulateCrash(d1)
	t.Cleanup(func() { killGroupOf(oldPid) })
	if err := os.Remove(filepath.Join(state, "opencode", "sessions", sess.ID+".json")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(k.srv.dir); err != nil {
		t.Fatal(err)
	}

	var logged logLines
	d2 := newStateDriver(t, state, WithLogf(logged.add))
	t.Cleanup(func() { _ = d2.Shutdown() })
	waitGone(t, "a server whose record and directory are gone", oldPid)
	if !logged.has("stopped a server left running", "pid "+strconv.Itoa(oldPid)) {
		t.Errorf("no log line says the server was stopped: %q", logged.all())
	}
}

// muster #763: a service that crashed left its engine running, and the engine
// left a tool server that ignores its closed input, with a child of its own. The
// start-up reap of the recorded server lists the server's descendants by parent
// pid before stopping it, so the hidden tool server and its child go too — the
// environment sweep alone would not name them. Adoption is off, as it was in the
// service that crashed, so the recorded server is reaped rather than taken over.
func TestOpen_StopsTheHiddenDescendantOfAnEngineACrashedServiceLeft(t *testing.T) {
	needsProcessScan(t)
	state := t.TempDir()
	d1 := newStateDriver(t, state, withStraySweep())
	t.Cleanup(func() { _ = d1.Shutdown() })
	sess := mustCreate(t, d1, "k1", fleet.SessionSpec{Name: "crashed"})
	engine := inside(t, d1, sess.ID).Pid
	child, grand := hiddenDescendantAt(t, d1, sess.ID)
	// No Shutdown: the service "crashed", and its engine is still running.
	simulateCrash(d1)
	t.Cleanup(func() { killGroupOf(engine) })

	d2 := newStateDriver(t, state, withoutStartSweep(), withStraySweep())
	t.Cleanup(func() { _ = d2.Shutdown() })
	waitGone(t, "the previous service's engine", engine)
	waitGone(t, "the hidden descendant of the crashed service's engine", child)
	waitGone(t, "the grandchild of the crashed service's engine", grand)
}

// ---- scoped directories no record names (muster #399) -------------------------

// Through the real start: with a state directory the driver removes the
// leftovers of a removal that did not finish and keeps a directory that may hold
// a conversation, a directory a record names, and one that was written a moment ago.
func TestOpen_RemovesRemnantDirectoriesNoRecordNames(t *testing.T) {
	needsProcessScan(t)
	state := t.TempDir()
	f := &scopedFixture{t: t, now: time.Now()}
	f.storeDir, f.root = stateLayout(state)
	for _, d := range []string{f.storeDir, f.root} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	old := 3 * time.Hour
	remnant := f.dir("muster-opencode-11", old, remnantXDG)
	scratch := f.dir("muster-opencode-12", old, remnantTmp)
	store := f.dir("muster-opencode-13", old, withStore)
	recent := f.dir("muster-opencode-14", time.Minute, remnantXDG)
	named := f.dir("muster-opencode-15", old, remnantXDG)
	// The record names a directory whose session cannot be relaunched here (it
	// carries caller-supplied environment), so the directory is kept as the
	// record's own.
	if err := (&recordStore{dir: f.storeDir}).write(&sessionRecord{ID: "ses_kept", Dir: named, EnvNames: []string{"X"}}); err != nil {
		t.Fatal(err)
	}

	var logged logLines
	d := newStateDriver(t, state, WithLogf(logged.add))
	t.Cleanup(func() { _ = d.Shutdown() })

	for _, p := range []string{remnant, scratch} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s was not removed at start (%v)", filepath.Base(p), err)
		}
	}
	for _, p := range []string{store, recent, named} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s was removed at start: %v", filepath.Base(p), err)
		}
	}
	if !logged.has("removed a session directory", "muster-opencode-11") {
		t.Errorf("no log line says the directory was removed: %q", logged.all())
	}
}

// ---- the count the doctor reports ---------------------------------------------

func TestOrphanServers_CountsServersNoRecordNames(t *testing.T) {
	needsProcessScan(t)
	state := t.TempDir()
	storeDir, root := stateLayout(state)
	recorded := spawnStandIn(t, standIn{tmpdir: scopedTmp(root, 1), leader: true})
	orphan := spawnStandIn(t, standIn{tmpdir: scopedTmp(root, 2), leader: true})
	other := spawnStandIn(t, standIn{tmpdir: scopedTmp(filepath.Join(t.TempDir(), "x"), 3), leader: true})
	_ = other

	pids, _, err := OrphanServers(state)
	if err != nil {
		t.Fatal(err)
	}
	if len(pids) != 2 || pids[0] != min(recorded.pid, orphan.pid) || pids[1] != max(recorded.pid, orphan.pid) {
		t.Fatalf("with no record: pids = %v; want the two servers under the root, %d and %d", pids, recorded.pid, orphan.pid)
	}

	store := &recordStore{dir: storeDir}
	if err := store.write(&sessionRecord{ID: "ses_recorded", Pid: recorded.pid, Port: recorded.port, Dir: filepath.Join(root, "muster-opencode-1")}); err != nil {
		t.Fatal(err)
	}
	pids, _, err = OrphanServers(state)
	if err != nil {
		t.Fatal(err)
	}
	if len(pids) != 1 || pids[0] != orphan.pid {
		t.Fatalf("with a record naming one: pids = %v; want only %d", pids, orphan.pid)
	}
}

// muster #678: the server scan must not count a process that belongs to another
// user — one that cannot own a scoped directory under our state root — as a
// server of ours it could not inspect. Counting it made the doctor warn on a
// machine nothing was wrong with, and held back the removal of directories that
// are ours. ownerUIDOfRoot stands in for the second account, named here by a uid
// no process on the test machine has.
func TestScan_SkipsProcessesOfAnotherOwner(t *testing.T) {
	needsProcessScan(t)
	state := t.TempDir()
	_, root := stateLayout(state)
	p := spawnStandIn(t, standIn{tmpdir: scopedTmp(root, 7), leader: true})

	t.Run("a process of the state directory's owner is found", func(t *testing.T) {
		found, _, err := scanServers(root)
		if err != nil {
			t.Fatal(err)
		}
		if len(found) != 1 || found[0].pid != p.pid {
			t.Fatalf("found = %+v; want the one server under the root", found)
		}
	})

	t.Run("a process of another owner is skipped, not counted", func(t *testing.T) {
		restore := ownerUIDOfRoot
		ownerUIDOfRoot = func(string) (int, error) { return 1 << 22, nil }
		t.Cleanup(func() { ownerUIDOfRoot = restore })

		found, uninspected, err := scanServers(root)
		if err != nil {
			t.Fatal(err)
		}
		if len(found) != 0 {
			t.Errorf("found = %+v; want none: the process under the root is another user's", found)
		}
		// A process of a uid that owns nothing here must not be read as one of
		// ours that failed to be inspected.
		if uninspected != 0 {
			t.Errorf("uninspected = %d; want 0: another user's process is not ours to count", uninspected)
		}
		if !alive(p.pid) {
			t.Error("the scan stopped a process")
		}
	})
}

// muster #678: a doctor run as a user who cannot read the service's directory
// must say it could not tell, not fall back to its own uid and pass. The state
// directory is mode 0700, so from another user the stat of it is "permission
// denied", not "does not exist"; an unenterable parent stands in for that here.
// Before the fix such a run counted nothing and reported a pass.
func TestScan_UnreadableOwnerIsAnError(t *testing.T) {
	needsProcessScan(t)
	if os.Getuid() == 0 {
		t.Skip("root traverses a directory whatever its mode")
	}
	parent := t.TempDir()
	state := filepath.Join(parent, "state")
	if err := os.Mkdir(state, 0o700); err != nil {
		t.Fatal(err)
	}
	_, root := stateLayout(state)
	if err := os.Chmod(parent, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })

	_, _, err := scanServers(root)
	if err == nil {
		t.Fatal("scanServers returned no error for an owner it cannot read: a row would pass without having looked")
	}
	if errors.Is(err, ErrScanUnsupported) {
		t.Fatalf("err = %v; the platform can list processes, so this is not unsupported", err)
	}
	// A doctor row names no path, so the error must not carry one.
	if strings.Contains(err.Error(), parent) {
		t.Errorf("err %q names a directory", err.Error())
	}
}

func TestSplitPSLine(t *testing.T) {
	cases := []struct {
		line           string
		pid, pgid, uid int
		cmd            string
		ok             bool
	}{
		{"  3410  3410   501 /Users/x/.local/bin/opencode serve --port 49458", 3410, 3410, 501, "/Users/x/.local/bin/opencode serve --port 49458", true},
		{"72562 72562     0 /bin/x a  b", 72562, 72562, 0, "/bin/x a  b", true},
		{"  1  1  0 ", 0, 0, 0, "", false},
		{"x 1 2 cmd", 0, 0, 0, "", false},
		{"", 0, 0, 0, "", false},
	}
	for _, tc := range cases {
		pid, pgid, uid, cmd, ok := splitPSLine(tc.line)
		if pid != tc.pid || pgid != tc.pgid || uid != tc.uid || cmd != tc.cmd || ok != tc.ok {
			t.Errorf("splitPSLine(%q) = %d %d %d %q %v; want %d %d %d %q %v", tc.line, pid, pgid, uid, cmd, ok, tc.pid, tc.pgid, tc.uid, tc.cmd, tc.ok)
		}
	}
}

// macOS prints no environment for a protected process; such a line must read as
// "could not be inspected", never as a server that is not ours.
func TestEnvHidden(t *testing.T) {
	if !envHidden("sh -c sleep 30; : serve --port 5 --hostname 127.0.0.1") {
		t.Error("a line with no environment was not read as hidden")
	}
	if envHidden("/bin/opencode serve --port 5 --hostname 127.0.0.1 PATH=/usr/bin HOME=/x TMPDIR=/x/tmp") {
		t.Error("a line with an environment was read as hidden")
	}
}

// muster #704 (rework 3): after SIGKILL a killed process leaves the process table
// only once it is reaped, and a re-parented engine is reaped by the system, which
// takes a moment — so stopGroups must wait a bounded time after the kill before
// it reports survivors, or it calls a dead process alive (macOS measured 19
// stopped engines reported still running). This is that wait, exercised with a
// stand-in for the process table (stillRunning) so it needs no real process and
// no sleep that races one: whether the pid "left the table" is decided poll by
// poll, so the test is deterministic. No test in this package calls t.Parallel,
// so swapping the package variable for the length of a subtest is safe.
func TestWaitGroupGone_WaitsForTheTableAndReportsWhatIsLeft(t *testing.T) {
	restore := stillRunning
	t.Cleanup(func() { stillRunning = restore })

	t.Run("every pid gone ends the wait at once", func(t *testing.T) {
		stillRunning = func(int) bool { return false }
		start := time.Now()
		if left := waitGroupGone([]int{11, 12}, time.Minute); len(left) != 0 {
			t.Fatalf("left = %v; want none", left)
		}
		if waited := time.Since(start); waited > 100*time.Millisecond {
			t.Errorf("waited %v with nothing left; want the wait to end at once", waited)
		}
	})

	t.Run("a pid that leaves after a few polls is not reported, and the wait ends early", func(t *testing.T) {
		var calls int
		stillRunning = func(int) bool { calls++; return calls <= 3 }
		const grace = 5 * time.Second
		start := time.Now()
		if left := waitGroupGone([]int{11}, grace); len(left) != 0 {
			t.Fatalf("left = %v; want none: the pid left after three polls", left)
		}
		if waited := time.Since(start); waited >= grace {
			t.Errorf("waited %v; want it to end early once the pid is gone", waited)
		}
	})

	t.Run("a pid that never leaves is reported after the grace", func(t *testing.T) {
		stillRunning = func(int) bool { return true }
		const grace = 150 * time.Millisecond
		start := time.Now()
		left := waitGroupGone([]int{11, 12}, grace)
		if len(left) != 2 || left[0] != 11 || left[1] != 12 {
			t.Fatalf("left = %v; want both pids", left)
		}
		if waited := time.Since(start); waited < grace {
			t.Errorf("waited %v; want the full grace %v before reporting", waited, grace)
		} else if waited > grace+2*time.Second {
			t.Errorf("waited %v; want it to stop soon after the grace %v", waited, grace)
		}
	})
}
