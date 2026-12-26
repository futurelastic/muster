package codex

import (
	"context"
	"errors"
	"sync"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// watchBuffer is how many events a stream keeps for a reader that does not read. Past
// it the stream ends, which the service reads as a gap, rather than drop one.
const watchBuffer = 256

var errFellBehind = errors.New("codex: the event stream's reader fell behind")

// watchers are the open event streams.
type watchers struct {
	mu   sync.Mutex
	open map[*stream]bool
}

type stream struct {
	from   *watchers
	filter driver.SubscribeFilter
	events chan fleet.Event
	once   sync.Once
	ended  chan struct{}
	err    error // set before ended is closed
}

// Subscribe implements driver.Driver: a session's creation, its change of state and
// its close.
func (d *Driver) Subscribe(_ context.Context, _ fleet.Request, f driver.SubscribeFilter) (driver.EventStream, error) {
	s := &stream{from: &d.watchers, filter: f, events: make(chan fleet.Event, watchBuffer), ended: make(chan struct{})}
	d.watchers.mu.Lock()
	defer d.watchers.mu.Unlock()
	if d.watchers.open == nil {
		d.watchers.open = map[*stream]bool{}
	}
	d.watchers.open[s] = true
	return s, nil
}

func (s *stream) Next(ctx context.Context) (fleet.Event, error) {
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

func (s *stream) end(err error) {
	s.once.Do(func() {
		s.err = err
		close(s.ended)
	})
}

func (s *stream) Close() error {
	s.end(context.Canceled)
	s.from.mu.Lock()
	defer s.from.mu.Unlock()
	delete(s.from.open, s)
	return nil
}

func (d *Driver) announce(s *session, kind fleet.EventKind, payload any) {
	d.watchers.mu.Lock()
	defer d.watchers.mu.Unlock()
	for w := range d.watchers.open {
		if !w.filter.Matches(s.rec.ID, s.rec.Cwd) {
			continue
		}
		select {
		case w.events <- fleet.Event{Machine: d.machine, Kind: kind, Payload: payload}:
		default:
			w.end(errFellBehind)
			delete(d.watchers.open, w)
		}
	}
}

func (d *Driver) announceState(s *session) {
	d.announce(s, fleet.EventSessionState, fleet.SessionStatePayload{Ref: d.ref(s), State: d.describe(s).State})
}
