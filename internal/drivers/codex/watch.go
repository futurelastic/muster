package codex

import (
	"context"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// Subscribe implements driver.Driver: a session's creation, its change of state and
// its close.
func (d *Driver) Subscribe(_ context.Context, _ fleet.Request, f driver.SubscribeFilter) (driver.EventStream, error) {
	return d.watchers.Subscribe(f), nil
}

func (d *Driver) announce(s *session, kind fleet.EventKind, payload any) {
	d.watchers.Publish(s.rec.ID, s.rec.Cwd, fleet.Event{Machine: d.machine, Kind: kind, Payload: payload})
}

func (d *Driver) announceState(s *session) {
	d.announce(s, fleet.EventSessionState, fleet.SessionStatePayload{Ref: d.ref(s), State: d.describe(s).State})
}
