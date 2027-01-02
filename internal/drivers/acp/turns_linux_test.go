package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/keeper"
	"github.com/futurelastic/muster/internal/sessioncred"
	"github.com/futurelastic/muster/internal/state"
)

func send(t *testing.T, d *Driver, s fleet.Session, text string) fleet.DeliveryReceipt {
	t.Helper()
	receipt, err := d.Send(t.Context(), fleet.Request{}, s.SessionRef, text, driver.SendOptions{Submit: true})
	must(t, err)
	return receipt
}

func mustQueue(t *testing.T, d *Driver, s fleet.Session, text string) {
	t.Helper()
	if receipt := send(t, d, s, text); receipt.Outcome != fleet.OutcomeQueued {
		t.Fatalf("sending %q answered %+v", text, receipt)
	}
}

func stateOf(t *testing.T, d *Driver, s fleet.Session) fleet.SessionState {
	t.Helper()
	st, err := d.State(t.Context(), fleet.Request{}, s.SessionRef)
	must(t, err)
	return st
}

func waitStatus(t *testing.T, d *Driver, s fleet.Session, want fleet.Status) fleet.SessionState {
	t.Helper()
	eventually(t, "the session is "+string(want), func() bool { return statusOf(t, d, s) == want })
	return stateOf(t, d, s)
}

// started a turn and seen it: the agent has the prompt.
func (r *rig) waitPrompts(n int) {
	r.t.Helper()
	eventually(r.t, "the agent has its prompt", func() bool { return len(r.prompts()) >= n })
}

func turnOf(st fleet.SessionState) string {
	if st.LastTurn == nil {
		return ""
	}
	return st.LastTurn.Outcome
}

func TestTurns_OnePromptAtATime(t *testing.T) {
	r, cfg := sessionRig(t)
	d := open(t, cfg)
	events, err := d.Subscribe(t.Context(), fleet.Request{}, driver.SubscribeFilter{})
	must(t, err)
	defer events.Close()
	s := mustCreate(t, d, in(t.TempDir()))

	mustQueue(t, d, s, "WAIT one")
	if st := stateOf(t, d, s); st.Status != fleet.StatusWorking {
		t.Errorf("a turn is running and the state is %+v", st)
	}
	second := send(t, d, s, "two")
	if second.Outcome != fleet.OutcomeRefused || !second.ClearsByItself {
		t.Errorf("a second message answered %+v, want a refusal that clears by itself", second)
	}
	r.release("one")
	st := waitStatus(t, d, s, fleet.StatusIdle)
	if turnOf(st) != "" || st.Usage == nil || st.Usage.Context == nil || st.Usage.Context.Tokens != 1000 ||
		st.Usage.Context.Window == nil || *st.Usage.Context.Window != 100000 || st.Usage.Input != nil {
		t.Errorf("after the turn the state is %+v, usage %+v", st, st.Usage)
	}
	mustQueue(t, d, s, "two")
	waitStatus(t, d, s, fleet.StatusIdle)
	eventually(t, "both prompts are there", func() bool { return slices.Equal(r.prompts(), []string{"WAIT one", "two"}) })
	r.onePromptAtATime()

	// The stream tells of the turn: working, then idle.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var told []fleet.Status
	for len(told) < 4 {
		e, err := events.Next(ctx)
		must(t, err)
		// The context's size changes during a turn too, which is told as well.
		p, ok := e.Payload.(fleet.SessionStatePayload)
		if ok && e.Kind == fleet.EventSessionState && (len(told) == 0 || told[len(told)-1] != p.State.Status) {
			told = append(told, p.State.Status)
		}
	}
	if !slices.Equal(told, []fleet.Status{fleet.StatusWorking, fleet.StatusIdle, fleet.StatusWorking, fleet.StatusIdle}) {
		t.Errorf("the stream told %v", told)
	}
	mustClose(t, d, s)
	r.nothingLeft(d, "the close")
}

func TestTurns_AFailedTurnSaysSoInTheServicesWords(t *testing.T) {
	_, cfg := sessionRig(t)
	d := open(t, cfg)
	s := mustCreate(t, d, in(t.TempDir()))
	mustQueue(t, d, s, "FAIL")
	eventually(t, "the turn failed", func() bool { return turnOf(stateOf(t, d, s)) == "failed" })
	st := stateOf(t, d, s)
	if st.Status != fleet.StatusIdle || strings.Contains(st.LastTurn.Reason+st.Evidence, "private") {
		t.Errorf("the state is %+v, last turn %+v", st, st.LastTurn)
	}
	mustQueue(t, d, s, "next")
	eventually(t, "the next turn completed", func() bool {
		st := stateOf(t, d, s)
		return st.Status == fleet.StatusIdle && st.LastTurn == nil
	})
}

