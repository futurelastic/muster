package codex

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/futurelastic/muster/internal/keeper"
)

// What a session started ends with it, because its keeper is the reaper of all of it
// (ADR 901 § 2a). This is for the one case where that cannot be shown: the keeper died
// first. What can still be found is then stopped, by its own id and only while its id
// and start time match. The seat stays kept back whatever this finds.
//
// A process is found if it is confined and the seat's path is in its command line, its
// environment, or is where it works or has a file open; and so is what it started.
// Confined means that it can gain no privilege and runs under a system call filter:
// every process of a session is, for good, and a person's own shell that looks into a
// seat is not. A process whose main thread has ended reads as ended, and shows none of
// those, while its other threads run: it is asked through them.
//
// What is not found: a process that gave up its environment and touches nothing in the
// seat, and one whose /proc entries cannot be read.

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
	ppid int
	// state is the main thread's alone. Others can run on after it has ended, so it says
	// nothing of the process.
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

// runs reports whether p is still that process. One that has ended counts until its
// parent has collected it: no signal does it harm.
func (p proc) runs() bool {
	now, ok := readStat(p.pid)
	return ok && now.start == p.start
}

// processes is this user's processes, whatever their state (runs).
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
		if s, ok := readStat(pid); ok {
			out[pid] = s
		}
	}
	return out, nil
}

// certificates is a file the server has to be pointed at to read any: none here.
const certificates = ""

// SystemProblem says what of this system keeps a session from starting, apart from its
// sandbox: nothing here.
func SystemProblem() string { return "" }

// killServer ends a session's server, if it is still that process.
func killServer(server keeper.AgentInfo, _ string) {
	if (proc{server.Pid, server.Started}).runs() {
		_ = syscall.Kill(server.Pid, syscall.SIGKILL)
	}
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

// stopLeftovers stops whatever is found to use the seat at dir, and what any of it
// started. It returns how many of those still run.
func stopLeftovers(dir string) (left int, err error) {
	known := map[proc]bool{}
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
	if entryNames(base, dir) {
		return true
	}
	// Asked after its entry was read: the main thread can have ended meanwhile.
	if now, ok := readStat(pid); !ok || now.state != "Z" {
		return false
	}
	threads, _ := os.ReadDir(filepath.Join(base, "task"))
	return slices.ContainsFunc(threads, func(t os.DirEntry) bool { return entryNames(filepath.Join(base, "task", t.Name()), dir) })
}

// entryNames is usesSeat for one entry of /proc, a process's or a thread's.
func entryNames(base, dir string) bool {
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
