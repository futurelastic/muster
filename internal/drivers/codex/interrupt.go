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

// Interrupt implements driver.Driver (ADR 901 § 5): the session stops working. The turn
// that runs is stopped, and so is the turn of every sub-agent of it, at any depth. Codex
// ends a turn and leaves its commands running, so the commands of the stopped turns are
// ended after them. One that an earlier turn of the session's own thread left running on
// purpose is not touched. A message the turn had not read is written again only after all
// of this, since it holds the session.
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
	// Ending the last turn can free the session to move to another seat (canLeave): not
	// before the server has been asked all that follows.
	s.setInterrupting(true)
	defer s.setInterrupting(false)
	// All of it is finished whether or not the caller waits.
	done, err := d.stopTurns(s, l)
	if err != nil {
		return fleet.Ack{}, err
	}
	note := d.endCommands(l, done.commands(s))
	if done.works > 0 || done.untold {
		what := "no turn of the session itself runs"
		if done.own {
			what = "the session's own turn was stopped"
		}
		rest := "whether a sub-agent of it still works could not be told"
		if done.works > 0 {
			rest = fmt.Sprintf("%d sub-agent(s) of it could not be confirmed stopped", done.works)
		}
		if note != "" {
			rest += "; " + note
		}
		return fleet.Ack{}, d.fail(fleet.ErrorUnreachable, true, "interrupt: "+what+", and "+rest+"; ask again")
	}
	s.interruptAnswered()
	if len(done.stopped) == 0 {
		if done.ownEnded {
			return fleet.Ack{Accepted: true, Note: "the turn had already ended"}, nil
		}
		return fleet.Ack{Accepted: true, Note: "no turn runs"}, nil
	}
	return fleet.Ack{Accepted: true, Note: note}, nil
}

// setInterrupting says whether an interrupt is under way, and has the session's watcher
// look again.
func (s *session) setInterrupting(yes bool) {
	s.mu.Lock()
	s.interrupting = yes
	s.mu.Unlock()
	s.wake()
}

// interrupted is what an interrupt did with the turns.
type interrupted struct {
	// stopped are the turns it stopped, and named what was known of their commands when
	// each was asked to stop.
	stopped []turnRef
	named   map[turnRef]commandsToEnd
	// own: the session's own turn is one of them; ownEnded: it was over by itself.
	own, ownEnded bool
	// works is how many sub-agents could not be confirmed stopped, and untold says that
	// whether there are any more could not be told.
	works  int
	untold bool
}

// commandsToEnd are commands of one thread: these items, or every one of the thread.
type commandsToEnd struct {
	thread string
	items  []string
	all    bool
}

// commands are what the stopped turns started: what was known when they were asked to
// stop, and what has been said since.
func (in *interrupted) commands(s *session) (out []commandsToEnd) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range in.stopped {
		of := in.named[t]
		items, unnamed := s.view.commandsOf(t)
		of.thread, of.all = t.thread, of.all || unnamed
		for _, item := range items {
			if !slices.Contains(of.items, item) {
				of.items = append(of.items, item)
			}
		}
		if len(of.items) > 0 || of.all {
			out = append(out, of)
		}
	}
	return out
}