func TestSend_WhatIsNotWritten(t *testing.T) {
	r, cfg := sessionRig(t)
	d := open(t, cfg)
	s := mustCreate(t, d, in(t.TempDir()))
	for name, opts := range map[string]driver.SendOptions{
		"a module route": {Submit: true, Route: fleet.RouteModule},
		"a resume":       {Submit: true, ResumeIfStranded: true},
		"a replacement":  {Submit: true, ReplaceIfStranded: true},
	} {
		receipt, err := d.Send(t.Context(), fleet.Request{}, s.SessionRef, "hello", opts)
		if err != nil || receipt.Outcome != fleet.OutcomeRefused || receipt.ClearsByItself {
			t.Errorf("%s answered %+v, %v", name, receipt, err)
		}
	}
	if _, err := d.Send(t.Context(), fleet.Request{}, s.SessionRef, "hello", driver.SendOptions{}); !errors.Is(err, driver.ErrUnsupported) {
		t.Errorf("text with no submit answered %v", err)
	}
	for _, text := range []string{"/init", "  /init", "\n/compact", "\uFEFF/init"} {
		if receipt := send(t, d, s, text); receipt.Outcome != fleet.OutcomeRefused || receipt.ClearsByItself {
			t.Errorf("%q answered %+v", text, receipt)
		}
	}
	if got := r.prompts(); len(got) != 0 {
		t.Fatalf("the agent was given %q", got)
	}
	// A person's own command is sent as it was typed, with no line before it.
	receipt, err := d.Send(t.Context(), fleet.Request{}, s.SessionRef, "/compact",
		driver.SendOptions{Submit: true, HumanRelay: true, Person: "Ada"})
	must(t, err)
	if receipt.Outcome != fleet.OutcomeQueued {
		t.Errorf("the relayed command answered %+v", receipt)
	}
	r.waitPrompts(1)
	if got := r.prompts(); got[0] != "/compact" {
		t.Errorf("the agent was given %q", got[0])
	}
}

func TestPermission_WaitsAndAnInterruptCancelsIt(t *testing.T) {
	r, cfg := sessionRig(t)
	d := open(t, cfg)
	s := mustCreate(t, d, in(t.TempDir()))
	mustQueue(t, d, s, "ASK")
	st := waitStatus(t, d, s, fleet.StatusWaitingInput)
	if st.Prompt == nil || st.WaitingOn != fleet.WaitingPrompt {
		t.Errorf("the state is %+v", st)
	}
	if receipt := send(t, d, s, "more"); receipt.Outcome != fleet.OutcomeRefused || !receipt.ClearsByItself {
		t.Errorf("a message during the question answered %+v", receipt)
	}
	ack, err := d.Interrupt(t.Context(), fleet.Request{}, s.SessionRef)
	must(t, err)
	if !ack.Accepted || ack.Note != "" {
		t.Errorf("the interrupt answered %+v", ack)
	}
	if st := waitStatus(t, d, s, fleet.StatusIdle); turnOf(st) != "interrupted" {
		t.Errorf("after the interrupt the last turn is %+v", st.LastTurn)
	}
	got := r.got()
	at := func(match func(map[string]any) bool) int { return slices.IndexFunc(got, match) }
	cancel := at(func(m map[string]any) bool { return m["method"] == "session/cancel" })
	answer := at(func(m map[string]any) bool { return m["method"] == nil && m["id"] == float64(0) })
	if cancel < 0 || answer < cancel {
		t.Errorf("the cancel is message %d and the answer %d", cancel, answer)
	}
	mustQueue(t, d, s, "next")
	waitStatus(t, d, s, fleet.StatusIdle)
}

// A guard that never answers looks like this to the service: a turn that does not
// end by itself.
func TestInterrupt_AHungTurn(t *testing.T) {
	r, cfg := sessionRig(t)
	d := open(t, cfg)
	s := mustCreate(t, d, in(t.TempDir()))
	if ack, err := d.Interrupt(t.Context(), fleet.Request{}, s.SessionRef); err != nil || !ack.Accepted || ack.Note != "no turn runs" {
		t.Errorf("an interrupt with no turn answered %+v, %v", ack, err)
	}
	mustQueue(t, d, s, "HANG")
	r.waitPrompts(1)
	ack, err := d.Interrupt(t.Context(), fleet.Request{}, s.SessionRef)
	must(t, err)
	if !ack.Accepted || ack.Note != "" {
		t.Errorf("the interrupt answered %+v", ack)
	}
	if st := waitStatus(t, d, s, fleet.StatusIdle); turnOf(st) != "interrupted" {
		t.Errorf("after the interrupt the last turn is %+v", st.LastTurn)
	}
	mustQueue(t, d, s, "next")
	waitStatus(t, d, s, fleet.StatusIdle)
	if len(r.starts()) != 1 {
		t.Errorf("the agent started %d times", len(r.starts()))
	}
}

