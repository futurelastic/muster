//go:build linux || darwin

package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/keeper"
	"github.com/futurelastic/muster/internal/service"
	"github.com/futurelastic/muster/internal/sessioncred"
	"github.com/futurelastic/muster/internal/state"
)

// Turns, with the real keeper and the real sandbox. What a message says is what the
// stand-in's model does (standin_session_test.go), and what reached the model is read
// from its own list and not from the driver.

// aTurn is a session to send to.
type aTurn struct {
	t   *testing.T
	r   *rig
	cfg Config
	d   *Driver
	s   fleet.Session
	cwd string
	cut *atomic.Bool // cutAt
}

func turnRig(t *testing.T, change ...func(*Config, *fleet.SessionSpec)) *aTurn {
	t.Helper()
	r, cfg := sessionRig(t)
	cwd := t.TempDir()
	spec := in(cwd)
	for _, f := range change {
		f(&cfg, &spec)
	}
	a := &aTurn{t: t, r: r, cfg: cfg, cwd: cwd, d: open(t, cfg)}
	addAccount(t, r, a.d, "one@example.test")
	a.s = mustCreate(t, a.d, spec)
	return a
}

func (a *aTurn) send(text string) fleet.DeliveryReceipt {
	a.t.Helper()
	got, err := a.d.Send(a.t.Context(), fleet.Request{}, a.s.SessionRef, text, driver.SendOptions{Submit: true})
	must(a.t, err)
	return got
}

func (a *aTurn) sent(text string, want fleet.Outcome) fleet.DeliveryReceipt {
	a.t.Helper()
	got := a.send(text)
	if got.Outcome != want {
		a.t.Fatalf("%q was answered %s (%s), want %s", text, got.Outcome, got.Reason, want)
	}
	return got
}

// file puts one of the files the stand-in looks for in the working folder, or takes it away.
func (a *aTurn) file(name string, there bool, text ...string) {
	a.t.Helper()
	path := filepath.Join(a.cwd, name)
	if there {
		must(a.t, os.WriteFile(path+".new", []byte(strings.Join(text, "")), 0o600))
		must(a.t, os.Rename(path+".new", path)) // nobody reads half of it
	} else {
		must(a.t, os.Remove(path))
	}
}

func (a *aTurn) lines(name string) []string {
	raw, _ := os.ReadFile(filepath.Join(a.cwd, name))
	if len(raw) == 0 {
		return nil
	}
	return strings.Split(strings.TrimSpace(string(raw)), "\n")
}

// asked is how often the model read the text, and in which turns.
func (a *aTurn) asked(text string) (turns []string) {
	for _, l := range a.lines(modelFile) {
		if turn, got, _ := strings.Cut(l, " "); got == text {
			turns = append(turns, turn)
		}
	}
	return turns
}

// calls are the requests for the thread that hold the text, by method.
func (a *aTurn) calls(text string) (methods []string) {
	for _, l := range a.lines(linesFile) {
		if method, params, _ := strings.Cut(l, " "); strings.Contains(params, text) {
			methods = append(methods, method)
		}
	}
	return methods
}

func (a *aTurn) now() fleet.SessionState {
	a.t.Helper()
	st, err := a.d.State(a.t.Context(), fleet.Request{}, a.s.SessionRef)
	must(a.t, err)
	return st
}

func (a *aTurn) reads(status fleet.Status) {
	a.t.Helper()
	eventually(a.t, "the session is "+string(status), func() bool { return a.now().Status == status })
}

func (a *aTurn) finish() {
	a.t.Helper()
	a.file(finishFile, true)
	eventually(a.t, "the turn is told to end", func() bool { return !thereIs(filepath.Join(a.cwd, finishFile)) })
}

func (a *aTurn) interrupt() fleet.Ack {
	a.t.Helper()
	ack, err := a.d.Interrupt(a.t.Context(), fleet.Request{}, a.s.SessionRef)
	must(a.t, err)
	if !ack.Accepted {
		a.t.Errorf("the interrupt answered %+v", ack)
	}
	return ack
}

func (a *aTurn) down() { a.t.Helper(); must(a.t, a.d.Shutdown()) }

func (a *aTurn) up() { a.t.Helper(); a.d = open(a.t, a.cfg) }

// journal is what the session's keeper has written down.
func (a *aTurn) journal() string {
	a.t.Helper()
	kept, err := keeper.OpenJournal(filepath.Join(a.d.sessionDir(a.d.find(a.s.ID).key), keeperName))
	must(a.t, err)
	var b strings.Builder
	for _, r := range kept.Records {
		fmt.Fprintf(&b, "%s %s\n", r.Kind, r.Body)
	}
	return b.String()
}

// replies are the answers to requests of the server that were written to it. The journal
// as a whole does not stand still: the service asks for the plan's figures by itself.
func (a *aTurn) replies() (out []string) {
	a.t.Helper()
	for _, l := range strings.Split(a.journal(), "\n") {
		kind, body, _ := strings.Cut(l, " ")
		var m struct{ Method string }
		if kind == "in" && json.Unmarshal([]byte(body), &m) == nil && m.Method == "" {
			out = append(out, body)
		}
	}
	return out
}

// trim drops all that the journal holds, while the service is down, and says through which
// record.
func (a *aTurn) trim() (through uint64) {
	a.t.Helper()
	cl, err := keeper.Attach(filepath.Join(a.d.sessionDir(a.d.find(a.s.ID).key), keeperName), 0)
	must(a.t, err)
	through = cl.Hello.Last
	must(a.t, cl.Trim(through))
	for {
		if f, _, err := cl.Next(); err != nil || f.K == "trimmed" {
			must(a.t, err)
			break
		}
	}
	must(a.t, cl.Close())
	return through
}

// trimThrough drops every frame up to and including through while the service is down.
func (a *aTurn) trimThrough(through uint64) {
	a.t.Helper()
	cl, err := keeper.Attach(filepath.Join(a.d.sessionDir(a.d.find(a.s.ID).key), keeperName), 0)
	must(a.t, err)
	must(a.t, cl.Trim(through))
	for {
		f, _, err := cl.Next()
		must(a.t, err)
		if f.K == "trimmed" {
			break
		}
	}
	must(a.t, cl.Close())
}

// states collects the session.state events of a session from now on.
func (a *aTurn) states() func() []fleet.SessionState {
	a.t.Helper()
	stream, err := a.d.Subscribe(a.t.Context(), fleet.Request{}, driver.SubscribeFilter{})
	must(a.t, err)
	a.t.Cleanup(func() { _ = stream.Close() })
	var mu sync.Mutex
	var got []fleet.SessionState
	go func() {
		for {
			e, err := stream.Next(context.Background())
			if err != nil {
				return
			}
			if p, ok := e.Payload.(fleet.SessionStatePayload); ok && e.Kind == fleet.EventSessionState {
				mu.Lock()
				got = append(got, p.State)
				mu.Unlock()
			}
		}
	}()
	return func() []fleet.SessionState {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(got)
	}
}

