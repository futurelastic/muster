package acp

import (
	"slices"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
)

func respond(t *testing.T, d *Driver, s fleet.Session, resp fleet.Response) fleet.DeliveryReceipt {
	t.Helper()
	receipt, err := d.Respond(t.Context(), fleet.Request{}, s.SessionRef, resp)
	must(t, err)
	return receipt
}

// asked waits until the session asks a question that says all of it.
func asked(t *testing.T, d *Driver, s fleet.Session, says ...string) *fleet.SessionPrompt {
	t.Helper()
	var p *fleet.SessionPrompt
	eventually(t, "the question about "+strings.Join(says, ", "), func() bool {
		st := stateOf(t, d, s)
		p = st.Prompt
		return st.Status == fleet.StatusWaitingInput && p != nil &&
			!slices.ContainsFunc(says, func(part string) bool { return !strings.Contains(p.Question, part) })
	})
	return p
}

func TestRespond_BothAnswers(t *testing.T) {
	r, cfg := sessionRig(t)
	d := open(t, cfg)
	if got := d.Capabilities().Respond; got == nil || !slices.Equal(got.Kinds, []fleet.PromptKind{fleet.PromptToolPermission}) || got.Unclassified {
		t.Errorf("the runtime declares %+v", got)
	}
	s := mustCreate(t, d, in(t.TempDir()))
	mustQueue(t, d, s, "ASK")
	p := asked(t, d, s, "make t1")
	receipt := respond(t, d, s, fleet.Response{Choice: 1, Nonce: p.Nonce})
	if receipt.Outcome != fleet.OutcomeQueued || !strings.Contains(receipt.Reason, "chose option 1 (Allow once)") {
		t.Errorf("the answer got %+v", receipt)
	}
	// The receipt is after the journal holds the answer: the question is gone.
	if st := stateOf(t, d, s); st.Prompt != nil {
		t.Errorf("after the receipt the state is %+v", st)
	}
	if st := waitStatus(t, d, s, fleet.StatusIdle); st.LastTurn != nil {
		t.Errorf("the turn ended %+v", st.LastTurn)
	}

	mustQueue(t, d, s, "ASK")
	p = asked(t, d, s, "make t1")
	if receipt := respond(t, d, s, fleet.Response{Cancel: true, Nonce: p.Nonce}); receipt.Outcome != fleet.OutcomeQueued {
		t.Errorf("the cancel got %+v", receipt)
	}
	waitStatus(t, d, s, fleet.StatusIdle)
	if got := r.answers(); !slices.Equal(got, []string{"selected once", "cancelled"}) {
		t.Errorf("the agent was answered %q", got)
	}
}

