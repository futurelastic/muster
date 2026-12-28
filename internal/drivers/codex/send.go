package codex

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// Delivery (ADR 901 § 5). A message is delivered when its own id comes back on a user
// message of the thread, and not when the server answers the call: a steer can be
// answered with success and be lost.

// newMessageID names one message of a caller.
func newMessageID(text string) string {
	var b [8]byte
	_, _ = rand.Read(b[:]) // never fails (crypto/rand)
	return messagePrefix + hex.EncodeToString(b[:]) + "-" + textDigest(text)
}

// opensLikeTheProbe: the guard answers such a text as it answers the probe, so it would
// never reach the model.
func opensLikeTheProbe(text string) bool {
	return strings.HasPrefix(strings.TrimSpace(text), probeWord)
}

// notTaken is why the server did not take a message at all.
type notTaken string

const (
	noTurn       notTaken = "no such turn"
	notSteerable notTaken = "not steerable"
)

// whyNotTaken tells apart the refusals of a message that prove it was not taken. "" is
// any other error, after which that is not known.
func whyNotTaken(e *rpcError) notTaken {
	var data struct {
		Info map[string]json.RawMessage `json:"codexErrorInfo"`
	}
	_ = json.Unmarshal(e.Data, &data)
	switch {
	// A new turn during a compaction is refused with no data, and names it in the message.
	case data.Info["activeTurnNotSteerable"] != nil, strings.HasPrefix(e.Message, "cannot steer a "),
		strings.HasPrefix(e.Message, "failed to submit turn input: ActiveTurnNotSteerable "):
		return notSteerable
	case e.Message == "no active turn to steer", strings.HasPrefix(e.Message, "expected active turn id "):
		return noTurn
	}
	return ""
}

func refusal(format string, args ...any) fleet.DeliveryReceipt {
	return fleet.DeliveryReceipt{Outcome: fleet.OutcomeRefused, Reason: fmt.Sprintf(format, args...)}
}

func unknown(reason string) fleet.DeliveryReceipt {
	return fleet.DeliveryReceipt{Outcome: fleet.OutcomeUnknown, Reason: reason}
}

// Send implements driver.Driver: a message starts a turn, or joins the running one.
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
		return refusal("route %q names a delivery module, and the codex runtime has none. Nothing was written", string(opts.Route)), nil
	case opts.ResumeIfStranded || opts.ReplaceIfStranded:
		return refusal("the codex runtime has no composer, so no text can be stranded in one. Nothing was written"), nil
	case !opts.Submit:
		return fleet.DeliveryReceipt{}, driver.ErrUnsupported
	}
	block := driver.LabelledBlock(text, opts.From, opts.Person, opts.ReplyNumber)
	if opensLikeTheProbe(block) {
		return fleet.DeliveryReceipt{}, &fleet.Error{Kind: fleet.ErrorInvalid, Machine: d.machine, Session: &ref,
			Message: "a message to a codex session may not open with " + probeWord + ": its guard answers that itself. Nothing was written"}
	}
	release, err := s.hold(ctx)
	if err != nil {
		return fleet.DeliveryReceipt{}, &driver.StepTimeout{Step: "waiting for an earlier message or interrupt of this session; nothing was written", Err: err}
	}
	return d.deliver(ctx, s, outgoing{text: block, delivery: opts.DeliveryID, labelled: block != text, writing: opts.Writing}, release)
}

// outgoing is a message to a session: its text as it is written, the call it is of, "" for
// a prompt of a create, whether the service put a line before what the caller said, and what
// is called just before the write (muster #605), nil for nothing.
type outgoing struct {
	text, delivery string
	labelled       bool
	writing        func()
}

