//go:build !unix && !windows

package opencode

// reapStale has nothing to stop off unix. Reaping a server a previous service
// left behind needs a process table query and a signal to the server's process
// group, neither of which exists here; and off unix the driver refuses to start
// anyway (procgroup.Supported is false there), so no server this
// package launched is ever left running to be found. (#303)
func reapStale(r *sessionRecord, sweep bool) (stopped bool, stoppedStrays, leftStrays []strayProc) {
	return false, nil, nil
}

// scanServers has no process table to read here (muster #398).
func scanServers(root string) ([]serverProc, int, error) { return nil, 0, ErrScanUnsupported }

// inspectServer finds nothing: there is no process table to read.
func inspectServer(pid int, root string) (serverProc, bool) { return serverProc{}, false }

// stopGroups stops nothing: scanServers never finds anything to stop.
func stopGroups(pids []int) []int { return nil }

// stopStrays has no process table to read here (muster #405).
func stopStrays(root, only string) (stopped, left []strayProc, err error) {
	return nil, nil, ErrScanUnsupported
}

// stopStraysSkipping stops nothing, for the same reason.
func stopStraysSkipping(root, only string, skip map[string]bool) (stopped, left []strayProc, err error) {
	return nil, nil, ErrScanUnsupported
}

// entryOf reads no process: there is no process table here (muster #763).
func entryOf(pid int) (procEntry, bool) { return procEntry{}, false }

// listDescendants lists nothing: there is no process table here.
func listDescendants(engine int, dir string) ([]listedProc, error) { return nil, nil }

// stopListed stops nothing: nothing is ever listed here.
func stopListed(dir string, listed []listedProc) (stopped, left []strayProc) {
	return nil, nil
}

// trailOf lists nothing: there is no process table to keep a list from here
// (muster #913).
func trailOf(engine procID, kept []procID) (procs []procID, ok bool) { return nil, false }

// engineEnded cannot say, so nothing is ended.
func engineEnded(engine procID) bool { return false }
