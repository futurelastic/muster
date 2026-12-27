package acp

import (
	"context"
	"fmt"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// Delivery (ADR 805 § 5). A session holds one prompt at a time. A second message
// is refused as one that clears by itself, so the service holds it and sends it
// after the turn (ADR 588); this driver queues nothing. The protocol confirms no
// delivery before the turn's answer, so a message that was wholly written to the
// agent is `queued` and never `delivered`.

func refused(format string, args ...any) fleet.DeliveryReceipt {
	return fleet.DeliveryReceipt{Outcome: fleet.OutcomeRefused, Reason: fmt.Sprintf(format, args...)}
}

func unknown(reason string) fleet.DeliveryReceipt {
	return fleet.DeliveryReceipt{Outcome: fleet.OutcomeUnknown, Reason: reason}
}

func queued() fleet.DeliveryReceipt {
	return fleet.DeliveryReceipt{Outcome: fleet.OutcomeQueued,
		Reason: "the message was written to the agent's input; the protocol confirms nothing more before the turn ends"}
}

func notReady(why string) error {
	return fmt.Errorf("%s; nothing was written, send again in a moment: %w", why, driver.ErrSessionNotReady)
}

// Send implements driver.Driver: a message starts a turn.
func (d *Driver) Send(ctx context.Context, req fleet.Request, ref fleet.SessionRef, text string, opts driver.SendOptions) (fleet.DeliveryReceipt, error) {
	s := d.find(ref.ID)
	// muster #938: s is what gets written to, so a run that is the one meant here
	// stays the one written to.
	if want := req.Expect.StartedAt; want != nil && (s == nil || !s.record().StartedAt.Equal(*want)) {
		return fleet.DeliveryReceipt{}, driver.ErrAnotherSession
	}
	switch {
	case s == nil:
		return fleet.DeliveryReceipt{}, d.noSession(ref)
	case opts.Route != "" && opts.Route != fleet.RouteAuto && opts.Route != fleet.RouteTerminal:
		return refused("route %q names a delivery module, and the %s runtime has none. Nothing was written", string(opts.Route), d.runtime), nil
	case opts.ResumeIfStranded || opts.ReplaceIfStranded:
		return refused("the %s runtime has no composer, so no text can be stranded in one. Nothing was written", d.runtime), nil
	case !opts.Submit:
		return fleet.DeliveryReceipt{}, driver.ErrUnsupported
	}
	// A command reaches the agent as it was typed, so it gets no person line.
	person := opts.Person
	if d.profile.readsAsCommand(text) {
		person = ""
		if !opts.HumanRelay {
			return refused("this agent reads a message beginning with %q as a command of its own, and one it does not know ends the turn with nothing done. "+
				"Nothing was written; only a caller holding the human-relay grant sends one. Rephrase if a message was meant", d.profile.commandPrefix), nil
		}
	}
	block := driver.LabelledBlock(text, opts.From, person, opts.ReplyNumber)

	// Looked at first, so that a message that cannot go now does not wait for the
	// session's turn at writing.
	if receipt, err := d.ready(s); receipt != nil || err != nil {
		return deref(receipt), err
	}
	wait, cancel := context.WithTimeout(ctx, d.limits.confirm)
	defer cancel()
	release, err := s.hold(wait)
	if err != nil {
		if ctx.Err() != nil {
			return fleet.DeliveryReceipt{}, &driver.StepTimeout{Step: "waiting for an earlier message or interrupt of this session; nothing was written", Err: ctx.Err()}
		}
		return fleet.DeliveryReceipt{}, notReady("an earlier message or interrupt of this session is still being written")
	}
	return d.deliver(ctx, s, outgoing{text: block, delivery: opts.DeliveryID, labelled: block != text, writing: opts.Writing}, release)
}

func deref(r *fleet.DeliveryReceipt) fleet.DeliveryReceipt {
	if r == nil {
		return fleet.DeliveryReceipt{}
	}
	return *r
}

// hold takes the session's turn at writing. Everything that looks at the session
// and then writes to its agent does both while it holds this. release may be
// called more than once.
func (s *session) hold(ctx context.Context) (release func(), err error) {
	select {
	case s.writing <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	held := true
	return func() {
		if held {
			held = false
			<-s.writing
		}
	}, nil
}

// outgoing is one message to be written: delivery is the call that asked for it,
// "" for none, and writing is called just before the write (muster #605), and may
// be nil.
type outgoing struct {
	text, delivery string
	labelled       bool
	writing        func()
}

// ready says why a session cannot take a message now: a receipt, or an error. Both
// are nil when it can. The receipt of a session that is busy clears by itself; the
// one of a dead session does not, and is a receipt so that a held message ends
// `refused` and not `unknown`.
func (d *Driver) ready(s *session) (*fleet.DeliveryReceipt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, err := d.reached(s); r != nil || err != nil {
		return r, err
	}
	if s.view.Prompt != 0 || len(s.view.permissions()) > 0 {
		r := refused("a turn is running, and the agent takes one prompt at a time; nothing was written").Clearing()
		return &r, nil
	}
	return nil, nil
}

// reached says why nothing can be written to a session's agent now, as ready does;
// both are nil when something can. The caller has the session's lock.
func (d *Driver) reached(s *session) (*fleet.DeliveryReceipt, error) {
	switch {
	case s.rec.Ending:
		r := refused("a close of the session has begun, and nothing was written; close it again if it does not finish")
		return &r, nil
	case s.gone:
		return nil, d.noSession(d.refTo(s.rec))
	case !s.up && s.state.Status == fleet.StatusDead:
		r := refused("the session's agent has ended and is not started again, and nothing was written; close the session")
		return &r, nil
	case !s.up || s.link == nil || s.link.over() || s.stuck != "" || s.view.Exited || s.view.Blind || s.view.Broken:
		return nil, notReady("the session's agent is being started or reached")
	}
	return nil, nil
}

// deliver writes a message as the session's prompt and waits a moment to hear that
// it was written. The caller holds the session, and release is called once the
// journal holds the prompt. A caller that leaves does not stop the write: the
// driver goes on following it.
func (d *Driver) deliver(ctx context.Context, s *session, m outgoing, release func()) (fleet.DeliveryReceipt, error) {
	if receipt, err := d.ready(s); receipt != nil || err != nil {
		release()
		return deref(receipt), err
	}
	if !d.enter() {
		release()
		return fleet.DeliveryReceipt{}, d.fail(fleet.ErrorUnreachable, true, "the service is stopping")
	}
	type answer struct {
		receipt fleet.DeliveryReceipt
		err     error
	}
	done := make(chan answer, 1)
	go func() {
		defer d.wg.Done()
		defer release()
		receipt, err := d.put(s, m, release)
		done <- answer{receipt, err}
	}()
	select {
	case a := <-done:
		return a.receipt, a.err
	case <-ctx.Done():
		return unknown("the caller left before it was known whether the message was written to the agent"), nil
	}
}

// enter counts one more piece of work that outlives its call, unless the service
// is stopping.
func (d *Driver) enter() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return false
	}
	d.wg.Add(1)
	return true
}

