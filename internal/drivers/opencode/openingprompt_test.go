package opencode

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// muster #751. A create tells the service what became of its opening prompt,
// in its answer and again if the post ends later, and a replay names the call
// that delivered.

type outcomeLog struct {
	mu  sync.Mutex
	got map[string][]fleet.Outcome
}

func (l *outcomeLog) PromptSettled(id string, o fleet.Outcome) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.got == nil {
		l.got = map[string][]fleet.Outcome{}
	}
	l.got[id] = append(l.got[id], o)
}

func (l *outcomeLog) of(id string) []fleet.Outcome {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]fleet.Outcome(nil), l.got[id]...)
}

func openingCall(id string) fleet.Request {
	req := fleet.RequestFrom(ledgerCaller)
	req.DeliveryID = id
	return req
}

var openingSpec = fleet.SessionSpec{Cwd: "/work/x", Prompt: "hello"}

func says(p *fleet.PromptDelivery) fleet.Outcome {
	if p == nil || p.Outcome == nil {
		return ""
	}
	return *p.Outcome
}

func TestCreateOutcome_TheAcceptedOpeningPromptIsAnsweredAndReported(t *testing.T) {
	d := newLockingLedgerDriver(t, newFakeServer(t))
	log := &outcomeLog{}
	d.SetPromptOutcomes(log)

	sess, err := d.Create(context.Background(), openingCall("d1"), "k", openingSpec)
	if err != nil {
		t.Fatal(err)
	}
	if says(sess.PromptDelivery) != fleet.OutcomeQueued {
		t.Errorf("promptDelivery = %+v, want queued", sess.PromptDelivery)
	}
	if got := log.of("d1"); len(got) != 1 || got[0] != fleet.OutcomeQueued {
		t.Errorf("reported = %v, want queued once", got)
	}
	again, err := d.Create(context.Background(), openingCall("d2"), "k", openingSpec)
	if err != nil {
		t.Fatal(err)
	}
	if !again.Replayed || again.DeliveredBy != "d1" || says(again.PromptDelivery) != fleet.OutcomeQueued {
		t.Errorf("replay = %+v, want the first call's delivery", again)
	}
	if got := log.of("d2"); len(got) != 0 {
		t.Errorf("the replay reported %v", got)
	}
}

func TestCreateOutcome_AnOpeningPromptAcceptedLateIsReportedThen(t *testing.T) {
	f := newFakeServer(t)
	f.promptHold = make(chan struct{})
	d := newLockingLedgerDriver(t, f)
	d.sendBound = 5 * time.Second
	log := &outcomeLog{}
	d.SetPromptOutcomes(log)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := d.Create(ctx, openingCall("d1"), "k", openingSpec)
		done <- err
	}()
	waitFor(t, "the opening prompt to reach the runtime", func() bool { return len(f.promptsSnapshot()) >= 1 })
	cancel()
	if err := <-done; err == nil {
		t.Fatal("an unanswered opening prompt reported success")
	}
	// The call may have delivered: the replay names it, with nothing settled yet.
	replay, err := d.Create(context.Background(), openingCall("d2"), "k", openingSpec)
	if err != nil {
		t.Fatal(err)
	}
	if replay.DeliveredBy != "d1" || replay.PromptDelivery == nil || replay.PromptDelivery.Outcome != nil {
		t.Errorf("replay = %+v, want d1's prompt still pending", replay)
	}
	close(f.promptHold)
	waitFor(t, "the late acceptance to be reported", func() bool { return len(log.of("d1")) == 1 })
	if got := log.of("d1"); got[0] != fleet.OutcomeQueued {
		t.Errorf("reported = %v, want queued", got)
	}
}

