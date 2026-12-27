package acp

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/keeper"
	"github.com/futurelastic/muster/internal/privfs"
	"github.com/futurelastic/muster/internal/sessionenv"
)

func kill(t *testing.T, d *Driver, s fleet.Session) {
	t.Helper()
	must(t, syscall.Kill(d.find(s.ID).record().Server.Pid, syscall.SIGKILL))
}

// refusalRead waits until the agent has read the driver's refusal of the request it
// makes as it opens a session, which the driver does not serve. An agent killed while
// that line is on its way leaves it unwritten, and the driver names that instead of
// the agent's end (#955).
func (r *rig) refusalRead() {
	r.t.Helper()
	eventually(r.t, "the agent has read the refusal of its request", func() bool {
		return slices.ContainsFunc(r.got(), func(m map[string]any) bool { return m["id"] == 7.0 && m["error"] != nil })
	})
}

// restarted waits for the session's next agent to be up.
func (r *rig) restarted(d *Driver, s fleet.Session, starts int) fleet.SessionState {
	r.t.Helper()
	eventually(r.t, "a new agent is up", func() bool { return len(r.starts()) == starts && statusOf(r.t, d, s) == fleet.StatusIdle })
	return stateOf(r.t, d, s)
}

// asked is the parameters of the agent's last request of a method.
func (r *rig) asked(method string) map[string]any {
	got := r.got()
	for i := len(got) - 1; i >= 0; i-- {
		if got[i]["method"] == method {
			params, _ := got[i]["params"].(map[string]any)
			return params
		}
	}
	return nil
}

func TestRestart_ARunningTurnFinishesAndIsReported(t *testing.T) {
	r, cfg := sessionRig(t)
	d := open(t, cfg)
	s := mustCreate(t, d, in(t.TempDir()))
	mustQueue(t, d, s, "WAIT one BIG")
	r.waitPrompts(1)
	must(t, d.Shutdown())

	d = open(t, cfg)
	if st := waitStatus(t, d, s, fleet.StatusWorking); st.LastTurn != nil {
		t.Errorf("the turn is running and the state is %+v", st)
	}
	if receipt := send(t, d, s, "two"); receipt.Outcome != fleet.OutcomeRefused || !receipt.ClearsByItself {
		t.Errorf("a message during the turn answered %+v", receipt)
	}
	r.release("one")
	st := waitStatus(t, d, s, fleet.StatusIdle)
	if turnOf(st) != "" || st.Usage == nil || st.Usage.Context == nil || st.Usage.Context.Tokens != bigContext {
		t.Errorf("after the turn the state is %+v, usage %+v", st, st.Usage)
	}
	mustQueue(t, d, s, "two")
	waitStatus(t, d, s, fleet.StatusIdle)
	if len(r.starts()) != 1 {
		t.Errorf("the agent started %d times; a live one is adopted", len(r.starts()))
	}
	r.onePromptAtATime()
	mustClose(t, d, s)
	r.nothingLeft(d, "the close")
}

// A turn that ended while the service was away is read from the journal.
func TestRestart_ATurnThatEndedMeanwhile(t *testing.T) {
	r, cfg := sessionRig(t)
	d := open(t, cfg)
	s := mustCreate(t, d, in(t.TempDir()))
	mustQueue(t, d, s, "WAIT one")
	r.waitPrompts(1)
	must(t, d.Shutdown())
	r.release("one")
	d = open(t, cfg)
	st := waitStatus(t, d, s, fleet.StatusIdle)
	if turnOf(st) != "" {
		t.Errorf("the last turn is %+v", st.LastTurn)
	}
	mustQueue(t, d, s, "two")
}

func TestAgentKilled_ResumedWithItsHistory(t *testing.T) {
	r, cfg := sessionRig(t)
	d := open(t, cfg)
	s := mustCreate(t, d, in(t.TempDir()))
	mustQueue(t, d, s, "one BIG")
	waitStatus(t, d, s, fleet.StatusIdle)
	eventually(t, "the turn's size is read", func() bool {
		u := stateOf(t, d, s).Usage
		return u != nil && u.Context != nil && u.Context.Tokens == bigContext
	})
	before := d.find(s.ID).record()
	receipt := r.starts()[0]
	kill(t, d, s)
	st := r.restarted(d, s, 2)
	if st.LastTurn != nil || st.Usage == nil || st.Usage.Context.Tokens != bigContext {
		t.Errorf("after the resume the state is %+v, usage %+v", st, st.Usage)
	}
	after := d.find(s.ID).record()
	if after.ID != before.ID || after.Run == before.Run || after.Server.Pid == before.Server.Pid {
		t.Errorf("the record went from %+v to %+v", before, after)
	}
	if got := r.asked("session/resume"); got == nil || got["sessionId"] != s.ID {
		t.Errorf("the agent was asked %v, with %v", r.methods(), got)
	}
	// The guard is written and proved anew for the new agent.
	if first, second := receipt.Config["plugin"], r.starts()[1].Config["plugin"]; len(second.([]any)) != 1 || len(first.([]any)) != 1 {
		t.Errorf("the plugins are %v, then %v", first, second)
	}
	mustQueue(t, d, s, "RECALL")
	waitStatus(t, d, s, fleet.StatusIdle)
	if got := r.prompts(); !slices.Equal(got, []string{"one BIG", "RECALL"}) {
		t.Errorf("the agent was given %q", got)
	}
}

