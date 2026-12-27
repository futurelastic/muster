//go:build linux || darwin

package codex

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/keeper"
	"github.com/futurelastic/muster/internal/sandbox"
)

// A session whose server ended, with the real keeper and the real sandbox. What the
// stand-in knows of the conversation is what is in the conversation's file.

func init() {
	// A leftover of a session that works against the service: it goes on putting a link in
	// the place of files of the seat. Its folder comes in two parts, so that the search by
	// seat does not find it. With "swap" the file itself is there in between.
	asTool["__linking"] = func(args []string) {
		dir, to := filepath.Join(args[1], args[2]), args[3]
		for {
			for _, name := range args[4:] {
				path := filepath.Join(dir, name)
				if args[0] == "swap" {
					if _, err := os.Lstat(path + ".real"); err != nil {
						_ = os.Rename(path, path+".real")
					}
					_ = os.Remove(path)
					_ = os.Link(path+".real", path)
				}
				_ = os.Remove(path + ".link")
				_ = os.Symlink(to, path+".link")
				_ = os.Rename(path+".link", path)
			}
		}
	}
}

func (a *aTurn) held() *session { return a.d.find(a.s.ID) }

func (a *aTurn) server() int {
	a.t.Helper()
	return a.held().record().Server.Pid
}

func (a *aTurn) seat() string {
	doc := a.d.seats.view()
	return doc.heldBy(a.held().key)
}

func (a *aTurn) seatDir() string { return a.d.seats.seatDir(a.seat()) }

func (a *aTurn) killServer() { a.t.Helper(); must(a.t, syscall.Kill(a.server(), syscall.SIGKILL)) }

// ended waits until it is written down that the server has ended.
func (a *aTurn) ended() {
	a.t.Helper()
	eventually(a.t, "the end of the server is written down", func() bool {
		st, exit, err := keeper.Inspect(filepath.Join(a.d.sessionDir(a.held().key), keeperName))
		return err == nil && (st != keeper.Alive || exit != nil)
	})
}

// runs waits until the session is idle on another server than before.
func (a *aTurn) runs(before int) {
	a.t.Helper()
	var st fleet.SessionState
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if st = a.now(); st.Status == fleet.StatusIdle && a.server() != before {
			return
		}
	}
	a.t.Fatalf("the session does not run again: %s, %s\n%s", st.Status, st.Evidence, a.r.logged())
}

// waits until the session has no server, for the reason given.
func (a *aTurn) waits(status fleet.Status, why string) {
	a.t.Helper()
	var st fleet.SessionState
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if st = a.now(); st.Status == status && strings.Contains(st.Evidence, why) {
			return
		}
	}
	a.t.Fatalf("the session reads %s, %s; want %s, %s\n%s", st.Status, st.Evidence, status, why, a.r.logged())
}

func (a *aTurn) started() int { return len(a.r.startsIn(a.cwd)) }

// history is what the server knows of the conversation.
func (a *aTurn) history() string {
	a.t.Helper()
	path := filepath.Join(a.cwd, recallFile)
	_ = os.Remove(path)
	a.sent(sayRecall, fleet.OutcomeSubmitted)
	eventually(a.t, "the history is written down", func() bool { return thereIs(path) })
	raw, err := os.ReadFile(path)
	must(a.t, err)
	a.reads(fleet.StatusIdle)
	return string(raw)
}

func (a *aTurn) guarded() {
	a.t.Helper()
	if said := tool(a.t, a.cwd, "echo DENYME"); said != "the guard refused it" {
		a.t.Errorf("a denied command answered %q", said)
	}
	if said := tool(a.t, a.cwd, "echo fine"); said != "fine\n" {
		a.t.Errorf("another command answered %q", said)
	}
}

// cutAt has the service end when it comes to the step the next time, as if it was killed:
// nothing is cleaned up. isCut waits for that.
func (a *aTurn) cutAt(step string) {
	d, done := a.d, new(atomic.Bool)
	d.mu.Lock()
	defer d.mu.Unlock()
	d.fault = func(at string) error {
		if at == step {
			done.Store(true)
		}
		if done.Load() {
			return errors.New("cut")
		}
		return nil
	}
	a.cut = done
}

func (a *aTurn) isCut() {
	a.t.Helper()
	eventually(a.t, "the service is cut", a.cut.Load)
	a.down()
}

// deaf is a guard that lets everything pass and proves nothing.
func (a *aTurn) guardFails(yes bool) {
	a.t.Helper()
	program := theGuard
	if yes {
		program = "#!/bin/sh\nexit 0\n"
	}
	must(a.t, os.WriteFile(a.cfg.Guard.Program+".new", []byte(program), 0o755))
	must(a.t, os.Rename(a.cfg.Guard.Program+".new", a.cfg.Guard.Program))
}