func TestInterrupt_ATurnThatDoesNotSettleGetsANewAgent(t *testing.T) {
	r, cfg := sessionRig(t)
	d := open(t, cfg)
	s := mustCreate(t, d, in(t.TempDir()))
	mustQueue(t, d, s, "DEAF")
	r.waitPrompts(1)
	ack, err := d.Interrupt(t.Context(), fleet.Request{}, s.SessionRef)
	must(t, err)
	if !ack.Accepted || ack.Note != unsettled {
		t.Errorf("the interrupt answered %+v", ack)
	}
	eventually(t, "a new agent is up", func() bool { return len(r.starts()) == 2 && statusOf(t, d, s) == fleet.StatusIdle })
	if st := stateOf(t, d, s); turnOf(st) != "interrupted" {
		t.Errorf("the last turn is %+v", st.LastTurn)
	}
	mustQueue(t, d, s, "next")
	waitStatus(t, d, s, fleet.StatusIdle)
	if got := r.prompts(); !slices.Equal(got, []string{"DEAF", "next"}) {
		t.Errorf("the agent was given %q: no prompt is sent twice", got)
	}
}

func TestClose_DuringATurn(t *testing.T) {
	r, cfg := sessionRig(t)
	d := open(t, cfg)
	s := mustCreate(t, d, in(t.TempDir()))
	mustQueue(t, d, s, "ASK")
	waitStatus(t, d, s, fleet.StatusWaitingInput)
	mustClose(t, d, s)
	if got := r.methods(); !slices.Contains(got, "session/cancel") || got[len(got)-1] != "session/close" {
		t.Errorf("the agent was asked %v", got)
	}
	r.nothingLeft(d, "the close")
}

type settled struct {
	calls chan string
	d     *Driver
}

func (p *settled) PromptSettled(call string, outcome fleet.Outcome) {
	p.calls <- call + " " + string(outcome)
}

