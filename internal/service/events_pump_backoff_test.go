package service

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/drivers/stub"
)

// shortLivedDriver hands out streams that end at once, the way a driver's stream
// ends when its consumer fell behind on a loaded machine.
type shortLivedDriver struct {
	stub.Driver
	opened atomic.Int64
}

type endedStream struct{}

func (endedStream) Next(context.Context) (fleet.Event, error) {
	return fleet.Event{}, errors.New("the driver's event stream fell behind its consumer")
}
func (endedStream) Close() error { return nil }

func (d *shortLivedDriver) Subscribe(context.Context, fleet.Request, driver.SubscribeFilter) (driver.EventStream, error) {
	d.opened.Add(1)
	return endedStream{}, nil
}

// muster #563: a subscription that ends again soon after it was re-opened must not
// be re-opened at the first, short, wait for ever. A successful subscribe used to
// reset the back-off, so a load-driven "fell behind" cycle came round every half
// second, announcing a gap and a restoration each time.
func TestPumpBackoffIsNotResetBySubscriptionsThatDoNotLast(t *testing.T) {
	svc := New("testbox")
	svc.events.linger = 0
	d := &shortLivedDriver{Driver: stub.Driver{DeadlineMs: 200}}
	if err := svc.RegisterLocalDriver("fake", d); err != nil {
		t.Fatalf("RegisterLocalDriver: %v", err)
	}
	_, _, _, cancel := svc.Events(context.Background(), ScopeLocal, driver.SubscribeFilter{}, 0, "")
	defer cancel()

	// Waits of 0.5 s, 1 s, 2 s: subscribes at 0, 0.5, 1.5 and 3.5 s. With the wait reset
	// by each success it would be 0, 0.5, 1.0, 1.5, 2.0 ... — six or more by 2.7 s.
	time.Sleep(2700 * time.Millisecond)
	if n := d.opened.Load(); n < 3 || n > 4 {
		t.Fatalf("the driver was subscribed to %d times in 2.7 s, want 3 or 4 (the wait doubles)", n)
	}
}
