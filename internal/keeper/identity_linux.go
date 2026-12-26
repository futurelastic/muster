//go:build linux

package keeper

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"syscall"
)

// socketPathMax is the longest unix-socket path this platform accepts.
const socketPathMax = 107

// bootID is this boot's identity, from the kernel. It changes on reboot, so a
// differing value in run.json proves the agent cannot still be running.
func bootID() (string, error) {
	b, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

// procStat is what the keeper reads of /proc/<pid>/stat.
type procStat struct {
	state   string // field 3
	ppid    int    // field 4
	pgrp    int    // field 5
	threads int    // field 20
	started string // field 22, in clock ticks since the boot
}

func readStat(pid int) (procStat, error) {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
		return procStat{}, errNoProcess
	}
	if err != nil {
		return procStat{}, err
	}
	// The command name (field 2) is in brackets and can hold anything.
	s := string(b)
	fields := strings.Fields(s[strings.LastIndexByte(s, ')')+1:])
	if len(fields) < 20 {
		return procStat{}, fmt.Errorf("keeper: /proc/%d/stat does not parse", pid)
	}
	ppid, errParent := strconv.Atoi(fields[1])
	pgrp, errGroup := strconv.Atoi(fields[2])
	threads, errThreads := strconv.Atoi(fields[17])
	if err := errors.Join(errParent, errGroup, errThreads); err != nil {
		return procStat{}, fmt.Errorf("keeper: /proc/%d/stat does not parse: %w", pid, err)
	}
	return procStat{state: fields[0], ppid: ppid, pgrp: pgrp, threads: threads, started: fields[19]}, nil
}

// ended reports whether nothing of the process runs. The state is the main thread's
// alone: it reads the same when that one has ended and others run on, and then more
// than one is counted.
func (s procStat) ended() bool { return (s.state == "Z" || s.state == "X") && s.threads <= 1 }

// processStart is the process's start time as the kernel counts it. It is
// opaque: two processes with the same id and the same start in one boot are the
// same process.
func processStart(pid int) (string, error) {
	if pid <= 0 {
		return "", errNoProcess
	}
	st, err := readStat(pid)
	if err != nil {
		return "", err
	}
	if st.ended() {
		return "", errNoProcess
	}
	return st.started, nil
}

// startedBefore compares two of processStart's answers.
func startedBefore(a, b string) (bool, error) {
	x, errX := strconv.ParseUint(a, 10, 64)
	y, errY := strconv.ParseUint(b, 10, 64)
	if err := errors.Join(errX, errY); err != nil {
		return false, fmt.Errorf("keeper: start times do not compare: %w", err)
	}
	return x < y, nil
}

// groupMembers lists the running processes of a group.
func groupMembers(pgrp int) ([]member, error) {
	ents, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	var found []member
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		st, err := readStat(pid)
		if errors.Is(err, errNoProcess) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if st.pgrp != pgrp || st.ended() {
			continue
		}
		info, err := os.Stat("/proc/" + e.Name())
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		sys, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return nil, fmt.Errorf("keeper: no owner for process %d", pid)
		}
		found = append(found, member{pid: pid, uid: int(sys.Uid), started: st.started})
	}
	return found, nil
}
