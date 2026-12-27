package kit

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"os/exec"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Runtime processes, read from the process table of the machine that holds
// them: no session API carries a pid. The same script runs on the harness's own
// machine and, over ssh, on a peer.

// RuntimeProc is one process working under a session's directory.
type RuntimeProc struct {
	PID, PPID, PGID int
	// Start is the process's start time as the host reports it, to the second
	// and in the host's own zone. It is only ever compared with another reading
	// from the same host.
	Start   time.Time
	Command string
}

// startTolerance absorbs the rounding of a start time that is derived from the
// boot time on one platform.
const startTolerance = 2 * time.Second

// runtimeProcsScript prints one `ps` line per process whose working directory is
// the directory $1 or below it. It exits non-zero when it cannot look, so an
// empty answer always means "nothing is there".
//
// Every `case` pattern in it opens with `(`. macOS ships bash 3.2 as `sh`, which
// otherwise reads a pattern's `)` as the end of the enclosing `$( … )` and
// refuses the whole script.
const runtimeProcsScript = `
d=$(cd "$1" 2>/dev/null && pwd -P) || { echo "no such directory" >&2; exit 90; }
command -v ps >/dev/null 2>&1 || { echo "no ps on this host" >&2; exit 91; }
if [ -e /proc/self/cwd ]; then
	command -v ls >/dev/null 2>&1 || { echo "no ls on this host" >&2; exit 94; }
	# One ls for every link; another user's cannot be read and prints no target.
	all=$(LC_ALL=C ls -l /proc/[0-9]*/cwd 2>/dev/null)
	[ -n "$all" ] || { echo "no process directory could be read" >&2; exit 93; }
	pids=$(printf '%s\n' "$all" | while IFS= read -r l; do
		case "$l" in (*" -> "*) ;; (*) continue ;; esac
		c=${l#* -> }
		p=${l%%/cwd -> *}
		case "$c/" in ("$d"/*) printf '%s ' "${p##*/proc/}" ;; esac
	done)
else
	command -v lsof >/dev/null 2>&1 || { echo "no lsof on this host" >&2; exit 92; }
	all=$(lsof -a -d cwd -F pn 2>/dev/null)
	[ -n "$all" ] || { echo "lsof listed nothing" >&2; exit 93; }
	pids=$(printf '%s\n' "$all" | while IFS= read -r l; do
		case "$l" in
		(p*) p=${l#p} ;;
		(n*) case "${l#n}/" in ("$d"/*) printf '%s ' "$p" ;; esac ;;
		esac
	done)
fi
[ -n "$pids" ] || exit 0
# A process that ended since it was listed is simply not printed.
LC_ALL=C ps -ww -o pid=,ppid=,pgid=,lstart=,command= -p "$(echo $pids | tr ' ' ',')" 2>/dev/null
exit 0
`

// sh runs a script with arguments on the host and returns stdout. An error
// carries what the script said on stderr.
func (h *Host) sh(script string, args ...string) ([]byte, error) {
	var (
		out []byte
		err error
	)
	if h.Remote() {
		line := "sh -c " + ShellQuote(script) + " sh"
		for _, a := range args {
			line += " " + ShellQuote(a)
		}
		out, err = h.ssh(line)
	} else {
		out, err = exec.Command("sh", append([]string{"-c", script, "sh"}, args...)...).Output()
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if said := strings.TrimSpace(string(exit.Stderr)); said != "" {
			err = fmt.Errorf("%w: %s", err, truncate([]byte(said), 300))
		}
	}
	return out, err
}

// RuntimeProcs returns the processes whose working directory is under dir. A
// host that cannot be asked is an error, never an empty answer.
func (h *Host) RuntimeProcs(dir string) ([]RuntimeProc, error) {
	out, err := h.sh(runtimeProcsScript, dir)
	if err != nil {
		return nil, fmt.Errorf("read processes: %w", err)
	}
	return parseRuntimeProcs(out)
}

func parseRuntimeProcs(out []byte) ([]RuntimeProc, error) {
	var procs []RuntimeProc
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20)
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 0 {
			continue
		}
		if len(f) < 9 {
			return nil, fmt.Errorf("read processes: unreadable ps line with %d fields", len(f))
		}
		var p RuntimeProc
		var err error
		for i, into := range []*int{&p.PID, &p.PPID, &p.PGID} {
			if *into, err = strconv.Atoi(f[i]); err != nil {
				return nil, fmt.Errorf("read processes: %w", err)
			}
		}
		if p.Start, err = time.Parse("Mon Jan 2 15:04:05 2006", strings.Join(f[3:8], " ")); err != nil {
			return nil, fmt.Errorf("read processes: %w", err)
		}
		p.Command = strings.Join(f[8:], " ")
		procs = append(procs, p)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read processes: %w", err)
	}
	sort.Slice(procs, func(i, j int) bool { return procs[i].PID < procs[j].PID })
	return procs, nil
}

// Roots are the processes of a set whose parent is not in it: a session's
// runtime, as opposed to what the runtime started.
func Roots(procs []RuntimeProc) []RuntimeProc {
	in := make(map[int]bool, len(procs))
	for _, p := range procs {
		in[p.PID] = true
	}
	var out []RuntimeProc
	for _, p := range procs {
		if !in[p.PPID] {
			out = append(out, p)
		}
	}
	return out
}

// SameRoots reports whether every process of before is still there in after with
// the same pid and start time.
func SameRoots(before, after []RuntimeProc) error {
	now := make(map[int]RuntimeProc, len(after))
	for _, p := range after {
		now[p.PID] = p
	}
	var errs []error
	for _, was := range before {
		is, ok := now[was.PID]
		switch {
		case !ok:
			errs = append(errs, fmt.Errorf("process %d is gone", was.PID))
		case !sameStart(was.Start, is.Start):
			errs = append(errs, fmt.Errorf("pid %d is now another process (started at another time)", was.PID))
		}
	}
	return errors.Join(errs...)
}

