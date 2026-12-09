//go:build linux

package opencode

import (
	"os"
	"strconv"
	"strings"
)

// groupRSS is the resident memory, in bytes, of every process in process group pgid:
// the runtime and the tools it started that stayed in its group. ok is false when /proc
// cannot be read, or the group holds no process.
func groupRSS(pgid int) (int64, bool) {
	ents, err := os.ReadDir("/proc")
	if err != nil {
		return 0, false
	}
	page := int64(os.Getpagesize())
	var total int64
	found := false
	for _, e := range ents {
		_, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		stat, err := os.ReadFile("/proc/" + e.Name() + "/stat")
		if err != nil {
			continue // gone since the listing, or not ours to read
		}
		// pid (comm) state ppid pgrp …: comm may hold spaces and parentheses, so the
		// fields are counted from the LAST ')'.
		s := string(stat)
		i := strings.LastIndexByte(s, ')')
		if i < 0 {
			continue
		}
		f := strings.Fields(s[i+1:])
		if len(f) < 3 {
			continue
		}
		if g, err := strconv.Atoi(f[2]); err != nil || g != pgid {
			continue
		}
		statm, err := os.ReadFile("/proc/" + e.Name() + "/statm")
		if err != nil {
			continue
		}
		m := strings.Fields(string(statm))
		if len(m) < 2 {
			continue
		}
		if pages, err := strconv.ParseInt(m[1], 10, 64); err == nil {
			total += pages * page
			found = true
		}
	}
	return total, found
}

// ownOOMKills is how many processes this service's cgroup (v2) has had killed for
// memory, by any OOM killer, since it was created. ok is false where the service is not
// in a readable cgroup v2.
func ownOOMKills() (int64, bool) {
	raw, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return 0, false
	}
	path := ""
	for _, line := range strings.Split(string(raw), "\n") {
		if rest, ok := strings.CutPrefix(line, "0::"); ok {
			path = rest
			break
		}
	}
	if path == "" {
		return 0, false
	}
	ev, err := os.ReadFile("/sys/fs/cgroup" + path + "/memory.events")
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(ev), "\n") {
		if v, ok := strings.CutPrefix(line, "oom_kill "); ok {
			n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			return n, err == nil
		}
	}
	return 0, false
}

// rssAvailable reports whether the state reaches this build: on Linux the figure
// is always reachable when a process exists (muster #535).
const rssAvailable = true
