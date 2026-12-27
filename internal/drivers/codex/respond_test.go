//go:build linux || darwin

package codex

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// Approvals, with the real keeper and the real sandbox. What was done is read from the
// disk, and what the server was told from its own list of answers.

// asks waits until the session asks what holds all the texts.
func (a *aTurn) asks(texts ...string) *fleet.SessionPrompt {
	a.t.Helper()
	a.reads(fleet.StatusWaitingInput)
	st := a.now()
	p := st.Prompt
	if p == nil || st.WaitingOn != fleet.WaitingPrompt || p.Kind != fleet.PromptToolPermission || p.Nonce == "" || p.Selected != 0 ||
		!slices.Equal(p.Options, []string{"Allow", "Refuse"}) || st.Since == nil {
		a.t.Fatalf("it asks %+v with %+v", st, p)
	}
	for _, text := range texts {
		if !strings.Contains(p.Question, text) {
			a.t.Errorf("the question does not say %q:\n%s", text, strings.Join(p.QuestionLines, "\n"))
		}
	}
	return p
}

func (a *aTurn) respond(r fleet.Response) fleet.DeliveryReceipt {
	a.t.Helper()
	got, err := a.d.Respond(a.t.Context(), fleet.Request{}, a.s.SessionRef, r)
	must(a.t, err)
	return got
}

func (a *aTurn) answers(r fleet.Response, want fleet.Outcome) fleet.DeliveryReceipt {
	a.t.Helper()
	got := a.respond(r)
	if got.Outcome != want {
		a.t.Fatalf("%+v was answered %s (%s), want %s", r, got.Outcome, got.Reason, want)
	}
	return got
}

func (a *aTurn) has(name string) bool { return thereIs(filepath.Join(a.cwd, name)) }

// lastTurn is how the last turn ended.
func (a *aTurn) lastTurn() string {
	s := a.d.find(a.s.ID)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.view.Last == nil {
		return ""
	}
	return s.view.Last.Outcome
}

func TestRespond_EachKindAndEachAnswer(t *testing.T) {
	for name, tc := range map[string]struct {
		message string
		says    []string
		done    func(a *aTurn) bool
		words   map[string]string // the server's word for allow, refuse and cancel
		cancels string            // how the turn of a cancel ends
	}{
		"a command": {
			message: "try touch made", says: []string{"Codex asks to run a command", "touch made", "it is outside the folder"},
			done:    func(a *aTurn) bool { return a.has("made") },
			words:   map[string]string{"allow": `{"decision":"accept"}`, "refuse": `{"decision":"decline"}`, "cancel": `{"decision":"cancel"}`},
			cancels: "interrupted",
		},
		"a file change": {
			message: "edit made", says: []string{"Codex asks to change 1 file(s)", "add ", "/made", "a new line"},
			done:    func(a *aTurn) bool { return a.has("made") },
			words:   map[string]string{"allow": `{"decision":"accept"}`, "refuse": `{"decision":"decline"}`, "cancel": `{"decision":"cancel"}`},
			cancels: "interrupted",
		},
		"a tool call": {
			message: `tool {"name":"write_note","arguments":{"text":"buy milk"}}`, says: []string{"Codex asks to call the tool write_note of the tool server notes", `"text": "buy milk"`},
			done: func(a *aTurn) bool { return slices.Equal(a.lines(calledFile), []string{"accept"}) },
			words: map[string]string{"allow": `{"action":"accept","content":null,"_meta":null}`, "refuse": `{"action":"decline","content":null,"_meta":null}`,
				"cancel": `{"action":"cancel","content":null,"_meta":null}`},
			cancels: "completed",
		},
	} {
		for how, r := range map[string]fleet.Response{"allow": {Choice: 1}, "refuse": {Choice: 2}, "cancel": {Cancel: true}} {
			t.Run(name+", "+how, func(t *testing.T) {
				a := turnRig(t)
				events := a.states()
				a.sent(tc.message, fleet.OutcomeSubmitted)
				p := a.asks(tc.says...)
				if tc.done(a) {
					t.Fatal("it was done before the answer")
				}
				r.Nonce = p.Nonce
				if got := a.answers(r, fleet.OutcomeSubmitted); strings.Contains(got.Reason, "without a nonce") {
					t.Errorf("the receipt says %q", got.Reason)
				}
				a.reads(fleet.StatusIdle)
				if tc.done(a) != (how == "allow") {
					t.Errorf("after %q done is %v", how, tc.done(a))
				}
				if got := a.lines(answersFile); len(got) != 1 || !strings.Contains(got[0], `"result":`+tc.words[how]) {
					t.Errorf("the server was told %v", got)
				}
				want := "completed"
				if how == "cancel" {
					want = tc.cancels
				}
				if got := a.lastTurn(); got != want {
					t.Errorf("the turn ended %s, want %s", got, want)
				}
				eventually(t, "the question is announced", func() bool {
					return slices.ContainsFunc(events(), func(s fleet.SessionState) bool { return s.Prompt != nil && s.Prompt.Nonce == p.Nonce })
				})
				a.sent("good morning", fleet.OutcomeSubmitted)
			})
		}
	}
}