func TestAgentKilled_DuringATurn(t *testing.T) {
	r, cfg := sessionRig(t)
	d := open(t, cfg)
	s := mustCreate(t, d, in(t.TempDir()))
	mustQueue(t, d, s, "DIE")
	eventually(t, "a new agent is up", func() bool { return len(r.starts()) == 2 && statusOf(t, d, s) == fleet.StatusIdle })
	if st := stateOf(t, d, s); turnOf(st) != "interrupted" {
		t.Errorf("the last turn is %+v", st.LastTurn)
	}
	mustQueue(t, d, s, "next")
	waitStatus(t, d, s, fleet.StatusIdle)
	if got := r.prompts(); !slices.Equal(got, []string{"DIE", "next"}) {
		t.Errorf("the agent was given %q: no prompt is sent twice", got)
	}
}

// An agent that declares no resume is given the session with a load, and what the
// load replays says nothing of the session now.
func TestAgentKilled_TakenUpByALoad(t *testing.T) {
	r, cfg := sessionRig(t)
	r.script(script{NoResume: true})
	d := open(t, cfg)
	s := mustCreate(t, d, in(t.TempDir()))
	mustQueue(t, d, s, "one")
	waitStatus(t, d, s, fleet.StatusIdle)
	eventually(t, "the turn's size is read", func() bool { return stateOf(t, d, s).Usage != nil })
	kill(t, d, s)
	st := r.restarted(d, s, 2)
	if r.asked("session/load") == nil || st.Usage == nil || st.Usage.Context.Tokens != 1000 {
		t.Errorf("the agent was asked %v, and the usage is %+v", r.methods(), st.Usage)
	}
}

func TestAgentKilled_DeadWithEvidence(t *testing.T) {
	for name, c := range map[string]struct {
		breakIt func(*rig)
		says    string
	}{
		"the guard does not load":     {func(r *rig) { r.plugin(brokenPlugin) }, "did not load"},
		"the session is not there":    {func(r *rig) { r.script(script{RefuseAt: "session/resume"}) }, "taken up again"},
		"the agent ends at its start": {func(r *rig) { r.script(script{ExitAt: "initialize"}) }, "stopped while"},
	} {
		t.Run(name, func(t *testing.T) {
			r, cfg := sessionRig(t)
			d := open(t, cfg)
			s := mustCreate(t, d, in(t.TempDir()))
			c.breakIt(r)
			r.refusalRead()
			kill(t, d, s)
			st := waitStatus(t, d, s, fleet.StatusDead)
			if !strings.Contains(st.Evidence, c.says) || !strings.Contains(st.Evidence, "signal") ||
				strings.Contains(st.Evidence, "private") {
				t.Errorf("the dead session says %q", st.Evidence)
			}
			if got := len(r.starts()); got != 4 {
				t.Errorf("the agent started %d times, want the create's and three more", got)
			}
			// A held message ends here and is not lost in a doubt.
			if receipt := send(t, d, s, "more"); receipt.Outcome != fleet.OutcomeRefused || receipt.ClearsByItself {
				t.Errorf("a message to a dead session answered %+v", receipt)
			}
			if _, err := d.Interrupt(t.Context(), fleet.Request{}, s.SessionRef); err == nil {
				t.Error("an interrupt of a dead session answered nothing wrong")
			}
			mustClose(t, d, s)
			r.nothingLeft(d, "the close")
		})
	}
}

