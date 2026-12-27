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

const (
	unsettled = "the turn did not settle, so its agent is being stopped and started again"
	unreached = "the connection to the session's agent broke while its turn was being cancelled, and it is not known " +
		"whether the turn ended; read the session's state, and interrupt again if it still runs"
)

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
	// With no agent up, none runs a turn while one is being started or waits to be.
	// One that is only out of reach may well run on.
	noAgent := !s.up && (s.parked || s.state.Status == fleet.StatusStarting)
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
	case noAgent:
		return accepted("no turn runs: the session's agent is being started, or waits to be")
	case !up || l == nil:
		release()
		return fleet.Ack{}, d.fail(fleet.ErrorUnreachable, true,
			"the session's agent is not reached, so whether a turn runs is not known; nothing was written, interrupt again in a moment")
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
// A connection that breaks meanwhile may have lost the cancel, so it is written
// again on the next one.
func (d *Driver) stopTurn(s *session, l *link, id string) (fleet.Ack, error) {
	const broke = "the connection to the session's agent broke while a turn was cancelled, and is made again"
	// Written first: with a request for permission answered before it, the agent
	// could go on with the turn once more.
	cancel := func() error { return l.notify("session/cancel", map[string]string{"sessionId": id}) }
	if err := cancel(); err != nil {
		d.giveUp(s, l, broke)
		return fleet.Ack{}, d.fail(fleet.ErrorUnreachable, true, "the interrupt could not be written to the session's agent")
	}
	answered := map[string]bool{}
	settle := time.NewTimer(d.limits.settle)
	defer settle.Stop()
	stuck, moved := false, false
	for {
		s.mu.Lock()
		var now *link // the one to the agent, nil while it is not reached
		if s.up {
			now = s.link
		}
		changed, gone := s.changed, s.gone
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
		if now != nil && now != l && !stuck {
			l, answered = now, map[string]bool{}
			if err := cancel(); err != nil {
				d.giveUp(s, l, broke)
				continue
			}
			if !moved { // once: connections that keep breaking do not put off the end
				moved = true
				settle.Reset(d.limits.settle)
			}
		}
		if now == l {
			for _, a := range asks {
				if !answered[string(a.ID)] {
					answered[string(a.ID)] = true
					_ = l.reply(a.ID, cancelledOutcome)
				}
			}
		}
		select {
		case <-changed:
		case <-settle.C:
			if stuck {
				return fleet.Ack{Accepted: true, Note: unsettled}, nil
			}
			s.mu.Lock()
			if s.up && s.link != nil {
				stuck, s.stuck = true, "an interrupted turn did not settle"
			}
			s.mu.Unlock()
			if !stuck {
				return fleet.Ack{Accepted: true, Note: unreached}, nil
			}
			s.wake()
			settle.Reset(d.limits.settle)
		case <-d.ctx.Done():
			return fleet.Ack{Accepted: true, Note: "the service stopped before the turn had settled"}, nil
		}
	}
}
