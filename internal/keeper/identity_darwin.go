//go:build darwin

package keeper

import (
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// socketPathMax is the longest unix-socket path this platform accepts.
const socketPathMax = 103

// bootID is this boot's identity, from the kernel. It moves on reboot (and not
// when the clock is corrected, which the boot time would).
func bootID() (string, error) {
	return syscall.Sysctl("kern.bootsessionuuid")
}

// ps runs the system's ps the same way on every machine (UTC, C locale), so two
// reads of one process compare equal. It is named by path: the keeper runs with
// an environment of its own.
func ps(args ...string) (string, error) {
	cmd := exec.Command("/bin/ps", args...)
	cmd.Env = []string{"TZ=UTC", "LC_ALL=C"}
	out, err := cmd.Output()
	return string(out), err
}

// processStart is the process's start time as an RFC 3339 string, to the second.
func processStart(pid int) (string, error) {
	if pid <= 0 {
		return "", errNoProcess
	}
	out, err := ps("-o", "stat=,lstart=", "-p", strconv.Itoa(pid))
	fields := strings.Fields(out)
	if len(fields) == 0 {
		// ps exits 1 and prints nothing when no process has the id.
		var exit *exec.ExitError
		if err == nil || errors.As(err, &exit) {
			return "", errNoProcess
		}
		return "", err
	}
	if ended(fields[0]) {
		return "", errNoProcess
	}
	return parseStart(fields[1:])
}

func ended(stat string) bool { return strings.HasPrefix(stat, "Z") }

func parseStart(fields []string) (string, error) {
	t, err := time.Parse("Mon Jan 2 15:04:05 2006", strings.Join(fields, " "))
	if err != nil {
		return "", fmt.Errorf("keeper: a start time does not parse: %w", err)
	}
	return t.UTC().Format(time.RFC3339), nil
}

// startedBefore compares two of processStart's answers.
func startedBefore(a, b string) (bool, error) {
	x, errX := time.Parse(time.RFC3339, a)
	y, errY := time.Parse(time.RFC3339, b)
	if err := errors.Join(errX, errY); err != nil {
		return false, fmt.Errorf("keeper: start times do not compare: %w", err)
	}
	return x.Before(y), nil
}

// groupMembers lists the running processes of a group.
func groupMembers(pgrp int) ([]member, error) {
	out, err := ps("-A", "-o", "pid=,pgid=,uid=,stat=,lstart=")
	if err != nil {
		return nil, err
	}
	var found []member
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 || fields[1] != strconv.Itoa(pgrp) || ended(fields[3]) {
			continue
		}
		pid, errPid := strconv.Atoi(fields[0])
		uid, errUID := strconv.Atoi(fields[2])
		started, errStart := parseStart(fields[4:])
		if err := errors.Join(errPid, errUID, errStart); err != nil {
			return nil, err
		}
		found = append(found, member{pid: pid, uid: uid, started: started})
	}
	return found, nil
}
