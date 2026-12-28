package refresh

import (
	"context"
	"sync"
	"testing"
	"time"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// A read that worked is due again after Every, one that failed after Retry, both
// by the wall clock: the clock jumps here, as it does when a machine sleeps, and
// no timer counted the time.
func TestRun_TheNextReadIsDueByTheWallClock(t *testing.T) {
	c := &clock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	s := Daily()
	s.Check = time.Millisecond

	type call struct{ first bool }
	calls := make(chan call)
	worked := make(chan bool)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.Run(ctx, c.now, func(first bool) bool {
			calls <- call{first}
			return <-worked
		})
	}()

	next := func(first bool) {
		t.Helper()
		select {
		case got := <-calls:
			if got.first != first {
				t.Errorf("first = %v, want %v", got.first, first)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("no read")
		}
	}
	quiet := func(what string) {
		t.Helper()
		select {
		case <-calls:
			t.Fatalf("a read %s", what)
		case <-time.After(30 * time.Millisecond):
		}
	}
	// settle lets Run take its due time from the clock before the clock moves.
	settle := func() { time.Sleep(20 * time.Millisecond) }

	next(true)
	worked <- true
	settle()
	c.advance(s.Retry + time.Minute)
	quiet("an hour after one that worked")
	c.advance(s.Every)
	next(false)

	worked <- false
	settle()
	quiet("at once after one that failed")
	c.advance(s.Retry + time.Minute)
	next(false)

	worked <- true
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not end with its context")
	}
}