func statuses(all []fleet.SessionState) (out []fleet.Status) {
	for _, s := range all {
		out = append(out, s.Status)
	}
	return out
}

// ---- delivery -------------------------------------------------------------------

func TestSend_IdleIsConfirmedByItsId(t *testing.T) {
	a := turnRig(t)
	events := a.states()
	got, err := a.d.Send(t.Context(), fleet.Request{}, a.s.SessionRef, "good morning",
		driver.SendOptions{Submit: true, Person: "Ada", DeliveryID: "d1"})
	must(t, err)
	if got.Outcome != fleet.OutcomeSubmitted {
		t.Fatalf("the send answered %+v", got)
	}
	if turns := a.asked(`[person: Ada]\ngood morning`); len(turns) != 1 {
		t.Errorf("the model read %v", a.lines(modelFile))
	}
	a.reads(fleet.StatusIdle)
	eventually(t, "both events", func() bool { return len(events()) >= 2 })
	if got := statuses(events()); !slices.Equal(got, []fleet.Status{fleet.StatusWorking, fleet.StatusIdle}) {
		t.Errorf("the events say %v", got)
	}
	if st := a.now(); st.LastTurn != nil || st.Since == nil {
		t.Errorf("after a turn that completed the state is %+v", st)
	}

	for name, opts := range map[string]driver.SendOptions{
		"a module":  {Submit: true, Route: "lane"},
		"a strand":  {Submit: true, ResumeIfStranded: true},
		"a replace": {Submit: true, ReplaceIfStranded: true},
	} {
		if got, err := a.d.Send(t.Context(), fleet.Request{}, a.s.SessionRef, "no", opts); err != nil || got.Outcome != fleet.OutcomeRefused || got.ClearsByItself {
			t.Errorf("%s answered %+v %v", name, got, err)
		}
	}
	if _, err := a.d.Send(t.Context(), fleet.Request{}, a.s.SessionRef, "no", driver.SendOptions{}); !errors.Is(err, driver.ErrUnsupported) {
		t.Errorf("a send that does not submit answered %v", err)
	}
	if _, err := a.d.Send(t.Context(), fleet.Request{}, a.s.SessionRef, "\n GUARD-PROBE 1", driver.SendOptions{Submit: true}); err == nil {
		t.Error("a message the guard would answer was sent")
	}
	if n := len(a.lines(modelFile)); n != 1 {
		t.Errorf("the model read %d messages", n)
	}
}

func TestSend_ARunningTurnIsSteered(t *testing.T) {
	a := turnRig(t)
	a.sent("hold on", fleet.OutcomeSubmitted)
	if st := a.now(); st.Status != fleet.StatusWorking {
		t.Fatalf("while a turn runs the session is %s", st.Status)
	}
	a.sent("and this", fleet.OutcomeSubmitted)
	first, second := a.asked("hold on"), a.asked("and this")
	if len(first) != 1 || !slices.Equal(first, second) {
		t.Errorf("the turns are %v and %v, want one and the same", first, second)
	}
	if got := a.calls("and this"); !slices.Equal(got, []string{"turn/steer"}) {
		t.Errorf("the second message was written as %v", got)
	}
	a.finish()
	a.reads(fleet.StatusIdle)
}

// The server answers a steer with success before the session has read it, and the
// session may never do so (measured).
func TestSend_AnAnswerIsNotADelivery(t *testing.T) {
	a := turnRig(t)
	a.sent("hold on", fleet.OutcomeSubmitted)
	a.file(deafFile, true)
	a.sent("later", fleet.OutcomeQueued)
	if got := a.asked("later"); got != nil {
		t.Fatalf("the model read it in %v", got)
	}
	a.file(deafFile, false)
	eventually(t, "it is read", func() bool { return len(a.asked("later")) == 1 })
	a.finish()
	a.reads(fleet.StatusIdle)
	if got := a.calls("later"); len(got) != 1 {
		t.Errorf("it was written as %v", got)
	}
}

func TestSend_ATurnThatTakesNoMessage(t *testing.T) {
	a := turnRig(t)
	a.sent("hold on", fleet.OutcomeSubmitted)
	a.file(busyFile, true)
	if got := a.sent("wait", fleet.OutcomeRefused); !got.ClearsByItself {
		t.Errorf("a turn that compacts answered %+v, which the service cannot hold", got)
	}
	a.file(busyFile, false)
	a.finish()
	a.reads(fleet.StatusIdle)
	if got := a.asked("wait"); got != nil {
		t.Errorf("a refused message was read in %v", got)
	}
}

func TestSend_ACallerThatLeaves(t *testing.T) {
	a := turnRig(t)
	a.sent("hold on", fleet.OutcomeSubmitted)
	a.file(deafFile, true)
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	got, err := a.d.Send(ctx, fleet.Request{}, a.s.SessionRef, "still goes", driver.SendOptions{Submit: true})
	if err != nil || got.Outcome != fleet.OutcomeUnknown {
		t.Errorf("a caller that left was answered %+v %v", got, err)
	}
	a.interrupt() // it was not read, so it is written again although nobody waits
	eventually(t, "it is read", func() bool { return len(a.asked("still goes")) == 1 })
}

// A steer that was answered with success, and whose turn ended before it was read, is
// written once more and no oftener.
func TestSend_ALostSteerIsDeliveredOnce(t *testing.T) {
	lose := func(a *aTurn, text string) {
		a.sent("hold on", fleet.OutcomeSubmitted)
		a.file(deafFile, true)
		a.sent(text, fleet.OutcomeQueued)
	}
	once := func(a *aTurn, text string, written int) {
		a.t.Helper()
		eventually(a.t, text+" is read", func() bool { return len(a.asked(text)) > 0 })
		a.reads(fleet.StatusIdle)
		if read, wrote := a.asked(text), a.calls(text); len(read) != 1 || len(wrote) != written {
			a.t.Errorf("%q was read in %v and written as %v", text, read, wrote)
		}
	}
	t.Run("after an interrupt", func(t *testing.T) {
		a := turnRig(t)
		lose(a, "lost one")
		a.interrupt()
		once(a, "lost one", 2)
	})
	t.Run("the answer comes after the turn's end", func(t *testing.T) {
		a := turnRig(t)
		a.sent("hold on", fleet.OutcomeSubmitted)
		a.file(deafFile, true)
		a.file(lateFile, true)
		done := make(chan fleet.DeliveryReceipt, 1)
		go func() { done <- a.send("lost one") }()
		eventually(t, "it is written", func() bool { return len(a.calls("lost one")) == 1 })
		a.finish()
		if got := <-done; got.Outcome != fleet.OutcomeSubmitted {
			t.Errorf("the send answered %+v", got)
		}
		once(a, "lost one", 2)
	})
	t.Run("no answer at all", func(t *testing.T) {
		a := turnRig(t)
		a.sent("hold on", fleet.OutcomeSubmitted)
		a.file(deafFile, true)
		a.file(lateFile, true)
		a.sent("lost one", fleet.OutcomeUnknown)
		if got := a.calls("lost one"); len(got) != 1 {
			t.Errorf("it was written as %v", got)
		}
	})
	t.Run("the service restarts before the second write", func(t *testing.T) {
		a := turnRig(t)
		lose(a, "lost one")
		a.down()
		a.finish()
		a.up()
		once(a, "lost one", 2)
	})
	t.Run("two, and the second is lost again", func(t *testing.T) {
		a := turnRig(t)
		lose(a, "hold again")
		a.sent("lost two", fleet.OutcomeQueued)
		a.interrupt()
		eventually(t, "both are written again", func() bool { return len(a.calls("lost two")) == 2 })
		if first, second := a.calls("hold again"), a.calls("lost two"); !slices.Equal(first, []string{"turn/steer", "turn/start"}) ||
			!slices.Equal(second, []string{"turn/steer", "turn/steer"}) {
			t.Errorf("they were written as %v and %v", first, second)
		}
		eventually(t, "the first is read", func() bool { return len(a.asked("hold again")) == 1 })
		a.down()
		a.finish()
		a.up()
		a.reads(fleet.StatusIdle)
		eventually(t, "it is given up", func() bool { return strings.Contains(a.r.logged(), "not sent again") })
		if got := a.calls("lost two"); len(got) != 2 {
			t.Errorf("a message was written %d times: %v", len(got), got)
		}
		if strings.Contains(a.r.logged(), "lost two") {
			t.Error("the log has the text of a message")
		}
	})
}

