// Package refresh is the timing of a read a driver repeats to keep something it
// serves less than a day old (muster #999): a runtime's model list, which has to
// be read again from the runtime itself.
//
// It holds no goroutine: a driver runs Run in its own, so that its own recovery
// and shutdown rules cover it.
package refresh

import (
	"context"
	"time"
)

// Schedule says when the next read is due.
type Schedule struct {
	// Every is how long after a read that worked the next one is made.
	Every time.Duration
	// Retry is how long after one that failed. It is what keeps a machine that is
	// offline from trying in a loop.
	Retry time.Duration
	// Check is how often the wall clock is looked at. A timer set for half a day
	// does not count the time a machine sleeps.
	Check time.Duration
}

// Daily is the schedule of something that is to be less than a day old: read
// again half a day after a read that worked, so one that then fails still leaves
// it under a day, and an hour after one that failed.
func Daily() Schedule {
	return Schedule{Every: 12 * time.Hour, Retry: time.Hour, Check: 5 * time.Minute}
}

// DailyOrTomorrow is Daily for a read that borrows something a person also uses,
// or starts the runtime's own program for it alone: one that failed is tried again
// a day later, not within the hour (muster #1003).
func DailyOrTomorrow() Schedule {
	s := Daily()
	s.Retry = 24 * time.Hour
	return s
}

// Run calls read at once, and again each time it falls due, until ctx ends. read
// reports whether it worked; first is true for the first call. now is the clock
// the due time is judged by.
func (s Schedule) Run(ctx context.Context, now func() time.Time, read func(first bool) bool) {
	for first := true; ; first = false {
		wait := s.Retry
		if read(first) {
			wait = s.Every
		}
		if _, ok := s.Await(ctx, now, now().Round(0).Add(wait), nil); !ok {
			return
		}
	}
}

// Await waits for the wall clock to reach due, or for a value on wake, whichever
// is first; a nil wake gives none. woken says it was the value, and ok is false
// when ctx ended first. Round(0) drops the monotonic reading, so time a machine
// spent asleep counts.
func (s Schedule) Await(ctx context.Context, now func() time.Time, due time.Time, wake <-chan struct{}) (woken, ok bool) {
	tick := time.NewTicker(s.Check)
	defer tick.Stop()
	for ctx.Err() == nil && now().Round(0).Before(due) {
		select {
		case <-ctx.Done():
			return false, false
		case <-wake:
			return true, ctx.Err() == nil
		case <-tick.C:
		}
	}
	return false, ctx.Err() == nil
}