// aToolServer answers whatever it is asked, and returns its address.
func aToolServer(t *testing.T) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":{"said":"hello"}}`)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestResume_AfterTheServerIsKilled(t *testing.T) {
	for name, down := range map[string]bool{"the service is up": false, "the service is down": true} {
		t.Run(name, func(t *testing.T) {
			context := filepath.Join(t.TempDir(), "context")
			must(t, os.WriteFile(context, []byte("you are careful"), 0o600))
			a := turnRig(t, func(c *Config, spec *fleet.SessionSpec) {
				c.Credentials, c.MessagingURL = credentialStore(t, c.StateDir), aToolServer(t)
				spec.ContextRef, spec.PermissionMode = fleet.AbsolutePath(context), string(fleet.PermissionModeBypass)
			})
			toolIsThere := func() bool { return a.now().MessagingTool.Available }
			eventually(t, "the tool is there", toolIsThere)
			a.sent("remember the lighthouse", fleet.OutcomeSubmitted)
			a.reads(fleet.StatusIdle)
			first, err := os.ReadFile(filepath.Join(a.cwd, threadFile))
			must(t, err)
			a.sent("run echo $$ > pid; exec sleep 1005", fleet.OutcomeSubmitted)
			eventually(t, "the command runs", func() bool { return len(a.lines("pid")) == 1 })
			var pid int
			_, _ = fmt.Sscan(a.lines("pid")[0], &pid)
			command, _ := procOf(pid)
			if !command.runs() {
				t.Fatal("the command does not run")
			}
			before, server, seat := a.states(), a.server(), a.seat()
			wrote := len(a.lines(linesFile))
			if down {
				a.down()
			}
			a.killServer()
			if down {
				a.ended()
				a.up()
			}
			a.runs(server)

			st := a.now()
			if st.LastTurn == nil || st.LastTurn.Outcome != "interrupted" {
				t.Errorf("the turn that was cut reads %+v", st.LastTurn)
			}
			if command.runs() {
				t.Error("the command of the turn that was cut still runs")
			}
			if a.seat() != seat || a.now().Sandbox == nil {
				t.Errorf("it is on seat %s, was on %s", a.seat(), seat)
			}
			lines := a.lines(linesFile)[wrote:]
			if len(lines) != 2 || !strings.HasPrefix(lines[0], "thread/resume ") || !strings.HasPrefix(lines[1], "turn/start ") || !strings.Contains(lines[1], probeWord) {
				t.Errorf("before anybody sent anything the server was asked %q", lines)
			}
			var was, is map[string]any
			now, err := os.ReadFile(filepath.Join(a.cwd, threadFile))
			must(t, err)
			must(t, json.Unmarshal(first, &was))
			must(t, json.Unmarshal(now, &is))
			if is["threadId"] != a.s.ID || is["excludeTurns"] != true {
				t.Errorf("the resume names %v, %v", is["threadId"], is["excludeTurns"])
			}
			for name, value := range was {
				// The hooks name the guard's copy, which lies at the same place.
				if fmt.Sprint(is[name]) != fmt.Sprint(value) {
					t.Errorf("%s was %v and is %v", name, value, is[name])
				}
			}
			if is["developerInstructions"] != "you are careful" {
				t.Errorf("the instructions are %v", is["developerInstructions"])
			}
			a.guarded()
			eventually(t, "the tool is there again", toolIsThere)
			a.sent(`call {"name":"list","arguments":{}}`, fleet.OutcomeSubmitted)
			eventually(t, "the call is answered", func() bool { return len(a.lines(calledFile)) == 1 })
			if said := a.lines(calledFile)[0]; !strings.Contains(said, "hello") {
				t.Errorf("the tool answered %s", said)
			}
			a.reads(fleet.StatusIdle)
			if got := a.history(); strings.Count(got, "remember the lighthouse") != 1 || strings.Count(got, "exec sleep 1005") != 1 {
				t.Errorf("the history is\n%s", got)
			}
			if a.started() != 2 {
				t.Errorf("the server was started %d times", a.started())
			}
			if !down {
				eventually(t, "it is told", func() bool {
					got := statuses(before())
					i := slices.Index(got, fleet.StatusUnknown)
					return i >= 0 && slices.Contains(got[i:], fleet.StatusIdle)
				})
			}
			mustClose(t, a.d, a.s)
			a.r.nothingLeft(a.d, "the close")
		})
	}
}