// What a gap in the journal hides is not known, so nothing is sent again.
func TestSend_AfterAGapNothingIsSentAgain(t *testing.T) {
	for name, ended := range map[string]bool{"the turn has ended": true, "the turn goes on": false} {
		t.Run(name, func(t *testing.T) {
			a := turnRig(t)
			a.sent("hold on", fleet.OutcomeSubmitted)
			a.file(deafFile, true)
			a.sent("lost one", fleet.OutcomeQueued)
			a.down()
			if ended {
				a.finish()
				eventually(t, "the end is written down", func() bool {
					return strings.Count(a.journal(), `"turn/completed"`) == 2 // the probe's is the first
				})
			}
			a.trim()
			a.up()
			if ended {
				a.reads(fleet.StatusIdle)
			} else {
				a.reads(fleet.StatusWorking)
				a.interrupt()
				a.reads(fleet.StatusIdle)
			}
			a.sent("good morning", fleet.OutcomeSubmitted)
			if got := a.calls("lost one"); len(got) != 1 || a.asked("lost one") != nil {
				t.Errorf("it was written as %v and read in %v", got, a.asked("lost one"))
			}
		})
	}
}

// aBlockingGuard also blocks a message that opens with FORBIDDEN.
var aBlockingGuard = strings.Replace(theGuard, `case "$in" in`, `case "$in" in
*'"prompt":"FORBIDDEN'*) printf '{"decision":"block","reason":"no"}' ;;`, 1)

func TestSend_AMessageTheGuardBlocks(t *testing.T) {
	r, cfg := sessionRig(t)
	cfg.Guard = r.guard(aBlockingGuard)
	a := &aTurn{t: t, r: r, cfg: cfg, cwd: t.TempDir(), d: open(t, cfg)}
	addAccount(t, r, a.d, "one@example.test")
	a.s = mustCreate(t, a.d, in(a.cwd))
	a.sent("FORBIDDEN words", fleet.OutcomeRefused)
	a.sent("other words", fleet.OutcomeSubmitted)
	a.reads(fleet.StatusIdle)
	if got := a.calls("FORBIDDEN"); len(got) != 1 || a.asked("FORBIDDEN words") != nil {
		t.Errorf("it was written as %v", got)
	}
}

// The server may still answer what an earlier connection asked. That is not the answer to
// anything the new one did.
func TestSend_AnOldAnswerIsNotTaken(t *testing.T) {
	a := turnRig(t)
	a.sent("hold on", fleet.OutcomeSubmitted)
	a.file(lateFile, true)
	a.file(deafFile, true)
	a.sent("old", fleet.OutcomeUnknown)
	a.down()
	a.file(lateFile, false)
	a.up()
	a.reads(fleet.StatusWorking)
	// The old one was the first connection's seventh request.
	for i := range 6 {
		a.sent(fmt.Sprint("filler ", i), fleet.OutcomeQueued)
	}
	a.file(lateFile, true)
	done := make(chan fleet.DeliveryReceipt, 1)
	go func() { done <- a.send("new") }()
	eventually(t, "it is written", func() bool { return len(a.calls(`"new"`)) == 1 })
	ids := map[string]string{}
	for _, l := range strings.Split(a.journal(), "\n") {
		if kind, body, _ := strings.Cut(l, " "); kind == "in" {
			var m struct {
				ID     json.RawMessage
				Method string
			}
			_ = json.Unmarshal([]byte(body), &m)
			if m.Method == "" {
				continue
			}
			if other, twice := ids[string(m.ID)]; twice {
				t.Errorf("the requests %s and %s have the one id %s", other, m.Method, m.ID)
			}
			ids[string(m.ID)] = m.Method
		}
	}
	a.finish()
	<-done
}

func TestSend_AfterALostSignIn(t *testing.T) {
	a := turnRig(t)
	a.sent(`fail "unauthorized"`, fleet.OutcomeSubmitted)
	a.reads(fleet.StatusIdle)
	refused := func(when string) {
		t.Helper()
		before := len(a.lines(linesFile))
		_, err := a.d.Send(t.Context(), fleet.Request{}, a.s.SessionRef, "hello", driver.SendOptions{Submit: true})
		if kind, reason, again := kindOf(err); kind != fleet.ErrorConflict || reason != fleet.ReasonSignInRequired || again {
			t.Errorf("%s: %v", when, err)
		}
		if got := a.lines(linesFile); len(got) != before {
			t.Errorf("%s this was written: %s", when, got[len(got)-1])
		}
	}
	if st := a.now(); st.LastTurn == nil || st.LastTurn.Outcome != "failed" || !strings.Contains(st.LastTurn.Reason, "sign-in") || strings.Contains(st.LastTurn.Reason, "http") {
		t.Errorf("the last turn reads %+v", st.LastTurn)
	}
	a.file(accountFile, true, "none")
	refused("signed out")
	a.down()
	a.up()
	a.reads(fleet.StatusIdle)
	refused("after a restart")

	a.file(accountFile, true, "fails") // not known is not "no"
	a.sent(`fail "unauthorized"`, fleet.OutcomeSubmitted)
	a.reads(fleet.StatusIdle)
	a.file(accountFile, false)
	a.sent("signed in", fleet.OutcomeSubmitted)
	a.reads(fleet.StatusIdle)
	if st := a.now(); st.LastTurn != nil {
		t.Errorf("after a turn that completed the last one reads %+v", st.LastTurn)
	}
}

