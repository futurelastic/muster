package codex

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// What only Linux has of leftover_test.go: a process whose main thread has ended is
// looked at through /proc, and a tool can change the mode of what it cannot write. macOS
// refuses that (TestSession_AToolIsKeptIn), and its case of the first is
// TestEndLabelled_AProcessWhoseMainThreadEnded of the sandbox package.

func init() {
	// A process that ends its main thread and works on in another: it writes to its
	// standard output for as long as it runs.
	if len(os.Args) > 1 && os.Args[1] == "__headless" {
		runtime.LockOSThread() // main then runs on the main thread, and can end it
	}
	asTool["__headless"] = func([]string) {
		go func() {
			for ; ; time.Sleep(10 * time.Millisecond) {
				_, _ = os.Stdout.WriteString(".")
			}
		}()
		// Not RawSyscall: Go has to know that this thread does not come back.
		_, _, _ = syscall.Syscall(syscall.SYS_EXIT, 0, 0, 0)
	}
	// A tool that closes a file or a folder to everybody, for as long as it runs.
	asTool["__closing"] = func(args []string) {
		for {
			_ = syscall.Chmod(args[0], 0)
		}
	}
}

// headless has a tool of the session run what starts processes that end their main
// thread, each writing to a file of its own (out.0, out.1 …), and returns them.
func headless(t *testing.T, cwd string, starts ...string) []proc {
	t.Helper()
	var command strings.Builder
	for i, start := range starts {
		fmt.Fprintf(&command, "( %s >%s/out.%d 2>/dev/null </dev/null & echo $! )\n", start, cwd, i)
	}
	var out []proc
	for _, field := range strings.Fields(tool(t, cwd, command.String())) {
		pid, _ := strconv.Atoi(field)
		var st procStat
		eventually(t, "the main thread has ended", func() bool { st, _ = readStat(pid); return st.state == "Z" })
		out = append(out, st.proc)
		t.Cleanup(func() {
			if st.runs() {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		})
	}
	if len(out) != len(starts) {
		t.Fatalf("the tool started %v", out)
	}
	for i := range out {
		if !works(cwd, i) {
			t.Fatalf("process %d does not work on without its main thread, so the case is not made", i)
		}
	}
	return out
}

// works reports whether process n of headless still writes.
func works(cwd string, n int) bool {
	size := func() int64 {
		fi, err := os.Stat(filepath.Join(cwd, fmt.Sprint("out.", n)))
		if err != nil {
			return 0
		}
		return fi.Size()
	}
	before := size()
	for range 50 {
		if time.Sleep(10 * time.Millisecond); size() > before {
			return true
		}
	}
	return false
}

// A process whose main thread has ended reads as ended while others of it run. A close
// stops it, and gives the seat on.
func TestClose_StopsWhatEndedItsMainThread(t *testing.T) {
	r, cfg := sessionRig(t)
	d := open(t, cfg)
	addAccount(t, r, d, "one@example.test")
	cwd := t.TempDir()
	s := mustCreate(t, d, in(cwd))
	seat := d.find(s.ID).rec.Seat
	left := headless(t, cwd, "cd /; exec env -i setsid "+r.pkg+"/"+serverProgram+" __headless")
	mustClose(t, d, s)
	if works(cwd, 0) || left[0].runs() {
		t.Error("the process still runs after the close")
	}
	if got := seatOf(d, seat); got.State != seatFree {
		t.Errorf("the seat is %+v", got)
	}
	r.nothingLeft(d, "the close")
	mustClose(t, d, mustCreate(t, d, in(t.TempDir())))
}

// Where its keeper died, such a process is found by itself, through a thread that still
// runs, whatever it is that names the seat.
func TestClose_FindsWhatEndedItsMainThread(t *testing.T) {
	r, cfg := sessionRig(t)
	d := open(t, cfg)
	addAccount(t, r, d, "one@example.test")
	cwd := t.TempDir()
	s := mustCreate(t, d, in(cwd))
	program := " setsid " + r.pkg + "/" + serverProgram + " __headless"
	by := []string{"its command line", "its environment", "its working folder", "an open file"}
	left := headless(t, cwd,
		`cd /; exec env -i`+program+` "$CODEX_HOME"`,
		`cd /; exec env -i CODEX_HOME="$CODEX_HOME"`+program,
		`cd "$CODEX_HOME"; exec env -i`+program,
		`cd /; exec 3<"$CODEX_HOME/config.toml"; exec env -i`+program)
	r.killKeeper(d, s)
	closeKept(t, d, s)
	for i, p := range left {
		if works(cwd, i) || p.runs() {
			t.Errorf("the process that %s names the seat of still runs", by[i])
		}
	}
}

// closes is what a tool can close to the service with one chmod, by name.
func (r *rig) closes(d *Driver, s fleet.Session) map[string]string {
	own := filepath.Join(d.stateDir, folderName)
	return map[string]string{
		"the state directory":   "000 " + d.stateDir,
		"the driver's folder":   "000 " + own,
		"the sessions' folder":  "000 " + filepath.Join(own, sessionsName),
		"the register":          "000 " + filepath.Join(own, registerName+".json"),
		"the seats' folder":     "000 " + filepath.Join(own, seatsName),
		"the session's folder":  "000 " + d.sessionDir(d.find(s.ID).key),
		"the keeper's folder":   "000 " + filepath.Join(d.sessionDir(d.find(s.ID).key), keeperName),
		"the keeper's run.json": "000 " + filepath.Join(d.sessionDir(d.find(s.ID).key), keeperName, "run.json"),
		"the sockets' folder":   "755 " + filepath.Join(d.stateDir, "k"),
	}
}

var closable = []string{"the state directory", "the driver's folder", "the sessions' folder", "the register", "the seats' folder",
	"the session's folder", "the keeper's folder", "the keeper's run.json", "the sockets' folder"}

func (r *rig) modes(when string) {
	r.t.Helper()
	own := filepath.Join(r.state, folderName)
	for path, want := range map[string]fs.FileMode{own: 0o700, filepath.Join(own, sessionsName): 0o700, filepath.Join(own, seatsName): 0o700,
		filepath.Join(r.state, "k"): 0o700, filepath.Join(own, registerName+".json"): 0o600} {
		fi, err := os.Stat(path)
		must(r.t, err)
		if fi.Mode().Perm() != want {
			r.t.Errorf("%s %s has mode %o", when, filepath.Base(path), fi.Mode().Perm())
		}
	}
}

// chmod has a tool of the session do it, and checks that it was done.
func chmod(t *testing.T, cwd, what string) {
	t.Helper()
	mode, path, _ := strings.Cut(what, " ")
	tool(t, cwd, "chmod "+what)
	fi, err := os.Stat(path)
	if want, _ := strconv.ParseUint(mode, 8, 32); err != nil || fi.Mode().Perm() != fs.FileMode(want) {
		t.Fatalf("the tool could not do chmod %s, so the case is not made: %v, %v", mode, fi, err)
	}
}

// The sandbox does not keep a tool from changing a mode. What one closed is opened again
// before it is used, for the session's own close and for everybody else.
func TestClose_AfterAToolClosedTheFolders(t *testing.T) {
	for _, name := range closable {
		for _, closeFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, close first %v", name, closeFirst), func(t *testing.T) {
				r, cfg := sessionRig(t)
				d := open(t, cfg)
				addAccount(t, r, d, "one@example.test")
				addAccount(t, r, d, "one@example.test")
				cwd := t.TempDir()
				s := mustCreate(t, d, in(cwd))
				chmod(t, cwd, r.closes(d, s)[name])
				var other fleet.Session
				if closeFirst {
					mustClose(t, d, s)
				}
				other = mustCreate(t, d, in(t.TempDir()))
				if !closeFirst {
					mustClose(t, d, s)
				}
				must(t, d.Shutdown())
				d = open(t, cfg)
				eventually(t, "the other session goes on", func() bool { return statusOf(t, d, other) == fleet.StatusIdle })
				mustClose(t, d, other)
				r.modes("at the end")
				if strings.Contains(r.logged(), "its server is stopped at once") {
					t.Error("a folder closed once was not repaired before it was needed: the server was killed for it")
				}
				r.nothingLeft(d, "both closes")
			})
		}
	}
}