func TestRespond_AnAnswerThatIsNoneIsRefused(t *testing.T) {
	a := turnRig(t)
	text := "yes"
	if got := a.answers(fleet.Response{Choice: 1}, fleet.OutcomeRefused); !strings.Contains(got.Reason, "waits for no approval") {
		t.Errorf("with nothing asked it says %q", got.Reason)
	}
	a.sent("try touch made", fleet.OutcomeSubmitted)
	first := a.asks("touch made").Nonce
	refused := func(nonce string) {
		t.Helper()
		before := a.journal()
		for name, r := range map[string]fleet.Response{
			"another nonce":        {Choice: 1, Nonce: "stale"},
			"a cancel with one":    {Cancel: true, Nonce: "stale"},
			"text":                 {Text: &text, Nonce: nonce},
			"choices":              {Choices: []int{1}, Nonce: nonce},
			"nothing":              {Nonce: nonce},
			"no such choice":       {Choice: 3, Nonce: nonce},
			"a choice below one":   {Choice: -1, Nonce: nonce},
			"a choice and choices": {Choice: 1, Choices: []int{1}, Nonce: nonce},
		} {
			if got := a.respond(r); got.Outcome != fleet.OutcomeRefused || got.Reason == "" {
				t.Errorf("%s was answered %+v", name, got)
			}
		}
		if a.journal() != before || a.has("made") {
			t.Error("a refused answer reached the server")
		}
	}
	refused(first)
	a.answers(fleet.Response{Choice: 2, Nonce: first}, fleet.OutcomeSubmitted)
	a.reads(fleet.StatusIdle)
	a.answers(fleet.Response{Choice: 1, Nonce: first}, fleet.OutcomeRefused)

	// The very same command, asked again, is another question.
	a.sent("try touch made", fleet.OutcomeSubmitted)
	second := a.asks("touch made").Nonce
	if second == first {
		t.Fatal("two requests have one nonce")
	}
	a.answers(fleet.Response{Choice: 1, Nonce: first}, fleet.OutcomeRefused)
	refused(second)
	if got := a.answers(fleet.Response{Choice: 1}, fleet.OutcomeSubmitted); !strings.Contains(got.Reason, "without a nonce") {
		t.Errorf("the receipt says %q", got.Reason)
	}
	a.reads(fleet.StatusIdle)
	if !a.has("made") {
		t.Error("it was allowed and not done")
	}
}

func TestRespond_TheOldestFirstAndASubAgents(t *testing.T) {
	a := turnRig(t)
	a.sent("both touch", fleet.OutcomeSubmitted)
	sub := a.asks("A sub-agent of the session asks to run a command", "touch sub")
	eventually(t, "both ask", func() bool { return strings.Count(a.journal(), "requestApproval") == 2 })
	if got := a.now().Prompt; got == nil || got.Nonce != sub.Nonce {
		t.Fatalf("the later request took its place: %+v", got)
	}
	a.answers(fleet.Response{Choice: 1, Nonce: sub.Nonce}, fleet.OutcomeSubmitted)
	eventually(t, "the next is asked", func() bool { p := a.now().Prompt; return p != nil && p.Nonce != sub.Nonce })
	own := a.asks("Codex asks to run a command", "touch own")
	a.answers(fleet.Response{Choice: 2, Nonce: sub.Nonce}, fleet.OutcomeRefused)
	a.answers(fleet.Response{Choice: 2, Nonce: own.Nonce}, fleet.OutcomeSubmitted)
	a.reads(fleet.StatusIdle)
	if !a.has("sub") || a.has("own") {
		t.Error("an answer went to the other request")
	}
}

// What nobody can be shown is answered at once, or it would hold its turn.
func TestRespond_AnyOtherRequestIsRefusedAtOnce(t *testing.T) {
	a := turnRig(t)
	for method, want := range map[string]string{
		askCommand:                           `"decision":"decline"`, // it names no command
		askTool:                              `"action":"decline"`,   // a tool server's own question
		"item/tool/requestUserInput":         `"code":-32601`,
		"item/permissions/requestApproval":   `"code":-32601`,
		"account/chatgptAuthTokens/refresh":  `"code":-32601`,
		"a request that is not known of yet": `"code":-32601`,
	} {
		before := len(a.lines(answersFile))
		a.sent("ask "+method, fleet.OutcomeSubmitted)
		a.reads(fleet.StatusIdle)
		if got := a.lines(answersFile); len(got) != before+1 || !strings.Contains(got[before], want) {
			t.Errorf("%s was answered %v", method, got[before:])
		}
	}
}

