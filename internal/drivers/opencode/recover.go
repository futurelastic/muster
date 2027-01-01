package opencode

import (
	"context"
	"errors"

	fleet "github.com/futurelastic/muster"
)

// A panic on a goroutine this driver starts (muster #808, #816).
//
// net/http recovers only the goroutine that serves a request. A panic on any
// other one ends the whole service, and with it every session it holds, so each
// goroutine here that parses what an engine sent recovers, logs (sayPanic), and
// gives up no more than the one read, event or session it was working on.
//
// Recovering is not enough: whatever waits for that goroutine must be answered.
// Each recover settles what its goroutine holds — a shared read's waiters, a
// send's entry, a lock, a follower's stream — before it lets the goroutine end.
// goroutines_test.go lists every goroutine the driver starts, with the test that
// drives its recover or the reason it has none, and fails on one not listed.
//
// The panic's value is logged and never answered: it can quote what was being
// read.

// errPanicked is what a caller is told about work that panicked.
func errPanicked(what string) error {
	return errors.New("opencode: " + what + " panicked; the service log has it")
}

// contained runs f, and keeps a panic in it from going further. f releases what
// it holds with its own defers.
func (d *Driver) contained(what string, f func()) {
	defer func() {
		if p := recover(); p != nil {
			d.sayPanic(what, p)
		}
	}()
	f()
}

// gapAfterPanic is how a follower is told its stream has a hole because this
// driver panicked while following it: the service announces the gap and
// subscribes again from a fresh baseline.
func (d *Driver) gapAfterPanic(what string) *fleet.Error {
	return &fleet.Error{
		Kind:      fleet.ErrorUnreachable,
		Message:   "opencode: " + what + " panicked; the service log has it; changes after this point were not seen",
		Machine:   d.machine,
		Retryable: true,
	}
}

// The places reached is called from.
const (
	reachedListing        = "listing"
	reachedListingTurns   = "listing turns"
	reachedDispatch       = "bus event"
	reachedToolCheckProbe = "tool server check"
)

// reached is called where a goroutine is about to use what an engine sent, on the
// paths no test can make panic from outside. onReached is a test seam; nil in the
// service.
func (d *Driver) reached(site string) {
	if d.onReached != nil {
		d.onReached(site)
	}
}

// fetchShared runs the request of one shared read, under the driver's own
// deadline. It runs on a goroutine of its own, so a panic here is the error every
// waiter on the read gets (muster #816).
func fetchShared[T any](ctx context.Context, d *Driver, fetch func(context.Context) (T, error)) (v T, err error) {
	defer func() {
		if p := recover(); p != nil {
			d.sayPanic("a shared read of a runtime", p)
			var zero T
			v, err = zero, errPanicked("a shared read of the runtime")
		}
	}()
	fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), d.deadline)
	defer cancel()
	return fetch(fctx)
}
