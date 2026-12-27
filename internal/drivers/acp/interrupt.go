package acp

import (
	"context"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// An interrupt cancels the running turn (ADR 805 § 5) and is over when the turn
// is. A turn that does not settle leaves an agent that takes no further prompt,
// so its agent is replaced.

// cancelledOutcome is the answer to a request for permission of a cancelled turn.
var cancelledOutcome = map[string]any{"outcome": map[string]string{"outcome": "cancelled"}}

const unsettled = "the turn did not settle, so its agent is being stopped and started again"

// Interrupt implements driver.Driver.
func (d *Driver) Interrupt(ctx context.Context, _ fleet.Request, ref fleet.SessionRef) (fleet.Ack, error) {
	s := d.find(ref.ID)
	if s == nil {
		return fleet.Ack{}, d.noSession(ref)
	}
	release, err := s.hold(ctx)
	if err != nil {
		return fleet.Ack{}, &driver.StepTimeout{Step: "waiting for a message that is being written; the turn was not interrupted", Err: err}
	}
	s.mu.Lock()
	gone, up, dead := s.gone, s.up, !s.up && s.state.Status == fleet.StatusDead
	ending := s.rec.Ending
	l, id := s.link, s.rec.ID
	open := s.view.Prompt != 0 || len(s.view.permissions()) > 0
	s.mu.Unlock()
	accepted := func(note string) (fleet.Ack, error) {
		release()
		return fleet.Ack{Accepted: true, Note: note}, nil
	}
	switch {
	case ending:
		release()
		return fleet.Ack{}, &fleet.Error{Kind: fleet.ErrorConflict, Machine: d.machine, Session: &ref,
			Message: "a close of the session has begun; close it again if it does not finish"}
	case gone:
		release()
		return fleet.Ack{}, d.noSession(ref)
	case dead:
		release()
		return fleet.Ack{}, &fleet.Error{Kind: fleet.ErrorConflict, Machine: d.machine, Session: &ref,
			Message: "the session's agent has ended and is not started again; close the session"}
	case !up || l == nil:
		return accepted("no turn runs: the session's agent is being started or reached")
	case !open:
		return accepted("no turn runs")
	case !d.enter():
		release()
		return fleet.Ack{}, d.fail(fleet.ErrorUnreachable, true, "the service is stopping")
	}
	type answer struct {
		ack fleet.Ack
		err error
	}
	done := make(chan answer, 1)
	go func() {
		defer d.wg.Done()
		defer release()
		ack, err := d.stopTurn(s, l, id)
		done <- answer{ack, err}
	}()
	select {
	case a := <-done:
		return a.ack, a.err
	case <-ctx.Done():
		return fleet.Ack{Accepted: true, Note: "the interrupt goes on; the turn has not settled yet"}, nil
	}
}

// stopTurn cancels the turn and waits for it to end. The caller holds the session.
func (d *Driver) stopTurn(s *session, l *link, id string) (fleet.Ack, error) {
	// Written first: with a request for permission answered before it, the agent
	// could go on with the turn once more.
	if err := l.notify("session/cancel", map[string]string{"sessionId": id}); err != nil {
		l.close()
		return fleet.Ack{}, d.fail(fleet.ErrorUnreachable, true, "the interrupt could not be written to the session's agent")
	}
	answered := map[string]bool{}
	settle := time.NewTimer(d.limits.settle)
	defer settle.Stop()
	stuck := false
	for {
		s.mu.Lock()
		current, changed, gone := s.link == l, s.changed, s.gone
		running := s.view.Prompt != 0
		asks := s.view.permissions()
		s.mu.Unlock()
		if gone || (!running && len(asks) == 0) {
			ack := fleet.Ack{Accepted: true}
			if stuck {
				ack.Note = unsettled
			}
			return ack, nil
		}
		for _, a := range asks {
			if current && !answered[string(a.ID)] {
				answered[string(a.ID)] = true
				_ = l.reply(a.ID, cancelledOutcome)
			}
		}
		select {
		case <-changed:
		case <-settle.C:
			if stuck {
				return fleet.Ack{Accepted: true, Note: unsettled}, nil
			}
			stuck = true
			s.mu.Lock()
			if s.link == l && s.up {
				s.stuck = "an interrupted turn did not settle"
			}
			s.mu.Unlock()
			s.wake()
			settle.Reset(d.limits.settle)
		case <-d.ctx.Done():
			return fleet.Ack{Accepted: true, Note: "the service stopped before the turn had settled"}, nil
		}
	}
}