// Where nobody is asked, nothing waits.
func TestRespond_OtherModesDoNotAsk(t *testing.T) {
	a := turnRig(t, func(_ *Config, s *fleet.SessionSpec) { s.PermissionMode = fleet.PermissionModeBypass })
	a.sent("try touch made", fleet.OutcomeSubmitted)
	a.reads(fleet.StatusIdle)
	if !a.has("made") || a.lines(answersFile) != nil {
		t.Error("the command did not run by itself")
	}
}

func TestSend_WhileAPersonIsAskedNothingIsWritten(t *testing.T) {
	a := turnRig(t)
	a.sent("try touch made", fleet.OutcomeSubmitted)
	p := a.asks()
	got := a.sent("one more thing", fleet.OutcomeRefused)
	if !got.ClearsByItself {
		t.Errorf("the service would not hold the message: %+v", got)
	}
	if len(a.calls("one more thing")) != 0 || strings.Contains(a.journal(), "one more thing") {
		t.Error("it was written")
	}
	a.answers(fleet.Response{Choice: 1, Nonce: p.Nonce}, fleet.OutcomeSubmitted)
	a.sent("one more thing", fleet.OutcomeSubmitted)
	if n := len(a.asked("one more thing")); n != 1 {
		t.Errorf("it was read %d times", n)
	}
}

func TestInterrupt_WithARequestPending(t *testing.T) {
	for _, message := range []string{"try touch made", "edit made", `tool {"name":"write_note","arguments":{}}`} {
		t.Run(message, func(t *testing.T) {
			a := turnRig(t)
			a.sent(message, fleet.OutcomeSubmitted)
			p := a.asks()
			if ack := a.interrupt(); ack.Note != "" {
				t.Errorf("the interrupt says %q", ack.Note)
			}
			a.reads(fleet.StatusIdle)
			if got := a.lastTurn(); got != "interrupted" {
				t.Errorf("the turn ended %s", got)
			}
			a.answers(fleet.Response{Choice: 1, Nonce: p.Nonce}, fleet.OutcomeRefused)
			if a.has("made") || a.lines(answersFile) != nil {
				t.Error("what was stopped was answered or done")
			}
			// The session is usable: it reads a message, and asks and is answered again.
			a.sent("good morning", fleet.OutcomeSubmitted)
			a.reads(fleet.StatusIdle)
			a.sent("try touch later", fleet.OutcomeSubmitted)
			next := a.asks("touch later")
			if next.Nonce == p.Nonce {
				t.Error("the next request has the nonce of the stopped one")
			}
			a.answers(fleet.Response{Choice: 1, Nonce: next.Nonce}, fleet.OutcomeSubmitted)
			a.reads(fleet.StatusIdle)
			if !a.has("later") {
				t.Error("the command that was allowed did not run")
			}
		})
	}
}

// An interrupt is of the session's own turn. A sub-agent's request stays, is said, and can
// still be answered.
func TestInterrupt_WithASubAgentsRequestPending(t *testing.T) {
	a := turnRig(t)
	a.sent("both touch", fleet.OutcomeSubmitted)
	a.asks("touch sub")
	eventually(t, "both ask", func() bool { return strings.Count(a.journal(), "requestApproval") == 2 })
	if ack := a.interrupt(); !strings.Contains(ack.Note, "sub-agent") {
		t.Errorf("the interrupt says %q", ack.Note)
	}
	if ack := a.interrupt(); !strings.Contains(ack.Note, "sub-agent") {
		t.Errorf("the second interrupt says %q", ack.Note)
	}
	a.answers(fleet.Response{Choice: 2, Nonce: a.asks("touch sub").Nonce}, fleet.OutcomeSubmitted)
	a.reads(fleet.StatusIdle)
	a.sent("good morning", fleet.OutcomeSubmitted)
	if a.has("sub") || a.has("own") {
		t.Error("a command ran that nobody allowed")
	}
}

