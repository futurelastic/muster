package service

// muster #730: a loop of the service's own names the passes a driver makes for
// it, so the driver's count can tell it from a caller's own read.

import (
	"context"
	"slices"
	"sync"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/drivers/stub"
)

// reasonDriver notes the reason each State and Send arrives with.
type reasonDriver struct {
	stub.Driver
	mu   sync.Mutex
	seen []driver.PassReason
}

func (d *reasonDriver) note(ctx context.Context) {
	d.mu.Lock()
	d.seen = append(d.seen, driver.PassReasonOf(ctx, driver.PassState))
	d.mu.Unlock()
}

func (d *reasonDriver) reasons() []driver.PassReason {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.seen)
}

func (d *reasonDriver) State(ctx context.Context, _ fleet.Request, _ fleet.SessionRef) (fleet.SessionState, error) {
	d.note(ctx)
	return fleet.SessionState{}, driver.ErrUnsupported
}

func (d *reasonDriver) Send(ctx context.Context, _ fleet.Request, _ fleet.SessionRef, _ string, _ driver.SendOptions) (fleet.DeliveryReceipt, error) {
	d.note(ctx)
	return fleet.DeliveryReceipt{Outcome: fleet.OutcomeQueued}, nil
}

func (d *reasonDriver) List(ctx context.Context, _ fleet.Request, _ driver.ListFilter) (fleet.Collection[fleet.Session], error) {
	d.mu.Lock()
	d.seen = append(d.seen, driver.PassReasonOf(ctx, driver.PassList))
	d.mu.Unlock()
	return fleet.NewCollection([]fleet.Session(nil), nil)
}

// #769: the service's own sweep is not a client's listing.
func TestPassReason_TheSweepHasItsOwn(t *testing.T) {
	d := &reasonDriver{Driver: stub.Driver{DeadlineMs: 200}}
	svc := New("test-machine")
	if err := svc.RegisterLocalDriver("stub", d); err != nil {
		t.Fatal(err)
	}
	svc.SweepLocal(context.Background())
	if got := d.reasons(); !slices.Equal(got, []driver.PassReason{driver.PassSweep}) {
		t.Errorf("reasons = %v, want [sweep]", got)
	}
}

func TestPassReason_HolderProbeIsAProbe(t *testing.T) {
	d := &reasonDriver{Driver: stub.Driver{DeadlineMs: 200}}
	local := map[fleet.RuntimeId]driver.Driver{"one": d}
	New("test-machine").probeHolders(context.Background(), fleet.Request{}, local, "anything", nil, 0)
	if got := d.reasons(); !slices.Equal(got, []driver.PassReason{driver.PassProbe}) {
		t.Errorf("reasons = %v, want [probe]", got)
	}
}

func TestPassReason_HoldReleaseIsTheHoldLoops(t *testing.T) {
	d := &reasonDriver{Driver: stub.Driver{DeadlineMs: 200}}
	svc := New("test-machine")
	if err := svc.RegisterLocalDriver("stub", d); err != nil {
		t.Fatal(err)
	}
	svc.attemptRelease(holdRecord{ID: "h1", Session: "alpha", Runtime: "stub", Principal: "agent", Text: "hi"})
	got := d.reasons()
	if len(got) == 0 {
		t.Fatal("the release never reached the driver")
	}
	for _, r := range got {
		if r != driver.PassHold {
			t.Errorf("reasons = %v, want every one hold", got)
			break
		}
	}
}
