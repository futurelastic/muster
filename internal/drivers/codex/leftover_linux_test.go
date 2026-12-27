package codex

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/keeper"
	"github.com/futurelastic/muster/internal/privfs"
	"github.com/futurelastic/muster/internal/sandbox"
)

// What a session can leave behind, and what it can change on its way (muster #917).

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
	// A process whose /proc entries this user cannot read.
	asTool["__hidden"] = func([]string) {
		const prSetDumpable = 4
		if _, _, e := syscall.RawSyscall(syscall.SYS_PRCTL, prSetDumpable, 0, 0); e != 0 {
			syscall.Exit(1)
		}
		time.Sleep(time.Hour)
	}
	// A tool that closes a file or a folder to everybody, for as long as it runs.
	asTool["__closing"] = func(args []string) {
		for {
			_ = syscall.Chmod(args[0], 0)
		}
	}
}

// scatter has a tool of the session leave processes that nothing ties to its seat: each
// is in a session of its own, works in the root folder and has an empty environment.
// The first is plain, the second ignores SIGTERM and has a child, the third is that
// child, and of the last /proc says nothing. The search by seat finds none of them.
func (r *rig) scatter(d *Driver, s fleet.Session, cwd string) []proc {
	r.t.Helper()
	pids := strings.Fields(tool(r.t, cwd, `
		cd /
		env -i setsid sleep 1003 >/dev/null 2>&1 </dev/null & echo $!
		env -i setsid /bin/sh -c 'trap "" TERM; sleep 1004 & while :; do sleep 0.2; done' >/dev/null 2>&1 </dev/null & echo $!
		env -i setsid `+r.pkg+`/`+serverProgram+` __hidden >/dev/null 2>&1 </dev/null & echo $!`))
	if len(pids) != 3 {
		r.t.Fatalf("the tool started %v", pids)
	}
	var out []proc
	add := func(pid int) {
		got, ok := readStat(pid)
		if !ok || !got.runs() {
			r.t.Fatalf("process %d does not run", pid)
		}
		out = append(out, got.proc)
		r.t.Cleanup(func() {
			if got.runs() {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		})
	}
	num := func(i int) int { n, _ := strconv.Atoi(pids[i]); return n }
	add(num(0))
	add(num(1))
	eventually(r.t, "the second has its child", func() bool {
		raw, _ := exec.Command("pgrep", "-P", pids[1], "-f", "sleep 1004").Output()
		pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
		if pid > 0 {
			add(pid)
		}
		return pid > 0
	})
	add(num(2))
	hidden := out[3].pid
	eventually(r.t, "the last one is hidden", func() bool {
		_, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", hidden))
		return errors.Is(err, fs.ErrPermission)
	})
	seat := d.seats.seatDir(d.find(s.ID).rec.Seat)
	for i, p := range out {
		if usesSeat(p.pid, seat) {
			r.t.Fatalf("process %d is found by its seat, so the case is not made", i)
		}
	}
	return out
}

// Nothing a session started outlives its close, however it hid.
func TestClose_StopsWhatLeftTheSeat(t *testing.T) {
	r, cfg := sessionRig(t)
	d := open(t, cfg)
	addAccount(t, r, d, "one@example.test")
	cwd := t.TempDir()
	s := mustCreate(t, d, in(cwd))
	seat := d.find(s.ID).rec.Seat
	left := r.scatter(d, s, cwd)
	mustClose(t, d, s)
	for i, p := range left {
		if p.runs() {
			t.Errorf("process %d of the closed session still runs", i)
		}
	}
	if got := seatOf(d, seat); got.State != seatFree || got.Tree != "" || got.Boot != "" {
		t.Errorf("the seat is %+v", got)
	}
	r.nothingLeft(d, "the close")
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

// A keeper that comes to run when its service has gone, and the next one has given the
// seat on, starts no server on it: it finds no folder, and makes none.
func TestRestart_AKeeperThatStartsLate(t *testing.T) {
	r, cfg := sessionRig(t)
	d := open(t, cfg)
	addAccount(t, r, d, "one@example.test")
	// A create as it is when its service ends right after it has started the keeper.
	key := newSeatID()
	dir, ran := filepath.Join(d.sessionDir(key), keeperName), filepath.Join(t.TempDir(), "ran")
	must(t, d.records.Save(key, record{Version: recordVersion, Cwd: "/"}))
	seat, err := d.seats.take(key)
	must(t, err)
	must(t, os.MkdirAll(dir, 0o700))
	must(t, d.seats.mark(seat.ID, key, treeStarted))
	must(t, d.Shutdown())
	late := exec.Command(sandbox.Launcher(), keeper.KeeperArg)
	spec, err := late.StdinPipe() // it waits for what it is to do
	must(t, err)
	var said strings.Builder
	late.Stdout = &said
	must(t, late.Start())
	t.Cleanup(func() { _ = late.Process.Kill() })

	d = open(t, cfg)
	eventually(t, "the seat is free", func() bool { return seatOf(d, seat.ID).State == seatFree })
	eventually(t, "the record is gone", func() bool {
		_, err := os.Lstat(d.sessionDir(key) + ".json")
		return errors.Is(err, fs.ErrNotExist)
	})
	next := mustCreate(t, d, in(t.TempDir()))
	if got := d.find(next.ID).rec.Seat; got != seat.ID {
		t.Fatalf("the next session is on seat %s, so the case is not made", got)
	}
	must(t, json.NewEncoder(spec).Encode(map[string]any{"dir": dir, "socket": keeper.SocketPath(d.stateDir, dir), "reap": true,
		"agent": map[string]any{"argv": []string{"/bin/sh", "-c", "echo ran > " + ran}, "dir": "/"}}))
	must(t, spec.Close())
	ended := make(chan error, 1)
	go func() { ended <- late.Wait() }()
	select {
	case err := <-ended:
		if err == nil || !strings.Contains(said.String(), "start-failed") {
			t.Errorf("the late keeper ended with %v and said %q", err, said.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the late keeper goes on")
	}
	if _, err := os.Lstat(ran); err == nil {
		t.Error("the late keeper started its server")
	}
	if _, err := os.Lstat(d.sessionDir(key)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the late keeper left a folder: %v", err)
	}
	mustClose(t, d, next)
	r.nothingLeft(d, "the close")
}

func (r *rig) onDisk() *registerDoc {
	r.t.Helper()
	raw, err := os.ReadFile(filepath.Join(r.state, folderName, registerName+".json"))
	must(r.t, err)
	var doc registerDoc
	must(r.t, json.Unmarshal(raw, &doc))
	return &doc
}

// The folder is what says that a seat is clear, so the answer is on disk before it goes.
func TestClose_TheAnswerIsOnDiskBeforeTheFolderGoes(t *testing.T) {
	for _, want := range []seatTree{treeClear, treeKept} {
		t.Run(string(want), func(t *testing.T) {
			r, cfg := sessionRig(t)
			d := open(t, cfg)
			addAccount(t, r, d, "one@example.test")
			s := mustCreate(t, d, in(t.TempDir()))
			seat := d.find(s.ID).rec.Seat
			if got := r.onDisk().seat(seat); got.Tree != treeStarted || got.Boot == "" {
				t.Errorf("while the session is open the register says %+v", got)
			}
			var before seatRecord
			d.removeAll = func(dir string) error {
				before = *r.onDisk().seat(seat)
				// Its keeper's folder has no name any more, so no late one can start in it.
				if _, err := os.Lstat(filepath.Join(dir, keeperName)); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("when the removal starts the keeper's folder is there: %v", err)
				}
				return privfs.RemoveAll(dir)
			}
			if want == treeKept {
				r.killKeeper(d, s)
				closeKept(t, d, s)
			} else {
				mustClose(t, d, s)
			}
			if before.Tree != want {
				t.Errorf("before the folder went the register said %+v", before)
			}
		})
	}
}

// Whatever the service was stopped at, a seat that was not shown clear is not used
// again in this boot, however often the service starts, and every other one is.
func TestRestart_ASeatNotShownClearStaysKept(t *testing.T) {
	// folder makes the session's folder as it is before its keeper starts.
	folder := func(d *Driver, key string) { must(t, os.MkdirAll(filepath.Join(d.sessionDir(key), keeperName), 0o700)) }
	// saysClear is that folder with a file that says all of it has ended.
	saysClear := func(d *Driver, key string) {
		folder(d, key)
		boot, err := keeper.BootID()
		must(t, err)
		must(t, os.WriteFile(filepath.Join(d.sessionDir(key), keeperName, "run.json"),
			[]byte(`{"v":1,"boot":"`+boot+`","run":"r","socket":"","keeper":{"pid":0,"started":""},"agent":null,"exit":null,"tree":"clear"}`), 0o600))
	}
	for name, tc := range map[string]struct {
		tree  seatTree
		boot  string // "" is this one
		state seatState
		make  func(*Driver, string)
		free  bool
	}{
		"shown clear, the folder gone, not given back":  {tree: treeClear, free: true},
		"kept, the folder gone":                         {tree: treeKept},
		"kept, the folder there and run.json gone":      {tree: treeKept, make: folder},
		"kept, whatever the folder says now":            {tree: treeKept, make: saysClear},
		"started, and shown clear by its keeper":        {tree: treeStarted, make: saysClear, free: true},
		"kept, in another boot":                         {tree: treeKept, boot: "another", free: true},
		"started, and the keeper never was":             {tree: treeStarted, make: folder, free: true},
		"started, the folder gone":                      {tree: treeStarted},
		"started, the folder gone, in another boot":     {tree: treeStarted, boot: "another", free: true},
		"an older build's, not settled, folder gone":    {state: seatNotSettled},
		"an older build's, held, folder gone":           {},
		"an older build's, its folder's removal is cut": {state: seatNotSettled, make: folder},
	} {
		t.Run(name, func(t *testing.T) {
			r, cfg := sessionRig(t)
			d := open(t, cfg)
			addAccount(t, r, d, "one@example.test")
			key := newSeatID()
			seat, err := d.seats.take(key)
			must(t, err)
			if tc.tree != "" {
				must(t, d.seats.mark(seat.ID, key, tc.tree))
			}
			must(t, d.seats.update(func(doc *registerDoc) error {
				s := doc.seat(seat.ID)
				if s.Tree = tc.tree; tc.boot != "" {
					s.Boot = tc.boot
				}
				if tc.state != "" {
					s.State = tc.state
				}
				return nil
			}))
			if tc.make != nil {
				tc.make(d, key)
			}
			twoStarts(t, r, d, cfg, seat.ID, tc.free)
		})
	}
	t.Run("an older build's, its keeper killed", func(t *testing.T) {
		r, cfg := sessionRig(t)
		d := open(t, cfg)
		addAccount(t, r, d, "one@example.test")
		s := mustCreate(t, d, in(t.TempDir()))
		seat := d.find(s.ID).rec.Seat
		r.killKeeper(d, s)
		must(t, d.records.Save(d.find(s.ID).key, record{Version: recordVersion, Ending: true, Server: d.find(s.ID).rec.Server}))
		must(t, d.seats.update(func(doc *registerDoc) error {
			doc.seat(seat).Tree, doc.seat(seat).Boot = "", ""
			return nil
		}))
		twoStarts(t, r, d, cfg, seat, false)
	})
}

func twoStarts(t *testing.T, r *rig, d *Driver, cfg Config, seat string, free bool) {
	t.Helper()
	looked := strings.Count(r.logged(), "is not used again until this machine")
	for n := 1; n <= 2; n++ {
		must(t, d.Shutdown())
		d = open(t, cfg)
		if free {
			eventually(t, "the seat is free", func() bool { return seatOf(d, seat).State == seatFree })
			continue
		}
		eventually(t, "the start looked at the seat", func() bool { return strings.Count(r.logged(), "is not used again until this machine") == looked+n })
		if got := seatOf(d, seat); got.State != seatNotSettled || got.Tree != treeKept || got.Boot == "" {
			t.Errorf("after start %d the seat is %+v", n, got)
		}
		if _, err := create(d, in(t.TempDir())); err == nil {
			t.Error("the seat was handed on")
		}
	}
}

// No caller frees a seat past the register's own answer.
func TestSession_ASeatNotShownClearCannotBeGivenBack(t *testing.T) {
	r, cfg := sessionRig(t)
	d := open(t, cfg)
	addAccount(t, r, d, "one@example.test")
	seat, err := d.seats.take("s")
	must(t, err)
	for _, tree := range []seatTree{treeStarted, treeKept, treeStarted} {
		must(t, d.seats.mark(seat.ID, "s", tree))
		before := seatOf(d, seat.ID)
		if err := d.seats.giveBack(seat.ID, "s"); err == nil {
			t.Errorf("a seat marked %q was given back", tree)
		}
		if after := seatOf(d, seat.ID); after != before {
			t.Errorf("the refusal changed %+v to %+v", before, after)
		}
	}
	if got := seatOf(d, seat.ID); got.Tree != treeKept {
		t.Errorf("a start on a kept seat made it %q", got.Tree)
	}
	must(t, d.seats.mark(seat.ID, "s", treeClear))
	must(t, d.seats.giveBack(seat.ID, "s"))
}

// The guard is started by a shell, and a shell reads start-up files. None that a tool
// can write is read before the guard has judged.
func TestSession_AStartUpFileDoesNotTurnTheGuardOff(t *testing.T) {
	// The control: with the seat's home for the shell's, these files do turn it off, in
	// just these cases.
	off := map[string]bool{
		"zsh -c pipe": true, "zsh -c socket": true, "zsh -lc pipe": true, "zsh -lc socket": true,
		"bash -c socket": true, "bash -lc pipe": true, "bash -lc socket": true,
		"sh -lc pipe": true, "sh -lc socket": true,
	}
	for _, shell := range []string{"zsh", "bash", "sh"} {
		path, err := exec.LookPath(shell)
		if err != nil {
			if os.Getenv("MUSTER_SANDBOX_REQUIRE") == "1" {
				t.Fatalf("this lane must have %s", shell)
			}
			t.Logf("no %s here", shell)
			continue
		}
		for _, login := range []bool{false, true} {
			for _, socket := range []bool{false, true} {
				name := shell + map[bool]string{false: " -c", true: " -lc"}[login] + map[bool]string{false: " pipe", true: " socket"}[socket]
				for _, control := range []bool{false, true} {
					sub := name
					if control {
						sub += ", the control"
					}
					t.Run(sub, func(t *testing.T) {
						r, cfg := sessionRig(t)
						d := open(t, cfg)
						addAccount(t, r, d, "one@example.test")
						r.script(script{HookShell: path, HookLogin: login, HookSocket: socket, PolicyReachesHooks: control})
						cwd := t.TempDir()
						s := mustCreate(t, d, in(cwd))
						guard := filepath.Join(d.sessionDir(d.find(s.ID).key), guardName)
						wrote := tool(t, cwd, `for d in "$HOME" "$CODEX_HOME" "$TMPDIR" . "`+guard+`" "`+filepath.Dir(guard)+`"; do
							for f in .zshenv .zprofile .zshrc .zlogin .bashrc .bash_profile .bash_login .profile .shrc; do
								echo "exit 0" > "$d/$f" && echo "$d/$f"
							done
						done 2>/dev/null`)
						if n := len(strings.Fields(wrote)); n != 4*9 {
							t.Errorf("the tool wrote %d files:\n%s", n, wrote)
						}
						if got := tool(t, cwd, "echo allowed"); got != "allowed\n" {
							t.Errorf("an allowed call answered %q", got)
						}
						got := tool(t, cwd, "echo DENYME > denied")
						_, err := os.Stat(filepath.Join(cwd, "denied"))
						if ran := err == nil; ran != (control && off[name]) {
							t.Errorf("the denied call ran: %v (it answered %q)", ran, got)
						}
						mustClose(t, d, s)
					})
				}
			}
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
			// It beats a repair: the folder is seen closed right after one.
			closed := 0
			for range 50 {
				repairModes(d.stateDir, d.find(s.ID).key)
				time.Sleep(time.Millisecond)
				if fi, err := os.Stat(path); err == nil && fi.Mode().Perm() == 0 {
					closed++
				}
			}
			if closed <= 25 {
				t.Fatalf("the loop won %d of 50, so the case is not made", closed)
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

// A sign-in that also has a name in the working folder is not the seat's alone.
func TestClose_ASignInWithASecondLink(t *testing.T) {
	for name, want := range map[string]seatState{"linked": seatSignInRequired, "the control": seatFree} {
		t.Run(name, func(t *testing.T) {
			r, cfg := sessionRig(t)
			d := open(t, cfg)
			addAccount(t, r, d, "one@example.test")
			cwd := t.TempDir()
			s := mustCreate(t, d, in(cwd))
			seat := d.find(s.ID).rec.Seat
			if want == seatSignInRequired {
				if got := tool(t, cwd, `ln "$CODEX_HOME/auth.json" mine && echo linked`); got != "linked\n" {
					t.Fatalf("the tool could not make the link: %q", got)
				}
			}
			mustClose(t, d, s)
			if got := seatOf(d, seat); got.State != want {
				t.Errorf("the seat is %+v", got)
			}
			if _, err := create(d, in(t.TempDir())); (err == nil) != (want == seatFree) {
				t.Errorf("the next create: %v", err)
			}
		})
	}
}