// put writes the prompt and waits to hear what became of the line (await).
func (d *Driver) put(s *session, m outgoing, release func()) (fleet.DeliveryReceipt, error) {
	s.mu.Lock()
	l, sessionID := s.link, s.rec.ID
	s.mu.Unlock()
	if l == nil {
		return fleet.DeliveryReceipt{}, notReady("the session's agent is being reached")
	}
	id := l.nextID()
	unlink := d.link(sessionID, id, m.text, m.delivery, m.labelled)
	if m.writing != nil {
		m.writing()
	}
	notTaken, forget, err := l.prompt(id, map[string]any{"sessionId": sessionID,
		"prompt": []any{map[string]string{"type": "text", "text": m.text}}})
	if err != nil {
		// The connection to the keeper broke while the line was on it.
		d.giveUp(s, l, "the connection to the session's agent broke while a message was written, and is made again")
		return unknown("the connection to the session's agent broke while the message was written"), nil
	}
	defer forget()
	return d.await(s, l, id, func(v *view) written { return v.write }, notTaken, unlink, release, "message", queued())
}

// await reads from the journal what became of a line that was handed to the
// keeper: the line of id in the view's fate, called what in the receipt, whose
// receipt is sent once it was written. It returns while the caller still holds
// the session: where it cannot say that the journal holds the line, the link is
// given up first, so that nobody writes a second one over it. Attaching again is
// the keeper's cut-off (ADR 890 § 7): the line is in the journal by then, or
// never will be. notWritten is called where the keeper says that nothing of the
// line reached the agent.
func (d *Driver) await(s *session, l *link, id int64, fate func(*view) written, notTaken <-chan string, notWritten, release func(),
	what string, sent fleet.DeliveryReceipt) (fleet.DeliveryReceipt, error) {
	broke := "the connection to the session's agent broke while the " + what + " was written, and is made again"
	deadline := time.NewTimer(d.limits.confirm)
	defer deadline.Stop()
	lost, journaled := false, false
	for {
		s.mu.Lock()
		w, exited, changed, current := fate(&s.view), s.view.Exited, s.changed, s.link == l
		s.mu.Unlock()
		if w.id == id {
			journaled = true
			release() // the journal holds the line: whoever looks now sees what it did
			switch {
			case w.failed:
				return unknown("the " + what + " was not wholly written to the agent, which is being replaced"), nil
			case w.sent:
				return sent, nil
			}
		}
		if exited && current {
			return fleet.DeliveryReceipt{Outcome: fleet.OutcomeEnded,
				Reason: "the session's agent ended (" + exitText(l.ended()) + ") while the " + what + " was written to it"}, nil
		}
		if lost || !current {
			d.giveUp(s, l, broke)
			return unknown("the connection to the session's agent broke before it was known whether the " + what + " was written"), nil
		}
		select {
		case <-changed:
		case why := <-notTaken:
			switch why {
			case "busy", "journal", "closed":
				notWritten()
				return fleet.DeliveryReceipt{}, notReady("the session's agent takes no input now")
			case "too-large", "bad-line", "mask":
				notWritten()
				return refused("the %s is one the agent's keeper does not take (%s), and nothing was written", what, why), nil
			}
			return unknown("the agent's keeper did not take the " + what + ", and does not say that nothing of it was written"), nil
		case <-l.done:
			lost = true // what was read before the link ended is looked at once more
		case <-deadline.C:
			s.mu.Lock()
			journaled = journaled || fate(&s.view).id == id
			s.mu.Unlock()
			if !journaled {
				d.giveUp(s, l, "the session's agent has not taken the "+what+" in time, and the connection to it is made again")
			}
			return unknown("it is not known whether the " + what + " was written: the agent has not taken it yet"), nil
		case <-d.ctx.Done():
			return unknown("the service stopped before it was known whether the " + what + " was written"), nil
		}
	}
}

// openWith gives the session the prompt of its create, and tells what became of
// it. The create does not wait for that.
func (d *Driver) openWith(s *session, prompt string, release func()) {
	receipt, err := d.deliver(d.ctx, s, outgoing{text: prompt}, release)
	if err != nil {
		receipt = refused("%s", err.Error())
	}
	if err := d.change(s, false, func(r *record) { r.Prompt = fleet.PromptDelivered(receipt.Outcome, receipt.Reason) }); err != nil && d.ctx.Err() == nil {
		d.logf("%s: what became of a create's prompt could not be written down: %s", d.runtime, bareCause(err))
	}
	s.mu.Lock()
	s.opening = false
	call := s.openedBy
	s.mu.Unlock()
	if d.prompts != nil && call != "" {
		d.prompts.PromptSettled(call, receipt.Outcome)
	}
}
