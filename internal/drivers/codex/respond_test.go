//go:build linux || darwin

package codex

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/keeper"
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
		!slices.Equal(p.Options, []string{"Refuse", "Allow"}) || st.Since == nil {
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
		for how, r := range map[string]fleet.Response{"allow": {Choice: 2}, "refuse": {Choice: 1}, "cancel": {Cancel: true}} {
			t.Run(name+", "+how, func(t *testing.T) {
				a := turnRig(t)
				events := a.states()
				a.sent(tc.message, fleet.OutcomeSubmitted)
				p := a.asks(tc.says...)
				if tc.done(a) {
					t.Fatal("it was done before the answer")
				}
				r.Nonce = p.Nonce
				a.answers(r, fleet.OutcomeSubmitted)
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
	if got := a.answers(fleet.Response{Cancel: true}, fleet.OutcomeRefused); !strings.Contains(got.Reason, "waits for no approval") {
		t.Errorf("with nothing asked it says %q", got.Reason)
	}
	a.sent("try touch made", fleet.OutcomeSubmitted)
	first := a.asks("touch made").Nonce
	refused := func(nonce string) {
		t.Helper()
		before := a.replies()
		for name, r := range map[string]fleet.Response{
			"another nonce":         {Choice: 2, Nonce: "stale"},
			"a cancel with one":     {Cancel: true, Nonce: "stale"},
			"a choice and no nonce": {Choice: 2},
			"a refusal and none":    {Choice: 1},
			"text":                  {Text: &text, Nonce: nonce},
			"choices":               {Choices: []int{1}, Nonce: nonce},
			"nothing":               {Nonce: nonce},
			"no such choice":        {Choice: 3, Nonce: nonce},
			"a choice below one":    {Choice: -1, Nonce: nonce},
			"a choice and choices":  {Choice: 2, Choices: []int{2}, Nonce: nonce},
		} {
			if got := a.respond(r); got.Outcome != fleet.OutcomeRefused || got.Reason == "" {
				t.Errorf("%s was answered %+v", name, got)
			}
		}
		if got := a.replies(); !slices.Equal(got, before) || a.has("made") {
			t.Errorf("a refused answer reached the server: it had %q and has %q", before, got)
		}
	}
	refused(first)
	had := len(a.replies())
	a.answers(fleet.Response{Choice: 1, Nonce: first}, fleet.OutcomeSubmitted)
	a.reads(fleet.StatusIdle)
	if got := a.replies(); len(got) != had+1 {
		t.Errorf("one answer was sent and the journal has %q after %d", got, had)
	}
	a.answers(fleet.Response{Choice: 2, Nonce: first}, fleet.OutcomeRefused)

	// The very same command, asked again, is another question.
	a.sent("try touch made", fleet.OutcomeSubmitted)
	second := a.asks("touch made").Nonce
	if second == first {
		t.Fatal("two requests have one nonce")
	}
	a.answers(fleet.Response{Choice: 2, Nonce: first}, fleet.OutcomeRefused)
	refused(second)
	a.answers(fleet.Response{Choice: 2, Nonce: second}, fleet.OutcomeSubmitted)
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
	a.answers(fleet.Response{Choice: 2, Nonce: sub.Nonce}, fleet.OutcomeSubmitted)
	eventually(t, "the next is asked", func() bool { p := a.now().Prompt; return p != nil && p.Nonce != sub.Nonce })
	own := a.asks("Codex asks to run a command", "touch own")
	a.answers(fleet.Response{Choice: 1, Nonce: sub.Nonce}, fleet.OutcomeRefused)
	a.answers(fleet.Response{Choice: 1, Nonce: own.Nonce}, fleet.OutcomeSubmitted)
	a.reads(fleet.StatusIdle)
	if !a.has("sub") || a.has("own") {
		t.Error("an answer went to the other request")
	}
}

// The same choice sent twice must not allow a request that nobody read.
func TestRespond_AChoiceNeedsTheNonce(t *testing.T) {
	a := turnRig(t)
	a.sent("both touch", fleet.OutcomeSubmitted)
	first := a.asks("touch sub").Nonce
	eventually(t, "both ask", func() bool { return strings.Count(a.journal(), "requestApproval") == 2 })
	for range 2 {
		if got := a.answers(fleet.Response{Choice: 2}, fleet.OutcomeRefused); !strings.Contains(got.Reason, "nonce") {
			t.Errorf("it was refused with %q", got.Reason)
		}
	}
	for range 2 {
		a.respond(fleet.Response{Choice: 2, Nonce: first})
	}
	a.answers(fleet.Response{Cancel: true}, fleet.OutcomeSubmitted) // it needs none: it allows nothing
	a.reads(fleet.StatusIdle)
	if !a.has("sub") || a.has("own") {
		t.Error("a request was allowed that nobody read")
	}
}

// The files of a change can become known after its request. An answer to the text without
// them is to another question, and the new one is announced.
func TestRespond_TheTextChanges(t *testing.T) {
	a := turnRig(t)
	events := a.states()
	a.file(lateItemFile, true)
	a.sent("edit made", fleet.OutcomeSubmitted)
	a.reads(fleet.StatusWaitingInput)
	before := a.now().Prompt
	if !slices.Equal(before.Options, []string{"Refuse"}) || !strings.Contains(before.Question, "did not say which") {
		t.Fatalf("without its files it asks %+v", before)
	}
	a.file(lateItemFile, false)
	eventually(t, "the files are said", func() bool { return strings.Contains(a.now().Prompt.Question, "/made") })
	p := a.asks("add ", "/made")
	a.answers(fleet.Response{Choice: 2, Nonce: before.Nonce}, fleet.OutcomeRefused)
	eventually(t, "the new text is announced", func() bool {
		return slices.ContainsFunc(events(), func(s fleet.SessionState) bool { return s.Prompt != nil && s.Prompt.Nonce == p.Nonce })
	})
	a.answers(fleet.Response{Choice: 2, Nonce: p.Nonce}, fleet.OutcomeSubmitted)
	a.reads(fleet.StatusIdle)
	if !a.has("made") {
		t.Error("it was allowed and not done")
	}
}

// A change can become another one while a person is asked. The answer to the old text counts
// for nothing, and the new one is announced.
func TestRespond_ThePatchChanges(t *testing.T) {
	a := turnRig(t)
	events := a.states()
	a.sent("edit made", fleet.OutcomeSubmitted)
	seen := a.asks("a new line")
	for _, changes := range []string{
		`[{"path":"/w/made","kind":{"type":"add"},"diff":"another line"}]`,
		`[{"path":"/w/made","kind":{"type":"add"},"diff":"another line"},{"path":"/w/more","kind":{"type":"delete"},"diff":""}]`,
	} {
		a.file(patchFile, true, changes)
		eventually(t, "the question is another one", func() bool { return a.now().Prompt.Nonce != seen.Nonce })
		p := a.asks("another line")
		if strings.Contains(p.Question, "a new line") || strings.Contains(changes, "/w/more") != strings.Contains(p.Question, "delete /w/more") {
			t.Errorf("after %s it asks\n%s", changes, p.Question)
		}
		a.answers(fleet.Response{Choice: 2, Nonce: seen.Nonce}, fleet.OutcomeRefused)
		eventually(t, "the new text is announced", func() bool {
			return slices.ContainsFunc(events(), func(s fleet.SessionState) bool { return s.Prompt != nil && s.Prompt.Nonce == p.Nonce })
		})
		seen = p
	}
	if a.has("made") || a.lines(answersFile) != nil {
		t.Fatal("an answer to an old text was sent")
	}
	// A change that cannot be read leaves nothing to allow.
	a.file(patchFile, true, `[{"path":7}]`)
	eventually(t, "it can only be refused", func() bool { return slices.Equal(a.now().Prompt.Options, []string{"Refuse"}) })
	a.answers(fleet.Response{Choice: 2, Nonce: a.now().Prompt.Nonce}, fleet.OutcomeRefused)
	a.answers(fleet.Response{Choice: 1, Nonce: a.now().Prompt.Nonce}, fleet.OutcomeSubmitted)
	a.reads(fleet.StatusIdle)
	if a.has("made") {
		t.Error("it was refused and done")
	}
}

// What is not shown in full cannot be allowed, whatever is chosen.
func TestRespond_APartialTextIsOnlyRefused(t *testing.T) {
	a := turnRig(t)
	a.sent("try touch made # "+strings.Repeat("x", askTextMax), fleet.OutcomeSubmitted)
	a.reads(fleet.StatusWaitingInput)
	p := a.now().Prompt
	if !slices.Equal(p.Options, []string{"Refuse"}) || !strings.HasSuffix(p.Question, "It can only be refused here: the command is not shown in full.") {
		t.Fatalf("it offers %v and ends %q", p.Options, p.Question[len(p.Question)-80:])
	}
	before := a.replies()
	a.answers(fleet.Response{Choice: 2, Nonce: p.Nonce}, fleet.OutcomeRefused)
	if !slices.Equal(a.replies(), before) || a.lines(answersFile) != nil {
		t.Error("the choice that allows a whole text was sent for a partial one")
	}
	got := a.answers(fleet.Response{Choice: 1, Nonce: p.Nonce}, fleet.OutcomeSubmitted)
	a.reads(fleet.StatusIdle)
	if said := a.lines(answersFile); len(said) != 1 || !strings.Contains(said[0], "decline") || !strings.Contains(got.Reason, "Refuse") || a.has("made") {
		t.Errorf("choice 1 was answered %q and sent as %v", got.Reason, said)
	}
}

// The caller of an answer has left when the keeper says that it did not pass it on.
func TestRespond_AnAnswerThatWasNotPassedOn(t *testing.T) {
	a := turnRig(t)
	a.sent("try touch made", fleet.OutcomeSubmitted)
	p := a.asks()
	s := a.d.find(a.s.ID)
	s.mu.Lock()
	l := s.link
	s.view.asking().given = &given{line: 77}
	s.mu.Unlock()
	a.answers(fleet.Response{Choice: 2, Nonce: p.Nonce}, fleet.OutcomeRefused)
	a.d.fold(s, l, keeper.Frame{K: frameResult, ID: "another-r-78", Error: "blocked"}, nil)
	a.answers(fleet.Response{Choice: 2, Nonce: p.Nonce}, fleet.OutcomeRefused)
	a.d.fold(s, l, keeper.Frame{K: frameResult, ID: "tag-r-77", Error: "blocked"}, nil)
	a.answers(fleet.Response{Choice: 2, Nonce: p.Nonce}, fleet.OutcomeSubmitted)
	a.reads(fleet.StatusIdle)
	if !a.has("made") {
		t.Error("it was allowed and not done")
	}
}

// The numbers of lines begin again on every link, so an answer is told from the one that was
// not passed on by itself, and not by its number.
func TestRespond_TwoAnswersOfOneNumber(t *testing.T) {
	a := turnRig(t)
	s := a.d.find(a.s.ID)
	id := json.RawMessage(`0`)
	request, first, second := &ask{ID: id, Shown: true, Rows: []string{"run a command"}}, &given{line: 5}, &given{line: 5}
	s.mu.Lock()
	s.view.Asks = []*ask{request}
	request.given = first
	s.view.notPassedOn(5)
	request.given = second
	s.mu.Unlock()
	if got := a.d.settledAs(t.Context(), s, request, first, "chose option 1"); got.Outcome != fleet.OutcomeRefused {
		t.Errorf("the one that was not passed on is %s: %s", got.Outcome, got.Reason)
	}
	if got := a.d.settledAs(t.Context(), s, request, second, "chose option 2"); got.Outcome != fleet.OutcomeUnknown {
		t.Errorf("the one on its way is %s: %s", got.Outcome, got.Reason)
	}
	s.mu.Lock()
	s.view.answeredAsk(id)
	s.view.resolvedAsk(id)
	s.mu.Unlock()
	if got := a.d.settledAs(t.Context(), s, request, second, "chose option 2"); got.Outcome != fleet.OutcomeSubmitted {
		t.Errorf("the one that was taken is %s: %s", got.Outcome, got.Reason)
	}
	if got := a.d.settledAs(t.Context(), s, request, &given{line: 6}, "chose option 1"); got.Outcome != fleet.OutcomeUnknown {
		t.Errorf("one from before is %s: %s", got.Outcome, got.Reason)
	}
}

// A request ends with its server, and the next server numbers its own from 0 again. An
// answer to the old one is not one to the new one, although both ask the same.
func TestResume_ARequestEndsWithItsServer(t *testing.T) {
	a := turnRig(t)
	a.sent("try touch made", fleet.OutcomeSubmitted)
	old, before := a.asks("touch made"), a.server()
	a.killServer()
	a.runs(before)
	if st := a.now(); st.Prompt != nil || st.LastTurn == nil || st.LastTurn.Outcome != "interrupted" {
		t.Errorf("it comes back as %+v", st)
	}
	yes := fleet.Response{Choice: 2, Nonce: old.Nonce}
	a.answers(yes, fleet.OutcomeRefused)
	a.sent("try touch made", fleet.OutcomeSubmitted)
	p := a.asks("touch made")
	if p.Question != old.Question || p.Nonce == old.Nonce {
		t.Errorf("the new request asks %q with the nonce %s, and the old one was %s", p.Question, p.Nonce, old.Nonce)
	}
	a.answers(yes, fleet.OutcomeRefused)
	if a.has("made") || a.lines(answersFile) != nil {
		t.Fatal("the answer to the old request was taken for the new one")
	}
	a.answers(fleet.Response{Choice: 2, Nonce: p.Nonce}, fleet.OutcomeSubmitted)
	a.reads(fleet.StatusIdle)
	if !a.has("made") {
		t.Error("it was allowed and not done")
	}
}

// A request in the part of the journal that is gone cannot be answered. The state says so,
// and an interrupt gets the session back.
func TestRestart_ARequestLostInAGap(t *testing.T) {
	a := turnRig(t)
	a.sent("try touch made", fleet.OutcomeSubmitted)
	a.asks()
	a.down()
	a.trim()
	a.up()
	a.reads(fleet.StatusWorking)
	if st := a.now(); !strings.Contains(st.Evidence, "may have been lost") || !strings.Contains(st.Evidence, "interrupt") {
		t.Errorf("the state says %q", st.Evidence)
	}
	a.interrupt()
	a.reads(fleet.StatusIdle)
	a.sent("hold on", fleet.OutcomeSubmitted)
	if st := a.now(); st.Status != fleet.StatusWorking || strings.Contains(st.Evidence, "lost") {
		t.Errorf("the next turn reads %s: %q", st.Status, st.Evidence)
	}
}

// A sub-agent's request can wait while no turn of the session runs. When it is lost, the
// state says so until a turn starts or an interrupt is answered, also over a restart. A
// sub-agent that still waits for it works, so the state says that too.
func TestRestart_ASubAgentsRequestLostInAGap(t *testing.T) {
	turn := func(a *aTurn) { a.sent("hold on", fleet.OutcomeSubmitted); a.finish() }
	interrupt := func(a *aTurn) { a.interrupt() }
	for name, tc := range map[string]struct {
		refused, waits bool
		status, after  fleet.Status
		end            func(a *aTurn)
	}{
		"a sub-agent waits, a turn":        {false, true, fleet.StatusWorking, fleet.StatusWorking, turn},
		"a sub-agent waits, an interrupt":  {false, true, fleet.StatusWorking, fleet.StatusIdle, interrupt},
		"it has ended, a turn":             {false, false, fleet.StatusIdle, fleet.StatusIdle, turn},
		"refused by a limit, a turn":       {true, false, fleet.StatusQuotaBlocked, fleet.StatusQuotaBlocked, turn}, // which nothing answers, so the refusal stays
		"refused by a limit, an interrupt": {true, false, fleet.StatusQuotaBlocked, fleet.StatusQuotaBlocked, interrupt},
	} {
		t.Run(name, func(t *testing.T) {
			a := turnRig(t)
			if tc.refused {
				a.sent("plan use 1; limit codex 5h=100; refused", fleet.OutcomeSubmitted)
				a.reads(tc.status)
				// The view is saved after the state says so, and not once the next turn
				// has begun. The journal is dropped below, so only a save holds the refusal.
				refused := a.d.find(a.s.ID)
				eventually(t, "the refusal is written down", func() bool { v := refused.record().View; return v != nil && v.Refused != nil })
			}
			a.sent("spawnask touch sub", fleet.OutcomeSubmitted)
			a.asks("touch sub")
			a.down()
			gone := a.trim()
			if !tc.waits { // the sub-agent gives up while nobody reads
				a.file(subFinishFile, true)
				eventually(t, "it has given up", func() bool { return !thereIs(filepath.Join(a.cwd, subFinishFile)) })
			}
			says := func(status fleet.Status, want bool) {
				t.Helper()
				var last fleet.SessionState
				defer func() {
					if t.Failed() {
						t.Logf("the state was %s: %s", last.Status, last.Evidence)
					}
				}()
				eventually(t, "the session is "+string(status)+", with the sentence or without", func() bool {
					st := a.now()
					last = st
					return st.Status == status && strings.Contains(st.Evidence, "sub-agent's request that waits for an answer may have been lost") == want
				})
			}
			a.up()
			says(tc.status, true)
			a.down()
			a.up()
			says(tc.status, true)
			tc.end(a)
			says(tc.after, false)
			if tc.after == fleet.StatusWorking {
				return // a view is saved only when nothing works
			}
			saved := a.d.find(a.s.ID)
			// The view saved before the gap says none of it either, so wait for one past it.
			eventually(t, "it is written down", func() bool { r := saved.record(); return r.Cursor >= gone && r.View != nil && !r.View.Torn })
			a.down()
			a.up()
			// A restart reads the journal from the last save, so a gap is not said again.
			says(tc.after, false)
		})
	}
}

// A sub-agent's turn can end and an interrupt be answered before a save is due after a
// gap. The view then says of the gap what the one saved before it said, no turn of the
// session has ended since, and it is still to be written down.
func TestRestart_AGapIsSavedAfterAnInterruptHasEndedWhatItSaid(t *testing.T) {
	a := turnRig(t)
	a.sent("good morning", fleet.OutcomeSubmitted)
	a.reads(fleet.StatusIdle)
	s := a.d.find(a.s.ID)
	eventually(t, "the turn is written down", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.rec.View != nil && s.rec.View.Last != nil && s.view.Last != nil && s.rec.View.Last.ID == s.view.Last.ID
	})
	// As the watcher finds it when all of that happened between two of its looks.
	s.mu.Lock()
	through := s.view.Seq + 1
	s.view.apply(keeper.Frame{K: frameDrop, Through: through}, nil)
	s.view.Torn, s.view.Blind, s.view.unlisted = false, false, false
	s.mu.Unlock()
	s.wake()
	eventually(t, "it is written down", func() bool { return s.record().Cursor == through })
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
	a.answers(fleet.Response{Choice: 2, Nonce: p.Nonce}, fleet.OutcomeSubmitted)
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
			a.answers(fleet.Response{Choice: 2, Nonce: p.Nonce}, fleet.OutcomeRefused)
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
			a.answers(fleet.Response{Choice: 2, Nonce: next.Nonce}, fleet.OutcomeSubmitted)
			a.reads(fleet.StatusIdle)
			if !a.has("later") {
				t.Error("the command that was allowed did not run")
			}
		})
	}
}