func TestCreate_WithAPrompt(t *testing.T) {
	r, cfg := sessionRig(t)
	d := open(t, cfg)
	told := &settled{calls: make(chan string, 1)}
	d.SetPromptOutcomes(told)
	spec := in(t.TempDir())
	spec.Prompt = "WAIT first"
	s, err := d.Create(t.Context(), fleet.Request{DeliveryID: "call-1"}, "with-a-prompt", spec)
	must(t, err)
	if s.PromptDelivery == nil {
		t.Fatal("the create says nothing of its prompt")
	}
	select {
	case got := <-told.calls:
		if got != "call-1 queued" {
			t.Errorf("the service was told %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the service was not told what became of the prompt")
	}
	got := sessions(t, d)
	if len(got) != 1 || got[0].PromptDelivery == nil || got[0].PromptDelivery.Outcome == nil ||
		*got[0].PromptDelivery.Outcome != fleet.OutcomeQueued || got[0].State.Status != fleet.StatusWorking {
		t.Errorf("the session is %+v", got)
	}
	r.release("first")
	waitStatus(t, d, s, fleet.StatusIdle)
}

// muster #983: a create the service found to be a person's own turn delivers a
// prompt that is a command, as `input` does; without the finding it is refused.
func TestCreate_APromptThatIsACommand(t *testing.T) {
	r, cfg := sessionRig(t)
	d := open(t, cfg)
	spec := in(t.TempDir())
	spec.Prompt = "  /compact"

	_, err := d.Create(t.Context(), fleet.Request{}, "nobodys-command", spec)
	if kind, _ := kindOf(err); kind != fleet.ErrorInvalid || !strings.Contains(err.Error(), "human-relay") {
		t.Fatalf("without the finding the create answered %v", err)
	}
	if got := r.prompts(); len(got) != 0 || len(sessions(t, d)) != 0 {
		t.Fatalf("a refused create left %d session(s) and the prompts %q", len(sessions(t, d)), got)
	}

	s, err := d.Create(t.Context(), fleet.Request{HumanRelay: true}, "a-persons-command", spec)
	must(t, err)
	r.waitPrompts(1)
	if got := r.prompts(); len(got) != 1 || got[0] != spec.Prompt {
		t.Errorf("the agent was given %q, want the prompt as typed", got)
	}
	eventually(t, "the prompt reads queued", func() bool {
		got := sessions(t, d)
		return len(got) == 1 && got[0].ID == s.ID && got[0].PromptDelivery != nil &&
			got[0].PromptDelivery.Outcome != nil && *got[0].PromptDelivery.Outcome == fleet.OutcomeQueued
	})
}

// The agent's messaging tool: given with the session's own credential, which no
// file the service wrote holds, and said to be there once the agent has used it.
func TestMessagingTool(t *testing.T) {
	credentials := func(t *testing.T, r *rig) *sessioncred.Store {
		st, err := state.Open(filepath.Join(r.state, "credentials"))
		must(t, err)
		store, err := sessioncred.Open(st)
		must(t, err)
		return store
	}
	t.Run("given", func(t *testing.T) {
		r, cfg := sessionRig(t)
		cfg.Credentials, cfg.MessagingURL = credentials(t, r), "http://127.0.0.1:9/mcp"
		d := open(t, cfg)
		s := mustCreate(t, d, in(t.TempDir()))
		if tool := s.State.MessagingTool; tool == nil || tool.Available || tool.Reason != messagingUnsaid {
			t.Errorf("before its first use the state says %+v", tool)
		}
		params := r.got()[1]["params"].(map[string]any)
		servers, _ := params["mcpServers"].([]any)
		if len(servers) != 1 {
			t.Fatalf("the session was given %v", params)
		}
		server := servers[0].(map[string]any)
		name, _ := server["name"].(string)
		header := server["headers"].([]any)[0].(map[string]any)
		token, ok := strings.CutPrefix(header["value"].(string), "Bearer ")
		if !strings.HasPrefix(name, messagingName+"-") || server["url"] != cfg.MessagingURL || !ok || !sessioncred.IsToken(token) {
			t.Errorf("the server is %v", server)
		}
		start := r.starts()[0]
		if file := envOf(start)[sessioncred.EnvName]; file == "" {
			t.Error("the session is not told where its credential is")
		} else if raw, err := os.ReadFile(file); err != nil || strings.TrimSpace(string(raw)) != token {
			t.Errorf("the credential's file does not hold the token: %v", err)
		}
		if permission, _ := start.Config["permission"].(map[string]any); permission[name+"_*"] != "allow" {
			t.Errorf("the tool is not approved: %v", start.Config["permission"])
		}
		mustQueue(t, d, s, "TOOL")
		eventually(t, "the tool is said to be there", func() bool {
			tool := stateOf(t, d, s).MessagingTool
			return tool != nil && tool.Available
		})
		dir := d.sessionDir(d.find(s.ID).key)
		must(t, filepath.WalkDir(dir, func(path string, e fs.DirEntry, err error) error {
			if err != nil || !e.Type().IsRegular() {
				return err
			}
			if raw, err := os.ReadFile(path); err == nil && strings.Contains(string(raw), token) {
				t.Errorf("%s holds the session's credential", path[len(dir):])
			}
			return nil
		}))
		// The same tool after the agent is started again.
		must(t, syscall.Kill(d.find(s.ID).record().Server.Pid, syscall.SIGKILL))
		eventually(t, "a new agent is up", func() bool { return len(r.starts()) == 2 && statusOf(t, d, s) == fleet.StatusIdle })
		resumed := r.got()
		i := slices.IndexFunc(resumed, func(m map[string]any) bool { return m["method"] == "session/resume" })
		if i < 0 {
			t.Fatalf("the agent was asked %v", r.methods())
		}
		again, _ := resumed[i]["params"].(map[string]any)["mcpServers"].([]any)
		if len(again) != 1 || again[0].(map[string]any)["name"] != name {
			t.Errorf("the resume was given %v", again)
		}
	})
	for name, c := range map[string]struct {
		set  func(*rig, *Config)
		sc   script
		says string
	}{
		"no credentials": {set: func(*rig, *Config) {}, says: messagingNoFeature},
		"no address":     {set: func(r *rig, c *Config) { c.Credentials = credentials(t, r) }, says: messagingNoAddress},
		"an agent without HTTP": {set: func(r *rig, c *Config) {
			c.Credentials, c.MessagingURL = credentials(t, r), "http://127.0.0.1:9/mcp"
		}, sc: script{NoHTTP: true}, says: messagingNoHTTP},
	} {
		t.Run(name, func(t *testing.T) {
			r, cfg := sessionRig(t)
			r.script(c.sc)
			c.set(r, &cfg)
			d := open(t, cfg)
			s := mustCreate(t, d, in(t.TempDir()))
			if tool := s.State.MessagingTool; tool == nil || tool.Available || tool.Reason != c.says {
				t.Errorf("the state says %+v, want %q", tool, c.says)
			}
			if servers, _ := r.got()[1]["params"].(map[string]any)["mcpServers"].([]any); len(servers) != 0 {
				t.Errorf("the session was given %v", servers)
			}
		})
	}
}

// freeze stops the session's keeper where it is, so that nothing it is sent is
// journaled until thaw. It stands for a keeper whose disk or machine stalls.
func (r *rig) freeze(d *Driver, s fleet.Session) (thaw func()) {
	r.t.Helper()
	raw, err := os.ReadFile(filepath.Join(d.sessionDir(d.find(s.ID).key), keeperName, "run.json"))
	must(r.t, err)
	var run keeper.Run
	must(r.t, json.Unmarshal(raw, &run))
	must(r.t, syscall.Kill(run.Keeper.Pid, syscall.SIGSTOP))
	thaw = func() { _ = syscall.Kill(run.Keeper.Pid, syscall.SIGCONT) }
	r.t.Cleanup(thaw) // a test that fails must not leave it stopped
	// The signal is only on its way. Until every thread has stopped, the keeper can
	// still take a line.
	eventually(r.t, "the keeper has stopped", func() bool { return stopped(r.t, run.Keeper.Pid) })
	return thaw
}

// stopped reports whether every thread of the process is stopped by a signal.
func stopped(t *testing.T, pid int) bool {
	t.Helper()
	threads, err := filepath.Glob(fmt.Sprintf("/proc/%d/task/*/stat", pid))
	must(t, err)
	for _, path := range threads {
		raw, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
			return false // a thread ended meanwhile: look again
		}
		must(t, err)
		// "pid (name) state ...", and the name may hold anything.
		_, rest, _ := strings.Cut(string(raw[bytes.LastIndexByte(raw, ')')+1:]), " ")
		if !strings.HasPrefix(rest, "T") {
			return false
		}
	}
	return len(threads) > 0
}

