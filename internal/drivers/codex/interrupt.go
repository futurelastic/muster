package codex

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// noTurnToInterrupt tells the refusals of an interrupt that say the turn is not there
// any more.
func noTurnToInterrupt(e *rpcError) bool {
	return e.Message == "no active turn to interrupt" || strings.HasPrefix(e.Message, "expected active turn id ")
}

// Interrupt implements driver.Driver, in two steps (ADR 901 § 5): Codex ends a turn and
// leaves its command running, so the turn's own commands are ended after it. One that an
// earlier turn left running on purpose is not touched. A message the turn had not read
// is written again only after both, since they hold the session.
func (d *Driver) Interrupt(ctx context.Context, _ fleet.Request, ref fleet.SessionRef) (fleet.Ack, error) {
	s := d.find(ref.ID)
	if s == nil {
		return fleet.Ack{}, d.noSession(ref)
	}
	release, err := s.hold(ctx)
	if err != nil {
		return fleet.Ack{}, &driver.StepTimeout{Step: "waiting for a message of this session to be written; nothing was stopped", Err: err}
	}
	defer release()
	l, err := d.ready(s)
	if err != nil {
		return fleet.Ack{}, err
	}
	commands := func(turn string) []string {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.view.CommandsOf != turn {
			return nil
		}
		return slices.Clone(s.view.Commands)
	}
	s.mu.Lock()
	turn, thread, asking := s.view.Turn, s.rec.ID, s.view.asking() != nil
	s.mu.Unlock()
	if turn == "" {
		s.interruptAnswered()
		if asking {
			return fleet.Ack{Accepted: true, Note: "no turn of the session itself runs; " + subAgentAsks}, nil
		}
		return fleet.Ack{Accepted: true, Note: "no turn runs"}, nil
	}
	its := commands(turn)
	// Both steps are finished whether or not the caller waits.
	call, cancel := context.WithTimeout(d.ctx, d.limits.answer)
	defer cancel()
	err = l.call(call, "turn/interrupt", map[string]any{"threadId": thread, "turnId": turn}, nil)
	var refused *rpcError
	switch {
	case err == nil:
		s.interruptAnswered()
	case errors.As(err, &refused) && noTurnToInterrupt(refused):
		s.interruptAnswered()
		return fleet.Ack{Accepted: true, Note: "the turn had already ended"}, nil
	default:
		return fleet.Ack{}, d.fail(fleet.ErrorUnreachable, true, "interrupt: the session's server did not confirm that the turn was stopped; ask again")
	}
	for _, c := range commands(turn) { // one can have started while the server was asked
		if !slices.Contains(its, c) {
			its = append(its, c)
		}
	}
	note := d.endCommands(l, thread, its)
	s.mu.Lock()
	if a := s.view.asking(); note == "" && a != nil && a.Thread != thread {
		note = "the turn was stopped; " + subAgentAsks
	}
	s.mu.Unlock()
	return fleet.Ack{Accepted: true, Note: note}, nil
}

// interruptAnswered: the state no longer says that a request may have been lost in a gap,
// unless there was another gap meanwhile. The session's watcher saves that.
func (s *session) interruptAnswered() {
	s.mu.Lock()
	s.view.Torn = s.view.Torn && s.view.Blind
	s.mu.Unlock()
	s.wake()
}

// subAgentAsks: an interrupt is of the session's own turn, so this one stays.
const subAgentAsks = "a sub-agent of it waits for the answer to an approval request, which can be refused or cancelled"

// endCommands ends the running commands among the given items, and says of what it could
// not confirm. It never sends …/clean, which would end every other one too.
func (d *Driver) endCommands(l *link, thread string, items []string) (note string) {
	if len(items) == 0 {
		return ""
	}
	ctx, cancel := context.WithTimeout(d.ctx, d.limits.commands)
	defer cancel()
	left := -1
	for {
		running, err := listCommands(ctx, l, thread, items)
		if err == nil {
			if left = len(running); left == 0 {
				return ""
			}
			for _, process := range running {
				_ = l.call(ctx, "thread/backgroundTerminals/terminate", map[string]any{"threadId": thread, "processId": process}, nil)
			}
		}
		select {
		case <-ctx.Done():
		case <-l.done:
		case <-time.After(d.limits.commands / 30):
			continue
		}
		if left < 0 {
			return "the turn was stopped; whether a command it started still runs could not be told"
		}
		return fmt.Sprintf("the turn was stopped; %d command(s) it started could not be confirmed ended", left)
	}
}

// listCommands are the process ids of the thread's running commands that belong to the
// items.
func listCommands(ctx context.Context, l *link, thread string, items []string) ([]string, error) {
	var out []string
	params := map[string]any{"threadId": thread}
	for {
		var page struct {
			Data []struct {
				ItemID    string `json:"itemId"`
				ProcessID string `json:"processId"`
			} `json:"data"`
			Next *string `json:"nextCursor"`
		}
		if err := l.call(ctx, "thread/backgroundTerminals/list", params, &page); err != nil {
			return nil, err
		}
		for _, t := range page.Data {
			if slices.Contains(items, t.ItemID) {
				out = append(out, t.ProcessID)
			}
		}
		if page.Next == nil || *page.Next == "" {
			return out, nil
		}
		params["cursor"] = *page.Next
	}
}