func TestRestart_ARequestIsStillAsked(t *testing.T) {
	for name, asked := range map[string]bool{"asked before": true, "asked while the service is down": false} {
		t.Run(name, func(t *testing.T) {
			a := turnRig(t)
			a.file(deafFile, true)
			a.sent("try touch made", fleet.OutcomeSubmitted)
			before := ""
			if asked {
				a.file(deafFile, false)
				before = a.asks("touch made").Nonce
			}
			a.down()
			if !asked {
				a.file(deafFile, false)
				eventually(t, "it asks", func() bool { return strings.Contains(a.journal(), "requestApproval") })
			}
			a.up()
			p := a.asks("touch made")
			if asked && p.Nonce != before {
				t.Error("the nonce did not outlast the restart")
			}
			time.Sleep(50 * time.Millisecond)
			if got := a.lines(answersFile); got != nil {
				t.Fatalf("somebody answered %v", got)
			}
			a.answers(fleet.Response{Choice: 1, Nonce: p.Nonce}, fleet.OutcomeSubmitted)
			a.reads(fleet.StatusIdle)
			if !a.has("made") || len(a.asked("try touch made")) != 1 || len(a.lines(answersFile)) != 1 {
				t.Errorf("it was answered %v", a.lines(answersFile))
			}
		})
	}
}

// One that was answered before the restart is not asked again, nor answered again.
func TestRestart_AnAnsweredRequest(t *testing.T) {
	a := turnRig(t)
	a.sent("try touch made; until test -e go; do sleep 0.02; done", fleet.OutcomeSubmitted)
	a.answers(fleet.Response{Choice: 1, Nonce: a.asks().Nonce}, fleet.OutcomeSubmitted)
	eventually(t, "it runs", func() bool { return a.has("made") })
	a.down()
	a.up()
	a.reads(fleet.StatusWorking)
	a.answers(fleet.Response{Choice: 2}, fleet.OutcomeRefused)
	a.file("go", true)
	a.reads(fleet.StatusIdle)
	if got := a.lines(answersFile); len(got) != 1 {
		t.Errorf("it was answered %v", got)
	}
}

// Two people answer at once: one answer counts, and the other is told so.
func TestRespond_TwoAtOnce(t *testing.T) {
	a := turnRig(t)
	a.sent("try touch made", fleet.OutcomeSubmitted)
	p := a.asks()
	got := make(chan fleet.DeliveryReceipt)
	for _, choice := range []int{1, 2} {
		go func() {
			r, _ := a.d.Respond(t.Context(), fleet.Request{}, a.s.SessionRef, fleet.Response{Choice: choice, Nonce: p.Nonce})
			got <- r
		}()
	}
	outcomes := []fleet.Outcome{(<-got).Outcome, (<-got).Outcome}
	slices.Sort(outcomes)
	if !slices.Equal(outcomes, []fleet.Outcome{fleet.OutcomeRefused, fleet.OutcomeSubmitted}) || len(a.lines(answersFile)) != 1 {
		t.Errorf("they were answered %v, and the server was told %v", outcomes, a.lines(answersFile))
	}
}

// The service's own way: a message sent meanwhile is held and arrives after the answer.
func TestRoutes_AnApprovalIsAnsweredAndAMessageIsHeld(t *testing.T) {
	r, cfg := sessionRig(t)
	svc := withCredentials(t, r, &cfg)
	c := serveAs(t, cfg, svc)
	svc.StartHolds()
	c.signIn(r, "one@example.test")
	cwd := t.TempDir()
	var s fleet.Session
	c.call("POST", "/v1/machines/testbox/sessions", `{"cwd":"`+cwd+`","runtime":"codex","sandbox":{}}`, 201, &s)
	path := "/v1/machines/testbox/sessions/" + s.ID
	t.Cleanup(func() { c.call("DELETE", path, "", 202, nil) })
	one := &aTurn{t: t, cwd: cwd}

	var got fleet.DeliveryReceipt
	c.call("POST", path+"/input", `{"text":"try touch made"}`, 200, &got)
	read := func() (at fleet.Session) { c.call("GET", path, "", 200, &at); return at }
	eventually(t, "it is asked", func() bool { return read().State.Prompt != nil })
	p := read().State.Prompt
	c.call("POST", path+"/input", `{"text":"one more thing"}`, 200, &got)
	if got.Outcome != fleet.OutcomeDeferred || len(one.calls("one more thing")) != 0 {
		t.Errorf("while a person is asked a message is answered %+v", got)
	}
	c.call("POST", path+"/respond", `{"choice":1,"nonce":"stale"}`, 200, &got)
	if got.Outcome != fleet.OutcomeRefused || one.has("made") {
		t.Errorf("a stale nonce is answered %+v", got)
	}
	c.call("POST", path+"/respond", `{"choice":1,"nonce":"`+p.Nonce+`"}`, 200, &got)
	if got.Outcome != fleet.OutcomeSubmitted {
		t.Errorf("the answer is answered %+v", got)
	}
	eventually(t, "the held message is read", func() bool { return strings.Count(strings.Join(one.lines(modelFile), " "), "one more thing") == 1 })
	if !one.has("made") {
		t.Error("the command did not run")
	}
}
