package service

import (
	"errors"
	"slices"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// muster #718: a paced relaunch (muster #714) is not a close. The request is
// watched on through it, on the session that comes back.

// reasons is what the only request of the rig was told, once the loop is at rest
// or two passes went by.
func (r *rlWaitingRig) reasons() []string {
	r.t.Helper()
	time.Sleep(60 * time.Millisecond)
	r.svc.requests.mu.Lock()
	defer r.svc.requests.mu.Unlock()
	if len(r.svc.requests.out) != 1 {
		r.t.Fatalf("%d requests on record", len(r.svc.requests.out))
	}
	return slices.Clone(r.svc.requests.out[0].Notified)
}

func (r *rlWaitingRig) watch() stopWatch {
	r.svc.stops.mu.Lock()
	defer r.svc.stops.mu.Unlock()
	for _, w := range r.svc.stops.watches {
		return *w
	}
	return stopWatch{}
}

func TestStops_ARelaunchIsNotAClose(t *testing.T) {
	// taken: the turn was running when the session was closed. waiting: the
	// message was not read yet, and is numbered again for the new run.
	for _, taken := range []bool{true, false} {
		r := newRlWaitingRig(t)
		if taken {
			r.facts.set("s01", driver.StopResult{State: driver.StopRunning})
		}
		if got := r.sendWaiting(r.withSender(), "do this"); got.Reply == nil || !got.Reply.Notice {
			t.Fatalf("send = %+v", got)
		}
		holdWait(t, "staged", func() bool { return r.waiting() == 1 })
		before := r.watch()
		between := ""
		r.d.beforeCreate = func(string) {
			time.Sleep(50 * time.Millisecond) // several passes
			between = r.watch().State
		}
		if row := rowOf(t, r.finish(r.start(`{"sessions":["s01"]}`).ID), "s01"); row.State != fleet.RelaunchRowResumed {
			t.Fatalf("row = %+v", row)
		}
		if got := r.reasons(); len(got) != 0 || between != stopArmed {
			t.Fatalf("taken=%v: told %v, the watch between the runs was %q", taken, got, between)
		}
		now, _ := r.creds.HandleOf(rlKind, "s01")
		if w := r.watch(); w.Handle != now || w.Handle == before.Handle || w.Carrying != "" {
			t.Fatalf("taken=%v: the watch is on %q carrying %q, want %q", taken, w.Handle, w.Carrying, now)
		}
		r.facts.set("s01", answered("done"))
		holdWait(t, "finished", func() bool { return slices.Equal(r.reasons(), []string{stopReasonFinished}) })
	}
}

func TestStops_ARelaunchThatFailsIsAClose(t *testing.T) {
	r := newRlWaitingRig(t)
	r.sendWaiting(r.withSender(), "do this")
	r.d.createFails = func(fleet.SessionSpec) error { return errors.New("no room") }
	r.finish(r.start(`{"sessions":["s01"]}`).ID)
	holdWait(t, "session closed", func() bool { return slices.Equal(r.reasons(), []string{stopReasonClosed}) })
}
