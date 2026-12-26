package service

import (
	"context"
	"errors"
	"fmt"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/drivers/stub"
)

// muster #728: probeHolders asks a driver.SessionProber first and takes only
// "held" from it. Each routing answer below is the one State alone would give.

type proberDriver struct {
	stub.Driver
	held     bool  // ProbeSession's answer
	stateErr error // State's answer
	// hang makes both wait out the deadline they are given.
	hang           bool
	probes, states int
	stateCtxDone   bool
}

func (d *proberDriver) ProbeSession(ctx context.Context, _ fleet.Request, _ fleet.SessionRef) bool {
	d.probes++
	if d.hang {
		<-ctx.Done()
		return false
	}
	return d.held
}

func (d *proberDriver) State(ctx context.Context, _ fleet.Request, _ fleet.SessionRef) (fleet.SessionState, error) {
	d.states++
	d.stateCtxDone = ctx.Err() != nil
	if d.hang {
		<-ctx.Done()
		return fleet.SessionState{}, ctx.Err()
	}
	if d.stateErr != nil {
		return fleet.SessionState{}, d.stateErr
	}
	return fleet.ObservedState(fleet.StatusDead, "was here and is not now", nil), nil
}

type proberWithRecord struct{ proberDriver }

func (d *proberWithRecord) Holds(string) bool { return true }

func TestProbeHolders_ThroughASessionProber(t *testing.T) {
	absent := fmt.Errorf("%w: %q", fleet.ErrNoSuchSession, "abc")
	for name, c := range map[string]struct {
		d                    *proberDriver
		holder, inconclusive bool
		states               int
	}{
		"held: no state read": {d: &proberDriver{held: true, stateErr: errors.New("must not be asked")}, holder: true},
		"absent":              {d: &proberDriver{stateErr: absent}, states: 1},
		"a session that has ended": {
			d: &proberDriver{}, holder: true, states: 1},
		"inconclusive": {
			d: &proberDriver{stateErr: errors.New("driver: connection refused")}, inconclusive: true, states: 1},
		"structurally unsupported": {d: &proberDriver{stateErr: driver.ErrUnsupported}, states: 1},
	} {
		t.Run(name, func(t *testing.T) {
			c.d.DeadlineMs = 200
			holders, inconclusive, _ := New("test-machine").probeHolders(context.Background(), fleet.Request{},
				map[fleet.RuntimeId]driver.Driver{"one": c.d}, "abc", nil, 0)
			if got := len(holders) == 1; got != c.holder {
				t.Errorf("holder = %v, want %v", got, c.holder)
			}
			if got := len(inconclusive) == 1; got != c.inconclusive {
				t.Errorf("inconclusive = %v, want %v", got, c.inconclusive)
			}
			if c.d.probes != 1 || c.d.states != c.states {
				t.Errorf("probes = %d, state reads = %d; want 1 and %d", c.d.probes, c.d.states, c.states)
			}
		})
	}
}

// A driver that holds the id only in its own record is asked nothing.
func TestProbeHolders_ARecordHolderIsNotProbed(t *testing.T) {
	d := &proberWithRecord{}
	holders, _, _ := New("test-machine").probeHolders(context.Background(), fleet.Request{},
		map[fleet.RuntimeId]driver.Driver{"one": d}, "abc", nil, 0)
	if len(holders) != 1 || d.probes != 0 || d.states != 0 {
		t.Errorf("holders = %v, probes = %d, state reads = %d; want one holder asked nothing", holders, d.probes, d.states)
	}
}

// The probe and the State it falls back to share one deadline, so a silent
// runtime does not cost two.
func TestProbeHolders_ProbeAndStateShareOneDeadline(t *testing.T) {
	d := &proberDriver{Driver: stub.Driver{DeadlineMs: 50}, hang: true}
	_, inconclusive, _ := New("test-machine").probeHolders(context.Background(), fleet.Request{},
		map[fleet.RuntimeId]driver.Driver{"one": d}, "abc", nil, 0)
	if len(inconclusive) != 1 {
		t.Errorf("inconclusive = %v, want the silent driver", inconclusive)
	}
	if d.states != 1 || !d.stateCtxDone {
		t.Errorf("state reads = %d, on a spent deadline = %v; want 1, true", d.states, d.stateCtxDone)
	}
}

// Two runtimes holding one id is still refused when one of them says so through
// the prober.
func TestResolve_ProberHitStillCountsTowardAmbiguity(t *testing.T) {
	svc := New("test-machine")
	if err := svc.RegisterLocalDriver("a", &proberDriver{Driver: stub.Driver{DeadlineMs: 200}, held: true}); err != nil {
		t.Fatal(err)
	}
	if err := svc.RegisterLocalDriver("b", &idDriver{Driver: stub.Driver{DeadlineMs: 200}, held: map[string]bool{"abc": true}}); err != nil {
		t.Fatal(err)
	}
	_, _, _, ferr := svc.resolveSessionDriver(context.Background(), fleet.Request{}, "test-machine", "abc", "", 0)
	if ferr == nil || ferr.Kind != fleet.ErrorInvalid {
		t.Fatalf("resolve = %v, want the ambiguity refusal", ferr)
	}
}