func sameStart(a, b time.Time) bool {
	d := a.Sub(b)
	return d >= -startTolerance && d <= startTolerance
}

// stopWait is how long an engine has to end on TERM before KILL.
const stopWait = 10 * time.Second

// StopOwnEngine ends the engine of a session THIS run created, by signalling its
// process group. It exists for D2 only, where it stands in for an engine that
// crashed around a restart; no service process is ever signalled. Every check is
// made again from a fresh reading of the process table, and a failed one means
// nothing is signalled: the directory must be this run's, the pid must still be
// working under it with the same start time, lead its own process group, and be
// running the runtime's server (IsServer, with the program the runtime's traits
// name).
func (h *Host) StopOwnEngine(dir, runID, program string, target RuntimeProc) error {
	refuse := func(why string) error {
		return fmt.Errorf("refusing to end process %d: %s", target.PID, why)
	}
	if target.PID <= 1 {
		return refuse("not a session's process")
	}
	if err := RemoveGuard(dir, runID); err != nil {
		return fmt.Errorf("refusing to end process %d: the directory is not this run's: %w", target.PID, err)
	}
	procs, err := h.RuntimeProcs(dir)
	if err != nil {
		return refuse(err.Error())
	}
	var found *RuntimeProc
	for i := range procs {
		if procs[i].PID == target.PID {
			found = &procs[i]
		}
	}
	switch {
	case found == nil:
		return refuse("it is not working under the session's directory")
	case !sameStart(found.Start, target.Start):
		return refuse("its start time changed, so it is another process")
	case found.PGID != found.PID:
		return refuse("it does not lead its own process group")
	case !IsServer(found.Command, program):
		return refuse("it is not a runtime server")
	}

	pid := strconv.Itoa(found.PID)
	if _, err := h.sh(`kill -s TERM -- "-$1"`, pid); err != nil {
		return fmt.Errorf("end process group %s: %w", pid, err)
	}
	deadline := time.Now().Add(stopWait)
	for {
		if _, err := h.sh(`kill -s 0 -- "-$1" 2>/dev/null`, pid); err != nil {
			return nil // nothing in the group answers any more
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if _, err := h.sh(`kill -s KILL -- "-$1"`, pid); err != nil {
		return fmt.Errorf("end process group %s: %w", pid, err)
	}
	return nil
}

// IsServer reports whether a command line is a runtime's server: it runs the
// program named, or with none named it runs `serve`.
func IsServer(command, program string) bool {
	for _, w := range strings.Fields(command) {
		if program == "" && w == "serve" {
			return true
		}
		if program != "" && path.Base(w) == program {
			return true
		}
	}
	return false
}

// envHoldsScript counts the lines of process $1's environment that are exactly
// $2. Only the count leaves the script: the environment also holds the server's
// credential.
const envHoldsScript = `
if [ -r "/proc/$1/environ" ]; then
	env=$(tr '\000' '\n' < "/proc/$1/environ") || { echo "cannot read the environment" >&2; exit 95; }
elif [ -e /proc/self/environ ]; then
	echo "cannot read the environment" >&2; exit 95
else
	env=$(LC_ALL=C ps -ww -E -o command= -p "$1" | tr ' ' '\n') || { echo "cannot read the environment" >&2; exit 95; }
fi
printf '%s\n' "$env" | grep -q '^PATH=' || { echo "the environment is hidden" >&2; exit 96; }
printf '%s\n' "$env" | grep -c -x -F -e "$2"
exit 0
`

// EnvHolds reports whether a process's environment holds name set to exactly
// value. An environment that cannot be read is an error, not "no".
func (h *Host) EnvHolds(pid int, name, value string) (bool, error) {
	out, err := h.sh(envHoldsScript, strconv.Itoa(pid), name+"="+value)
	if err != nil {
		return false, fmt.Errorf("read the environment of process %d: %w", pid, err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return false, fmt.Errorf("read the environment of process %d: %w", pid, err)
	}
	return n > 0, nil
}

// ReplaceWithLink moves a directory of this run aside and leaves a link to
// another, empty directory in its place: a granted folder that now leads
// somewhere else, which a runtime refuses to start a session on again.
func (h *Host) ReplaceWithLink(dir, runID string) error {
	if err := RemoveGuard(dir, runID); err != nil {
		return err
	}
	if _, err := h.sh(`[ -d "$1" ] && [ ! -L "$1" ] && mv -- "$1" "$1.kept" && mkdir -p -- "$1.other" && ln -s -- "$1.other" "$1"`, dir); err != nil {
		return fmt.Errorf("replace a granted folder with a link: %w", err)
	}
	return nil
}

// RestoreDir undoes ReplaceWithLink.
func (h *Host) RestoreDir(dir, runID string) error {
	if err := RemoveGuard(dir, runID); err != nil {
		return err
	}
	if _, err := h.sh(`[ -L "$1" ] && rm -- "$1" && mv -- "$1.kept" "$1"`, dir); err != nil {
		return fmt.Errorf("put a granted folder back: %w", err)
	}
	return nil
}

// List returns the names in a directory of the host.
func (h *Host) List(dir string) ([]string, error) {
	out, err := h.sh(`ls -1A -- "$1"`, dir)
	if err != nil {
		return nil, fmt.Errorf("list a directory: %w", err)
	}
	var names []string
	for _, line := range strings.Split(string(out), "\n") {
		if line != "" {
			names = append(names, line)
		}
	}
	return names, nil
}
