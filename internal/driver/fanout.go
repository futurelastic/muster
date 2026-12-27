package driver

import (
	"context"
	"errors"
	"sync"

	fleet "github.com/futurelastic/muster"
)

// fanoutBuffer is how many events a stream keeps for a reader that does not read.
// Past it the stream ends, which the service reads as a gap, rather than drop one.
const fanoutBuffer = 256

var errFellBehind = errors.New("driver: the event stream's reader fell behind")

// Fanout is the open event streams of a driver that makes its own events. The zero
// value is ready.
type Fanout struct {
	mu   sync.Mutex
	open map[*fanStream]bool
}

type fanStream struct {
	from   *Fanout
	filter SubscribeFilter
	events chan fleet.Event
	once   sync.Once
	ended  chan struct{}
	err    error // set before ended is closed
}

// Subscribe opens a stream of what Publish sends that the filter matches, and of all
// PublishAll sends. first are what it says before anything else, whatever the filter: a
// caller that must miss nothing in between holds a lock of its own that its publishing
// takes too. More of them than a stream keeps end it, as any other events would.
func (f *Fanout) Subscribe(filter SubscribeFilter, first ...fleet.Event) EventStream {
	s := &fanStream{from: f, filter: filter, events: make(chan fleet.Event, fanoutBuffer), ended: make(chan struct{})}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.open == nil {
		f.open = map[*fanStream]bool{}
	}
	f.open[s] = true
	for _, ev := range first {
		f.sendLocked(s, ev)
	}
	return s
}

// Publish sends one event about the session with this id, working in cwd. It never
// blocks.
func (f *Fanout) Publish(id, cwd string, ev fleet.Event) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for s := range f.open {
		if s.filter.Matches(id, cwd) {
			f.sendLocked(s, ev)
		}
	}
}

// PublishAll sends an event that is about no session. A filter names sessions, so it
// keeps none of these back. It never blocks.
func (f *Fanout) PublishAll(ev fleet.Event) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for s := range f.open {
		f.sendLocked(s, ev)
	}
}

func (f *Fanout) sendLocked(s *fanStream, ev fleet.Event) {
	if !f.open[s] {
		return
	}
	select {
	case s.events <- ev:
	default:
		s.end(errFellBehind)
		delete(f.open, s)
	}
}

func (s *fanStream) Next(ctx context.Context) (fleet.Event, error) {
	select {
	case e := <-s.events:
		return e, nil
	default:
	}
	select {
	case e := <-s.events:
		return e, nil
	case <-s.ended:
		return fleet.Event{}, s.err
	case <-ctx.Done():
		return fleet.Event{}, ctx.Err()
	}
}

func (s *fanStream) end(err error) {
	s.once.Do(func() {
		s.err = err
		close(s.ended)
	})
}

func (s *fanStream) Close() error {
	s.end(context.Canceled)
	s.from.mu.Lock()
	defer s.from.mu.Unlock()
	delete(s.from.open, s)
	return nil
}