// An interrupt ends a sub-agent's request with its turn: it is gone, and its nonce is
// refused.
func TestInterrupt_WithASubAgentsRequestPending(t *testing.T) {
	for name, message := range map[string]string{"beside the session's own": "both touch", "when only the sub-agent works": "spawnask touch sub"} {
		t.Run(name, func(t *testing.T) {
			a := turnRig(t)
			a.sent(message, fleet.OutcomeSubmitted)
			p := a.asks("touch sub")
			if name == "beside the session's own" {
				eventually(t, "both ask", func() bool { return strings.Count(a.journal(), "requestApproval") == 2 })
				p = a.asks("touch sub")
			}
			if ack := a.interrupt(); ack.Note != "" {
				t.Errorf("the interrupt says %q", ack.Note)
			}
			a.reads(fleet.StatusIdle)
			a.answers(fleet.Response{Choice: 2, Nonce: p.Nonce}, fleet.OutcomeRefused)
			a.sent("good morning", fleet.OutcomeSubmitted)
			a.reads(fleet.StatusIdle)
			if a.has("sub") || a.has("own") || a.lines(answersFile) != nil {
				t.Error("what was stopped was answered or done")
			}
		})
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
			a.answers(fleet.Response{Choice: 2, Nonce: p.Nonce}, fleet.OutcomeSubmitted)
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
	a.answers(fleet.Response{Choice: 2, Nonce: a.asks().Nonce}, fleet.OutcomeSubmitted)
	eventually(t, "it runs", func() bool { return a.has("made") })
	a.down()
	a.up()
	a.reads(fleet.StatusWorking)
	a.answers(fleet.Response{Cancel: true}, fleet.OutcomeRefused)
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
	c.call("POST", path+"/respond", `{"choice":2,"nonce":"stale"}`, 200, &got)
	if got.Outcome != fleet.OutcomeRefused || one.has("made") {
		t.Errorf("a stale nonce is answered %+v", got)
	}
	c.call("POST", path+"/respond", `{"choice":2,"nonce":"`+p.Nonce+`"}`, 200, &got)
	if got.Outcome != fleet.OutcomeSubmitted {
		t.Errorf("the answer is answered %+v", got)
	}
	eventually(t, "the held message is read", func() bool { return strings.Count(strings.Join(one.lines(modelFile), " "), "one more thing") == 1 })
	if !one.has("made") {
		t.Error("the command did not run")
	}
}