// ---- interrupt ------------------------------------------------------------------

func TestInterrupt_EndsItsCommandAndNoOther(t *testing.T) {
	a := turnRig(t)
	pid := func(name string) int {
		n := 0
		eventually(t, name+" runs", func() bool {
			raw, _ := os.ReadFile(filepath.Join(a.cwd, name))
			n, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
			return n != 0
		})
		return n
	}
	runs := func(pid int) bool { return syscall.Kill(pid, 0) == nil }

	if ack := a.interrupt(); ack.Note == "" || len(a.calls("")) != 0 && slices.Contains(a.calls(""), "turn/interrupt") {
		t.Errorf("with no turn the interrupt answered %+v", ack)
	}
	a.sent("leave echo $$ > first; exec sleep 1000", fleet.OutcomeSubmitted)
	a.reads(fleet.StatusIdle)
	a.sent("run echo $$ > second; exec sleep 1000", fleet.OutcomeSubmitted)
	first, second := pid("first"), pid("second")
	if ack := a.interrupt(); ack.Note != "" {
		t.Errorf("the interrupt says %q", ack.Note)
	}
	if runs(second) {
		t.Error("the turn was stopped and its command runs on")
	}
	if !runs(first) {
		t.Error("a command that an earlier turn left running was ended too")
	}
	if st := a.now(); st.Status != fleet.StatusIdle || st.LastTurn == nil || st.LastTurn.Outcome != "interrupted" {
		t.Errorf("after the interrupt the session is %+v", st)
	}
	a.sent("good morning", fleet.OutcomeSubmitted)
}

// ---- interrupt, and sub-agents --------------------------------------------------

// sleeper is a command that writes its process id to the file and stays. What the
// stand-in adds after it is a comment.
func sleeper(file string) string { return "echo $$ >> " + file + "; exec sleep 1000 #" }

// running waits for so many process ids in the file.
func (a *aTurn) running(file string, n int) (pids []int) {
	a.t.Helper()
	eventually(a.t, file+" runs", func() bool {
		raw, _ := os.ReadFile(filepath.Join(a.cwd, file))
		pids = nil
		for _, line := range strings.Fields(string(raw)) {
			if pid, err := strconv.Atoi(line); err == nil {
				pids = append(pids, pid)
			}
		}
		return len(pids) == n
	})
	return pids
}

// gone checks that none of them runs.
func (a *aTurn) gone(pids []int) {
	a.t.Helper()
	eventually(a.t, "the commands are gone", func() bool {
		return !slices.ContainsFunc(pids, func(pid int) bool { return syscall.Kill(pid, 0) == nil })
	})
}

// stopsIt interrupts and finds the session at rest, and usable.
func (a *aTurn) stopsIt() {
	a.t.Helper()
	if ack := a.interrupt(); ack.Note != "" {
		a.t.Errorf("the interrupt says %q", ack.Note)
	}
	a.reads(fleet.StatusIdle)
	a.sent("good morning", fleet.OutcomeSubmitted)
}

// An interrupt stops the turns of the sub-agents and ends their commands, whether the
// session's own turn runs or is over. A command that an earlier turn of the session's own
// thread left running goes on.
func TestInterrupt_StopsASubAgent(t *testing.T) {
	for name, message := range map[string]string{"beside the session's own turn": "spawnheld ", "after it": "spawn "} {
		t.Run(name, func(t *testing.T) {
			a := turnRig(t)
			a.sent("leave "+sleeper("first"), fleet.OutcomeSubmitted)
			a.reads(fleet.StatusIdle)
			first := a.running("first", 1)
			a.sent(message+sleeper("sub"), fleet.OutcomeSubmitted)
			sub := a.running("sub", 1)
			if name == "after it" {
				eventually(t, "only the sub-agent works", func() bool {
					st := a.now()
					return st.Status == fleet.StatusWorking && strings.Contains(st.Evidence, "sub-agent")
				})
			}
			a.stopsIt()
			a.gone(sub)
			if syscall.Kill(first[0], 0) != nil {
				t.Error("a command that an earlier turn of the session left running was ended too")
			}
		})
	}
}

func TestInterrupt_ASubAgentOfASubAgent(t *testing.T) {
	a := turnRig(t)
	a.sent("spawnnested "+sleeper("both"), fleet.OutcomeSubmitted)
	pids := a.running("both", 2)
	a.stopsIt()
	a.gone(pids)
}

// One that starts while the others are asked to stop is stopped too.
func TestInterrupt_ASubAgentThatStartsMeanwhile(t *testing.T) {
	a := turnRig(t)
	a.sent("spawn "+sleeper("sub"), fleet.OutcomeSubmitted)
	sub := a.running("sub", 1)
	a.file(meanwhileFile, true, sleeper("late"))
	a.stopsIt()
	a.gone(append(sub, a.running("late", 1)...))
}

// A sub-agent that is not confirmed stopped makes the interrupt fail: it does not read as
// done. What could be stopped is stopped, and asking again finishes it.
func TestInterrupt_ASubAgentThatCannotBeStopped(t *testing.T) {
	a := turnRig(t)
	a.sent("spawnheld "+sleeper("sub"), fleet.OutcomeSubmitted)
	sub := a.running("sub", 1)
	a.file(stubbornFile, true)
	_, err := a.d.Interrupt(a.t.Context(), fleet.Request{}, a.s.SessionRef)
	var failed *fleet.Error
	if !errors.As(err, &failed) || failed.Kind != fleet.ErrorUnreachable || !failed.Retryable ||
		!strings.Contains(failed.Message, "the session's own turn was stopped") || !strings.Contains(failed.Message, "1 sub-agent") {
		t.Fatalf("the interrupt answered %v", err)
	}
	if st := a.now(); st.Status != fleet.StatusWorking {
		t.Errorf("the session is %+v", st)
	}
	if got := a.lastTurn(); got != "interrupted" {
		t.Errorf("the session's own turn ended %s", got)
	}
	a.file(stubbornFile, false)
	a.stopsIt()
	a.gone(sub)
}

// While only a sub-agent works, a message starts a turn of the session's own.
func TestSend_WhileOnlyASubAgentWorks(t *testing.T) {
	a := turnRig(t)
	a.sent("spawn "+sleeper("sub"), fleet.OutcomeSubmitted)
	a.running("sub", 1)
	eventually(t, "the session's own turn is over", func() bool { return a.lastTurn() == "completed" })
	a.sent("good morning", fleet.OutcomeSubmitted)
	if got := a.calls("good morning"); !slices.Equal(got, []string{"turn/start"}) {
		t.Errorf("it was written as %v", got)
	}
	a.interrupt()
}