func TestRespond_WhatIsNotWritten(t *testing.T) {
	r, cfg := sessionRig(t)
	d := open(t, cfg)
	s := mustCreate(t, d, in(t.TempDir()))
	refusedWith := func(name string, resp fleet.Response, says string) {
		t.Helper()
		receipt := respond(t, d, s, resp)
		if receipt.Outcome != fleet.OutcomeRefused || receipt.ClearsByItself || !strings.Contains(receipt.Reason, says) {
			t.Errorf("%s answered %+v", name, receipt)
		}
	}
	refusedWith("with nothing asked", fleet.Response{Choice: 1, Nonce: "n"}, "waits for no permission request")

	mustQueue(t, d, s, "ASK")
	p := asked(t, d, s, "make t1")
	text := "yes"
	for name, c := range map[string]struct {
		resp fleet.Response
		says string
	}{
		"a stale nonce":          {fleet.Response{Choice: 1, Nonce: "stale"}, "has changed"},
		"a stale cancel":         {fleet.Response{Cancel: true, Nonce: "stale"}, "has changed"},
		"a choice with no nonce": {fleet.Response{Choice: 1}, "needs the nonce"},
		"no choice at all":       {fleet.Response{Nonce: p.Nonce}, "highlights nothing"},
		"a text":                 {fleet.Response{Text: &text, Nonce: p.Nonce}, "no text"},
		"choices":                {fleet.Response{Choices: []int{1}, Nonce: p.Nonce}, "no text"},
		"a choice out of range":  {fleet.Response{Choice: 3, Nonce: p.Nonce}, "has 2 option(s): Allow once, Reject"},
		"a choice below range":   {fleet.Response{Choice: -1, Nonce: p.Nonce}, "has 2 option(s)"},
	} {
		refusedWith(name, c.resp, c.says)
	}
	if got := r.answers(); len(got) != 0 {
		t.Fatalf("the agent was answered %q", got)
	}
	if again := asked(t, d, s, "make t1"); again.Nonce != p.Nonce {
		t.Errorf("the nonce moved from %q to %q", p.Nonce, again.Nonce)
	}
	// The interrupt answers it, and then the next message is answered.
	_, err := d.Interrupt(t.Context(), fleet.Request{}, s.SessionRef)
	must(t, err)
	waitStatus(t, d, s, fleet.StatusIdle)
	refusedWith("after the interrupt", fleet.Response{Choice: 1, Nonce: p.Nonce}, "waits for no permission request")
	mustQueue(t, d, s, "next")
	waitStatus(t, d, s, fleet.StatusIdle)
	if got := r.answers(); !slices.Equal(got, []string{"cancelled"}) {
		t.Errorf("the agent was answered %q", got)
	}
	mustClose(t, d, s)
	if _, err := d.Respond(t.Context(), fleet.Request{}, s.SessionRef, fleet.Response{Cancel: true}); err == nil {
		t.Error("a closed session took an answer")
	} else if kind, _ := kindOf(err); kind != fleet.ErrorNotFound {
		t.Errorf("a closed session answered %v", err)
	}
}

func TestRespond_TwoRequestsOneAtATime(t *testing.T) {
	r, cfg := sessionRig(t)
	d := open(t, cfg)
	s := mustCreate(t, d, in(t.TempDir()))
	mustQueue(t, d, s, "ASK2")
	first := asked(t, d, s, "make t1")
	respond(t, d, s, fleet.Response{Choice: 2, Nonce: first.Nonce})
	second := asked(t, d, s, "make t3")
	// The answer to the first, sent again, does not reach the second.
	if receipt := respond(t, d, s, fleet.Response{Choice: 2, Nonce: first.Nonce}); receipt.Outcome != fleet.OutcomeRefused {
		t.Errorf("the first answer again got %+v", receipt)
	}
	respond(t, d, s, fleet.Response{Choice: 1, Nonce: second.Nonce})
	waitStatus(t, d, s, fleet.StatusIdle)
	if got := r.answers(); !slices.Equal(got, []string{"selected reject", "selected once"}) {
		t.Errorf("the agent was answered %q", got)
	}
}

func TestRespond_AcrossARestartOfTheService(t *testing.T) {
	r, cfg := sessionRig(t)
	d := open(t, cfg)
	s := mustCreate(t, d, in(t.TempDir()))
	mustQueue(t, d, s, "ASK")
	before := asked(t, d, s, "make t1")
	must(t, d.Shutdown())
	d = open(t, cfg)
	after := asked(t, d, s, "make t1")
	if after.Nonce != before.Nonce || after.Question != before.Question {
		t.Errorf("the question was %+v and is %+v", before, after)
	}
	if receipt := respond(t, d, s, fleet.Response{Choice: 1, Nonce: before.Nonce}); receipt.Outcome != fleet.OutcomeQueued {
		t.Errorf("the answer got %+v", receipt)
	}
	if st := waitStatus(t, d, s, fleet.StatusIdle); st.LastTurn != nil {
		t.Errorf("the turn ended %+v", st.LastTurn)
	}
	if got := r.answers(); !slices.Equal(got, []string{"selected once"}) || len(r.starts()) != 1 {
		t.Errorf("the agent was answered %q over %d starts", got, len(r.starts()))
	}
}
