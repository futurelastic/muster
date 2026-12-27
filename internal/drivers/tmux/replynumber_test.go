package tmux

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/delivery/modclient/modtest"
	"github.com/futurelastic/muster/internal/driver"
)

// muster #638 on the terminal runtime.

func TestSend_LabelCarriesTheNumber(t *testing.T) {
	r, id := liveRig(t, modtest.Behaviour{})
	r.send(id, "do the thing", driver.SendOptions{ReplyNumber: 3})
	if got, want := r.lastSendText(), "[from #3: agent-x · s1]\ndo the thing"; got != want {
		t.Errorf("the module was given %q, want %q", got, want)
	}
	if got, want := paneLabelled("hi", agentFrom, "", 3), "[from #3: agent-x · s1]\nhi"; got != want {
		t.Errorf("the pane is given %q, want %q", got, want)
	}
}

// muster #959: create gives the pane after the attach poll has started, so on a
// loaded host the pane is late. The rig's poll must still be running when it
// arrives, or the lane never reads live.
func TestSend_ALaneWhosePaneIsLateStillAttaches(t *testing.T) {
	r := newModRig(t, rigOptions{paneDelay: 3 * time.Second})
	sess := r.create("lane1", nil)
	r.waitLive(sess.ID)
}

// muster #760: a long agent name leaves the session and the machine on the line
// this runtime pastes.
func TestSend_ALongNameKeepsItsOriginInTheLabel(t *testing.T) {
	from := &fleet.MessageFrom{Agent: strings.Repeat("a", 80), Session: "s-1", Machine: "m"}
	want := "[from: " + strings.Repeat("a", 53) + "… · s-1 · m]\nhello"
	if got := paneLabelled("hello", from, "", 0); got != want {
		t.Errorf("the pane is given %q, want %q", got, want)
	}
}

// muster #787: a sender whose session or agent does not print still opens with a
// label line on this runtime.
func TestSend_AnUnprintableSenderIsStillLabelled(t *testing.T) {
	for _, tc := range []struct {
		from fleet.MessageFrom
		want string
	}{
		{fleet.MessageFrom{Session: "x\u0378", Machine: "m"}, "[from: unidentified · m]\nhello"},
		{fleet.MessageFrom{Agent: "x\u0378", Session: "x\u0378", Machine: "m"}, "[from: unidentified · m]\nhello"},
		{fleet.MessageFrom{Agent: "worker", Session: "x\u0378", Machine: "m"}, "[from: worker · m]\nhello"},
	} {
		from := driver.Labelable(tc.from)
		if got := paneLabelled("hello", &from, "", 0); got != tc.want {
			t.Errorf("the pane is given %q, want %q", got, tc.want)
		}
	}
}

// Without a request the key is the one every stored record already has; with one,
// the same words answering two requests are two messages.
func TestModuleSend_TheRequestIsPartOfTheLedgerKey(t *testing.T) {
	// The values trunk computed before the request existed.
	from := &fleet.MessageFrom{Agent: "agent-x", Session: "s-1", Machine: "m"}
	if got := deliveryKey("deploy it", from, "", "", ""); got != "a845dddcc36d57009bfff4b1a5fe8f8f57edab24b784acc8ec4e1dfeb6baa7fc" {
		t.Errorf("the key of an ordinary send changed: %s", got)
	}
	if got := deliveryKey("deploy it", nil, "Ada", "", ""); got != "54b487cc02fbfed9039ebf1a1db0d0a0760341988c3b042b68bdbf7bee4b04f8" {
		t.Errorf("the key of a person's send changed: %s", got)
	}

	silent := modtest.JSON(map[string]any{"verdict": "silent", "enqueued": false, "elapsedMs": 5, "final": false})
	r, id := liveRig(t, modtest.Behaviour{Ops: map[string]modtest.OpScript{
		"confirm": {Results: []json.RawMessage{silent}, DelayMs: 60},
	}})
	ctx, cancel := short(t)
	defer cancel()
	if first := r.sendCtx(ctx, id, "done", driver.SendOptions{ReplyTo: "request-a"}); first.Outcome != fleet.OutcomeUnknown {
		t.Fatalf("first = %+v", first)
	}
	same := r.send(id, "done", driver.SendOptions{ReplyTo: "request-a"})
	if same.Outcome != fleet.OutcomeUnknown || !strings.Contains(same.Reason, "been sent again") {
		t.Errorf("a repeat of the same reply was not answered from the ledger: %+v", same)
	}
	other := r.send(id, "done", driver.SendOptions{ReplyTo: "request-b"})
	if other.Outcome == fleet.OutcomeUnknown && other.ModuleOf() == modName {
		t.Errorf("a reply to another request was held as the first: %+v", other)
	}
}

// A numbered send that stranded is finished, not typed a second time.
func TestResume_ANumberedSendLeavesOneCopy(t *testing.T) {
	f := twoSessions()
	f.swallowSubmit = true
	d := New("testbox", withExec(f.exec), withNonce(func() string { return testNonce }))
	ref := fleet.SessionRef{Machine: "testbox", ID: "alpha💬"}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	opts := driver.SendOptions{Submit: true, From: agentFrom, ReplyNumber: 3}
	first, err := d.Send(ctx, testCaller, ref, "status report please", opts)
	if err != nil || first.Outcome != fleet.OutcomeUnknown {
		t.Fatalf("setup: %+v %v", first, err)
	}
	pastes := f.pasteLogLen()
	f.mu.Lock()
	f.swallowSubmit = false
	f.mu.Unlock()
	opts.ResumeIfStranded = true
	retry, err := d.Send(ctx, testCaller, ref, "status report please", opts)
	if err != nil || retry.Outcome != fleet.OutcomeQueued {
		t.Fatalf("retry = %+v %v", retry, err)
	}
	if got := f.pasteLogLen(); pastes != 1 || got != 1 {
		t.Fatalf("pasted %d time(s) then %d, want one copy", pastes, got)
	}
}
