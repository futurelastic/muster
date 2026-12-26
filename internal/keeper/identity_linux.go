//go:build linux

package keeper

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
)

// bootID is this boot's identity, from the kernel. It changes on reboot, so a
// differing value in run.json proves the agent cannot still be running.
func bootID() (string, error) {
	b, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

var errNoStat = errors.New("keeper: process stat not found")

// processStart is the process's start time as the kernel counts it (field 22 of
// /proc/<pid>/stat). It is opaque: two processes with the same pid and the same
// start value are the same process.
func processStart(pid int) (string, error) {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return "", err
	}
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	if i < 0 || i+2 > len(s) {
		return "", errNoStat
	}
	fields := strings.Fields(s[i+2:])
	// fields[0] is field 3 (state); starttime is field 22, index 19.
	if len(fields) < 20 {
		return "", errNoStat
	}
	return fields[19], nil
}

// processAlive reports whether a process with this id exists (a zombie still
// counts, as it does for kill(2)).
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// groupAlive reports whether any process remains in this process group.
func groupAlive(pgrp int) bool {
	if pgrp <= 0 {
		return false
	}
	err := syscall.Kill(-pgrp, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// killGroupTerm asks a whole process group to stop (SIGTERM).
func killGroupTerm(pgrp int) error { return ignoreGone(syscall.Kill(-pgrp, syscall.SIGTERM)) }

// killGroupKill ends a whole process group (SIGKILL).
func killGroupKill(pgrp int) error { return ignoreGone(syscall.Kill(-pgrp, syscall.SIGKILL)) }

// prepareChild puts the child in its own process group, so the whole tree can be
// stopped together.
func prepareChild(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

// execReplace becomes argv[0], replacing this process image.
func execReplace(argv, env []string) error {
	if len(argv) == 0 {
		return errors.New("keeper: exec with no program")
	}
	return syscall.Exec(argv[0], argv, env)
}

// setsidDetach puts this process in a new session. Used by the keeper's own
// child startup only where the service did not already do it.
func setsidDetach(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setsid = true
}

func ignoreGone(err error) error {
	if errors.Is(err, syscall.ESRCH) || errors.Is(err, syscall.EPERM) {
		return nil
	}
	return err
}

// signalName is the name of the signal that ended a process, or "" if it
// exited normally.
func signalName(ee *exec.ExitError) string {
	if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return ws.Signal().String()
	}
	return ""
}

// socketPathMax is the longest unix-socket path this platform accepts.
func socketPathMax() int { return 107 }

// killPid asks one process to stop (SIGTERM).
func killPid(pid int) error { return ignoreGone(syscall.Kill(pid, syscall.SIGTERM)) }
