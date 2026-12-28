//go:build unix

package opencode

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// muster #941: what ends a run's engines when the test process itself is gone.
// The cleanup (stopEnginesUnder) and the check after m.Run
// (guardAgainstLeakedEngines) are both code of the test process, so neither runs
// when it is killed or times out, and an engine leads a process group of its own
// that nothing else stops.
//
// The watcher is a second process. It is told of each engine as it starts, over
// a pipe whose write end only the test process holds, so the kernel closes the
// pipe however that process ends, on Linux and macOS alike. It then ends every
// engine it was told of that is still there.

// startedEngine is one engine this run started: its pid, which is also its
// process group, and the port it serves on. Both must match before anything is
// signalled, so a pid the system has since given to another process is left
// alone.
type startedEngine struct{ pid, port int }

var startedEngines struct {
	sync.Mutex
	list []startedEngine
	pipe *os.File // the watcher's input; nil when no watcher runs
}

// startEngineWatch starts the watcher and reports every engine to it from here
// on. Called once, by TestMain, before any test runs.
func startEngineWatch() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	defer r.Close()
	cmd := exec.Command(exe, engineWatchArg)
	// No standard output or error: `go test` waits for whoever holds those.
	cmd.Stdin = r
	// A session of its own: what stops the test run's process group or closes its
	// terminal (Ctrl-C, the end of the session that ran it) must not stop the
	// watcher with it.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		_ = w.Close()
		return err
	}
	go func() { _ = cmd.Wait() }()
	startedEngines.pipe = w
	engineStarted = noteEngine
	return nil
}

// noteEngine records an engine and tells the watcher of it. The driver calls it
// through engineStarted; a test that starts an engine itself calls it directly.
func noteEngine(pid, port int) {
	startedEngines.Lock()
	defer startedEngines.Unlock()
	startedEngines.list = append(startedEngines.list, startedEngine{pid: pid, port: port})
	if startedEngines.pipe == nil {
		return
	}
	// One short write, so it arrives whole or not at all.
	if _, err := fmt.Fprintf(startedEngines.pipe, "%d %d\n", pid, port); err != nil {
		fmt.Fprintf(os.Stderr, "opencode: the engine watcher is gone, engine pid %d is not watched: %v\n", pid, err)
	}
}

// runEngineWatch is the watcher process: it reads engines until the test process
// closes its end, by ending in whatever way, and then ends the ones still there.
func runEngineWatch(in io.Reader) {
	var engines []startedEngine
	lines := bufio.NewScanner(in)
	for lines.Scan() {
		var e startedEngine
		if _, err := fmt.Sscan(lines.Text(), &e.pid, &e.port); err == nil && e.pid > 1 {
			engines = append(engines, e)
		}
	}
	// A process table that cannot be read is not an empty one, so it is read
	// again until the deadline.
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		targets, err := liveEngines(engines)
		if err == nil && len(targets) == 0 {
			return
		}
		for _, target := range targets {
			_ = syscall.Kill(target, syscall.SIGKILL)
		}
	}
}

// liveEngines returns what to signal for the engines still running: the negated
// group id of an engine's group while any server in it serves the engine's port
// (a wrapper's server can be its child), or the pid alone for a stand-in that
// was started without a group of its own.
func liveEngines(engines []startedEngine) ([]int, error) {
	if len(engines) == 0 {
		return nil, nil
	}
	out, err := exec.Command("ps", "-axww", "-o", "pid=,pgid=,uid=,command=").Output()
	if err != nil {
		return nil, err
	}
	ports := make(map[startedEngine]bool, len(engines))
	for _, e := range engines {
		ports[e] = true
	}
	var targets []int
	for _, line := range strings.Split(string(out), "\n") {
		pid, pgid, _, cmd, ok := splitPSLine(line)
		if !ok {
			continue
		}
		port, isServe := servePort(cmd)
		if !isServe {
			continue
		}
		switch {
		case ports[startedEngine{pid: pgid, port: port}]:
			targets = append(targets, -pgid)
		case ports[startedEngine{pid: pid, port: port}]:
			targets = append(targets, pid)
		}
	}
	return targets, nil
}

// liveStartedEngines is liveEngines over what this run has started, as pids.
func liveStartedEngines() []int {
	startedEngines.Lock()
	engines := append([]startedEngine(nil), startedEngines.list...)
	startedEngines.Unlock()
	targets, err := liveEngines(engines)
	if err != nil {
		return nil
	}
	for i, target := range targets {
		if target < 0 {
			targets[i] = -target
		}
	}
	return targets
}

const (
	// holdEngineEnv names the directory in which a second run of this test binary
	// starts an engine and then waits to be killed.
	holdEngineEnv = "MUSTER_TEST_HOLD_AN_ENGINE"
	// heldEngineLine begins the line on which that run names the engine's pid.
	heldEngineLine = "engine-held "
)

// holdAnEngine is the second run: it starts an engine, names it, and waits.
func holdAnEngine(t *testing.T, dir string) {
	d := newStateDriver(t, filepath.Join(dir, "state"))
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{Cwd: fleet.AbsolutePath(filepath.Join(dir, "cwd"))})
	fmt.Printf("%s%d\n", heldEngineLine, inside(t, d, sess.ID).Pid)
	// The first run holds the other end: if that one is gone, this one ends too.
	_, _ = io.Copy(io.Discard, os.Stdin)
}

// muster #941: the case no cleanup can cover. A second run of this test binary
// starts an engine and is killed with SIGKILL while the engine is up; the engine
// must end all the same.
func TestEngines_AKilledTestRunLeavesNoEngine(t *testing.T) {
	if dir := os.Getenv(holdEngineEnv); dir != "" {
		holdAnEngine(t, dir)
		return
	}
	needsProcessScan(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for _, sub := range []string{"state", "cwd"} {
		if err := os.Mkdir(filepath.Join(dir, sub), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	run := exec.Command(exe, "-test.run=^"+t.Name()+"$", "-test.timeout=2m")
	run.Env = append(os.Environ(), holdEngineEnv+"="+dir)
	if _, err := run.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	out, err := run.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	run.Stderr = run.Stdout
	if err := run.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = run.Process.Kill() })

	pid := 0
	var said []string
	for lines := bufio.NewScanner(out); pid == 0 && lines.Scan(); {
		if rest, ok := strings.CutPrefix(lines.Text(), heldEngineLine); ok {
			pid, _ = strconv.Atoi(rest)
			continue
		}
		said = append(said, lines.Text())
	}
	if pid <= 1 {
		t.Fatalf("the second run started no engine:\n%s", strings.Join(said, "\n"))
	}
	if !alive(pid) {
		t.Fatalf("the engine (pid %d) is not running", pid)
	}

	if err := run.Process.Kill(); err != nil {
		t.Fatalf("killing the second run: %v", err)
	}
	_ = run.Wait()

	for deadline := time.Now().Add(30 * time.Second); alive(pid); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			// A failing run must not be the one that leaks it.
			killGroupOf(pid)
			t.Fatalf("the engine (pid %d) outlived the test run that started it", pid)
		}
	}
}
