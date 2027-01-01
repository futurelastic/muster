package opencode

import (
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// muster #1026: this driver does stop an idle engine, but a session whose create
// asked for `sleepAfter: "never"` is exempt. The exemption is kept in the session
// record, so it survives a restart (docs/adr/engine-sleep.md, decision 8).

func TestSleep_ASessionThatAskedForNeverIsNotStopped(t *testing.T) {
	d, clock, sink, _ := newParkDriver(t)
	forever := mustCreate(t, d, "k1", fleet.SessionSpec{Name: "forever", SleepAfter: fleet.SleepNever})
	idler := mustCreate(t, d, "k2", fleet.SessionSpec{Name: "idler"})

	d.parkIdle() // first seen idle: the quiet time starts now
	clock.advance(parkBound + time.Minute)
	d.parkIdle()

	if known, _ := d.wasSeen(forever.ID); d.phaseOf(known.srv) != phaseRunning {
		t.Errorf("a `never` session past the bound is phase %d, want running: nothing stops it for being idle", d.phaseOf(known.srv))
	}
	if sink.has("parked session " + forever.ID) {
		t.Error("a `never` session was parked after all")
	}
	// The pass is real: the other session, with no such request, is stopped.
	if known, _ := d.wasSeen(idler.ID); d.phaseOf(known.srv) != phaseParked {
		t.Errorf("the session that asked for nothing is phase %d, want parked: the sweep ran", d.phaseOf(known.srv))
	}

	// The list still says `never`, not a blank that could be read as "no time set".
	if got := listed(t, d)[forever.ID]; got.SleepAfter != fleet.SleepNever {
		t.Errorf("listed sleepAfter = %q, want %q", got.SleepAfter, fleet.SleepNever)
	}
	if got := listed(t, d)[idler.ID]; got.SleepAfter != "" {
		t.Errorf("a session that asked for nothing lists sleepAfter %q, want empty", got.SleepAfter)
	}
}

func TestSleep_NeverSurvivesARestart(t *testing.T) {
	state := t.TempDir()
	clock, sink := newParkClock(), &parkLog{}
	opts := []Option{WithIdleStop(parkBound), withClock(clock.now), WithLogf(sink.logf)}

	d1 := newStateDriver(t, state, opts...)
	sess := mustCreate(t, d1, "k1", fleet.SessionSpec{Name: "forever", SleepAfter: fleet.SleepNever})
	if err := d1.Shutdown(); err != nil {
		t.Fatal(err)
	}

	d2 := newStateDriver(t, state, opts...)
	t.Cleanup(func() { _ = d2.Shutdown() })
	got, ok := listed(t, d2)[sess.ID]
	if !ok {
		t.Fatalf("the `never` session is not listed after a restart")
	}
	if got.SleepAfter != fleet.SleepNever {
		t.Fatalf("after a restart the session lists sleepAfter %q, want %q: the exemption is kept in the record", got.SleepAfter, fleet.SleepNever)
	}

	// Start it again and drive the sweep past the bound: it must stay running.
	if _, err := sendText(t, d2, got.SessionRef, "welcome back"); err != nil {
		t.Fatalf("Send after a restart: %v", err)
	}
	known, ok := d2.wasSeen(sess.ID)
	if !ok {
		t.Fatalf("the relaunched session is not known to the new driver")
	}
	d2.parkIdle()
	clock.advance(parkBound + time.Minute)
	d2.parkIdle()
	if d2.phaseOf(known.srv) != phaseRunning {
		t.Errorf("after a restart a `never` session past the bound is phase %d, want running", d2.phaseOf(known.srv))
	}
	if sink.has("parked session " + sess.ID) {
		t.Error("a `never` session was parked after a restart")
	}
}

func TestSleep_StopsIdleEnginesNeedsTheSettingAndItsOwnServer(t *testing.T) {
	t.Run("idle stop and a state directory", func(t *testing.T) {
		d, _, _, _ := newParkDriver(t)
		if !d.StopsIdleEngines() {
			t.Error("StopsIdleEngines = false with an idle stop and a state directory, want true")
		}
	})
	t.Run("no idle stop", func(t *testing.T) {
		d := newStateDriver(t, t.TempDir())
		t.Cleanup(func() { _ = d.Shutdown() })
		if d.StopsIdleEngines() {
			t.Error("StopsIdleEngines = true with no idle stop, want false")
		}
	})
	t.Run("shared server", func(t *testing.T) {
		d, err := newDriverWithOptions(t, newFakeServer(t), WithIdleStop(parkBound), WithStateDir(t.TempDir()))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = d.Shutdown() })
		if d.StopsIdleEngines() {
			t.Error("StopsIdleEngines = true in shared mode, where the server is not this driver's to stop")
		}
	})
}

// The capability is declared false like every other runtime's: even here, the
// service does not hand this driver a sleep time to keep (docs/adr/engine-sleep.md
// §3) — the driver's own `FLEET_OPENCODE_IDLE_STOP` setting is what stops it.
func TestCapabilities_DoesNotDeclareSleep(t *testing.T) {
	d, _ := newIsolatedDriver(t)
	if got := d.Capabilities().Sleep; got == nil || *got {
		t.Errorf("Sleep = %v, want declared false", got)
	}
}
