//go:build linux || darwin

package codex

import (
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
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

// scatter has a tool of the session leave processes that nothing ties to its seat: each
// is in a session of its own, works in the root folder and has an empty environment.
// The first is plain, the second ignores SIGTERM and has a child, the third is that
// child, and of the last /proc says nothing, where there is one. A search by seat finds
// none of them.
func (r *rig) scatter(d *Driver, s fleet.Session, cwd string) []proc {
	r.t.Helper()
	pids := strings.Fields(tool(r.t, cwd, `
		cd /
		env -i `+r.setsid()+` /bin/sleep 1003 >/dev/null 2>&1 </dev/null & echo $!
		env -i `+r.setsid()+` /bin/sh -c 'trap "" TERM; sleep 1004 & while :; do sleep 0.2; done' >/dev/null 2>&1 </dev/null & echo $!
		env -i `+r.setsid()+` `+r.pkg+`/`+serverProgram+` __hidden >/dev/null 2>&1 </dev/null & echo $!`))
	if len(pids) != 3 {
		r.t.Fatalf("the tool started %v", pids)
	}
	var out []proc
	add := func(pid int) {
		got, ok := procOf(pid)
		if !ok || !got.runs() {
			r.t.Fatalf("process %d does not run", pid)
		}
		out = append(out, got)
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
	eventually(r.t, "the last one is hidden", func() bool { return isHidden(hidden) })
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
	seat, err := d.seats.take(key, "")
	must(t, err)
	must(t, os.MkdirAll(dir, 0o700))
	label := ""
	if d.labels {
		label = sandbox.NewLabel()
	}
	must(t, d.seats.markStarted(seat.ID, key, label))
	opt := d.keeperOptions(dir)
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
	must(t, json.NewEncoder(spec).Encode(map[string]any{"dir": dir, "socket": opt.Socket, "reap": opt.Reap, "callersDir": opt.CallersDir,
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
			if want == treeKept && runtime.GOOS == "darwin" { // a killed keeper costs no seat there
				cfg.endLabelled = func(string) (bool, error) { return false, nil }
			}
			d := open(t, cfg)
			addAccount(t, r, d, "one@example.test")
			s := mustCreate(t, d, in(t.TempDir()))
			seat := d.find(s.ID).rec.Seat
			if got := r.onDisk().seat(seat); got.Tree != treeStarted || got.Boot == "" || (got.Label != "") != d.labels {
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
	type row struct {
		tree  seatTree
		boot  string // "" is this one
		state seatState
		make  func(*Driver, string)
		free  bool
		label string
	}
	rows := map[string]row{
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
	}
	if runtime.GOOS == "darwin" {
		// The keeper shows nothing, so without a label only the register's own word and a
		// new boot free a seat. With one, the system is asked: nothing carries these.
		for name, tc := range maps.Clone(rows) {
			tc.free = tc.tree == treeClear || tc.boot != ""
			rows[name] = tc
			if tc.tree != "" {
				tc.free, tc.label = true, sandbox.NewLabel()
				rows[name+", with a label"] = tc
			}
		}
	}
	for name, tc := range rows {
		t.Run(name, func(t *testing.T) {
			r, cfg := sessionRig(t)
			d := open(t, cfg)
			addAccount(t, r, d, "one@example.test")
			key := newSeatID()
			seat, err := d.seats.take(key, "")
			must(t, err)
			if tc.tree != "" {
				must(t, d.seats.mark(seat.ID, key, tc.tree))
			}
			must(t, d.seats.update(func(doc *registerDoc) error {
				s := doc.seat(seat.ID)
				if s.Tree, s.Label = tc.tree, tc.label; tc.boot != "" {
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
		must(t, d.Shutdown())
		r.kill(d, s)
		must(t, d.records.Save(d.find(s.ID).key, record{Version: recordVersion, Ending: true, Server: d.find(s.ID).rec.Server}))
		must(t, d.seats.update(func(doc *registerDoc) error {
			doc.seat(seat).Tree, doc.seat(seat).Boot, doc.seat(seat).Label = "", "", ""
			return nil
		}))
		twoStarts(t, r, d, cfg, seat, false)
	})
}

func twoStarts(t *testing.T, r *rig, d *Driver, cfg Config, seat string, free bool) {
	t.Helper()
	for n := 1; n <= 2; n++ {
		must(t, d.Shutdown())
		d = open(t, cfg)
		if free {
			eventually(t, "the seat is free", func() bool { return seatOf(d, seat).State == seatFree })
			continue
		}
		eventually(t, "the start looked at the seat", func() bool { return strings.Count(r.logged(), "is not used again until this machine") == n })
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
	seat, err := d.seats.take("s", "")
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
	if runtime.GOOS == "darwin" {
		delete(off, "bash -c socket") // its bash does not take a socket for a remote shell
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
