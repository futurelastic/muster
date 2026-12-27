//go:build !unix

package opencode

import "io"

// Off unix there is no watcher to run: a server is held in a job object that the
// system closes with the test process, however it ends.
func startEngineWatch() error { return nil }

func runEngineWatch(io.Reader) {}

// scanLeftoverEngines finds nothing off unix: without a process table to read
// there is no leak to look for, and a server cannot outlive the service here
// anyway (reap_windows.go). The guard is then a no-op that never fails a run.
func scanLeftoverEngines() []int { return nil }