// cut breaks the session's connection to its keeper. The keeper and the agent go
// on.
func cut(d *Driver, s fleet.Session) {
	held := d.find(s.ID)
	held.mu.Lock()
	l := held.link
	held.mu.Unlock()
	if l != nil {
		_ = l.cl.Close()
	}
}

// reached waits until the session's agent is reached again.
func reached(t *testing.T, d *Driver, s fleet.Session) {
	t.Helper()
	eventually(t, "the session is reached again", func() bool { return statusOf(t, d, s) != fleet.StatusUnknown })
}

// A keeper that does not journal a prompt in time: the line is still on its way,
// so the connection is given up before anybody else may write.
//
// The confirm limit stays the rig's own (muster #1004). It bounds the sends that
// follow the thaw too, and one shortened to make the stalled send quick is one a
// loaded machine does not always meet.
func TestSend_AStalledKeeperNeverGivesTheAgentTwoPrompts(t *testing.T) {
	r, cfg := sessionRig(t)
	d := open(t, cfg)
	s := mustCreate(t, d, in(t.TempDir()))
	thaw := r.freeze(d, s)

	if receipt := send(t, d, s, "WAIT one"); receipt.Outcome != fleet.OutcomeUnknown {
		t.Errorf("a send to a stalled keeper answered %+v", receipt)
	}
	receipt, err := d.Send(t.Context(), fleet.Request{}, s.SessionRef, "two", driver.SendOptions{Submit: true})
	if !errors.Is(err, driver.ErrSessionNotReady) {
		t.Errorf("the next send answered %+v, %v; want not ready, which the service holds", receipt, err)
	}
	thaw()
	reached(t, d, s)
	r.release("one")
	waitStatus(t, d, s, fleet.StatusIdle)
	mustQueue(t, d, s, "three")
	eventually(t, "the agent has the last message", func() bool { return slices.Contains(r.prompts(), "three") })
	waitStatus(t, d, s, fleet.StatusIdle)
	// The first line was in the journal by the time the connection was made again,
	// or it never will be. The second was never written.
	if got := r.prompts(); slices.Contains(got, "two") || len(got) > 2 {
		t.Errorf("the agent was given %q", got)
	}
	r.onePromptAtATime()
}

