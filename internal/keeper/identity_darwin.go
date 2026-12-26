//go:build darwin

package keeper

import (
	"errors"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// bootID is this boot's identity, from the kernel. It moves on reboot (and not
// when the clock is corrected, which the boot time would).
func bootID() (string, error) {
	return syscall.Sysctl("kern.bootsessionuuid")
}

// processStart is the process's start time as an RFC 3339 string, read the same
// way on every macOS machine (UTC, C locale) so two reads compare equal.
func processStart(pid int) (string, error) {
	if pid <= 0 {
		return "", errors.New("keeper: no pid")
	}
	cmd := exec.Command("ps", "-o", "lstart=", "-p", strconv.Itoa(pid))
	cmd.Env = append(cmd.Environ(), "TZ=UTC", "LC_ALL=C")
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	s := strings.TrimSpace(string(out))
	if s == "" {
		return "", errors.New("keeper: no such process")
	}
	t, err := time.Parse("Mon Jan _2 15:04:05 2006", s)
	if err != nil {
		return "", err
	}
	return t.UTC().Format(time.RFC3339), nil
}

// processAlive reports whether a process with this id exists.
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

// prepareChild puts the child in its own process group.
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

// setsidDetach puts this process in a new session.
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
func socketPathMax() int { return 103 }

// killPid asks one process to stop (SIGTERM).
func killPid(pid int) error { return ignoreGone(syscall.Kill(pid, syscall.SIGTERM)) }