// hold takes the session's turn at writing. Everything that looks at the thread and then
// writes to it does both while it holds this.
func (s *session) hold(ctx context.Context) (release func(), err error) {
	select {
	case s.writing <- struct{}{}:
		return func() { <-s.writing }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// deliver writes a message and waits a moment for its id. The caller holds the session,
// and release is called once the message is written. A caller that leaves does not stop
// the write: the driver goes on following it.
func (d *Driver) deliver(ctx context.Context, s *session, m outgoing, release func()) (fleet.DeliveryReceipt, error) {
	l, err := d.ready(s)
	if err == nil && !d.enter() {
		err = d.fail(fleet.ErrorUnreachable, true, "the service is stopping")
	}
	if err != nil {
		release()
		return fleet.DeliveryReceipt{}, err
	}
	type answer struct {
		receipt fleet.DeliveryReceipt
		err     error
	}
	id, done := newMessageID(m.text), make(chan answer, 1)
	s.interested(id, true)
	go func() {
		defer d.wg.Done()
		defer s.interested(id, false)
		receipt, settled, err := d.put(s, l, id, m)
		release()
		if err == nil && !settled {
			receipt = d.confirm(s, id)
		}
		done <- answer{receipt, err}
	}()
	select {
	case a := <-done:
		return a.receipt, a.err
	case <-ctx.Done():
		return unknown("the caller left before it was known whether the session took the message"), nil
	}
}

// ready is the link of a session that can be written to, or why it cannot.
func (d *Driver) ready(s *session) (*link, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ref := d.refTo(s.rec)
	switch {
	case s.gone:
		return nil, d.noSession(ref)
	case s.down && s.state.Status == fleet.StatusDead:
		return nil, &fleet.Error{Kind: fleet.ErrorConflict, Machine: d.machine, Session: &ref,
			Message: "the session's Codex server has ended and cannot be started again, and nothing was written; close the session"}
	case s.down && s.lost:
		return nil, d.signInRefusal(ref)
	case s.link == nil || !s.live || s.proving || s.view.Blind || s.view.Exited:
		return nil, fmt.Errorf("the session's server is not reached yet, or has not said what it does; nothing was written, send again in a moment: %w", driver.ErrSessionNotReady)
	}
	return s.link, nil
}

// put writes one message. settled means the receipt is the answer; otherwise the
// journal has it. The caller holds the session.
func (d *Driver) put(s *session, l *link, id string, m outgoing) (receipt fleet.DeliveryReceipt, settled bool, err error) {
	if s.waitsForAPerson() {
		// The server would take it and show it to the model only after the answer, and an
		// interrupt in between would lose it.
		return refusal("the session waits for the answer to an approval request, and nothing was written").Clearing(), true, nil
	}
	if d.signInLost(s, l) {
		return receipt, true, d.signInRefusal(d.ref(s))
	}
	unlink := d.link(s, id, m)
	if m.writing != nil {
		m.writing()
	}
	err = d.write(s, l, id, m.text)
	var refused *rpcError
	switch {
	case !errors.As(err, &refused):
		return receipt, false, nil // the journal says what became of it
	case refused.unsent:
		unlink()
		return refusal("the session's server takes no more input now, and nothing was written; send it again"), true, nil
	case whyNotTaken(refused) == notSteerable:
		unlink()
		return refusal("the running turn takes no message (it compacts or reviews the conversation), and nothing was written").Clearing(), true, nil
	}
	return receipt, false, nil
}

func (s *session) waitsForAPerson() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.view.asking() != nil
}

func (d *Driver) signInRefusal(ref fleet.SessionRef) error {
	return &fleet.Error{Kind: fleet.ErrorConflict, Machine: d.machine, Session: &ref, Reason: fleet.ReasonSignInRequired,
		Message: "the session's signed-in home is no longer signed in to its account, and nothing was written"}
}

// signInLost asks, after a turn that was refused for the sign-in, whether the seat still
// has one.
func (d *Driver) signInLost(s *session, l *link) bool {
	lost, _ := d.askSignIn(s, l)
	return lost
}

// askSignIn is signInLost, and says whether the server answered. Only a server that says
// so counts: a question that fails is no answer.
func (d *Driver) askSignIn(s *session, l *link) (lost, answered bool) {
	s.mu.Lock()
	ask, seat := s.view.unauthorized(), s.rec.Seat
	s.mu.Unlock()
	if !ask {
		return false, true
	}
	ctx, cancel := context.WithTimeout(d.ctx, d.limits.answer)
	defer cancel()
	a, named, _, err := l.readAccount(ctx)
	if err != nil {
		return false, false
	}
	doc := d.seats.view()
	row := doc.seat(seat)
	if lost = !named || (row != nil && !isAccount(&doc, row.Account, a.Email)); !lost {
		d.learnProvider(l, seat, a.ProviderID)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.link == l && s.view.unauthorized() {
		if s.askedFor = s.view.Last.ID; lost && !s.lost {
			defer s.wake() // it may go to another seat (canLeave)
		}
		s.lost = lost
	}
	return lost, true
}

// write gives one message to the thread: to the running turn, or as a new one. The
// caller holds the session.
func (d *Driver) write(s *session, l *link, id, text string) error {
	ctx, cancel := context.WithTimeout(d.ctx, d.limits.answer)
	defer cancel()
	s.mu.Lock()
	turn, rec := s.view.Turn, s.rec
	s.mu.Unlock()
	params := map[string]any{"threadId": rec.ID, "clientUserMessageId": id,
		"input": []any{map[string]any{"type": "text", "text": text, "text_elements": []any{}}}}
	if turn != "" {
		params["expectedTurnId"] = turn
		err := l.call(ctx, "turn/steer", params, nil)
		var refused *rpcError
		if !errors.As(err, &refused) || refused.unsent || whyNotTaken(refused) != noTurn {
			return err
		}
		delete(params, "expectedTurnId") // it ended meanwhile
	}
	// Said each time, from the record: nothing else has to remember it.
	if b := rec.Start; b != nil {
		if b.Model != "" {
			params["model"] = b.Model
		}
		if b.Effort != "" {
			params["effort"] = b.Effort
		}
	}
	return l.call(ctx, "turn/start", params, nil)
}

// confirm waits a moment for the message's id to come back.
func (d *Driver) confirm(s *session, id string) fleet.DeliveryReceipt {
	bound := time.NewTimer(d.limits.confirm)
	defer bound.Stop()
	for late := false; ; {
		s.mu.Lock()
		m, more := s.view.message(id), s.changed
		var now sent
		if m != nil {
			now = *m
		}
		s.mu.Unlock()
		switch {
		case now.seen:
			return fleet.DeliveryReceipt{Outcome: fleet.OutcomeSubmitted}
		case now.unsure:
			return unknown("the message was written, and it cannot be told whether the session took it; it is not sent again")
		case now.blocked():
			return refusal("the turn it started ended without taking the message: the session's guard refused it, or the turn was stopped first. It is not sent again")
		case late && now.answered:
			return fleet.DeliveryReceipt{Outcome: fleet.OutcomeQueued, Reason: "the session's server has the message, and the session has not read it yet"}
		case late:
			return unknown("the message was written, and the session's server has not answered")
		}
		select {
		case <-more:
		case <-bound.C:
			late = true
		case <-d.ctx.Done():
			late = true
		}
	}
}

// ---- lost messages --------------------------------------------------------------

// judge settles what can be settled by looking, and says when to look again. rewrite is
// true when a lost message can be written once more.
func (d *Driver) judge(s *session) (rewrite bool, again time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	wait := func(since *time.Time, bound time.Duration) (over bool) {
		if since.IsZero() {
			*since = now
		}
		left := bound - now.Sub(*since)
		if left > 0 && (again == 0 || left < again) {
			again = left
		}
		return left <= 0
	}
	for _, m := range s.view.sent {
		switch {
		case m.settled():
		case m.again():
			rewrite = rewrite || (m.waitFor != s.view.lastID() && s.view.asking() == nil)
		case m.lost():
			d.giveUp(m, "a second try was lost too, or the journal does not show that the first was")
		case m.answered:
		case m.over && wait(&m.overAt, d.limits.confirm), !m.over && wait(&m.askedAt, d.limits.answer+d.limits.confirm):
			d.giveUp(m, "the server did not answer it")
		}
	}
	return rewrite, again
}

// giveUp makes a message one that is never written again. It is called under the
// session's lock, and names the message by its id and never by its text.
func (d *Driver) giveUp(m *sent, why string) {
	m.unsure = true
	d.logf("codex: it cannot be told whether a session took the message %s, and it is not sent again: %s", m.id, why)
}

// rewriteLost writes each lost message once more, oldest first: the first starts a turn
// and the next ones join it.
func (d *Driver) rewriteLost(s *session, l *link) {
	release, err := s.hold(d.ctx)
	if err != nil {
		return
	}
	defer release()
	for {
		var next *sent
		s.mu.Lock()
		for _, m := range s.view.sent {
			if m.again() && m.waitFor != s.view.lastID() {
				next = m
				break
			}
		}
		// While a person is asked nothing is written; the answer wakes the watcher.
		stop := next == nil || s.link != l || s.gone || s.view.asking() != nil
		var id, text string
		if !stop {
			id, text = next.id, next.text
		}
		s.mu.Unlock()
		if stop {
			return
		}
		lost := d.signInLost(s, l)
		if !lost {
			if d.unasked != nil {
				d.unasked(d.ref(s).ID) // muster #605: no caller's send is behind this write
			}
			err = d.write(s, l, id, text)
		}
		if l.over() || d.ctx.Err() != nil {
			return // the journal says what became of it, to whoever reads it next
		}
		var refused *rpcError
		s.mu.Lock()
		switch {
		case lost:
			d.giveUp(next, "the session's sign-in is lost")
		case err == nil:
		case errors.As(err, &refused) && !refused.unsent && whyNotTaken(refused) == notSteerable:
			next.waitFor = s.view.lastID() // the next turn's end is time enough
		default:
			if !next.settled() {
				d.giveUp(next, "the second try was not answered")
			}
		}
		s.mu.Unlock()
	}
}

// lastID names the last turn that ended, and is never "".
func (v *view) lastID() string {
	if v.Last == nil {
		return "none"
	}
	return "after " + v.Last.ID
}