func TestRevive_TheCallersEnvironmentIsBroughtAgain(t *testing.T) {
	r, cfg := sessionRig(t)
	d := open(t, cfg)
	spec := in(t.TempDir())
	spec.Env = map[string]string{"TASK": "value-of-the-task"}
	s := mustCreate(t, d, spec)
	// While the service runs it has the values, and starts the agent again with them.
	kill(t, d, s)
	r.restarted(d, s, 2)
	if got := envOf(r.starts()[1])["TASK"]; got != "value-of-the-task" {
		t.Errorf("the new agent has TASK=%q", got)
	}
	must(t, d.Shutdown())
	held := d.find(s.ID).record()
	must(t, syscall.Kill(held.Server.Pid, syscall.SIGKILL))
	kd := filepath.Join(d.sessionDir(d.find(s.ID).key), keeperName)
	eventually(t, "its agent's end is recorded", func() bool {
		_, exit, err := keeper.Inspect(kd)
		return err == nil && exit != nil
	})

	d = open(t, cfg)
	st := waitStatus(t, d, s, fleet.StatusUnknown)
	eventually(t, "it waits for its caller", func() bool {
		return strings.Contains(stateOf(t, d, s).Evidence, "Revive it")
	})
	if left, waiting := d.NeedingRecreation(); left != 1 || waiting != 1 {
		t.Errorf("the report is %d left, %d waiting (%+v)", left, waiting, st)
	}
	_, err := d.Send(t.Context(), fleet.Request{}, s.SessionRef, "hello", driver.SendOptions{Submit: true})
	if !errors.Is(err, driver.ErrSessionNotReady) {
		t.Errorf("a message to it answered %v", err)
	}
	for name, env := range map[string]map[string]string{"with none": nil, "with another": {"OTHER": "x"}, "with one more": {"TASK": "x", "OTHER": "y"}} {
		_, err := d.Revive(t.Context(), fleet.Request{}, s.SessionRef, driver.ReviveSpec{Env: env})
		if kind, _ := kindOf(err); kind != fleet.ErrorInvalid {
			t.Errorf("a revive %s answered %v", name, err)
		}
	}
	got, err := d.Revive(t.Context(), fleet.Request{}, s.SessionRef, driver.ReviveSpec{Env: map[string]string{"TASK": "brought-again"}})
	must(t, err)
	if got.ID != s.ID || got.State.Status != fleet.StatusIdle {
		t.Errorf("the revive answered %+v", got)
	}
	starts := r.starts()
	if envOf(starts[len(starts)-1])["TASK"] != "brought-again" {
		t.Errorf("the new agent has %v", envOf(starts[len(starts)-1])["TASK"])
	}
	if _, waiting := d.NeedingRecreation(); waiting != 0 {
		t.Errorf("%d still wait", waiting)
	}
	_, err = d.Revive(t.Context(), fleet.Request{}, s.SessionRef, driver.ReviveSpec{Env: map[string]string{"TASK": "x"}})
	if kind, _ := kindOf(err); kind != fleet.ErrorConflict {
		t.Errorf("a revive of a running session answered %v", err)
	}
	mustQueue(t, d, s, "go on")
	waitStatus(t, d, s, fleet.StatusIdle)

	// One that waits for its caller is closed with nothing left and nothing to say.
	must(t, d.Shutdown())
	must(t, syscall.Kill(d.find(s.ID).record().Server.Pid, syscall.SIGKILL))
	d = open(t, cfg)
	eventually(t, "it waits for its caller again", func() bool {
		return strings.Contains(stateOf(t, d, s).Evidence, "Revive it")
	})
	mustClose(t, d, s)
	r.nothingLeft(d, "the close")
}

// A record the build before this one wrote says nothing of how the session was
// started: with its agent alive it is taken over, and without it the session is
// dead.
func TestRestart_ARecordOfAnEarlierBuild(t *testing.T) {
	r, cfg := sessionRig(t)
	d := open(t, cfg)
	s := mustCreate(t, d, in(t.TempDir()))
	held := d.find(s.ID)
	must(t, d.Shutdown())
	rec := held.record()
	rec.View, rec.Start, rec.Tool, rec.Resume = nil, nil, nil, ""
	must(t, d.records.Save(held.key, rec))

	d = open(t, cfg)
	st := waitStatus(t, d, s, fleet.StatusIdle)
	if st.MessagingTool == nil || st.MessagingTool.Reason != messagingOlder {
		t.Errorf("the state says %+v", st.MessagingTool)
	}
	mustQueue(t, d, s, "one")
	waitStatus(t, d, s, fleet.StatusIdle)
	kill(t, d, s)
	if st := waitStatus(t, d, s, fleet.StatusDead); !strings.Contains(st.Evidence, "earlier build") {
		t.Errorf("the dead session says %q", st.Evidence)
	}
	if len(r.starts()) != 1 {
		t.Errorf("the agent started %d times", len(r.starts()))
	}
}

