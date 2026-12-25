package opencode

// muster #749: what waits for a session's next turn is posted only where it
// cannot start one.

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

func nextTurnRig(t *testing.T) (*fakeServer, *Driver, fleet.SessionRef) {
	t.Helper()
	f := newFakeServer(t)
	d, err := newDriverWithOptions(t, f, WithStateDir(t.TempDir()))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(d.stopNextTurn)
	if !d.Capabilities().DeliversNextTurn {
		t.Fatal("a driver with a state directory declares it delivers a waiting message")
	}
	ref := createOne(t, d, "/work/x", "k-749")
	if _, refusal, err := d.NextTurnCheck(context.Background(), ref); err != nil || refusal != "" {
		t.Fatalf("check: %q %v", refusal, err)
	}
	return f, d, ref
}

func stageWaiting(t *testing.T, d *Driver, ref fleet.SessionRef, id string, seq int64, text string) {
	t.Helper()
	err := d.StageNextTurn(context.Background(), ref, driver.NextTurnMessage{ID: id, Seq: seq, Text: text,
		ExpiresAt: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
}

func setBusy(f *fakeServer, id string, busy bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if busy {
		f.statuses[id] = wireStatus{Type: "busy"}
	} else {
		delete(f.statuses, id)
	}
}

func polled(t *testing.T, d *Driver, ref fleet.SessionRef) map[string]fleet.Outcome {
	t.Helper()
	results, err := d.NextTurnPoll(context.Background(), ref, "")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]fleet.Outcome{}
	for _, r := range results {
		out[r.ID] = r.Outcome
	}
	return out
}

func TestNextTurn_NothingIsPostedToAnIdleSessionAndAPromptCarriesIt(t *testing.T) {
	f, d, ref := nextTurnRig(t)
	stageWaiting(t, d, ref, "b", 2, "second")
	stageWaiting(t, d, ref, "a", 1, "first")
	time.Sleep(300 * time.Millisecond)
	if got := f.promptsFor(ref.ID); len(got) != 0 {
		t.Fatalf("an idle session was posted to: %+v", got)
	}

	rec, err := d.Send(context.Background(), fleet.RequestFrom(ledgerCaller), fleet.SessionRef{ID: ref.ID},
		"go on", driver.SendOptions{Submit: true})
	if err != nil || rec.Outcome != fleet.OutcomeQueued {
		t.Fatalf("send: %+v %v", rec, err)
	}
	got := f.promptsFor(ref.ID)
	if len(got) != 3 || got[0].text != "first" || got[1].text != "second" || got[2].text != "go on" {
		t.Fatalf("posted %+v", got)
	}
	if !got[0].noReply || !got[1].noReply || got[2].noReply {
		t.Fatalf("noReply = %v %v %v", got[0].noReply, got[1].noReply, got[2].noReply)
	}
	if res := polled(t, d, ref); res["a"] != fleet.OutcomeQueued || res["b"] != fleet.OutcomeQueued {
		t.Fatalf("results = %v", res)
	}
}

func TestNextTurn_ATurnSomethingElseStartedTakesIt(t *testing.T) {
	f, d, ref := nextTurnRig(t)
	stageWaiting(t, d, ref, "a", 1, "while you are at it")
	setBusy(f, ref.ID, true)
	waitFor(t, "the message to be posted", func() bool { return len(f.promptsFor(ref.ID)) == 1 })
	if got := f.promptsFor(ref.ID)[0]; !got.noReply || got.text != "while you are at it" {
		t.Fatalf("posted %+v", got)
	}
}

func TestNextTurn_APostThatGotNoAnswerIsUnknownAndNotRepeated(t *testing.T) {
	f, d, ref := nextTurnRig(t)
	f.mu.Lock()
	f.promptDrop = true
	f.mu.Unlock()
	setBusy(f, ref.ID, true)
	stageWaiting(t, d, ref, "a", 1, "once")
	waitFor(t, "the outcome", func() bool { return polled(t, d, ref)["a"] == fleet.OutcomeUnknown })
	stageWaiting(t, d, ref, "a", 1, "once")
	time.Sleep(100 * time.Millisecond)
	if n := len(f.promptsFor(ref.ID)); n != 1 {
		t.Fatalf("posted %d times", n)
	}
}

// A post that certainly wrote nothing leaves that message and every later one
// waiting: none is written ahead of it.
func TestNextTurn_AFailedPostKeepsTheOrder(t *testing.T) {
	f, d, ref := nextTurnRig(t)
	f.mu.Lock()
	f.promptStatus = http.StatusNotFound
	f.mu.Unlock()
	stageWaiting(t, d, ref, "a", 1, "first")
	stageWaiting(t, d, ref, "b", 2, "second")
	setBusy(f, ref.ID, true)
	waitFor(t, "a post", func() bool { return len(f.promptsFor(ref.ID)) > 0 })
	time.Sleep(100 * time.Millisecond)
	for _, p := range f.promptsFor(ref.ID) {
		if p.text != "first" {
			t.Fatalf("%q was posted ahead of the one that failed", p.text)
		}
	}
	f.mu.Lock()
	f.promptStatus, f.prompts = 0, nil
	f.mu.Unlock()
	setBusy(f, ref.ID, false)
	setBusy(f, ref.ID, true)
	waitFor(t, "both", func() bool { return polled(t, d, ref)["b"] == fleet.OutcomeQueued })
	got := f.promptsFor(ref.ID)
	if len(got) != 2 || got[0].text != "first" || got[1].text != "second" {
		t.Fatalf("posted %+v", got)
	}
}

func TestNextTurn_AnUnknownSessionIsNotFound(t *testing.T) {
	_, d, _ := nextTurnRig(t)
	gone := fleet.SessionRef{ID: "ses_nothing"}
	if _, _, err := d.NextTurnCheck(context.Background(), gone); err == nil {
		t.Fatal("check of an unknown session answered")
	}
	if _, err := d.NextTurnPoll(context.Background(), gone, ""); err == nil {
		t.Fatal("poll of an unknown session answered")
	}
}

// On the 2.x wire a waiting message is admitted without waking the session.
func TestNextTurn_TheTwoWireAdmitsItWithoutResuming(t *testing.T) {
	stand := &wire2StandIn{reply: func(w http.ResponseWriter, _ string) { _, _ = w.Write([]byte(`{"data":{}}`)) }}
	d, srv := newWire2Driver(t, stand)
	if err := d.sendQuietPrompt(context.Background(), srv, "ses_1", "waited", "", "", "", ""); err != nil {
		t.Fatal(err)
	}
	stand.mu.Lock()
	defer stand.mu.Unlock()
	var body map[string]any
	if err := json.Unmarshal([]byte(stand.lastBody), &body); err != nil {
		t.Fatalf("%s: %q", stand.lastPath, stand.lastBody)
	}
	if resume, ok := body["resume"].(bool); !ok || resume {
		t.Fatalf("%s was sent %s", stand.lastPath, stand.lastBody)
	}
}

// What a session still holds when it goes is kept for the service to read.
func TestNextTurn_ASessionsSpoolOutlivesItWhileSomethingIsKept(t *testing.T) {
	_, d, ref := nextTurnRig(t)
	stageWaiting(t, d, ref, "a", 1, "kept")
	s, ok := d.nextTurnSpool(ref.ID)
	if !ok {
		t.Fatal("no spool")
	}
	d.dropNextTurn(ref.ID)
	if s.Waiting() != 1 {
		t.Fatal("removed with a message in it")
	}
	if !d.WithdrawNextTurn(ref, "", "a") {
		t.Fatal("not taken back")
	}
	d.dropNextTurn(ref.ID)
	if _, err := os.Stat(s.Dir); !os.IsNotExist(err) {
		t.Fatalf("an empty spool was kept: %v", err)
	}
}