func TestResume_AGateThatFailsWritesNoPrompt(t *testing.T) {
	a := turnRig(t)
	a.sent("one", fleet.OutcomeSubmitted)
	a.reads(fleet.StatusIdle)
	server := a.server()
	a.guardFails(true)
	a.killServer()
	refused := func(when string) {
		t.Helper()
		for range 20 { // over several tries, so also while a server is there
			_, err := a.d.Send(t.Context(), fleet.Request{}, a.s.SessionRef, "hello", driver.SendOptions{Submit: true})
			if !errors.Is(err, driver.ErrSessionNotReady) {
				t.Fatalf("%s a send answered %v", when, err)
			}
			if st := a.now(); st.Status != fleet.StatusUnknown {
				t.Fatalf("%s it reads %s, %s", when, st.Status, st.Evidence)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	a.waits(fleet.StatusUnknown, "tried again later")
	refused("with a guard that proves nothing")
	a.down()
	a.up()
	a.waits(fleet.StatusUnknown, "tried again later")
	refused("after a restart")
	if a.started() < 3 {
		t.Errorf("it was started %d times", a.started())
	}
	a.guardFails(false)
	a.runs(server)
	a.guarded()
	if got := a.calls("hello"); got != nil {
		t.Errorf("this was written: %v", got)
	}
	a.sent("two", fleet.OutcomeSubmitted)
}

// While a server is there and the gate has not passed, nobody gets a word to it.
func TestResume_NothingIsSentBeforeTheGateHasPassed(t *testing.T) {
	a := turnRig(t)
	server, d := a.server(), a.d
	asked := make(chan error, 1)
	d.mu.Lock()
	d.fault = func(step string) error {
		if step == "guard proved" {
			_, err := d.Send(t.Context(), fleet.Request{}, a.s.SessionRef, "hello", driver.SendOptions{Submit: true})
			if st := d.describe(d.find(a.s.ID)).State; st.Status != fleet.StatusUnknown {
				t.Errorf("it reads %s, %s", st.Status, st.Evidence)
			}
			asked <- err
		}
		return nil
	}
	d.mu.Unlock()
	a.killServer()
	if err := <-asked; !errors.Is(err, driver.ErrSessionNotReady) {
		t.Errorf("a send answered %v", err)
	}
	a.runs(server)
	if got := a.calls("hello"); got != nil {
		t.Errorf("this was written: %v", got)
	}
}

// A server that was started again and whose guard was not proved when the service ended
// is no server of the session, however well it answers.
func TestResume_AServerWhoseGuardWasNotProvedIsNotUsed(t *testing.T) {
	a := turnRig(t)
	first := a.server()
	a.guardFails(true)
	a.cutAt("keeper started")
	a.killServer()
	a.isCut()
	left := a.held().record()
	if !left.Unproved || left.Server.Pid == first {
		t.Fatalf("the case is not made: %+v", left)
	}
	server := proc{left.Server.Pid, left.Server.Started}
	if !server.runs() {
		t.Fatal("the server that was left does not run")
	}
	a.guardFails(false)
	a.up()
	a.runs(left.Server.Pid)
	if server.runs() {
		t.Error("the server that was left still runs")
	}
	if a.held().record().Unproved {
		t.Error("the record still says that the guard was not proved")
	}
	a.guarded()
}

func TestResume_AToolRewroteTheHome(t *testing.T) {
	a := turnRig(t)
	a.sent("one", fleet.OutcomeSubmitted)
	a.reads(fleet.StatusIdle)
	server := a.server()
	tool(t, a.cwd, `cd "$CODEX_HOME" && echo x > extra && mkdir -p hooks && echo x > hooks/more && echo 'model = "another"' >> config.toml && echo x > "$HOME/.profile"`)
	if raw, err := os.ReadFile(filepath.Join(a.seatDir(), codexName, settingsName)); err != nil || !strings.Contains(string(raw), "another") {
		t.Fatalf("the tool changed nothing: %v", err)
	}
	a.killServer()
	a.runs(server)
	starts := a.r.startsIn(a.cwd)
	if first, last := starts[0], starts[len(starts)-1]; last.Settings != first.Settings {
		t.Errorf("the settings are\n%s\nand were\n%s", last.Settings, first.Settings)
	} else {
		for _, f := range last.Seat {
			if !slices.Contains(first.Seat, f) && !strings.Contains(f, a.s.ID) {
				t.Errorf("the seat has %s", f)
			}
		}
	}
	if got := a.history(); !strings.Contains(got, `"one"`) {
		t.Errorf("the history is\n%s", got)
	}
	a.guarded()
}

func TestResume_AGrantThatLeadsElsewhere(t *testing.T) {
	for name, tc := range map[string]struct {
		above bool // the link is in the place of the folder above
		state bool // it leads into the state directory
	}{
		"into the state directory":                 {state: true},
		"to a harmless folder":                     {},
		"the folder above it, to a harmless place": {above: true},
	} {
		t.Run(name, func(t *testing.T) {
			above := filepath.Join(sandbox.ResolvePath(t.TempDir()), "above")
			granted := filepath.Join(above, "granted")
			must(t, os.MkdirAll(granted, 0o700))
			a := turnRig(t, func(_ *Config, spec *fleet.SessionSpec) {
				spec.Sandbox.WritePaths = []fleet.AbsolutePath{fleet.AbsolutePath(granted)}
			})
			server := a.server()
			a.down()
			a.killServer()
			moved, to := granted, t.TempDir()
			if tc.above {
				moved = above
				must(t, os.Mkdir(filepath.Join(to, "granted"), 0o700))
			}
			if tc.state {
				to = a.r.state
			}
			must(t, os.Rename(moved, moved+".was"))
			must(t, os.Symlink(to, moved))
			a.up()
			a.waits(fleet.StatusUnknown, "leads somewhere else")
			time.Sleep(200 * time.Millisecond) // some more tries
			if a.started() != 1 {
				t.Errorf("a server was started %d times", a.started())
			}
			must(t, os.Remove(moved))
			must(t, os.Rename(moved+".was", moved))
			a.runs(server)
		})
	}
}

// Without its own conversation or its own text a session is another one, and is not
// started.
func TestResume_WhatIsGoneForGood(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*aTurn)
		why    string
	}{
		"its conversation": {func(a *aTurn) { must(a.t, os.RemoveAll(filepath.Join(a.seatDir(), codexName, "sessions"))) }, string(rolloutGone)},
		"its context": {func(a *aTurn) {
			must(a.t, os.Remove(filepath.Join(a.d.sessionDir(a.held().key), contextName)))
		}, "contextRef"},
		"its context, changed": {func(a *aTurn) {
			must(a.t, os.WriteFile(filepath.Join(a.d.sessionDir(a.held().key), contextName), []byte("be careless"), 0o600))
		}, "contextRef"},
	} {
		t.Run(name, func(t *testing.T) {
			context := filepath.Join(t.TempDir(), "context")
			must(t, os.WriteFile(context, []byte("you are careful"), 0o600))
			a := turnRig(t, func(_ *Config, spec *fleet.SessionSpec) { spec.ContextRef = fleet.AbsolutePath(context) })
			a.sent("one", fleet.OutcomeSubmitted)
			a.reads(fleet.StatusIdle)
			a.down()
			a.killServer()
			tc.change(a)
			a.up()
			a.waits(fleet.StatusDead, tc.why)
			_, err := a.d.Send(t.Context(), fleet.Request{}, a.s.SessionRef, "hello", driver.SendOptions{Submit: true})
			if kind, _, _ := kindOf(err); kind != fleet.ErrorConflict {
				t.Errorf("a send answered %v", err)
			}
			if a.started() != 1 {
				t.Errorf("a server was started %d times", a.started())
			}
			mustClose(t, a.d, a.s)
			a.r.nothingLeft(a.d, "the close")
		})
	}
}

// A server that takes up another conversation is not the session's.
func TestResume_AnotherConversation(t *testing.T) {
	a := turnRig(t)
	server := a.server()
	a.r.script(script{ResumesAs: "01a2b1db-1ca6-79a2-8525-000000000000"})
	a.killServer()
	a.waits(fleet.StatusUnknown, "another conversation")
	a.r.script(script{})
	a.runs(server)
}

// leftLinking leaves a process of the session that nothing finds and that goes on putting
// links to a file into its seat. It returns the file, which nobody may write to.
func (a *aTurn) leftLinking(how, to string, names ...string) proc {
	a.t.Helper()
	dir := a.seatDir()
	var args []string
	for _, n := range names {
		args = append(args, "'"+n+"'")
	}
	pid := strings.TrimSpace(tool(a.t, a.cwd, fmt.Sprintf("cd /; env -i %s %s/%s __linking %s %s %s %s %s >/dev/null 2>&1 </dev/null & echo $!",
		a.r.setsid(), a.r.pkg, serverProgram, how, filepath.Dir(dir), filepath.Base(dir), to, strings.Join(args, " "))))
	var n int
	_, _ = fmt.Sscan(pid, &n)
	got, ok := procOf(n)
	if !ok {
		a.t.Fatalf("the tool started %q", pid)
	}
	a.t.Cleanup(func() {
		if got.runs() {
			_ = syscall.Kill(n, syscall.SIGKILL)
		}
	})
	return got
}

// keeperDies kills the session's keeper where that leaves it unknown what of the session
// still runs. By itself that is so on Linux only: macOS shows it.
func (a *aTurn) keeperDies() {
	a.t.Helper()
	a.r.cannotTell.Store(true)
	a.r.kill(a.d, a.s)
}

// noSeat is what a session reads then while no other seat is free.
func (a *aTurn) noSeat() string {
	if a.d.labels {
		return noSeatYet
	}
	return noSeatKept
}

// eachWay runs a test the two ways it can be shown that nothing of a session still runs:
// by its keeper, and by a label. The answers about a label are the rig's (cannotTell).
func eachWay(t *testing.T, test func(t *testing.T, way func(*Config, *fleet.SessionSpec))) {
	if runtime.GOOS != "darwin" {
		t.Run("by the keeper", func(t *testing.T) { test(t, func(*Config, *fleet.SessionSpec) {}) })
	}
	t.Run("by the label", func(t *testing.T) { test(t, func(c *Config, _ *fleet.SessionSpec) { c.goos = "darwin" }) })
}

func (a *aTurn) anotherBoot() {
	a.t.Helper()
	a.down()
	must(a.t, a.d.seats.update(func(doc *registerDoc) error {
		for i := range doc.Seats {
			if doc.Seats[i].Boot != "" {
				doc.Seats[i].Boot = "another"
			}
		}
		return nil
	}))
	a.up()
}

func (a *aTurn) addSeat(address string) string {
	a.t.Helper()
	before := a.d.seats.view()
	addAccount(a.t, a.r, a.d, address)
	for _, s := range a.d.seats.view().Seats {
		if before.seat(s.ID) == nil {
			return s.ID
		}
	}
	a.t.Fatal("there is no new seat")
	return ""
}

func TestResume_TheKeeperWasKilled(t *testing.T) { eachWay(t, theKeeperWasKilled) }

func theKeeperWasKilled(t *testing.T, way func(*Config, *fleet.SessionSpec)) {
	// prepare leaves a process that works against the service in the seat of a session
	// whose keeper is then killed, and returns what shows whether anything was written.
	prepare := func(t *testing.T, spare bool) (a *aTurn, next string, left proc, untouched func(string)) {
		a = turnRig(t, way)
		if spare {
			next = a.addSeat("one@example.test")
		}
		a.sent("remember the lighthouse", fleet.OutcomeSubmitted)
		a.reads(fleet.StatusIdle)
		old := a.seatDir()
		victim := filepath.Join(t.TempDir(), "victim")
		must(t, os.WriteFile(victim, []byte("untouched"), 0o600))
		must(t, os.WriteFile(filepath.Join(old, codexName, "marker"), []byte("x"), 0o600))
		left = a.leftLinking("link", victim, codexName+"/config.toml", codexName+"/planted")
		eventually(t, "the links are there", func() bool {
			_, err := os.Readlink(filepath.Join(old, codexName, "planted"))
			return err == nil
		})
		a.keeperDies()
		return a, next, left, func(when string) {
			t.Helper()
			if raw, err := os.ReadFile(victim); err != nil || string(raw) != "untouched" {
				t.Errorf("%s the file outside is %q, %v", when, raw, err)
			}
			if !thereIs(filepath.Join(old, codexName, "marker")) {
				t.Errorf("%s the old seat was emptied", when)
			}
			if !left.runs() {
				t.Errorf("%s the leftover does not run, so the case is not made", when)
			}
		}
	}
	t.Run("another seat is free", func(t *testing.T) {
		a, next, left, untouched := prepare(t, true)
		old, server := a.held().record().Seat, a.server()
		a.runs(server)
		if a.seat() != next || a.held().record().Seat != next {
			t.Fatalf("it is on seat %s, want %s", a.seat(), next)
		}
		if got := seatOf(a.d, old); got.Holder != "" || got.Left != a.held().key || got.Tree != treeKept || got.State != seatNotSettled || got.Boot == "" {
			t.Errorf("the old seat is %+v", got)
		}
		untouched("after the move")
		if got := a.history(); strings.Count(got, "remember the lighthouse") != 1 {
			t.Errorf("the history is\n%s", got)
		}
		a.guarded()
		if rep, err := InspectSeats(a.r.state); err != nil || !slices.Contains(append(rep.KeptBack, rep.NotSettled...), old) || a.d.labels != slices.Contains(rep.NotSettled, old) {
			t.Errorf("the doctor says %+v, %v", rep, err)
		}
		a.down()
		a.up()
		a.reads(fleet.StatusIdle)
		if got := seatOf(a.d, old); got.Left == "" || got.Tree != treeKept {
			t.Errorf("after a restart the old seat is %+v", got)
		}
		untouched("after a restart")
		if _, err := create(a.d, in(t.TempDir())); err == nil {
			t.Error("the old seat was handed on")
		}
		must(t, syscall.Kill(left.pid, syscall.SIGKILL))
		a.anotherBoot()
		eventually(t, "the old seat is free", func() bool { return seatOf(a.d, old).State == seatFree })
	})
	t.Run("no other seat is free", func(t *testing.T) {
		a, _, _, untouched := prepare(t, false)
		server := a.server()
		a.waits(fleet.StatusUnknown, a.noSeat())
		time.Sleep(200 * time.Millisecond)
		if a.started() != 1 {
			t.Errorf("a server was started %d times", a.started())
		}
		untouched("while it waits")
		a.down()
		a.up()
		a.waits(fleet.StatusUnknown, a.noSeat())
		untouched("after a restart")
		a.addSeat("two@example.test") // another account's, which it never gets
		time.Sleep(100 * time.Millisecond)
		if a.started() != 1 {
			t.Error("it went to a seat of another account")
		}
		next := a.addSeat("one@example.test")
		a.runs(server)
		if a.seat() != next {
			t.Errorf("it is on seat %s, want %s", a.seat(), next)
		}
		untouched("after the move")
	})
	t.Run("another boot", func(t *testing.T) {
		a, _, left, _ := prepare(t, false)
		server, seat := a.server(), a.seat()
		a.waits(fleet.StatusUnknown, a.noSeat())
		must(t, syscall.Kill(left.pid, syscall.SIGKILL))
		a.anotherBoot()
		a.runs(server)
		if got := seatOf(a.d, seat); a.seat() != seat || got.State != seatHeld || got.Tree != treeStarted {
			t.Errorf("it is on seat %s, which is %+v", a.seat(), got)
		}
		if got := a.history(); strings.Count(got, "remember the lighthouse") != 1 {
			t.Errorf("the history is\n%s", got)
		}
	})
}

// A killed keeper costs the account one more seat, and not one for every try after it.
func TestResume_OneMoreSeatInABoot(t *testing.T) { eachWay(t, oneMoreSeatInABoot) }

func oneMoreSeatInABoot(t *testing.T, way func(*Config, *fleet.SessionSpec)) {
	a := turnRig(t, way)
	again := noSeatAgain
	if a.d.labels {
		again = noSeatYet
	}
	first := a.seat()
	a.addSeat("one@example.test")
	a.addSeat("one@example.test")
	a.guardFails(true)
	server := a.server()
	a.keeperDies()
	a.waits(fleet.StatusUnknown, again)
	second := a.seat()
	free := func(when string) {
		t.Helper()
		time.Sleep(300 * time.Millisecond) // time for more tries
		n := 0
		for _, s := range a.d.seats.view().Seats {
			if s.State == seatFree {
				n++
			}
		}
		if n != 1 || a.seat() != second || a.started() != 2 {
			t.Errorf("%s %d seats are free, it is on %s and was on %s, and %d servers were started", when, n, a.seat(), second, a.started())
		}
	}
	free("after some tries")
	a.guardFails(false) // the seat is not shown clear, whatever the guard says now
	free("with a good guard")
	for range 2 {
		a.down()
		a.up()
		a.waits(fleet.StatusUnknown, again)
		free("after a restart")
	}
	if second == first {
		t.Fatal("it did not move, so the case is not made")
	}
	a.anotherBoot()
	a.runs(server)
	if a.seat() != second {
		t.Errorf("in another boot it is on %s", a.seat())
	}
	eventually(t, "the first seat is free", func() bool { return seatOf(a.d, first).State == seatFree })
	// In the real boot, which has not changed, its keeper's folder shows nothing any more.
	closeKept(t, a.d, a.s)
}

// The service can end between the start of a keeper and the keeper's taking its folder,
// and that one can come first.
func TestResume_AKeeperThatStartsLate(t *testing.T) {
	a := turnRig(t)
	a.sent("one", fleet.OutcomeSubmitted)
	a.reads(fleet.StatusIdle)
	server, d := a.server(), a.d
	dir := filepath.Join(d.sessionDir(a.held().key), keeperName)
	var late keeper.AgentInfo
	d.mu.Lock()
	d.fault = func(step string) error {
		if step != "folder given up" || late.Pid != 0 {
			return nil
		}
		opt := d.keeperOptions(dir)
		opt.Argv, opt.WorkDir = []string{"/bin/sleep", "1006"}, "/"
		h, err := keeper.Start(opt)
		if err != nil {
			t.Errorf("the late keeper did not start: %v", err)
			return nil
		}
		late = *h.Run.Agent
		return nil
	}
	d.mu.Unlock()
	a.killServer()
	a.runs(server)
	if late.Pid == 0 || (proc{late.Pid, late.Started}).runs() {
		t.Errorf("the late keeper's server %+v still runs, or never did", late)
	}
	if said := a.r.logged(); strings.Contains(said, "was not started again") {
		t.Errorf("a try failed:\n%s", said)
	}
	if got := a.history(); !strings.Contains(got, `"one"`) {
		t.Errorf("the history is\n%s", got)
	}
}

func TestResume_ACrashDoesNotLoop(t *testing.T) {
	t.Run("a server that ends again and again", func(t *testing.T) {
		a := turnRig(t, func(c *Config, _ *fleet.SessionSpec) {
			c.limits.steady, c.limits.again = time.Hour, []time.Duration{time.Hour}
		})
		server := a.server()
		a.killServer()
		a.runs(server)
		a.killServer()
		a.waits(fleet.StatusUnknown, "only just been started again")
		time.Sleep(200 * time.Millisecond)
		if a.started() != 2 {
			t.Errorf("it was started %d times", a.started())
		}
	})
	t.Run("a start that fails", func(t *testing.T) {
		a := turnRig(t, func(c *Config, _ *fleet.SessionSpec) {
			c.limits.again = []time.Duration{time.Millisecond, 2 * time.Millisecond, time.Hour}
		})
		a.guardFails(true)
		a.killServer()
		eventually(t, "it was tried", func() bool { return a.started() == 4 })
		time.Sleep(300 * time.Millisecond)
		if a.started() != 4 {
			t.Errorf("it was started %d times", a.started())
		}
	})
}

func TestClose_DuringAResume(t *testing.T) {
	for _, step := range []string{"stopped", "conversation taken", "seat filled", "folder given up", "keeper started", "old seat settled", "guard proved"} {
		t.Run(step, func(t *testing.T) {
			a := turnRig(t)
			s, d, closed := a.held(), a.d, make(chan error, 1)
			var once atomic.Bool
			d.mu.Lock()
			d.fault = func(at string) error {
				if at == step && once.CompareAndSwap(false, true) {
					go func() {
						ack, err := d.Close(t.Context(), fleet.Request{}, a.s.SessionRef)
						if err == nil && ack.Note != "" {
							err = errors.New(ack.Note)
						}
						closed <- err
					}()
					for waiting := false; !waiting; time.Sleep(time.Millisecond) {
						s.mu.Lock()
						waiting = s.closes > 0
						s.mu.Unlock()
					}
				}
				return nil
			}
			d.mu.Unlock()
			a.killServer()
			if err := <-closed; err != nil {
				t.Errorf("the close answered %v", err)
			}
			a.r.nothingLeft(d, "the close")
		})
	}
	t.Run("a server that does not answer", func(t *testing.T) {
		a := turnRig(t)
		a.r.script(script{MuteAt: "thread/resume"})
		a.killServer()
		eventually(t, "it is being started", func() bool { return a.started() == 2 })
		began := time.Now()
		mustClose(t, a.d, a.s)
		if took := time.Since(began); took > a.cfg.limits.gate/2 {
			t.Errorf("the close took %s", took)
		}
		a.r.nothingLeft(a.d, "the close")
	})
}

func TestRevive_NeedsTheSameNames(t *testing.T) {
	const secret = "value-of-the-caller"
	a := turnRig(t, func(_ *Config, spec *fleet.SessionSpec) {
		spec.Env = map[string]string{"FIRST": secret, "SECOND": "two"}
		spec.PermissionMode = string(fleet.PermissionModeAuto)
	})
	a.sent("one", fleet.OutcomeSubmitted)
	a.reads(fleet.StatusIdle)
	revive := func(env map[string]string, may bool, context string) error {
		_, err := a.d.Revive(t.Context(), fleet.Request{}, a.s.SessionRef, driver.ReviveSpec{Env: env, MayBypass: may, ContextRef: fleet.AbsolutePath(context)})
		return err
	}
	same := map[string]string{"FIRST": secret + "-2", "SECOND": "two"}
	if _, reason, _ := kindOf(revive(same, true, "")); reason != fleet.ReasonNotRevivable {
		t.Errorf("with its server it answered %v", revive(same, true, ""))
	}
	server := a.server()
	a.killServer() // while the service runs it has the values
	a.runs(server)
	if env := a.r.startsIn(a.cwd)[1].Env; !slices.Contains(env, "FIRST="+secret) {
		t.Errorf("its variables are %v", env)
	}
	if left, waiting := a.d.NeedingRecreation(); left != 0 || waiting != 0 {
		t.Errorf("%d and %d need it", left, waiting)
	}

	server = a.server()
	a.down()
	a.killServer()
	a.ended()
	a.up()
	if left, waiting := a.d.NeedingRecreation(); left != 1 || waiting != 1 {
		t.Errorf("%d and %d need it", left, waiting)
	}
	a.waits(fleet.StatusUnknown, "needs re-creation")
	for name, tc := range map[string]struct {
		env     map[string]string
		may     bool
		context string
		want    fleet.ErrorKind
	}{
		"one is missing":     {map[string]string{"FIRST": secret}, true, "", fleet.ErrorInvalid},
		"one is new":         {map[string]string{"FIRST": secret, "SECOND": "two", "THIRD": "3"}, true, "", fleet.ErrorInvalid},
		"another name":       {map[string]string{"FIRST": secret, "THIRD": "3"}, true, "", fleet.ErrorInvalid},
		"none":               {nil, true, "", fleet.ErrorInvalid},
		"without the grant":  {same, false, "", fleet.ErrorUnauthorized},
		"a context it lacks": {same, true, "/context", fleet.ErrorInvalid},
	} {
		err := revive(tc.env, tc.may, tc.context)
		if kind, _, _ := kindOf(err); kind != tc.want || strings.Contains(fmt.Sprint(err), secret) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if a.started() != 2 {
		t.Errorf("it was started %d times", a.started())
	}
	must(t, revive(same, true, ""))
	if st := a.now(); st.Status != fleet.StatusIdle || a.server() == server {
		t.Errorf("after the revive it reads %s, %s", st.Status, st.Evidence)
	}
	if env := a.r.startsIn(a.cwd)[2].Env; !slices.Contains(env, "FIRST="+secret+"-2") {
		t.Errorf("its variables are %v", env)
	}
	if left, waiting := a.d.NeedingRecreation(); left != 1 || waiting != 0 {
		t.Errorf("%d and %d need it", left, waiting)
	}
	a.guarded()
	if got := a.history(); !strings.Contains(got, `"one"`) {
		t.Errorf("the history is\n%s", got)
	}
	if strings.Contains(a.r.logged(), secret) {
		t.Error("the log has a value")
	}
}

// ---- another seat ----------------------------------------------------------------

// signedOut has the server on the session's seat say that the seat has no account.
func (a *aTurn) signedOut() {
	a.t.Helper()
	a.file(accountFile, true, "none in "+filepath.Join(a.seatDir(), codexName))
}

// loses has the seat lose its sign-in and the session find that out.
func (a *aTurn) loses() {
	a.t.Helper()
	a.signedOut()
	a.sent(`fail "unauthorized"`, fleet.OutcomeSubmitted)
	eventually(a.t, "it is known to have lost its sign-in", func() bool {
		s := a.held()
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.lost
	})
}

func TestSeat_ALostSignInMovesToTheSameAccount(t *testing.T) {
	for _, step := range []string{"", "stopped", "copied for the next seat", "move counted", "moved", "conversation taken", "keeper started", "old seat settled", "guard proved"} {
		t.Run("cut at "+step, func(t *testing.T) {
			a := turnRig(t)
			other := a.addSeat("two@example.test")
			a.sent("remember the lighthouse", fleet.OutcomeSubmitted)
			a.reads(fleet.StatusIdle)
			old, server := a.seat(), a.server()
			a.loses()
			time.Sleep(100 * time.Millisecond)
			if a.server() != server || a.seat() != old || a.started() != 1 {
				t.Fatal("it did not stay where it is while no seat of its account is free")
			}
			if step != "" {
				a.cutAt(step)
			}
			next := a.addSeat("one@example.test")
			if step != "" {
				a.isCut()
				a.up()
			}
			a.runs(server)
			a.guarded()
			if a.seat() != next || a.held().record().Seat != next {
				t.Errorf("it is on seat %s, want %s", a.seat(), next)
			}
			// Wherever it was cut: a restart must not give it a second move.
			if m := a.held().record().LostMove; m == nil || m.From != old {
				t.Errorf("the move is not counted: %+v", m)
			}
			eventually(t, "the old seat is gone", func() bool {
				doc := a.d.seats.view()
				return doc.seat(old) == nil && !thereIs(a.d.seats.seatDir(old))
			})
			doc := a.d.seats.view()
			if len(doc.Seats) != 2 || doc.seat(other).State != seatFree || doc.seat(next).State != seatHeld {
				t.Errorf("the seats are %+v", doc.Seats)
			}
			if got := a.history(); strings.Count(got, "remember the lighthouse") != 1 {
				t.Errorf("the history is\n%s", got)
			}
			servers := 0
			for _, p := range a.r.ours() {
				if strings.Contains(p, "--listen") && !strings.Contains(p, sandbox.LauncherArg) {
					servers++
				}
			}
			if servers != 1 {
				t.Errorf("%d servers run: %v", servers, a.r.ours())
			}
			mustClose(t, a.d, a.s)
			a.r.nothingLeft(a.d, "the close")
		})
	}
}

// Another server would end a sub-agent that works, so the session is not moved until it
// has ended.
func TestSeat_ALostSignInWaitsForASubAgent(t *testing.T) {
	a := turnRig(t)
	a.sent("spawn "+sleeper("sub"), fleet.OutcomeSubmitted)
	a.running("sub", 1)
	eventually(t, "the session's own turn is over", func() bool { return a.lastTurn() == "completed" })
	old, server := a.seat(), a.server()
	next := a.addSeat("one@example.test")
	a.loses()
	time.Sleep(200 * time.Millisecond)
	if a.server() != server || a.seat() != old {
		t.Fatal("it moved while a sub-agent worked")
	}
	a.interrupt()
	a.runs(server)
	if a.seat() != next {
		t.Errorf("it is on seat %s, want %s", a.seat(), next)
	}
}

// A question that fails says nothing of the sign-in.
func TestSeat_AnUnansweredQuestionMovesNothing(t *testing.T) {
	a := turnRig(t, func(c *Config, _ *fleet.SessionSpec) { c.limits.answer = 100 * time.Millisecond })
	next := a.addSeat("one@example.test")
	server := a.server()
	a.file(accountFile, true, "fails")
	a.sent(`fail "unauthorized"`, fleet.OutcomeSubmitted)
	a.reads(fleet.StatusIdle)
	time.Sleep(400 * time.Millisecond)
	if a.server() != server || a.started() != 1 {
		t.Fatal("it moved because a question was not answered")
	}
	a.signedOut() // it is asked again, and nobody has to send anything
	a.runs(server)
	if a.seat() != next {
		t.Errorf("it is on seat %s, want %s", a.seat(), next)
	}
}

// holds reports the files below the folders that hold the text.
func holds(t *testing.T, text string, dirs ...string) (out []string) {
	t.Helper()
	for _, dir := range dirs {
		_ = filepath.WalkDir(dir, func(path string, e os.DirEntry, err error) error {
			if err == nil && e.Type().IsRegular() {
				if raw, _ := os.ReadFile(path); strings.Contains(string(raw), text) {
					out = append(out, path)
				}
			}
			return nil
		})
	}
	return out
}

func TestSeat_TheRolloutIsALink(t *testing.T) {
	t.Run("to the sign-in of another seat", func(t *testing.T) {
		a := turnRig(t)
		a.addSeat("two@example.test")
		theirs := a.d.seats.seatDir(a.d.seats.spare(a.d.seats.view().Accounts[1].ID))
		must(t, os.WriteFile(filepath.Join(theirs, codexName, signInName), []byte("their sign-in"), 0o600))
		a.sent("one", fleet.OutcomeSubmitted)
		a.reads(fleet.StatusIdle)
		old, rollout := a.seat(), filepath.Join(a.seatDir(), a.held().record().Start.Rollout)
		a.sent(fmt.Sprintf("leave rm %s; ln -s %s %s; exec sleep 1007", rollout, filepath.Join(theirs, codexName, signInName), rollout), fleet.OutcomeSubmitted)
		eventually(t, "the link is there", func() bool { _, err := os.Readlink(rollout); return err == nil })
		a.reads(fleet.StatusIdle)
		a.signedOut()
		a.sent(`fail "unauthorized"`, fleet.OutcomeSubmitted)
		next := a.addSeat("one@example.test")
		a.waits(fleet.StatusDead, string(rolloutNotIts))
		if a.seat() != old || seatOf(a.d, next).State != seatFree {
			t.Errorf("it is on seat %s, and the new one is %+v", a.seat(), seatOf(a.d, next))
		}
		if got := holds(t, "their sign-in", a.d.sessionDir(a.held().key), a.d.seats.seatDir(next), a.seatDir()); got != nil {
			t.Errorf("the other seat's sign-in is in %v", got)
		}
		if a.started() != 1 {
			t.Errorf("a server was started %d times", a.started())
		}
	})
	for n := range 5 {
		t.Run(fmt.Sprint("again and again, by a leftover, ", n), func(t *testing.T) {
			a := turnRig(t)
			next := a.addSeat("one@example.test")
			a.sent("one", fleet.OutcomeSubmitted)
			a.reads(fleet.StatusIdle)
			victim := filepath.Join(t.TempDir(), "victim")
			must(t, os.WriteFile(victim, []byte("not the session's to read"), 0o600))
			server := a.server()
			left := a.leftLinking("swap", victim, a.held().record().Start.Rollout)
			a.keeperDies()
			eventually(t, "it is decided", func() bool {
				st := a.now()
				return st.Status == fleet.StatusDead || st.Status == fleet.StatusIdle && a.server() != server
			})
			if !left.runs() {
				t.Fatal("the leftover does not run, so the case is not made")
			}
			if got := holds(t, "not the session's to read", a.d.sessionDir(a.held().key), a.d.seats.seatDir(next)); got != nil {
				t.Errorf("the other file is in %v", got)
			}
		})
	}
}

func TestSeat_NothingRunsWhenTheFileIsTaken(t *testing.T) {
	a := turnRig(t)
	a.sent("leave echo $$ > pid; exec sleep 1008", fleet.OutcomeSubmitted)
	eventually(t, "the command runs", func() bool { return len(a.lines("pid")) == 1 })
	a.reads(fleet.StatusIdle)
	var pid int
	_, _ = fmt.Sscan(a.lines("pid")[0], &pid)
	command, _ := procOf(pid)
	rec, old, server := a.held().record(), a.seat(), a.server()
	theServer := proc{rec.Server.Pid, rec.Server.Started}
	a.signedOut()
	a.sent(`fail "unauthorized"`, fleet.OutcomeSubmitted)
	looked := 0
	a.d.mu.Lock()
	a.d.openRollout = func(seat, rel string) (*os.File, error) {
		looked++
		if theServer.runs() || command.runs() {
			t.Error("the old server or its command runs when the file is taken")
		}
		if got := a.r.onDisk().seat(old); got.Tree != treeClear || got.Holder == "" {
			t.Errorf("when the file is taken the old seat is %+v", got)
		}
		return openRollout(seat, rel)
	}
	a.d.mu.Unlock()
	a.addSeat("one@example.test")
	a.runs(server)
	if looked != 1 {
		t.Errorf("the file was taken %d times", looked)
	}
	if got := a.history(); strings.Count(got, `{"last":`) != 1 {
		t.Errorf("the last line of the old server is not in the history:\n%s", got)
	}
}

func TestSeat_TheOldSeatIsNotGranted(t *testing.T) {
	a := turnRig(t)
	next := a.addSeat("one@example.test")
	old, server := a.seatDir(), a.server()
	a.keeperDies() // so the old seat stays there
	a.runs(server)
	if a.seat() != next {
		t.Fatal("it did not move, so the case is not made")
	}
	if said := tool(t, a.cwd, "cat "+filepath.Join(old, codexName, signInName)+" && echo read; echo x > "+filepath.Join(old, "written")+" && echo written; cat \"$CODEX_HOME/config.toml\" > /dev/null && echo its own"); strings.Contains(said, "read\n") ||
		strings.Contains(said, "written\n") || !strings.Contains(said, "its own") {
		t.Errorf("a tool of the session said %q", said)
	}
	if raw, _ := json.Marshal(a.now().Sandbox); strings.Contains(string(raw), old) || !strings.Contains(string(raw), a.seatDir()) {
		t.Errorf("the sandbox is %s", raw)
	}
}

func TestSeat_TheOldSeatGoesWhenItIsClear(t *testing.T) { eachWay(t, theOldSeatGoesWhenItIsClear) }

func theOldSeatGoesWhenItIsClear(t *testing.T, way func(*Config, *fleet.SessionSpec)) {
	// That it goes at once when it is clear is in the test of the move.
	a := turnRig(t, way)
	old, server := a.seat(), a.server()
	a.loses()
	a.keeperDies()
	a.waits(fleet.StatusUnknown, noSeatLost)
	_, err := a.d.Send(t.Context(), fleet.Request{}, a.s.SessionRef, "hello", driver.SendOptions{Submit: true})
	if _, reason, _ := kindOf(err); reason != fleet.ReasonSignInRequired {
		t.Errorf("a send answered %v", err)
	}
	next := a.addSeat("one@example.test")
	a.runs(server)
	kept := func(when string) {
		t.Helper()
		if got := seatOf(a.d, old); got.State != seatSignInRequired || got.Tree != treeKept || got.Holder != "" || got.Left == "" || !thereIs(a.d.seats.seatDir(old)) {
			t.Errorf("%s the old seat is %+v", when, got)
		}
		if _, err := create(a.d, in(t.TempDir())); err == nil {
			t.Errorf("%s the old seat was handed out", when)
		}
	}
	if a.seat() != next {
		t.Errorf("it is on %s", a.seat())
	}
	kept("after the move")
	a.down()
	a.up()
	a.reads(fleet.StatusIdle)
	kept("after a restart")
	a.anotherBoot()
	eventually(t, "the old seat is gone", func() bool {
		doc := a.d.seats.view()
		return doc.seat(old) == nil && !thereIs(a.d.seats.seatDir(old))
	})
}

// A keeper that was started before a move can come late and run on the seat that was left.
// So what is not shown clear of the session is not shown clear of that seat either.
func TestSeat_TheOldSeatIsKeptWithTheNewOne(t *testing.T) { eachWay(t, theOldSeatIsKeptWithTheNewOne) }

func theOldSeatIsKeptWithTheNewOne(t *testing.T, way func(*Config, *fleet.SessionSpec)) {
	a := turnRig(t, way)
	old := a.seat()
	a.loses()
	a.cutAt("keeper started")
	next := a.addSeat("one@example.test")
	a.isCut()
	if got := seatOf(a.d, old); a.seat() != next || got.Tree != treeClear || got.Left == "" {
		t.Fatalf("it is on %s and the old seat is %+v, so the case is not made", a.seat(), got)
	}
	a.keeperDies()
	a.up()
	// Nor is it known of two seats now, so it gets no other one.
	want := noSeatAgain
	if a.d.labels {
		want = noSeatYet
	}
	a.waits(fleet.StatusUnknown, want)
	if got := seatOf(a.d, old); got.Tree != treeKept || got.Left == "" || !thereIs(a.d.seats.seatDir(old)) {
		t.Errorf("the old seat is %+v", got)
	}
}

// A session that is closed takes the seats it has left with it.
func TestClose_SettlesASeatThatWasLeft(t *testing.T) {
	a := turnRig(t)
	old := a.seat()
	a.addSeat("one@example.test")
	a.cutAt("moved")
	a.signedOut()
	a.sent(`fail "unauthorized"`, fleet.OutcomeSubmitted)
	a.isCut()
	a.up()
	mustClose(t, a.d, a.s)
	eventually(t, "the old seat is gone", func() bool { doc := a.d.seats.view(); return doc.seat(old) == nil })
	a.r.nothingLeft(a.d, "the close")
}

func TestSwitch_GoesWithTheNextTurn(t *testing.T) {
	a := turnRig(t, func(_ *Config, spec *fleet.SessionSpec) { spec.Model = "gpt-6-luna" })
	eventually(t, "the models are known", func() bool { return a.d.Capabilities().Switch != nil })
	if got := a.d.Capabilities().Switch; !slices.Equal(got.Model.Values, a.d.Models().IDs) || !slices.Contains(got.Effort.Values, "high") {
		t.Errorf("it declares %+v", got)
	}
	to := func(what func() (fleet.DeliveryReceipt, error), want fleet.Outcome) {
		t.Helper()
		if got, err := what(); err != nil || got.Outcome != want {
			t.Errorf("it answered %+v, %v; want %s", got, err, want)
		}
	}
	model := func(m string) func() (fleet.DeliveryReceipt, error) {
		return func() (fleet.DeliveryReceipt, error) {
			return a.d.SwitchModel(t.Context(), fleet.Request{}, a.s.SessionRef, m)
		}
	}
	effort := func(e string) func() (fleet.DeliveryReceipt, error) {
		return func() (fleet.DeliveryReceipt, error) {
			return a.d.SwitchEffort(t.Context(), fleet.Request{}, a.s.SessionRef, e)
		}
	}
	a.sent("hold", fleet.OutcomeSubmitted)
	a.reads(fleet.StatusWorking)
	before := len(a.lines(linesFile))
	to(model("no-such-model"), fleet.OutcomeRefused)
	to(model("gpt-6-inner"), fleet.OutcomeRefused) // hidden
	to(effort("max"), fleet.OutcomeRefused)        // not this model's
	to(model("gpt-6-sol"), fleet.OutcomeQueued)
	to(effort("high"), fleet.OutcomeRefused)
	to(effort("max"), fleet.OutcomeQueued)
	if got := a.lines(linesFile); len(got) != before {
		t.Errorf("the running turn was told %s", got[len(got)-1])
	}
	pin := func() *fleet.PinResult { return a.d.describe(a.held()).Pins.Model }
	if got := pin(); got == nil || got.Honoured != nil {
		t.Errorf("before the next turn the model reads %+v", got)
	}
	a.finish()
	a.reads(fleet.StatusIdle)
	if got := pin(); got == nil || got.Honoured != nil {
		t.Errorf("after the turn it was switched in the model reads %+v", got)
	}
	turn := func(text string) {
		t.Helper()
		a.sent(text, fleet.OutcomeSubmitted)
		a.reads(fleet.StatusIdle)
		for _, l := range a.lines(linesFile) {
			if strings.HasPrefix(l, "turn/start") && strings.Contains(l, text) && (!strings.Contains(l, `"model":"gpt-6-sol"`) || !strings.Contains(l, `"effort":"max"`)) {
				t.Errorf("the turn was started with %s", l)
			}
		}
		if got := pin(); got == nil || got.Honoured == nil || !*got.Honoured {
			t.Errorf("after %q the model reads %+v", text, got)
		}
	}
	turn("the next turn")
	server := a.server()
	a.down()
	a.killServer()
	a.up()
	a.runs(server)
	turn("one after a resume")
}