// A message over the socket's buffer cannot be handed to a keeper that does not
// read. The write is given up within the confirm limit and the connection with it,
// and a close that comes meanwhile does not wait for the keeper (muster #942).
func TestSend_ALargeMessageToAStalledKeeper(t *testing.T) {
	large := "WAIT " + strings.Repeat("x", 4<<20)
	// stalled is a session whose keeper does not read, on a connection the test
	// holds, so that it can tell when the message is on it. confirm also bounds
	// what is sent once the keeper runs again.
	stalled := func(t *testing.T, confirm time.Duration) (*rig, *Driver, fleet.Session, func(), *link) {
		r, cfg := sessionRig(t)
		cfg.limits.confirm = confirm
		d := open(t, cfg)
		s := mustCreate(t, d, in(t.TempDir()))
		thaw := r.freeze(d, s)
		held := d.find(s.ID)
		held.mu.Lock()
		defer held.mu.Unlock()
		return r, d, s, thaw, held.link
	}
	sending := func(d *Driver, s fleet.Session) <-chan fleet.DeliveryReceipt {
		answered := make(chan fleet.DeliveryReceipt, 1)
		go func() {
			receipt, err := d.Send(context.Background(), fleet.Request{}, s.SessionRef, large, driver.SendOptions{Submit: true})
			if err != nil {
				receipt.Reason = err.Error()
			}
			answered <- receipt
		}()
		return answered
	}
	const slack = 3 * time.Second

	t.Run("send", func(t *testing.T) {
		// The rig's own limit, not a short one: the message after the thaw is
		// given the same, and has to be taken within it (muster #1004).
		confirm := quick().confirm
		r, d, s, thaw, l := stalled(t, confirm)
		select {
		case receipt := <-sending(d, s):
			if receipt.Outcome != fleet.OutcomeUnknown {
				t.Errorf("a large send to a stalled keeper answered %+v", receipt)
			}
		case <-time.After(confirm + slack):
			t.Fatalf("a large send to a stalled keeper has no answer after %v", confirm+slack)
		}
		if !l.over() {
			t.Error("the connection the message was left half on is not given up")
		}
		thaw()
		reached(t, d, s)
		mustQueue(t, d, s, "three")
		waitStatus(t, d, s, fleet.StatusIdle)
		if got := r.prompts(); len(got) != 1 || got[0] != "three" {
			t.Errorf("the agent was given %d prompts, want only the last message", len(got))
		}
	})

	t.Run("close", func(t *testing.T) {
		const confirm = time.Second
		_, d, s, thaw, l := stalled(t, confirm)
		answered := sending(d, s)
		eventually(t, "the prompt is on the connection", func() bool {
			l.mu.Lock()
			defer l.mu.Unlock()
			return len(l.refusals) == 1
		})
		// The keeper stays stopped until the close has answered. It gives up, as it
		// does after a small message: nothing of the keeper can be ended while it
		// is stopped. That takes the keeper's own limit for a stop, about 30 s.
		closed := make(chan error, 1)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, err := d.Close(ctx, fleet.Request{}, s.SessionRef)
			closed <- err
		}()
		select {
		case receipt := <-answered:
			if receipt.Outcome != fleet.OutcomeUnknown {
				t.Errorf("a large send to a stalled keeper answered %+v", receipt)
			}
		case <-time.After(confirm + slack):
			t.Fatalf("a large send has no answer after %v while a close waits", confirm+slack)
		}
		select {
		case <-l.done:
		case <-time.After(slack):
			t.Fatal("the close still waits for the connection")
		}
		select {
		case err := <-closed:
			if err == nil {
				t.Error("a close over a stopped keeper says the session is closed")
			}
		case <-time.After(45 * time.Second):
			t.Fatal("the close has no answer while the keeper is stopped")
		}
		thaw()
		if _, err := d.Close(t.Context(), fleet.Request{}, s.SessionRef); err != nil {
			t.Errorf("closing again once the keeper runs: %v", err)
		}
	})
}

func TestSend_LinkCutWhileWriting(t *testing.T) {
	r, cfg := sessionRig(t)
	d := open(t, cfg)
	s := mustCreate(t, d, in(t.TempDir()))
	thaw := r.freeze(d, s)

	held := d.find(s.ID)
	held.mu.Lock()
	before := held.view.MaxID
	l := held.link
	held.mu.Unlock()
	answered := make(chan fleet.DeliveryReceipt, 1)
	go func() {
		receipt, _ := d.Send(context.Background(), fleet.Request{}, s.SessionRef, "WAIT one", driver.SendOptions{Submit: true})
		answered <- receipt
	}()
	eventually(t, "the prompt is on the connection", func() bool {
		l.mu.Lock()
		defer l.mu.Unlock()
		return len(l.refusals) == 1 && before < l.last
	})
	l.sending.Lock() // the write is over once nothing holds this
	l.sending.Unlock()
	cut(d, s)
	if receipt := <-answered; receipt.Outcome != fleet.OutcomeUnknown {
		t.Errorf("a send over a connection that broke answered %+v", receipt)
	}
	receipt, err := d.Send(t.Context(), fleet.Request{}, s.SessionRef, "two", driver.SendOptions{Submit: true})
	if !errors.Is(err, driver.ErrSessionNotReady) {
		t.Errorf("the next send answered %+v, %v; want not ready", receipt, err)
	}
	thaw()
	reached(t, d, s)
	r.release("one")
	waitStatus(t, d, s, fleet.StatusIdle)
	mustQueue(t, d, s, "three")
	waitStatus(t, d, s, fleet.StatusIdle)
	eventually(t, "the agent has the last message", func() bool { return slices.Contains(r.prompts(), "three") })
	if got := r.prompts(); slices.Contains(got, "two") || len(got) > 2 {
		t.Errorf("the agent was given %q", got)
	}
	r.onePromptAtATime()
}

