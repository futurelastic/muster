//go:build !linux

package opencode

// Resident memory per process group and the cgroup's OOM count are read from Linux's
// /proc and cgroup v2 files; elsewhere nothing measures (muster #534).
func groupRSS(pgid int) (int64, bool) { return 0, false }

func ownOOMKills() (int64, bool) { return 0, false }

// rssAvailable reports whether the state reaches this build: the figure is read
// from Linux's /proc, so elsewhere it never arrives (muster #535).
const rssAvailable = false