func TestCreateDelivery_OpeningPromptEndings(t *testing.T) {
	for name, tc := range map[string]struct {
		status   int
		drop     bool
		reported []fleet.Outcome
		by       string
		replay   fleet.Outcome
	}{
		"refused by the runtime":           {status: http.StatusBadRequest, reported: []fleet.Outcome{fleet.OutcomeRefused}, replay: fleet.OutcomeRefused},
		"a failure after it read the text": {status: http.StatusInternalServerError, by: "d1", replay: fleet.OutcomeUnknown},
		"no answer":                        {drop: true, reported: []fleet.Outcome{fleet.OutcomeUnknown}, by: "d1", replay: fleet.OutcomeUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeServer(t)
			f.promptStatus, f.promptDrop = tc.status, tc.drop
			d := newLockingLedgerDriver(t, f)
			d.sendBound = 5 * time.Second
			log := &outcomeLog{}
			d.SetPromptOutcomes(log)

			if _, err := d.Create(context.Background(), openingCall("d1"), "k", openingSpec); err == nil {
				t.Fatal("create succeeded")
			}
			got := log.of("d1")
			if len(got) != len(tc.reported) || (len(got) == 1 && got[0] != tc.reported[0]) {
				t.Errorf("reported = %v, want %v", got, tc.reported)
			}
			replay, err := d.Create(context.Background(), openingCall("d2"), "k", openingSpec)
			if err != nil {
				t.Fatal(err)
			}
			if replay.DeliveredBy != tc.by || says(replay.PromptDelivery) != tc.replay {
				t.Errorf("replay delivered by %q saying %q, want %q saying %q",
					replay.DeliveredBy, says(replay.PromptDelivery), tc.by, tc.replay)
			}
		})
	}
}

// A create can be answered before its post ends: the session is ended under it.
// The runtime has the text by then, so "refused" (handed nothing) would be false
// and only the post may say how it ended.
func TestCreateOutcome_ASessionEndedWhileTheRuntimeHasThePromptIsNeverRefused(t *testing.T) {
	for name, end := range map[string]func(t *testing.T, f *fakeServer, d *Driver, id string){
		"closed": func(t *testing.T, _ *fakeServer, d *Driver, id string) {
			ref := fleet.SessionRef{Machine: d.machine, ID: id}
			if _, err := d.Close(context.Background(), fleet.RequestFrom(ledgerCaller), ref); err != nil {
				t.Fatal(err)
			}
		},
		"deleted on the runtime": func(t *testing.T, f *fakeServer, d *Driver, id string) {
			subscribe(t, d, driver.SubscribeFilter{})
			waitFor(t, "the bus connection", func() bool { return f.busConns() == 1 })
			f.emit("session.deleted", map[string]any{"info": map[string]any{"id": id}})
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeServer(t)
			f.promptHold = make(chan struct{})
			t.Cleanup(func() { close(f.promptHold) })
			d := newLockingLedgerDriver(t, f)
			d.sendBound = 5 * time.Second
			log := &outcomeLog{}
			d.SetPromptOutcomes(log)

			done := make(chan error, 1)
			go func() {
				_, err := d.Create(context.Background(), openingCall("d1"), "k", openingSpec)
				done <- err
			}()
			waitFor(t, "the prompt to reach the runtime", func() bool { return len(f.promptsSnapshot()) == 1 })
			var id string
			for known := range d.knownIDs() {
				id = known
			}
			end(t, f, d, id)
			if err := <-done; err == nil {
				t.Fatal("create succeeded")
			}
			waitFor(t, "the post to report", func() bool { return len(log.of("d1")) > 0 })
			if got := log.of("d1"); got[0] != fleet.OutcomeUnknown {
				t.Errorf("reported = %v, want unknown: the runtime has the text", got)
			}
		})
	}
}

// No post began, so the runtime was handed nothing and only Create can say so.
func TestCreateOutcome_AnOpeningPromptThatWasNeverPostedIsRefused(t *testing.T) {
	f := newFakeServer(t)
	d := newLockingLedgerDriver(t, f)
	log := &outcomeLog{}
	d.SetPromptOutcomes(log)
	d.sends.shutdown() // the ledger takes no new post

	if _, err := d.Create(context.Background(), openingCall("d1"), "k", openingSpec); err == nil {
		t.Fatal("create succeeded")
	}
	if got := len(f.promptsSnapshot()); got != 0 {
		t.Fatalf("the runtime received %d prompts", got)
	}
	if got := log.of("d1"); len(got) != 1 || got[0] != fleet.OutcomeRefused {
		t.Errorf("reported = %v, want refused", got)
	}
}