func TestSend_ManyAtOnce(t *testing.T) {
	r, cfg := sessionRig(t)
	d := open(t, cfg)
	s := mustCreate(t, d, in(t.TempDir()))
	const senders = 20
	answers := make(chan fleet.DeliveryReceipt, senders)
	for range senders {
		go func() {
			receipt, err := d.Send(context.Background(), fleet.Request{}, s.SessionRef, "WAIT one", driver.SendOptions{Submit: true})
			if err != nil {
				receipt.Reason = err.Error()
			}
			answers <- receipt
		}()
	}
	queued := 0
	for range senders {
		switch receipt := <-answers; {
		case receipt.Outcome == fleet.OutcomeQueued:
			queued++
		case receipt.Outcome != fleet.OutcomeRefused || !receipt.ClearsByItself:
			t.Errorf("a sender was answered %+v", receipt)
		}
	}
	if queued != 1 {
		t.Errorf("%d senders were queued, want one", queued)
	}
	r.release("one")
	waitStatus(t, d, s, fleet.StatusIdle)
	if got := r.prompts(); len(got) != 1 {
		t.Errorf("the agent was given %q", got)
	}
	r.onePromptAtATime()
}

type interrupted struct {
	ack fleet.Ack
	err error
}

// interrupting starts an interrupt and returns once the agent has its cancel.
func (r *rig) interrupting(d *Driver, s fleet.Session) <-chan interrupted {
	r.t.Helper()
	done := make(chan interrupted, 1)
	go func() {
		ack, err := d.Interrupt(context.Background(), fleet.Request{}, s.SessionRef)
		done <- interrupted{ack, err}
	}()
	eventually(r.t, "the agent has its cancel", func() bool { return slices.Contains(r.methods(), "session/cancel") })
	return done
}

func (r *rig) cancels() (n int) {
	for _, m := range r.methods() {
		if m == "session/cancel" {
			n++
		}
	}
	return n
}

// inTime runs a test that must do something to a session before an interrupt of it has
// waited limits.settle, and then sees that limit run out. No limit is long enough for
// every machine, so try says whether it was in time, and one that was not is run again
// with twice the limit.
func inTime(t *testing.T, try func(t *testing.T, settle time.Duration) (made bool)) {
	t.Helper()
	settle := quick().settle
	for range 5 {
		made := false
		t.Run(settle.String(), func(t *testing.T) { made = try(t, settle) })
		if made || t.Failed() {
			return
		}
		t.Logf("the case was not set up within %s", settle)
		settle *= 2
	}
	t.Error("the case was never set up: the machine is far too slow, or what the test waits for does not come")
}

// within waits until ok, and reports whether that was so less than limit after began.
func within(began time.Time, limit time.Duration, ok func() bool) bool {
	for time.Since(began) < limit {
		if ok() {
			return time.Since(began) < limit // ok may have taken long
		}
		time.Sleep(5 * time.Millisecond)
	}
	return false
}

// The connection breaks while an interrupt waits: the turn is cancelled again on
// the next one, and one that still does not settle gets a new agent.
func TestInterrupt_TheConnectionBreaks(t *testing.T) {
	inTime(t, func(t *testing.T, settle time.Duration) bool {
		r, cfg := sessionRig(t)
		cfg.limits.settle = settle
		d := open(t, cfg)
		s := mustCreate(t, d, in(t.TempDir()))
		mustQueue(t, d, s, "DEAF")
		r.waitPrompts(1)
		began := time.Now()
		done := r.interrupting(d, s)
		cut(d, s)
		// With the second cancel the wait begins anew.
		if !within(began, settle, func() bool { return r.cancels() == 2 }) {
			return false
		}
		got := <-done
		must(t, got.err)
		if !got.ack.Accepted || got.ack.Note != unsettled {
			t.Errorf("the interrupt answered %+v", got.ack)
		}
		eventually(t, "a new agent is up", func() bool { return len(r.starts()) == 2 && statusOf(t, d, s) == fleet.StatusIdle })
		if n := r.cancels(); n != 2 {
			t.Errorf("the agent was sent %d cancels, want one on each connection", n)
		}
		return true
	})
}