func TestClose_WhileTheAgentIsStartedAgain(t *testing.T) {
	r, cfg := sessionRig(t)
	d := open(t, cfg)
	s := mustCreate(t, d, in(t.TempDir()))
	r.script(script{MuteAt: "session/resume"})
	kill(t, d, s)
	eventually(t, "the new agent is being started", func() bool { return r.asked("session/resume") != nil })
	if _, err := d.Send(t.Context(), fleet.Request{}, s.SessionRef, "hello", driver.SendOptions{Submit: true}); !errors.Is(err, driver.ErrSessionNotReady) {
		t.Errorf("a message during the start answered %v", err)
	}
	if ack, err := d.Interrupt(t.Context(), fleet.Request{}, s.SessionRef); err != nil || !ack.Accepted {
		t.Errorf("an interrupt during the start answered %+v, %v", ack, err)
	}
	ack, err := d.Close(t.Context(), fleet.Request{}, s.SessionRef)
	must(t, err)
	if !ack.Accepted {
		t.Errorf("the close answered %+v", ack)
	}
	r.nothingLeft(d, "the close")
}

// A keeper of another run than the one the guard was proved in, as a service that
// stopped in the middle of a start leaves, is stopped and not spoken to.
func TestRestart_AnUnprovedRunIsNotAdopted(t *testing.T) {
	r, cfg := sessionRig(t)
	d := open(t, cfg)
	s := mustCreate(t, d, in(t.TempDir()))
	held := d.find(s.ID)
	must(t, d.Shutdown())
	rec := held.record()
	unproved, agent := rec.Run, rec.Server.Pid
	rec.Run, rec.View, rec.Cursor = "the-run-before", nil, 0
	must(t, d.records.Save(held.key, rec))
	asked := len(r.methods())

	d = open(t, cfg)
	r.restarted(d, s, 2)
	eventually(t, "the unproved agent is stopped", func() bool { return !alive(agent) })
	if after := d.find(s.ID).record(); after.Run == unproved || after.Server.Pid == agent {
		t.Errorf("the record is %+v", after)
	}
	if got := r.methods()[asked:]; len(got) < 2 || got[0] != "initialize" || got[1] != "session/resume" {
		t.Errorf("after the restart the agents were asked %v; the first is the new one's start", got)
	}
}

// The home is the session's to write. A link it left where the service writes is
// removed, and nothing is written through it.
func TestResume_AHomeWithLinks(t *testing.T) {
	for _, name := range []string{homeName, filepath.Join(homeName, "config"), filepath.Join(homeName, "config", "opencode")} {
		t.Run(filepath.ToSlash(name), func(t *testing.T) {
			r, cfg := sessionRig(t)
			d := open(t, cfg)
			s := mustCreate(t, d, in(t.TempDir()))
			outside := t.TempDir()
			must(t, os.WriteFile(filepath.Join(outside, "keep"), []byte("as it was"), 0o600))
			at := filepath.Join(d.sessionDir(d.find(s.ID).key), name)
			must(t, privfs.RemoveAll(at))
			must(t, os.Symlink(outside, at))

			kill(t, d, s)
			r.restarted(d, s, 2)
			entries, err := os.ReadDir(outside)
			must(t, err)
			if len(entries) != 1 || entries[0].Name() != "keep" {
				t.Errorf("outside the home there is now %v", entries)
			}
			if fi, err := os.Lstat(at); err != nil || !fi.IsDir() {
				t.Errorf("in the link's place there is %v, %v", fi, err)
			}
		})
	}
}

// muster #885: a sessionEnv entry that leaves a folder out leaves it out of a
// start again too, not only of the create.
func TestRestart_AnExceptedFolderStaysLeftOut(t *testing.T) {
	r, cfg := sessionRig(t)
	root := t.TempDir()
	chat, work := filepath.Join(root, "chat"), filepath.Join(root, "work")
	for _, p := range []string{chat, work} {
		must(t, os.MkdirAll(p, 0o700))
	}
	cfg.SessionEnv = []sessionenv.Entry{{Name: "MACHINE_NOTE", FromFile: write(t, "machine-value-1234"),
		AppliesTo: sessionenv.Scope{ExceptUnder: []string{chat}}}}
	d := open(t, cfg)
	starts := 0
	for _, c := range []struct{ cwd, want string }{{work, "machine-value-1234"}, {chat, ""}} {
		s := mustCreate(t, d, in(c.cwd))
		kill(t, d, s)
		r.restarted(d, s, starts+2)
		for i, when := range []string{"create", "start again"} {
			if got := envOf(r.starts()[starts+i])["MACHINE_NOTE"]; got != c.want {
				t.Errorf("the %s in %s: MACHINE_NOTE = %q, want %q", when, filepath.Base(c.cwd), got, c.want)
			}
		}
		starts += 2
		mustClose(t, d, s)
	}
}
