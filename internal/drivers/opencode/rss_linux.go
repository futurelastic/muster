//go:build linux

package opencode

import (
	"os"
	"strconv"
	"strings"
)

// ptyDaemonComm is the command name of the terminal daemon a 2.x runtime starts
// under itself (muster #770). A tool server and the shell command a turn runs are
// both its children; the daemon and everything the runtime starts above it are
// the session's, but the commands below it are what a turn runs, so the walk
// stops there. Measured on 2.6.6; a supported version that renames it would start
// counting shell commands (a risk the 2.x probe is meant to catch).
const ptyDaemonComm = "opencode-pty"

// procInfo is what one /proc/<pid>/stat says about a process for the memory walk
// (muster #770): its parent, its process group, and its command name.
type procInfo struct {
	ppid int
	pgrp int
	comm string
}

// groupRSS is the resident memory, in bytes, of the processes that make up srv's
// session (muster #770): the runtime and its helpers, not the commands a turn
// runs. On the 1.x line that is the runtime's process group; on the 2.x line,
// where each tool server is started in a group of its own, it is the group plus
// every descendant of the runtime down to, but not below, the terminal daemon
// (runtimeMembers). ok is false when /proc cannot be read, or the set holds no
// process.
func groupRSS(srv *server) (int64, bool) {
	if srv == nil || srv.proc == nil {
		return 0, false
	}
	return groupRSSFor(srv.proc.pid(), srv.wire == wire2)
}

// groupRSSFor is groupRSS for a runtime pid and whether to walk its descendants
// (a 2.x runtime), with no server to read it from. tree is false for the 1.x line.
func groupRSSFor(root int, tree bool) (int64, bool) {
	if root == 0 {
		return 0, false
	}
	members := runtimeMembers(procTable(), root, tree)
	if len(members) == 0 {
		return 0, false
	}
	page := int64(os.Getpagesize())
	var total int64
	found := false
	for pid := range members {
		statm, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/statm")
		if err != nil {
			continue // gone since the table was read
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

// procTable reads ppid, pgrp and comm for every pid under /proc. A pid that
// cannot be read (gone since the listing, or not ours to read) is left out.
func procTable() map[int]procInfo {
	ents, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	table := make(map[int]procInfo, len(ents))
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		if info, ok := readProcInfo(e.Name()); ok {
			table[pid] = info
		}
	}
	return table
}

// readProcInfo reads one /proc/<pid>/stat's comm, ppid and pgrp. comm may hold
// spaces and parentheses, so the fields after it are counted from the LAST ')'.
func readProcInfo(name string) (procInfo, bool) {
	raw, err := os.ReadFile("/proc/" + name + "/stat")
	if err != nil {
		return procInfo{}, false
	}
	s := string(raw)
	open := strings.IndexByte(s, '(')
	close := strings.LastIndexByte(s, ')')
	if open < 0 || close < open {
		return procInfo{}, false
	}
	f := strings.Fields(s[close+1:])
	if len(f) < 3 {
		return procInfo{}, false
	}
	ppid, err1 := strconv.Atoi(f[1])
	pgrp, err2 := strconv.Atoi(f[2])
	if err1 != nil || err2 != nil {
		return procInfo{}, false
	}
	return procInfo{ppid: ppid, pgrp: pgrp, comm: s[open+1 : close]}, true
}

// runtimeMembers chooses the pids whose resident memory belongs to a session's
// runtime, from a table of every process (muster #770). root is the runtime's own
// pid, which is also its process group id (procgroup sets Setpgid). tree is
// whether to walk root's descendants, which only the 2.x line does.
//
// On the 1.x line (tree false) the answer is exactly root's process group: the
// runtime and the tools it started that stayed in its group, which is what the
// figure has always counted. A walk there would newly count the shell commands a
// turn runs — direct children of the runtime in a group of their own — so it is
// not done.
//
// On the 2.x line (tree true) the runtime starts each tool server in a group of
// its own, so the group alone misses them. The answer is then root's group plus
// every descendant of root, without descending below the terminal daemon
// (ptyDaemonComm): the daemon itself is counted, but the commands a turn runs
// under it are not. Both lines then count the same things: the runtime and its
// helpers, not the commands a turn runs. A descendant that is also in root's
// group is counted once.
func runtimeMembers(table map[int]procInfo, root int, tree bool) map[int]bool {
	members := make(map[int]bool)
	for pid, info := range table {
		if info.pgrp == root {
			members[pid] = true
		}
	}
	if !tree {
		return members
	}
	members[root] = true
	children := make(map[int][]int, len(table))
	for pid, info := range table {
		children[info.ppid] = append(children[info.ppid], pid)
	}
	// Walk root's descendants breadth-first, stopping below the terminal daemon.
	seen := map[int]bool{root: true}
	queue := append([]int(nil), children[root]...)
	for len(queue) > 0 {
		pid := queue[0]
		queue = queue[1:]
		if seen[pid] {
			continue
		}
		seen[pid] = true
		members[pid] = true
		if table[pid].comm == ptyDaemonComm {
			continue
		}
		queue = append(queue, children[pid]...)
	}
	return members
}

// cgroupRoot is where cgroup v2 is mounted.
const cgroupRoot = "/sys/fs/cgroup"

// oomCountDir is the control group whose memory.events counts a kernel memory
// kill of the runtime pid (muster #534, #706). ok is false where this service is
// not in a readable cgroup v2.
//
// A runtime started in the service's own group is counted there. One started in a
// slice has a scope of its own, and a scope cannot be read once the kill that
// emptied it has happened, so it is counted in the slice above it, whose count
// includes its scopes' and outlives them (countingGroup).
func oomCountDir(pid int) (string, bool) {
	own, ok := unifiedGroup("/proc/self/cgroup")
	if !ok {
		return "", false
	}
	child, ok := unifiedGroup("/proc/" + strconv.Itoa(pid) + "/cgroup")
	if !ok {
		child = own // gone already: the group it most likely was in
	}
	return cgroupRoot + countingGroup(own, child), true
}

// unifiedGroup reads the cgroup v2 path out of a /proc/<pid>/cgroup file.
func unifiedGroup(file string) (string, bool) {
	raw, err := os.ReadFile(file)
	if err != nil {
		return "", false
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if rest, ok := strings.CutPrefix(line, "0::"); ok && rest != "" {
			return rest, true
		}
	}
	return "", false
}

// rssAvailable reports whether the state reaches this build: on Linux the figure
// is always reachable when a process exists (muster #535).
const rssAvailable = true