// After a gap the server says that a sub-agent works, and an interrupt ends its command
// although the record that named it is gone.
func TestRestart_ASubAgentWorksAfterAGap(t *testing.T) {
	a := turnRig(t)
	a.sent("spawn "+sleeper("sub"), fleet.OutcomeSubmitted)
	sub := a.running("sub", 1)
	eventually(t, "the session's own turn is over", func() bool { return a.lastTurn() == "completed" })
	a.down()
	a.trim()
	a.up()
	eventually(t, "it says that a sub-agent works", func() bool {
		st := a.now()
		if st.Status == fleet.StatusIdle {
			t.Fatalf("it reads idle: %+v", st)
		}
		return st.Status == fleet.StatusWorking && strings.Contains(st.Evidence, "sub-agent")
	})
	a.stopsIt()
	a.gone(sub)
}

// ---- a restart of the service ---------------------------------------------------

func TestRestart_ARunningTurnFinishes(t *testing.T) {
	for name, while := range map[string]bool{"while the service is down": true, "after it is back": false} {
		t.Run(name, func(t *testing.T) {
			a := turnRig(t)
			a.sent("hold on", fleet.OutcomeSubmitted)
			server := a.d.find(a.s.ID).record().Server.Pid
			a.down()
			if while {
				a.finish()
				eventually(t, "the end is written down", func() bool { return strings.Count(a.journal(), `"turn/completed"`) == 2 })
				a.up()
				a.reads(fleet.StatusIdle)
			} else {
				a.up()
				a.reads(fleet.StatusWorking)
				eventually(t, "it is announced", func() bool {
					s := a.d.find(a.s.ID)
					s.mu.Lock()
					defer s.mu.Unlock()
					return s.told
				})
				events := a.states()
				a.finish()
				a.reads(fleet.StatusIdle)
				a.sent("good morning", fleet.OutcomeSubmitted)
				a.reads(fleet.StatusIdle)
				eventually(t, "the events", func() bool { return len(events()) >= 3 })
				if got := statuses(events()); !slices.Equal(got, []fleet.Status{fleet.StatusIdle, fleet.StatusWorking, fleet.StatusIdle}) {
					t.Errorf("the events say %v", got)
				}
			}
			if st := a.now(); st.LastTurn != nil {
				t.Errorf("the turn completed and reads %+v", st.LastTurn)
			}
			s := a.d.find(a.s.ID)
			s.mu.Lock()
			last := s.view.Last
			s.mu.Unlock()
			if last == nil || last.Outcome != "completed" {
				t.Errorf("the view has %+v", last)
			}
			if got := a.d.find(a.s.ID).record().Server.Pid; got != server || !(syscall.Kill(server, 0) == nil) || len(a.r.startsIn(a.cwd)) != 1 {
				t.Error("it is not the same server")
			}
			if n := len(a.asked("hold on")); n != 1 {
				t.Errorf("the message was read %d times", n)
			}
		})
	}
}

func TestRestart_TheNextTurnNamesTheModel(t *testing.T) {
	a := turnRig(t, func(_ *Config, s *fleet.SessionSpec) { s.Model, s.Effort = "gpt-6-sol", "max" })
	named := func() bool {
		var p struct{ Model, Effort string }
		all := a.lines(linesFile)
		_, params, _ := strings.Cut(all[len(all)-1], " ")
		must(t, json.Unmarshal([]byte(params), &p))
		return p.Model == "gpt-6-sol" && p.Effort == "max"
	}
	if p := sessions(t, a.d)[0].Pins; p == nil || p.Model == nil || p.Model.Honoured != nil {
		t.Errorf("before the first turn the pins are %+v", p)
	}
	a.sent("one", fleet.OutcomeSubmitted)
	if !named() {
		t.Error("the first turn does not name them")
	}
	if p := sessions(t, a.d)[0].Pins; p == nil || p.Model == nil || p.Model.Honoured == nil || !*p.Model.Honoured || !*p.Effort.Honoured {
		t.Errorf("after it the pins are %+v", p)
	}
	a.down()
	a.up()
	a.reads(fleet.StatusIdle)
	a.sent("two", fleet.OutcomeSubmitted)
	if !named() {
		t.Error("the turn after a restart does not name them")
	}
	if got := a.d.Models(); got.Source != fleet.ModelsFromRuntime || !got.Stored || !slices.Equal(got.IDs, []string{"gpt-6-luna", "gpt-6-sol"}) ||
		got.Default == nil || *got.Default != "gpt-6-luna" || !slices.Equal(got.Efforts["gpt-6-luna"], []string{"low", "high"}) {
		t.Errorf("the models are %+v", got)
	}
	// muster #997: the names and the maker survive the restart, and a model the
	// server named nothing for has no name.
	got := a.d.Models()
	if !maps.Equal(got.Labels, map[string]string{"gpt-6-luna": "GPT-6 Luna"}) ||
		!maps.Equal(got.Makers, map[string]string{"gpt-6-luna": "openai", "gpt-6-sol": "openai"}) {
		t.Errorf("labels = %v, makers = %v", got.Labels, got.Makers)
	}
}

// muster #997: a list kept before names were still loads.
func TestLoadModels_AListKeptWithoutNamesStillLoads(t *testing.T) {
	_, cfg := sessionRig(t)
	d := open(t, cfg)
	must(t, d.seats.store.Save(modelsName, fleet.RuntimeModels{Source: fleet.ModelsFromRuntime, IDs: []string{"gpt-6-luna"}}))
	d.loadModels()
	got := d.Models()
	if !got.Stored || !slices.Equal(got.IDs, []string{"gpt-6-luna"}) || got.Labels != nil || got.Makers != nil {
		t.Errorf("the models are %+v", got)
	}
}

// ---- a create -------------------------------------------------------------------

func TestCreate_AModelItDoesNotHave(t *testing.T) {
	r, cfg := sessionRig(t)
	d := open(t, cfg)
	addAccount(t, r, d, "one@example.test")
	if got := d.Models(); got.Source != fleet.ModelsFromRuntime || got.Stored {
		t.Errorf("before a session the models are %+v", got) // the sign-in's server gave them (#998)
	}
	for name, tc := range map[string]struct {
		model, effort string
		script        script
		kind          fleet.ErrorKind
	}{
		"no such model":                       {model: "gpt-9", kind: fleet.ErrorInvalid},
		"no such effort":                      {model: "gpt-6-sol", effort: "low", kind: fleet.ErrorInvalid},
		"no such effort on the default model": {effort: "max", kind: fleet.ErrorInvalid},
		"no list, and a model":                {model: "gpt-6-sol", script: script{NoModels: true}, kind: fleet.ErrorUnreachable},
		"no list":                             {script: script{NoModels: true}},
		"a hidden model":                      {model: "gpt-6-inner"},
		"an effort":                           {effort: "high"},
	} {
		t.Run(name, func(t *testing.T) {
			r.script(tc.script)
			spec := in(t.TempDir())
			spec.Model, spec.Effort = tc.model, tc.effort
			s, err := create(d, spec)
			if kind, _, _ := kindOf(err); kind != tc.kind || (err == nil) != (tc.kind == "") {
				t.Fatalf("the create answered %v", err)
			}
			if err == nil {
				mustClose(t, d, s)
			}
			r.nothingLeft(d, name)
		})
	}
}

