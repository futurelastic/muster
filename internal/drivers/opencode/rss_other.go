//go:build !linux

package opencode

// Resident memory of the processes that make up a session's runtime, and the
// cgroup's OOM count, are read from Linux's /proc and cgroup v2 files; elsewhere
// nothing measures (muster #534, #770).
func groupRSS(srv *server) (int64, bool) { return 0, false }

func oomCountDir(pid int) (string, bool) { return "", false }

// rssAvailable reports whether the state reaches this build: the figure is read
// from Linux's /proc, so elsewhere it never arrives (muster #535).
const rssAvailable = false
