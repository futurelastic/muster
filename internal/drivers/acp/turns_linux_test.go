package acp

import (
	"context"
	"errors"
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
	if st.Prompt != nil || !strings.Contains(st.Evidence, "#894") {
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