// And when it cannot be made again in time, the answer says that nobody knows.
func TestInterrupt_TheAgentIsNotReached(t *testing.T) {
	inTime(t, func(t *testing.T, settle time.Duration) bool {
		r, cfg := sessionRig(t)
		cfg.limits.settle = settle
		d := open(t, cfg)
		s := mustCreate(t, d, in(t.TempDir()))
		mustQueue(t, d, s, "DEAF")
		r.waitPrompts(1)
		began := time.Now()
		done := r.interrupting(d, s)
		thaw := r.freeze(d, s)
		cut(d, s)
		if !within(began, settle, func() bool { return statusOf(t, d, s) == fleet.StatusUnknown }) {
			return false
		}
		got := <-done
		must(t, got.err)
		if !got.ack.Accepted || got.ack.Note != unreached {
			t.Errorf("the interrupt answered %+v", got.ack)
		}
		_, err := d.Interrupt(t.Context(), fleet.Request{}, s.SessionRef)
		if kind, retryable := kindOf(err); kind != fleet.ErrorUnreachable || !retryable {
			t.Errorf("an interrupt while the agent is not reached answered %v", err)
		}
		thaw()
		if st := waitStatus(t, d, s, fleet.StatusWorking); st.LastTurn != nil {
			t.Errorf("the turn still runs and the state is %+v", st)
		}
		if len(r.starts()) != 1 {
			t.Errorf("the agent started %d times; nothing said it would be replaced", len(r.starts()))
		}
		return true
	})
}

// A link that has ended is not written to, also in the moment before the watcher
// has given it up.
func TestSend_ALinkThatHasEnded(t *testing.T) {
	l := &link{done: make(chan struct{})}
	close(l.done)
	receipt, err := (&Driver{}).ready(&session{up: true, link: l})
	if receipt != nil || !errors.Is(err, driver.ErrSessionNotReady) {
		t.Errorf("ready answered %+v, %v", receipt, err)
	}
}

// The ACP continuation cursor binds the agent session, its start, the exact
// frame/stamp and the byte offset (#1019 rework).
func TestRestCursor_BindsTheSessionAndTheFrame(t *testing.T) {
	at := time.Date(2026, 10, 4, 10, 0, 4, 0, time.UTC)
	rec := record{ID: "session-1", StartedAt: at}
	m := mark{place: place{seq: 7, n: 2}, stamp: at.Add(time.Second), at: at.Add(2 * time.Second)}
	rest := restCursor(rec, m, 65536)
	got, err := readCursor("rest", tagRest, rest, rec)
	if err != nil {
		t.Fatalf("readCursor(rest): %v", err)
	}
	if got.Session != "session-1" || got.Started != at.UnixMilli() || got.Seq != 7 || got.N != 2 || got.O != 65536 || got.At != m.stamp.UnixNano() {
		t.Fatalf("cursor = %+v", got)
	}
	if _, err := readCursor("rest", tagRest, rest, record{ID: "session-2", StartedAt: at}); !errors.Is(err, fleet.ErrAmbiguousTarget) {
		t.Errorf("other session: err = %v, want ErrAmbiguousTarget", err)
	}
	if _, err := readCursor("rest", tagRest, rest, record{ID: "session-1", StartedAt: at.Add(time.Hour)}); !errors.Is(err, fleet.ErrAmbiguousTarget) {
		t.Errorf("other startedAt: err = %v, want ErrAmbiguousTarget", err)
	}
	// At the floor find reports "no mark before" with no error: the caller
	// must treat after == 0 as the conflict, not as a fresh place.
	if after, _, err := got.find(nil, got.Seq); err != nil || after != 0 {
		t.Errorf("dropped frame at floor: after=%d err=%v, want after=0 with no error", after, err)
	}
	m.stamp = m.stamp.Add(time.Second)
	if _, _, err := got.find([]mark{m}, 0); !errors.Is(err, fleet.ErrAmbiguousTarget) {
		t.Errorf("rewritten frame: err = %v, want ErrAmbiguousTarget", err)
	}
	turns := cursorAt(tagTurns, rec, mark{place: place{seq: 8, n: 0}, stamp: at}, 0)
	if _, err := readCursor("rest", tagRest, turns, rec); err == nil {
		t.Error("next as rest was accepted")
	}
	if _, err := readCursor("since", tagTurns, rest, rec); err == nil {
		t.Error("rest as since was accepted")
	}
}
