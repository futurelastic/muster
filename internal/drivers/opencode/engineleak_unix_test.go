//go:build unix

package opencode

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
)

// scanLeftoverEngines returns the pids of this run's engines still running: the
// stand-ins of this test binary, and every engine the run recorded as it started,
// which is how one of a real runtime binary is seen (muster #941). It is empty
// when the process table cannot be read.
func scanLeftoverEngines() []int {
	pids := scanStandIns()
	for _, pid := range liveStartedEngines() {
		if !containsPid(pids, pid) {
			pids = append(pids, pid)
		}
	}
	return pids
}

// scanStandIns returns the pids of processes whose command line names this test
// binary and is a server's (`serve --port N --hostname 127.0.0.1`). Requiring
// this binary's own path keeps an unrelated opencode on the machine from being
// mistaken for a leak.
func scanStandIns() []int {
	exe, err := os.Executable()
	if err != nil {
		return nil
	}
	out, err := exec.Command("ps", "-axww", "-o", "pid=,command=").Output()
	if err != nil {
		return nil
	}
	var pids []int
	for _, line := range strings.Split(string(out), "\n") {
		pid, cmd, ok := splitPidCommand(line)
		if !ok || !strings.Contains(cmd, exe) {
			continue
		}
		if _, isServe := servePort(cmd); isServe {
			pids = append(pids, pid)
		}
	}
	return pids
}

// splitPidCommand splits one line of `ps -o pid=,command=`. The pid field is
// right-aligned, so it may be preceded by spaces; the separator between the pid
// and the command is whitespace (a space or a tab), and the command itself may
// contain spaces, so only the first run of whitespace is a separator.
func splitPidCommand(line string) (pid int, cmd string, ok bool) {
	rest := strings.TrimLeft(line, " \t")
	i := strings.IndexAny(rest, " \t")
	if i < 0 {
		return 0, "", false
	}
	pid, err := strconv.Atoi(rest[:i])
	if err != nil {
		return 0, "", false
	}
	cmd = strings.TrimLeft(rest[i:], " \t")
	return pid, cmd, cmd != ""
}

func containsPid(pids []int, want int) bool {
	for _, pid := range pids {
		if pid == want {
			return true
		}
	}
	return false
}

// splitPidCommand must read the shape `ps -o pid=,command=` prints on both
// platforms: the field is right-aligned (leading spaces), and the command may
// itself contain spaces, so everything after the first run is the command.
func TestEngines_SplitPidCommandReadsThePSLine(t *testing.T) {
	for _, tc := range []struct {
		line string
		pid  int
		cmd  string
		ok   bool
	}{
		{line: "  1234 /tmp/go/opencode.test serve --port 7 --hostname 127.0.0.1", pid: 1234, cmd: "/tmp/go/opencode.test serve --port 7 --hostname 127.0.0.1", ok: true},
		{line: "9 cmd with spaces", pid: 9, cmd: "cmd with spaces", ok: true},
		{line: "  42\tcmd", pid: 42, cmd: "cmd", ok: true},
		{line: "no-pid", ok: false},
		{line: "  77   ", ok: false},
		{line: "", ok: false},
	} {
		pid, cmd, ok := splitPidCommand(tc.line)
		if ok != tc.ok || (ok && (pid != tc.pid || cmd != tc.cmd)) {
			t.Errorf("splitPidCommand(%q) = (%d, %q, %v), want (%d, %q, %v)", tc.line, pid, cmd, ok, tc.pid, tc.cmd, tc.ok)
		}
	}
}

// muster #607: the two pieces of the fix are exercised on a real engine, not a
// fake. A test that leaves its driver running the way a crash or an early
// t.Fatalf does must still have its engine stopped, and the guard must be able
// to see an engine that got away. This starts one engine, does not shut the
// driver down, and asserts both that the guard's scan finds the engine and that
// the cleanup stops it for good.
func TestEngines_TheGuardFindsALeakedEngineAndTheCleanupStopsIt(t *testing.T) {
	needsProcessScan(t)
	d := newStateDriver(t, t.TempDir())
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{})
	pid := inside(t, d, sess.ID).Pid
	if !alive(pid) {
		t.Fatalf("the engine (pid %d) is not running", pid)
	}
	// The driver is deliberately left running. The guard's scan must see this
	// engine — it is exactly what a leak looks like from TestMain.
	if !containsPid(scanLeftoverEngines(), pid) {
		t.Fatalf("the guard's scan did not find the running engine (pid %d)", pid)
	}
	// And the cleanup every driver helper registers must stop it, for good.
	if left := stopEnginesIn(d.sessionRoot); len(left) > 0 {
		t.Fatalf("the cleanup left engines running: %v", left)
	}
	waitGone(t, "the engine the cleanup was asked to stop", pid)
	if containsPid(scanLeftoverEngines(), pid) {
		t.Errorf("the guard still sees engine pid %d after the cleanup", pid)
	}
}
