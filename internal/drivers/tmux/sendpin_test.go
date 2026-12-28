package tmux

import (
	"context"
	"errors"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/delivery/modclient/modtest"
	"github.com/futurelastic/muster/internal/driver"
)

// muster #938: a send bound to one run is written to that run or not at all. The
// service checks who a reply goes to and writes later, and a new session can take
// the name in between.

// pinned is testCaller's request bound to the run that started at started.
func pinned(started time.Time) fleet.Request {
	req := testCaller
	req.Expect.StartedAt = &started
	return req
}

// startOf is the start time the listing gives the session called id.
func startOf(t *testing.T, d *Driver, id string) time.Time {
	t.Helper()
	got, err := d.List(context.Background(), testCaller, driver.ListFilter{})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range got.Items() {
		if s.ID == id && s.StartedAt != nil {
			return *s.StartedAt
		}
	}
	t.Fatalf("the listing gives %q no start time", id)
	return time.Time{}
}

func TestSendBoundToARunWritesToThatRunOnly(t *testing.T) {
	f := twoSessions()
	d := newTestDriver(f)
	ref := fleet.SessionRef{Machine: "testbox", ID: "alpha💬"}
	started := startOf(t, d, ref.ID)

	got, err := d.Send(context.Background(), pinned(started), ref, "hello", driver.SendOptions{Submit: true})
	if err != nil || got.Outcome != fleet.OutcomeQueued {
		t.Fatalf("a send to the run that was meant = %+v, %v", got, err)
	}
	writes := func() (n int) {
		for _, c := range f.callsSnapshot() {
			for _, a := range c {
				if a == "paste-buffer" || a == "send-keys" || a == "load-buffer" {
					n++
				}
			}
		}
		return n
	}
	before := writes()
	for name, id := range map[string]string{"another run holds the name": ref.ID, "nothing holds the name": "nope"} {
		_, err := d.Send(context.Background(), pinned(started.Add(-time.Hour)),
			fleet.SessionRef{Machine: "testbox", ID: id}, "not for you", driver.SendOptions{Submit: true})
		if !errors.Is(err, driver.ErrAnotherSession) || !errors.Is(err, fleet.ErrAmbiguousTarget) {
			t.Errorf("%s: err = %v, want ErrAnotherSession", name, err)
		}
	}
	if after := writes(); after != before {
		t.Errorf("the refused sends wrote to the multiplexer %d time(s)", after-before)
	}
}

func TestModuleSendBoundToARunWritesToThatRunOnly(t *testing.T) {
	r, id := liveRig(t, modtest.Behaviour{})
	ref := fleet.SessionRef{Machine: "testbox", ID: id}
	started := startOf(t, r.d, id)
	opts := driver.SendOptions{Submit: true, From: agentFrom, LiveLaneOnly: true}

	_, err := r.d.Send(context.Background(), pinned(started.Add(-time.Hour)), ref, "not for you", opts)
	if !errors.Is(err, driver.ErrAnotherSession) {
		t.Fatalf("err = %v, want ErrAnotherSession", err)
	}
	if r.sends() != 0 || r.pastes() != 0 {
		t.Fatalf("module sends = %d, pastes = %d; want 0 and 0", r.sends(), r.pastes())
	}
	got, err := r.d.Send(context.Background(), pinned(started), ref, "hello", opts)
	if err != nil || got.RouteOf() != fleet.RouteModule || r.sends() != 1 {
		t.Fatalf("a send to the run that was meant = %+v, %v with %d module sends", got, err, r.sends())
	}
}
