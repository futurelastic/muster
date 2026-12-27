package codex

import (
	"context"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// Subscribe implements driver.Driver: a session's creation, its change of state and
// its close, and an account that begins or ends to refuse work.
func (d *Driver) Subscribe(_ context.Context, _ fleet.Request, f driver.SubscribeFilter) (driver.EventStream, error) {
	d.quotaMu.Lock()
	defer d.quotaMu.Unlock()
	// A stream that opens while an account refuses work hears of it first.
	var first []fleet.Event
	for _, q := range d.plans.blocks() {
		first = append(first, d.quotaEvent(q.Credential, &q))
	}
	return d.watchers.Subscribe(f, first...), nil
}

func (d *Driver) announce(rec record, kind fleet.EventKind, payload any) {
	d.watchers.Publish(rec.ID, rec.Cwd, fleet.Event{Machine: d.machine, Kind: kind, Payload: payload})
}

func (d *Driver) announceState(s *session) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d.announceNow(s)
}

// announceNow is announceState for a caller that has the session's lock, so that two
// events cannot change places. Publishing never blocks.
func (d *Driver) announceNow(s *session) {
	d.announce(s.rec, fleet.EventSessionState, fleet.SessionStatePayload{Ref: d.refTo(s.rec), State: d.current(s)})
}