func TestRestart_RepairsWhatASessionClosed(t *testing.T) {
	for _, name := range closable {
		t.Run(name, func(t *testing.T) {
			r, cfg := sessionRig(t)
			d := open(t, cfg)
			addAccount(t, r, d, "one@example.test")
			cwd := t.TempDir()
			s := mustCreate(t, d, in(cwd))
			what := r.closes(d, s)[name]
			must(t, d.Shutdown())
			chmod(t, cwd, what)
			d = open(t, cfg)
			r.modes("after the start")
			eventually(t, "the session is idle again", func() bool { return statusOf(t, d, s) == fleet.StatusIdle })
			mustClose(t, d, s)
			r.nothingLeft(d, "the close")
		})
	}
}

// What a tool closes while a step of an end waits is opened again under it: the keeper
// the step waits for still has its record to write there (#930).
func TestEnder_RepairsWhileAStepRuns(t *testing.T) {
	state := t.TempDir()
	const key = "a-session"
	held := filepath.Join(state, folderName, sessionsName, key, keeperName)
	must(t, os.MkdirAll(held, 0o700))
	t.Cleanup(func() { _ = os.Chmod(held, 0o700) })
	end := &ender{d: &Driver{stateDir: state}, key: key}
	must(t, end.try(func() error {
		must(t, os.Chmod(held, 0))
		eventually(t, "the folder is opened under the step", func() bool {
			fi, err := os.Stat(held)
			return err == nil && fi.Mode().Perm() == 0o700
		})
		return nil
	}))
}

