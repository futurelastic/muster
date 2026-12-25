//go:build linux

package opencode

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestGroupRSSCountsTheProcessGroup(t *testing.T) {
	got, ok := groupRSSFor(syscall.Getpgrp(), false)
	if !ok || got <= 0 {
		t.Fatalf("groupRSSFor(own group) = %d, %v; want a positive figure", got, ok)
	}
	if got, ok := groupRSSFor(1<<30, false); ok || got != 0 {
		t.Errorf("groupRSSFor(no such group) = %d, %v; want nothing", got, ok)
	}
}

func TestRuntimeMembersPicksTheRuntimeNotTheShell(t *testing.T) {
	// A 1.x table: the runtime's group holds the runtime and a helper it started; a
	// turn's shell command is a child in a group of its own and must not be counted
	// (muster #770).
	table := map[int]procInfo{
		100: {ppid: 1, pgrp: 100, comm: "opencode"},
		101: {ppid: 100, pgrp: 100, comm: "opencode-helper"},
		200: {ppid: 100, pgrp: 200, comm: "sh"},
	}
	got := runtimeMembers(table, 100, false)
	if !got[100] || !got[101] {
		t.Errorf("1.x members = %v; want the runtime's group {100,101}", got)
	}
	if got[200] {
		t.Errorf("1.x members = %v; the turn's shell 200 must not be counted", got)
	}
}

func TestRuntimeMembersWalksToToolServersOn2x(t *testing.T) {
	// A 2.x table: the runtime's group holds the runtime; a tool server and the
	// terminal daemon are children in groups of their own; a shell under the daemon
	// and a process reparented away must not be counted (muster #770).
	table := map[int]procInfo{
		100: {ppid: 1, pgrp: 100, comm: "opencode"},
		110: {ppid: 100, pgrp: 110, comm: "opencode-tool-server"},
		120: {ppid: 100, pgrp: 120, comm: "opencode-pty"},
		121: {ppid: 120, pgrp: 121, comm: "sh"},
		130: {ppid: 1, pgrp: 130, comm: "sleep"},
	}
	got := runtimeMembers(table, 100, true)
	for _, pid := range []int{100, 110, 120} {
		if !got[pid] {
			t.Errorf("2.x members = %v; want pid %d counted", got, pid)
		}
	}
	for _, pid := range []int{121, 130} {
		if got[pid] {
			t.Errorf("2.x members = %v; pid %d must not be counted", got, pid)
		}
	}
}

func TestGroupRSSForWalksARealDescendant(t *testing.T) {
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skip("setsid is not on this machine")
	}
	dir := t.TempDir()
	pidfile := filepath.Join(dir, "child.pid")
	// sh becomes the runtime (its own group); setsid puts the sleep in a session of
	// its own, still a child of sh — a 2.x tool server in miniature.
	cmd := exec.Command("sh", "-c", "setsid sleep 30 & echo $! > "+pidfile+"; wait")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start sh: %v", err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _, _ = cmd.Process.Wait() })

	child := waitForPidFile(t, pidfile)
	root := cmd.Process.Pid

	// 1.x: the child is in a group of its own, so the group walk misses it.
	if members := runtimeMembers(procTable(), root, false); members[child] {
		t.Errorf("1.x members = %v; the setsid child %d must not be in the runtime's group", members, child)
	}
	// 2.x: the child is a descendant of the runtime, so the tree walk finds it.
	members := runtimeMembers(procTable(), root, true)
	if !members[root] {
		t.Errorf("2.x members = %v; want the runtime %d counted", members, root)
	}
	if !members[child] {
		t.Errorf("2.x members = %v; want the setsid child %d counted", members, child)
	}
}

// waitForPidFile reads a pid another process wrote, giving it up to five seconds.
func waitForPidFile(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if b, err := os.ReadFile(path); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid > 0 {
				return pid
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("the child pid was never written")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