type outcomes struct {
	mu  sync.Mutex
	got map[string]fleet.Outcome
}

func (o *outcomes) PromptSettled(id string, as fleet.Outcome) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.got[id] = as
}

func (o *outcomes) of(id string) fleet.Outcome {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.got[id]
}

func TestCreate_WithAPrompt(t *testing.T) {
	r, cfg := sessionRig(t)
	d := open(t, cfg)
	told := &outcomes{got: map[string]fleet.Outcome{}}
	d.SetPromptOutcomes(told)
	addAccount(t, r, d, "one@example.test")
	cwd := t.TempDir()
	spec := in(cwd)
	spec.Prompt = "hold the door"
	s, err := d.Create(t.Context(), fleet.Request{DeliveryID: "call-1"}, "key-1", spec)
	must(t, err)
	if s.PromptDelivery == nil {
		t.Fatal("the create says nothing of its prompt")
	}
	a := &aTurn{t: t, r: r, cfg: cfg, d: d, s: s, cwd: cwd}
	eventually(t, "the prompt is settled", func() bool { return told.of("call-1") != "" })
	if got := told.of("call-1"); got != fleet.OutcomeSubmitted || len(a.asked("hold the door")) != 1 {
		t.Errorf("the prompt was %s, and the model read %v", got, a.lines(modelFile))
	}
	again, err := d.Create(t.Context(), fleet.Request{DeliveryID: "call-2"}, "key-1", spec)
	must(t, err)
	if p := again.PromptDelivery; !again.Replayed || again.DeliveredBy != "call-1" || p == nil || p.Outcome == nil || *p.Outcome != fleet.OutcomeSubmitted {
		t.Errorf("the replay answered %+v", again)
	}
	if len(a.asked("hold the door")) != 1 {
		t.Error("the replay sent it again")
	}
	a.finish()
	a.reads(fleet.StatusIdle)
}

// The record says what the create asked for, and not what the start made of it.
func TestCreate_TheRecordSaysWhatItWasStartedWith(t *testing.T) {
	r, cfg := sessionRig(t)
	d := open(t, cfg)
	addAccount(t, r, d, "one@example.test")
	notes, readable, writable := write(t, "Answer in one line."), t.TempDir(), t.TempDir()
	spec := in(t.TempDir())
	spec.Name, spec.ContextRef = "build", fleet.AbsolutePath(notes)
	spec.Env = map[string]string{"TICKET": "a caller's value", "AREA": "another value"}
	spec.Model, spec.Effort = "gpt-6-luna", "high"
	spec.Sandbox.ReadPaths = []fleet.AbsolutePath{fleet.AbsolutePath(readable)}
	spec.Sandbox.WritePaths = []fleet.AbsolutePath{fleet.AbsolutePath(writable)}
	s := mustCreate(t, d, spec)
	key := d.find(s.ID).key
	raw, err := os.ReadFile(d.sessionDir(key) + ".json")
	must(t, err)
	var rec record
	must(t, json.Unmarshal(raw, &rec))
	want := startRecord{Cwd: string(spec.Cwd), Read: []string{readable}, Write: []string{writable}, EnvNames: []string{"AREA", "TICKET"},
		ContextRef: notes, ContextDigest: "0d3f2ae7a4dd9d2dd3e0d1c1a40a5a9a", Model: "gpt-6-luna", Effort: "high"}
	got := *rec.Start
	if !strings.HasPrefix(got.Rollout, "codex/sessions/") || !strings.Contains(got.Rollout, s.ID) || len(got.ContextDigest) != 64 {
		t.Errorf("the record has the rollout %q and the digest %q", got.Rollout, got.ContextDigest)
	}
	got.Rollout, got.ContextDigest = "", want.ContextDigest
	if fmt.Sprintf("%+v", got) != fmt.Sprintf("%+v", want) {
		t.Errorf("the record says\n%+v\nwant\n%+v", got, want)
	}
	if text, err := os.ReadFile(filepath.Join(d.sessionDir(key), contextName)); err != nil || string(text) != "Answer in one line." {
		t.Errorf("the context is kept as %q %v", text, err)
	}
	for _, value := range spec.Env {
		if strings.Contains(string(raw), value) {
			t.Errorf("the record has a variable's value: %s", raw)
		}
	}
	mustClose(t, d, s)

	s = mustCreate(t, d, in(t.TempDir()))
	raw, err = os.ReadFile(d.sessionDir(d.find(s.ID).key) + ".json")
	must(t, err)
	for _, field := range []string{`"read": []`, `"write": []`, `"envNames": []`, `"agent": ""`, `"contextRef": ""`, `"contextDigest": ""`, `"model": ""`, `"effort": ""`} {
		if strings.Contains(string(raw), `"marker"`) {
			t.Errorf("the record still writes a marker: %s", raw)
		}
		if !strings.Contains(string(raw), field) && !strings.Contains(string(raw), strings.ReplaceAll(field, ": ", ":")) {
			t.Errorf("with nothing asked for the record lacks %s: %s", field, raw)
		}
	}
}

// A session of an earlier build has no word of how it was started. While its server
// runs it is like any other.
func TestResume_ARecordThatDoesNotSay(t *testing.T) {
	a := turnRig(t)
	a.sent("one", fleet.OutcomeSubmitted)
	a.reads(fleet.StatusIdle)
	a.down()
	key := a.d.find(a.s.ID).key
	rec := a.d.find(a.s.ID).record()
	rec.Start, rec.View, rec.Messaging = nil, nil, nil // and with no view its journal is read whole
	must(t, a.d.records.Save(key, rec))
	a.up()
	a.reads(fleet.StatusIdle)
	a.sent("two", fleet.OutcomeSubmitted)
	if len(a.asked("one")) != 1 || len(a.asked("two")) != 1 {
		t.Errorf("the model read %v", a.lines(modelFile))
	}
	must(t, syscall.Kill(rec.Server.Pid, syscall.SIGKILL))
	a.reads(fleet.StatusDead)
	if st := a.now(); !strings.Contains(st.Evidence, "earlier build") {
		t.Errorf("it is dead with %q", st.Evidence)
	}
	a.down() // and one whose server is gone when the service starts
	a.up()
	a.reads(fleet.StatusDead)
	if got := a.r.startsIn(a.cwd); len(got) != 1 {
		t.Errorf("a server was started %d times", len(got))
	}
	if _, err := a.d.Send(t.Context(), fleet.Request{}, a.s.SessionRef, "three", driver.SendOptions{Submit: true}); err == nil {
		t.Error("a dead session took a message")
	}
}

// ---- the messaging tool ---------------------------------------------------------

