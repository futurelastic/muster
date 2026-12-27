package opencode

import (
	"fmt"
	"os"
	"testing"
	"time"
)

// muster #607: a test that starts or adopts an engine must leave none behind.
// These are the two pieces that make that true for the whole package: a cleanup
// every driver helper registers, and a check that fails the run if one slipped
// through anyway. Neither runs when the test process is killed; that case is the
// watcher's (muster #941, enginewatch_unix_test.go).

// engineWatchArg is the invocation of this test binary that runs the watcher.
const engineWatchArg = "__enginewatch"

// stopEnginesUnder registers a cleanup that stops every stand-in engine still
// running under root, whatever the test did with its driver — shut it down
// cleanly, crashed it, or failed before reaching a cleanup of its own.
//
// It finds engines the way the orphan sweep does (scanServers): a server is
// recognised by its own environment, so an adopted, relaunched or detached engine
// is found too, and the whole process group is stopped so a tool the server
// started goes with it. Where there is no process table to read there is nothing
// left running to stop (reap_windows.go), so the cleanup is a no-op there.
func stopEnginesUnder(t *testing.T, root string) {
	t.Helper()
	t.Cleanup(func() {
		if left := stopEnginesIn(root); len(left) > 0 {
			t.Errorf("an engine this test started is still running: pids %v", left)
		}
	})
}

// stopEnginesIn stops every stand-in engine running under root and returns the
// pids that would not stop. It is the cleanup above, callable on its own so a
// test can prove it stops a real engine rather than only demonstrate it.
func stopEnginesIn(root string) []int {
	found, _, err := scanServers(root)
	if err != nil {
		return nil
	}
	var pids []int
	for _, p := range found {
		pids = append(pids, p.pid)
	}
	if len(pids) == 0 {
		return nil
	}
	return stopGroups(pids)
}

// guardAgainstLeakedEngines fails the package's run when any engine this run
// started is still alive after every test has finished — the check
// muster #607 asks for. It is the backstop for an engine started some other way
// than the driver helpers, which stop their own.
//
// A pid is given a short grace before it counts: a teardown already under way can
// leave a process in the table for a moment. Called only from TestMain, after
// m.Run, so os.Exit is the right way to fail the run.
func guardAgainstLeakedEngines() {
	deadline := time.Now().Add(2 * time.Second)
	for {
		pids := scanLeftoverEngines()
		if len(pids) == 0 {
			return
		}
		if !time.Now().Before(deadline) {
			fmt.Fprintf(os.Stderr, "opencode: %d engine(s) started by this package's tests are still running: %v\n", len(pids), pids)
			stopGroups(pids)
			os.Exit(1)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
