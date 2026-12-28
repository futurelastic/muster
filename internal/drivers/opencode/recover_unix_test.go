//go:build unix

package opencode

import (
	"testing"

	fleet "github.com/futurelastic/muster"
)

// muster #816: adopting an engine, which only some platforms can do.

func TestRecover_AnAdoptionThatPanickedStartsANewRuntime(t *testing.T) {
	if !adoptSupported {
		t.Skip("this platform cannot adopt a running engine")
	}
	state := t.TempDir()
	d1, _ := adoptDriver(t, state)
	sess := mustCreate(t, d1, "k1", fleet.SessionSpec{Name: "keeper"})
	before := inside(t, d1, sess.ID)
	leakGuard(t, before.Pid)
	if err := d1.Shutdown(); err != nil {
		t.Fatal(err)
	}

	b := newBoom(nil)
	b.armOn("GET", "/session/"+sess.ID)
	d2, log := adoptDriver(t, state, WithHTTPClient(b.client()))
	t.Cleanup(func() { _ = d2.Shutdown() })
	waitForPanicLine(t, log, "adopting the runtime of session "+sess.ID)
	got, ok := listed(t, d2)[sess.ID]
	if !ok || got.State.Status != fleet.StatusIdle {
		t.Fatalf("listed %v as %s (%s), want idle on a new runtime", ok, got.State.Status, got.State.Evidence)
	}
	if after := inside(t, d2, sess.ID); after.Pid == before.Pid {
		t.Error("the engine whose adoption panicked is still the session's")
	}
	waitGone(t, "the engine that was not adopted", before.Pid)
}