func credentialStore(t *testing.T, dir string) *sessioncred.Store {
	t.Helper()
	st, err := state.Open(dir)
	must(t, err)
	store, err := sessioncred.Open(st)
	must(t, err)
	return store
}

func withCredentials(t *testing.T, r *rig, cfg *Config) *service.Service {
	t.Helper()
	st, err := state.Open(r.state)
	must(t, err)
	svc, err := service.NewWithState("testbox", st)
	must(t, err)
	t.Cleanup(func() { _ = svc.Close() })
	cfg.Credentials, err = sessioncred.Open(st)
	must(t, err)
	svc.SetSessionCredentials(cfg.Credentials)
	return svc
}

// The tool is approved for every permission mode: nobody is asked, and nothing is
// refused where nobody may be.
func TestRoutes_ASessionSendsWithTheMessagingTool(t *testing.T) {
	for _, mode := range []string{string(fleet.PermissionModeDefault), fleet.PermissionModeBypass} {
		t.Run(mode, func(t *testing.T) {
			r, cfg := sessionRig(t)
			svc := withCredentials(t, r, &cfg)
			c := serveAs(t, cfg, svc)
			c.signIn(r, "one@example.test")
			c.signIn(r, "one@example.test")
			cwd := map[string]string{"one": t.TempDir(), "two": t.TempDir()}
			var s [2]fleet.Session
			for i, name := range []string{"one", "two"} {
				c.call("POST", "/v1/machines/testbox/sessions", fmt.Sprintf(
					`{"cwd":%q,"runtime":"codex","name":%q,"permissionMode":%q,"sandbox":{}}`, cwd[name], name, mode), 201, &s[i])
			}
			ended := false
			end := func() {
				for _, one := range s {
					if !ended {
						c.call("DELETE", "/v1/machines/testbox/sessions/"+one.ID, "", 202, nil)
					}
				}
				ended = true
			}
			t.Cleanup(end) // also after a failure
			path := "/v1/machines/testbox/sessions/" + s[0].ID
			eventually(t, "the tool is there", func() bool {
				var got fleet.Session
				c.call("GET", path, "", 200, &got)
				return got.State.MessagingTool != nil && got.State.MessagingTool.Available
			})
			text, err := json.Marshal(map[string]any{"text": fmt.Sprintf(`call {"name":"send_message","arguments":{"session":%q,"text":"over here"}}`, s[1].ID)})
			must(t, err)
			var got fleet.DeliveryReceipt
			c.call("POST", path+"/input", string(text), 200, &got)
			one := &aTurn{t: t, cwd: cwd["one"]}
			two := &aTurn{t: t, cwd: cwd["two"]}
			eventually(t, "the call is answered", func() bool { return len(one.lines(calledFile)) == 1 })
			if said := one.lines(calledFile)[0]; !strings.Contains(said, `"submitted"`) {
				t.Errorf("the tool answered %s", said)
			}
			if asked := one.lines(answersFile); asked != nil {
				t.Errorf("somebody was asked: %v", asked)
			}
			read := strings.Join(two.lines(modelFile), " ")
			if !strings.Contains(read, "over here") || !strings.Contains(read, s[0].ID) {
				t.Errorf("the other session read %q", read)
			}
			end()
			if left, _ := filepath.Glob(filepath.Join(r.state, "session-tokens", "*")); len(left) != 0 {
				t.Errorf("after the close there are the credentials %v", left)
			}
		})
	}
}

// The session's credential is in its own file and nowhere else on the disk.
func TestSession_TheTokenIsInNoFile(t *testing.T) {
	a := turnRig(t, func(c *Config, _ *fleet.SessionSpec) {
		c.Credentials = credentialStore(t, c.StateDir)
		c.MessagingURL = "http://127.0.0.1:9/mcp"
	})
	a.sent("good morning", fleet.OutcomeSubmitted)
	a.reads(fleet.StatusIdle)
	eventually(t, "the tool is known to be missing", func() bool { return a.now().MessagingTool.Reason == messagingFailed })
	files, err := filepath.Glob(filepath.Join(a.cfg.StateDir, "session-tokens", "*"))
	must(t, err)
	if len(files) != 1 {
		t.Fatalf("the credentials are %v", files)
	}
	raw, err := os.ReadFile(files[0])
	must(t, err)
	token := strings.TrimSpace(string(raw))
	// The stand-in was given it: else this test would prove nothing.
	if given, err := os.ReadFile(filepath.Join(a.cwd, threadFile)); err != nil || !strings.Contains(string(given), "Bearer "+token) {
		t.Fatalf("the thread was not given the credential: %v", err)
	}
	looked := 0
	must(t, filepath.WalkDir(a.cfg.StateDir, func(path string, e fs.DirEntry, err error) error {
		if err != nil || !e.Type().IsRegular() || path == files[0] {
			return nil
		}
		looked++
		if raw, err := os.ReadFile(path); err == nil && strings.Contains(string(raw), token) {
			t.Errorf("%s holds the credential", path)
		}
		return nil
	}))
	if looked == 0 || !strings.Contains(a.journal(), "[secret:"+tokenMask+"]") {
		t.Errorf("%d files were read, and the journal does not show the mask", looked)
	}
	mustClose(t, a.d, a.s)
	if _, err := os.Stat(files[0]); err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Error(err)
	}
}

// muster #938: a send bound to one run is written to that run or not at all.
func TestSend_BoundToARunOfTheName(t *testing.T) {
	a := turnRig(t)
	other := a.s.StartedAt.Add(-time.Hour)
	for name, ref := range map[string]fleet.SessionRef{"another run holds the name": a.s.SessionRef, "nothing holds the name": {ID: "nobody"}} {
		req := fleet.Request{Expect: fleet.Expectation{StartedAt: &other}}
		if _, err := a.d.Send(t.Context(), req, ref, "not for you", driver.SendOptions{Submit: true}); !errors.Is(err, driver.ErrAnotherSession) {
			t.Errorf("%s: err = %v, want ErrAnotherSession", name, err)
		}
	}
	if lines := a.lines(linesFile); slices.ContainsFunc(lines, func(s string) bool { return strings.Contains(s, "not for you") }) {
		t.Errorf("a refused send was written: %v", lines)
	}
	req := fleet.Request{Expect: fleet.Expectation{StartedAt: a.s.StartedAt}}
	got, err := a.d.Send(t.Context(), req, a.s.SessionRef, "for you", driver.SendOptions{Submit: true})
	must(t, err)
	if got.Outcome != fleet.OutcomeSubmitted {
		t.Errorf("a send to the run that was meant = %+v", got)
	}
}

