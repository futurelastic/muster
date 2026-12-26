package codex

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/futurelastic/muster/internal/keeper"
)

// What a session started can outlive its server: a tool's command runs in a process
// group of its own (ADR 901 § 7). Before a seat is given on, each such process is
// found and stopped, by its own id and only while its id and start time still match.
//
// Two facts name one. It descends from the server, read before the server is stopped.
// Or it is confined and the seat's path is in its command line, its environment, or
// is where it works or has a file open. Confined means that it can gain no privilege
// and runs under a system call filter: every process of a session is, for good, and a
// person's own shell that looks into a seat is not.
//
// What is not found: a process that left the server's tree, gave up its environment
// and touches nothing in the seat.

const (
	leftoverGrace = 2 * time.Second
	leftoverPoll  = 20 * time.Millisecond
)

type proc struct {
	pid   int
	start string
}

type procStat struct {
	proc
	ppid  int
	state string
}

func readStat(pid int) (procStat, bool) {
	raw, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return procStat{}, false
	}
	// "pid (name) state ppid …": the name can hold a space or a parenthesis.
	fields := strings.Fields(string(raw[bytes.LastIndexByte(raw, ')')+1:]))
	if len(fields) < 20 {
		return procStat{}, false
	}
	ppid, _ := strconv.Atoi(fields[1])
	return procStat{proc: proc{pid, fields[19]}, ppid: ppid, state: fields[0]}, true
}

// runs reports whether p is still that process and has not ended.
func (p proc) runs() bool {
	now, ok := readStat(p.pid)
	return ok && now.start == p.start && now.state != "Z" && now.state != "X"
}

// processes is this user's running processes.
func processes() (map[int]procStat, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	out := map[int]procStat{}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 1 || pid == os.Getpid() {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != os.Getuid() {
			continue
		}
		if s, ok := readStat(pid); ok && s.state != "Z" && s.state != "X" {
			out[pid] = s
		}
	}
	return out, nil
}

// startedBy is what the server, if it still runs, has started, however deep.
func startedBy(server *keeper.AgentInfo) ([]proc, error) {
	if server == nil || !(proc{server.Pid, server.Started}).runs() {
		return nil, nil
	}
	all, err := processes()
	if err != nil {
		return nil, err
	}
	return below(all, map[int]bool{server.Pid: true}), nil
}

func below(all map[int]procStat, roots map[int]bool) []proc {
	var out []proc
	for pid, s := range all {
		seen := map[int]bool{pid: true}
		for at := s.ppid; at > 1 && !seen[at]; at = all[at].ppid {
			if roots[at] {
				out = append(out, s.proc)
				break
			}
			seen[at] = true
		}
	}
	return out
}

// stopLeftovers stops the listed processes, whatever uses the seat at dir, and what
// any of them started meanwhile. It returns how many still run, and an error when that
// cannot be told.
func stopLeftovers(dir string, listed []proc) (left int, err error) {
	known := map[proc]bool{}
	for _, p := range listed {
		known[p] = true
	}
	look := func() error {
		all, err := processes()
		if err != nil {
			return err
		}
		for p := range known {
			if s, ok := all[p.pid]; !ok || s.start != p.start {
				delete(known, p)
			}
		}
		roots := map[int]bool{}
		for pid, s := range all {
			if known[s.proc] || usesSeat(pid, dir) {
				known[s.proc], roots[pid] = true, true
			}
		}
		for _, p := range below(all, roots) {
			known[p] = true
		}
		return nil
	}
	if err := look(); err != nil {
		return 0, err
	}
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		for deadline := time.Now().Add(leftoverGrace); len(known) > 0 && time.Now().Before(deadline); {
			for p := range known {
				if p.runs() {
					_ = syscall.Kill(p.pid, sig)
				}
			}
			time.Sleep(leftoverPoll)
			if err := look(); err != nil {
				return len(known), err
			}
		}
	}
	return len(known), nil
}

// usesSeat reports whether the process is a confined one that the seat's path names.
func usesSeat(pid int, dir string) bool {
	base := filepath.Join("/proc", strconv.Itoa(pid))
	status, err := os.ReadFile(filepath.Join(base, "status"))
	if err != nil || !bytes.Contains(status, []byte("\nNoNewPrivs:\t1\n")) || !bytes.Contains(status, []byte("\nSeccomp:\t2\n")) {
		return false
	}
	// A seat's name is 128 random bits, so its path anywhere in these is the seat.
	for _, name := range []string{"cmdline", "environ"} {
		if raw, err := os.ReadFile(filepath.Join(base, name)); err == nil && bytes.Contains(raw, []byte(dir)) {
			return true
		}
	}
	links := []string{filepath.Join(base, "cwd"), filepath.Join(base, "exe")}
	if fds, err := os.ReadDir(filepath.Join(base, "fd")); err == nil {
		for _, fd := range fds {
			links = append(links, filepath.Join(base, "fd", fd.Name()))
		}
	}
	for _, link := range links {
		if to, err := os.Readlink(link); err == nil && strings.HasPrefix(to, dir) {
			return true
		}
	}
	return false
}
