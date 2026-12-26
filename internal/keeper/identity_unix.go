//go:build linux || darwin

package keeper

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// supported says whether a keeper can run on this platform.
const supported = true

// errNoProcess is what processStart answers when no process has the id. One that
// has ended and was not yet collected by its parent is not a process here: it
// runs nothing and holds nothing.
var errNoProcess = errors.New("keeper: no such process")

// member is one process of a group.
type member struct {
	pid     int
	uid     int
	started string
}

// sameProcess reports whether pid is running and is the process that started at
// started. An error means it could not be told, which is neither answer.
func sameProcess(pid int, started string) (bool, error) {
	got, err := processStart(pid)
	if errors.Is(err, errNoProcess) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if started == "" {
		return false, fmt.Errorf("keeper: process %d has no recorded start time", pid)
	}
	return got == started, nil
}

// groupEmpty reports whether no running process is left in the group.
func groupEmpty(pgrp int) (bool, error) {
	if pgrp <= 1 {
		return false, fmt.Errorf("keeper: %d is not an agent's process group", pgrp)
	}
	if err := syscall.Kill(-pgrp, 0); errors.Is(err, syscall.ESRCH) {
		return true, nil
	}
	// Something has the group's number; it may only be waiting to be collected.
	members, err := groupMembers(pgrp)
	if err != nil {
		return false, err
	}
	return len(members) == 0, nil
}

// waitGroupEmpty waits at most d for the group to empty.
func waitGroupEmpty(pgrp int, d time.Duration) bool {
	for deadline := time.Now().Add(d); ; {
		if empty, err := groupEmpty(pgrp); err == nil && empty {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// endGroup asks a process group to stop, waits, then ends it. It reports whether
// the group is empty. The caller knows the group is the agent's.
func endGroup(pgrp int, grace time.Duration) bool {
	if pgrp <= 1 {
		return false
	}
	_ = syscall.Kill(-pgrp, syscall.SIGTERM)
	if waitGroupEmpty(pgrp, grace) {
		return true
	}
	_ = syscall.Kill(-pgrp, syscall.SIGKILL)
	return waitGroupEmpty(pgrp, killWait)
}

// killWait is how long a group is given to go after SIGKILL.
const killWait = 3 * time.Second

// treeGrace is how long what an agent left is given to stop, where the keeper reaps.
const treeGrace = 2 * time.Second

// leftBehind looks at the group of an agent whose own process is gone. It answers
// nil when nothing is left, or when all that is left can be the agent's: every
// member is this user's and started no earlier than the agent.
func leftBehind(a AgentInfo) (empty bool, err error) {
	empty, err = groupEmpty(a.Pgrp)
	if err != nil || empty {
		return empty, err
	}
	members, err := groupMembers(a.Pgrp)
	if err != nil {
		return false, err
	}
	for _, m := range members {
		early, err := startedBefore(m.started, a.Started)
		if err != nil {
			return false, err
		}
		if m.uid != os.Getuid() || early {
			return false, fmt.Errorf("keeper: process %d in group %d is not the agent's", m.pid, a.Pgrp)
		}
	}
	return len(members) == 0, nil
}

// askToStop sends one process SIGTERM.
func askToStop(pid int) error {
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}

// ownGroup puts the child in a process group of its own, so the whole tree can
// be stopped together.
func ownGroup(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} }

// ownSession puts the child in a session of its own, away from the terminal and
// the group of whoever starts it.
func ownSession(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} }

// execReplace becomes argv[0], replacing this process image.
func execReplace(argv, env []string) error { return syscall.Exec(argv[0], argv, env) }

// signalName is the name of the signal that ended a process, or "" if it exited.
func signalName(ee *exec.ExitError) string {
	if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return ws.Signal().String()
	}
	return ""
}