// A continuation cursor names the thread, its start and the exact frame/time it
// was cut from, and carries the byte offset (#1019 rework): readCursor must accept
// it first use and refuse another session's.
func TestRestCursor_BindsTheSessionAndTheFrame(t *testing.T) {
	at := time.Date(2026, 10, 4, 10, 0, 4, 0, time.UTC)
	rec := record{ID: "thread-1", StartedAt: at}
	m := mark{place: place{seq: 7, n: 2}, at: at.Add(time.Second)}
	rest := restCursor(rec, m, 65536)
	got, err := readCursor("rest", tagRest, rest, rec)
	if err != nil {
		t.Fatalf("readCursor(rest): %v", err)
	}
	if got.Thread != "thread-1" || got.Started != at.UnixMilli() || got.Seq != 7 || got.N != 2 || got.O != 65536 || got.At != m.at.UnixNano() {
		t.Fatalf("cursor = %+v", got)
	}
	if _, err := readCursor("rest", tagRest, rest, record{ID: "thread-2", StartedAt: at}); !errors.Is(err, fleet.ErrAmbiguousTarget) {
		t.Errorf("other session: err = %v, want ErrAmbiguousTarget", err)
	}
	if _, err := readCursor("rest", tagRest, rest, record{ID: "thread-1", StartedAt: at.Add(time.Hour)}); !errors.Is(err, fleet.ErrAmbiguousTarget) {
		t.Errorf("other startedAt: err = %v, want ErrAmbiguousTarget", err)
	}
	// Dropped frame at the cursor's place and a rewritten frame with the same
	// place both refuse with conflict, never as a fresh continuation.
	// At the floor find reports "no mark before" with no error: the caller
	// must treat after == 0 as the conflict, not as a fresh place.
	if after, _, err := got.find(nil, got.Seq); err != nil || after != 0 {
		t.Errorf("dropped frame at floor: after=%d err=%v, want after=0 with no error", after, err)
	}
	m.at = m.at.Add(time.Second)
	if _, _, err := got.find([]mark{m}, 0); !errors.Is(err, fleet.ErrAmbiguousTarget) {
		t.Errorf("rewritten frame: err = %v, want ErrAmbiguousTarget", err)
	}
	// A page's next names tagTurns, never tagRest, and the reverse.
	turns := cursorAt(tagTurns, rec, mark{place: place{seq: 8, n: 0}, at: at}, 0)
	if _, err := readCursor("rest", tagRest, turns, rec); err == nil {
		t.Error("next as rest was accepted")
	}
	if _, err := readCursor("since", tagTurns, rest, rec); err == nil {
		t.Error("rest as since was accepted")
	}
}

// The real runtime over its journal: a cut answer is continued from the rest
// cursor to its last character (#1019). Runs where the sandbox is supported.
func TestTurns_RealAgentContinuesACutTurn(t *testing.T) {
	a := turnRig(t)
	whole := strings.Repeat("a", 2) + strings.Repeat("😀", 52_000) + "·tail-visible"
	a.sent("show answer "+whole, fleet.OutcomeSubmitted)
	a.reads(fleet.StatusIdle)

	page, err := a.d.Turns(a.t.Context(), fleet.Request{}, a.s.SessionRef, fleet.TurnsQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Turns) != 1 || !page.Turns[0].Truncated || page.Turns[0].Rest == "" {
		t.Fatalf("first page = %+v", page)
	}
	// The journal and the cursor stay valid across a service restart.
	a.down()
	a.up()
	a.reads(fleet.StatusIdle)
	var got strings.Builder
	cur := page.Turns[0]
	got.WriteString(cur.Text)
	offset := len(cur.Text)
	for guard := 0; cur.Truncated && guard < 10; guard++ {
		next, err := a.d.Turns(a.t.Context(), fleet.Request{}, a.s.SessionRef, fleet.TurnsQuery{Rest: cur.Rest})
		if err != nil {
			t.Fatalf("continuation %d: %v", guard, err)
		}
		if len(next.Turns) != 1 || next.Next != "" {
			t.Fatalf("continuation = %+v", next)
		}
		cur = next.Turns[0]
		if cur.Offset != offset {
			t.Fatalf("offset = %d, want %d", cur.Offset, offset)
		}
		got.WriteString(cur.Text)
		offset += len(cur.Text)
	}
	if got.String() != whole {
		t.Fatalf("stitched %d bytes, want %d", got.Len(), len(whole))
	}
}

// A frame dropped at the cursor's exact place is a conflict, never a fresh
// continuation, and the cursor survives a restart otherwise.
func TestTurns_ADroppedFrameRefusesTheCursor(t *testing.T) {
	a := turnRig(t)
	whole := strings.Repeat("a", 2) + strings.Repeat("😀", 52_000) + "·tail-visible"
	a.sent("show answer "+whole, fleet.OutcomeSubmitted)
	a.reads(fleet.StatusIdle)
	page, err := a.d.Turns(a.t.Context(), fleet.Request{}, a.s.SessionRef, fleet.TurnsQuery{})
	must(a.t, err)
	if len(page.Turns) != 1 || !page.Turns[0].Truncated || page.Turns[0].Rest == "" {
		a.t.Fatalf("first page = %+v", page)
	}
	cur, err := readCursor("rest", tagRest, page.Turns[0].Rest, a.held().record())
	must(a.t, err)
	a.down()
	a.trimThrough(cur.Seq)
	a.up()
	a.reads(fleet.StatusIdle)
	_, err = a.d.Turns(a.t.Context(), fleet.Request{}, a.s.SessionRef, fleet.TurnsQuery{Rest: page.Turns[0].Rest})
	if !errors.Is(err, fleet.ErrAmbiguousTarget) {
		a.t.Fatalf("dropped frame at floor %d answered %v, want ErrAmbiguousTarget", cur.Seq, err)
	}
}

// Old next as rest and rest as since are both refused through Driver.Turns.
func TestTurns_OldNextAndRestAreNotInterchangeable(t *testing.T) {
	a := turnRig(t)
	whole := strings.Repeat("a", 2) + strings.Repeat("😀", 52_000) + "·tail-visible"
	a.sent("show answer "+whole, fleet.OutcomeSubmitted)
	a.reads(fleet.StatusIdle)
	page, err := a.d.Turns(a.t.Context(), fleet.Request{}, a.s.SessionRef, fleet.TurnsQuery{})
	must(a.t, err)
	first := page.Turns[0]
	a.sent("show answer after", fleet.OutcomeSubmitted)
	a.reads(fleet.StatusIdle)
	later, err := a.d.Turns(a.t.Context(), fleet.Request{}, a.s.SessionRef, fleet.TurnsQuery{Limit: 1})
	must(a.t, err)
	if later.Next == "" {
		a.t.Fatalf("a page of one turn has no next: %+v", later)
	}
	if _, err := a.d.Turns(a.t.Context(), fleet.Request{}, a.s.SessionRef, fleet.TurnsQuery{Rest: later.Next}); err == nil {
		a.t.Error("next as rest was accepted")
	}
	if _, err := a.d.Turns(a.t.Context(), fleet.Request{}, a.s.SessionRef, fleet.TurnsQuery{Since: first.Rest}); err == nil {
		a.t.Error("rest as since was accepted")
	}
}