// One that is closed again and again beats the repair, and does not beat the close.
func TestClose_WhileAToolKeepsClosingAFolder(t *testing.T) {
	for _, name := range []string{"the sessions' folder", "the keeper's folder", "the keeper's run.json"} {
		t.Run(name, func(t *testing.T) {
			r, cfg := sessionRig(t)
			d := open(t, cfg)
			addAccount(t, r, d, "one@example.test")
			cwd := t.TempDir()
			s := mustCreate(t, d, in(cwd))
			_, path, _ := strings.Cut(r.closes(d, s)[name], " ")
			pid, _ := strconv.Atoi(strings.TrimSpace(tool(t, cwd, "cd /; env -i setsid "+r.pkg+"/"+serverProgram+" __closing "+path+" >/dev/null 2>&1 </dev/null & echo $!")))
			loop, ok := readStat(pid)
			if !ok {
				t.Fatal("the loop does not run")
			}
			t.Cleanup(func() {
				if loop.runs() {
					_ = syscall.Kill(pid, syscall.SIGKILL)
				}
			})
			// It beats a repair: after each one the loop closes the path again. How soon it
			// does is the scheduler's, so each is waited for and none is timed (#930).
			for range 5 {
				repairModes(d.stateDir, d.find(s.ID).key)
				eventually(t, "the loop closes it again after a repair", func() bool {
					fi, err := os.Stat(path)
					return err == nil && fi.Mode().Perm() == 0
				})
			}
			begun := time.Now()
			mustClose(t, d, s)
			if took := time.Since(begun); took > DefaultDeadlineMs*time.Millisecond/2 {
				t.Errorf("the close took %s", took)
			}
			if loop.runs() {
				t.Error("the loop still runs")
			}
			r.modes("after the close")
			r.nothingLeft(d, "the close")
		})
	}
}
