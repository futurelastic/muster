package codex

import (
	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// replay answers a repeat of a completed create with the session it made.
func (d *Driver) replay(key string, prior driver.Created, req fleet.Request) (fleet.Session, error) {
	if fleet.BodyChanged(prior.Digest, req.BodyDigest) {
		return fleet.Session{}, fleet.KeyReusedError(key, d.machine)
	}
	s := d.find(prior.ID)
	if s == nil {
		return fleet.Session{}, &fleet.Error{Kind: fleet.ErrorConflict, Machine: d.machine, Reason: fleet.ReasonReplayOfEndedSession,
			Message: "create: the session this idempotency key made has been closed; use a new key for a new session"}
	}
	out := d.describe(s)
	out.Replayed = true
	out.DeliveredBy = s.deliveredBy()
	return out, nil
}