// stopTurns stops every turn of the session that runs, in passes, until the server and the
// journal both show none: a sub-agent can start one while the others are stopped. It
// fails only when the session's own turn was not confirmed stopped.
func (d *Driver) stopTurns(s *session, l *link) (*interrupted, error) {
	ctx, cancel := context.WithTimeout(d.ctx, d.limits.answer)
	defer cancel()
	s.mu.Lock()
	thread := s.rec.ID
	s.mu.Unlock()
	in := &interrupted{named: map[turnRef]commandsToEnd{}}
	// over are the turns that were stopped or had ended; kept are those the server would
	// not stop, which are not asked again: that is the caller's to do.
	over, kept := map[turnRef]bool{}, map[turnRef]bool{}
	for {
		s.mu.Lock()
		running := s.view.running()
		s.mu.Unlock()
		for _, t := range running {
			if over[t] || kept[t] {
				continue
			}
			s.mu.Lock()
			items, unnamed := s.view.commandsOf(t)
			s.mu.Unlock()
			err := l.call(ctx, "turn/interrupt", map[string]any{"threadId": t.thread, "turnId": t.turn}, nil)
			var refused *rpcError
			switch {
			case err == nil:
				over[t] = true
				in.stopped, in.named[t] = append(in.stopped, t), commandsToEnd{items: items, all: unnamed}
				in.own = in.own || t.thread == thread
			case errors.As(err, &refused) && (turnIsOver(refused) || t.thread != thread && threadIsGone(refused)):
				over[t] = true
				if t.thread == thread {
					in.ownEnded = true
				} else {
					d.amend(s, func(v *view) { v.subOver(t, d.now()) })
				}
			case t.thread == thread:
				return nil, d.fail(fleet.ErrorUnreachable, true, "interrupt: the session's server did not confirm that the turn was stopped; ask again")
			default:
				kept[t] = true
			}
		}

		s.mu.Lock()
		gaps := s.view.gaps
		s.mu.Unlock()
		listed, complete, err := workingSubs(ctx, l, thread)
		if err == nil {
			d.amend(s, func(v *view) { v.listed(listed, complete, gaps, d.now()) })
		}

		s.mu.Lock()
		unknown := err != nil || !complete || s.view.Blind || s.view.unlisted
		running = append(s.view.running(), listed...)
		s.mu.Unlock()
		works, open := map[string]bool{}, false
		for _, t := range running {
			if !over[t] {
				works[t.thread] = true
				open = open || !kept[t]
			}
		}
		if !unknown && !open {
			in.works = len(works)
			return in, nil
		}
		select {
		case <-ctx.Done():
		case <-l.done:
		case <-time.After(d.limits.commands / 30):
			continue
		}
		delete(works, thread)
		in.works, in.untold = len(works), unknown
		return in, nil
	}
}

// turnIsOver: the server's words for a turn that is not there to be stopped.
func turnIsOver(e *rpcError) bool {
	return e.Message == "no active turn to interrupt" || strings.HasPrefix(e.Message, "expected active turn id ")
}

// threadIsGone: the server has no such thread, so none of its turns runs.
func threadIsGone(e *rpcError) bool { return strings.HasPrefix(e.Message, "thread not found: ") }

// interruptAnswered: the state no longer says that a request may have been lost in a gap,
// unless there was another gap meanwhile. The session's watcher saves that.
func (s *session) interruptAnswered() {
	s.mu.Lock()
	s.view.Torn = s.view.Torn && s.view.Blind
	s.mu.Unlock()
	s.wake()
}

// endCommands ends the running commands among these, and says of what it could not
// confirm. It never sends …/clean, which would end every other one too.
func (d *Driver) endCommands(l *link, of []commandsToEnd) (note string) {
	if len(of) == 0 {
		return ""
	}
	ctx, cancel := context.WithTimeout(d.ctx, d.limits.commands)
	defer cancel()
	// left is how many of each still run, -1 until the server has said it.
	left := make([]int, len(of))
	for i := range left {
		left[i] = -1
	}
	for {
		pending := false
		for i, c := range of {
			if left[i] == 0 {
				continue
			}
			if running, err := listCommands(ctx, l, c); err == nil {
				left[i] = len(running)
				for _, process := range running {
					_ = l.call(ctx, "thread/backgroundTerminals/terminate", map[string]any{"threadId": c.thread, "processId": process}, nil)
				}
			}
			pending = pending || left[i] != 0
		}
		if !pending {
			return ""
		}
		select {
		case <-ctx.Done():
		case <-l.done:
		case <-time.After(d.limits.commands / 30):
			continue
		}
		count := 0
		for _, n := range left {
			if n < 0 {
				return "the turn was stopped; whether a command it started still runs could not be told"
			}
			count += n
		}
		return fmt.Sprintf("the turn was stopped; %d command(s) it started could not be confirmed ended", count)
	}
}

// listCommands are the process ids of the running commands that are among these.
func listCommands(ctx context.Context, l *link, of commandsToEnd) ([]string, error) {
	var out []string
	params := map[string]any{"threadId": of.thread}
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
			if of.all || slices.Contains(of.items, t.ItemID) {
				out = append(out, t.ProcessID)
			}
		}
		if page.Next == nil || *page.Next == "" {
			return out, nil
		}
		params["cursor"] = *page.Next
	}
}
