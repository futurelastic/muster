package service

import (
	"context"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/drivers/stub"
)

// muster #589: the service finishes its own proven stranded delivery when the
// session is idle, with no client retry, and what was held behind it is then
// released. A person's draft is never submitted.

// strandSession is a session whose composer holds unsent text. While it does, a
// send is refused for a cause that clears by itself. It is also a
// driver.StrandFinisher: its memory says the text is its own (or not).
type strandSession struct {
	stub.Driver
	mu sync.Mutex
	// unsent is the composer holding text; own says the driver's memory proves
	// the text is the service's own; idle says the session is not mid-turn.
	unsent, own, idle bool
	// finishOutcome is what FinishStranded answers when it acts.
	finishOutcome fleet.Outcome
	finishCalls   int
	finished      int
	delivered     []string
}

func (d *strandSession) Send(_ context.Context, _ fleet.Request, _ fleet.SessionRef, text string, _ driver.SendOptions) (fleet.DeliveryReceipt, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.unsent {
		return fleet.DeliveryReceipt{Outcome: fleet.OutcomeRefused, Reason: "composer holds unsent input"}.Clearing(), nil
	}
	d.delivered = append(d.delivered, text)
	return fleet.DeliveryReceipt{Outcome: fleet.OutcomeQueued}, nil
}

func (d *strandSession) State(context.Context, fleet.Request, fleet.SessionRef) (fleet.SessionState, error) {
	return fleet.SessionState{}, driver.ErrUnsupported
}

func (d *strandSession) StrandedSessions() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.unsent && d.own {
		return []string{"s1"}
	}
	return nil
}

func (d *strandSession) FinishStranded(context.Context, fleet.Request, fleet.SessionRef, func()) (fleet.DeliveryReceipt, bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.finishCalls++
	if !d.unsent || !d.own || !d.idle {
		return fleet.DeliveryReceipt{}, false, nil
	}
	out := d.finishOutcome
	if out == "" {
		out = fleet.OutcomeQueued
	}
	if out == fleet.OutcomeQueued {
		d.unsent = false // the submit registered: the composer is empty
		d.finished++
	}
	return fleet.DeliveryReceipt{Outcome: out}, true, nil
}

func (d *strandSession) set(f func(*strandSession)) {
	d.mu.Lock()
	f(d)
	d.mu.Unlock()
}

func (d *strandSession) got() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.delivered...)
}

func (d *strandSession) calls() (finishCalls, finished int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.finishCalls, d.finished
}

func strandsRig(t *testing.T, d *strandSession) (*Service, *httptest.Server) {
	t.Helper()
	svc, err := NewWithState("owner", nil)
	if err != nil {
		t.Fatal(err)
	}
	svc.setHoldPoll(20 * time.Millisecond)
	svc.setStrandPoll(20 * time.Millisecond)
	svc.setStrandWaits(20*time.Millisecond, 40*time.Millisecond, 20*time.Millisecond)
	if err := svc.RegisterLocalDriver("stub", d); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewMux(svc, Config{AllowLocalMutations: true, Principals: []Principal{
		{Name: "agent", Token: "agent-token", Grants: []Grant{GrantSend, GrantRead}},
	}}))
	t.Cleanup(func() { srv.Close(); _ = svc.Close() })
	return svc, srv
}

func sendTo(t *testing.T, srv *httptest.Server, text string) fleet.DeliveryReceipt {
	t.Helper()
	resp := postInput(t, srv, "agent-token", nil, map[string]any{"text": text})
	return receiptOf(t, resp)
}

func TestStrands_AnIdleSessionHoldingItsOwnStrandIsFinishedAndTheQueueGoesOn(t *testing.T) {
	d := &strandSession{Driver: stub.Driver{DeadlineMs: 500}, unsent: true, own: true}
	_, srv := strandsRig(t, d)

	// A send behind the stranded text is deferred; nobody retries anything. The
	// session is mid-turn, so nothing is finished yet.
	if r := sendTo(t, srv, "next report"); r.Outcome != fleet.OutcomeDeferred {
		t.Fatalf("outcome = %s, want deferred", r.Outcome)
	}
	d.set(func(d *strandSession) { d.idle = true })
	holdWait(t, "the stranded delivery finished and the held one delivered", func() bool {
		_, finished := d.calls()
		return finished == 1 && len(d.got()) == 1
	})
	time.Sleep(100 * time.Millisecond) // a second pass must not finish or deliver anything again
	if _, finished := d.calls(); finished != 1 {
		t.Fatalf("finished %d times, want exactly once", finished)
	}
	if got := d.got(); len(got) != 1 || got[0] != "next report" {
		t.Fatalf("delivered %v, want [next report] once", got)
	}
}

func TestStrands_ASessionThatIsNotIdleIsLeftAloneAndFinishedWhenItIs(t *testing.T) {
	d := &strandSession{Driver: stub.Driver{DeadlineMs: 500}, unsent: true, own: true}
	_, srv := strandsRig(t, d)
	if r := sendTo(t, srv, "queued behind a turn"); r.Outcome != fleet.OutcomeDeferred {
		t.Fatalf("outcome = %s, want deferred", r.Outcome)
	}
	holdWait(t, "the finisher to have looked", func() bool { n, _ := d.calls(); return n >= 2 })
	if _, finished := d.calls(); finished != 0 {
		t.Fatal("finished a delivery in a session that was not idle")
	}
	d.set(func(d *strandSession) { d.idle = true })
	holdWait(t, "finished once idle", func() bool { _, f := d.calls(); return f == 1 && len(d.got()) == 1 })
}

// The draft rule: text the driver's memory does not prove is never finished, and
// what is queued waits behind it.
func TestStrands_APersonsDraftIsNeverFinished(t *testing.T) {
	d := &strandSession{Driver: stub.Driver{DeadlineMs: 500}, unsent: true, own: false, idle: true}
	_, srv := strandsRig(t, d)
	if r := sendTo(t, srv, "behind a draft"); r.Outcome != fleet.OutcomeDeferred {
		t.Fatalf("outcome = %s, want deferred", r.Outcome)
	}
	time.Sleep(200 * time.Millisecond)
	if n, finished := d.calls(); finished != 0 || n != 0 {
		// A driver with no memory of the session is never even asked.
		t.Fatalf("finishCalls=%d finished=%d, want the finisher never to act on a draft", n, finished)
	}
	if got := d.got(); len(got) != 0 {
		t.Fatalf("delivered %v behind a person's draft", got)
	}
}

func TestStrands_AnAttemptThatDoesNotResolveIsRepeatedAFewTimesThenLeft(t *testing.T) {
	d := &strandSession{Driver: stub.Driver{DeadlineMs: 500}, unsent: true, own: true, idle: true,
		finishOutcome: fleet.OutcomeUnknown}
	_, _ = strandsRig(t, d)
	holdWait(t, "the attempts to be made", func() bool { n, _ := d.calls(); return n >= strandMaxAttempts })
	time.Sleep(200 * time.Millisecond)
	n, _ := d.calls()
	if n != strandMaxAttempts {
		t.Fatalf("finish attempts = %d, want exactly %d and then left alone", n, strandMaxAttempts)
	}
}
