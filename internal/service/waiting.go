package service

// Messages that wait for a session's next turn — muster #749. See
// docs/adr/749-a-waiting-message-joins-the-next-turn.md and api-http.md §3.3.
//
// # A second queue, not a kind of hold
//
// A waiting message is kept like a deferred send (holds.go) and has the same
// rules — persisted, expiring, cancellable, following a rename — but it lives in
// a queue and a file of its own. That is what keeps it from ever holding back an
// ordinary send, whose order is judged by the hold queue alone; and it is what
// keeps an older build, which would not know the difference, from releasing one
// as an ordinary send after a downgrade.
//
// # The service does not write it
//
// It hands the labelled message to the driver (driver.NextTurnDeliverer), which
// delivers it inside a turn that something else starts, and reports how it
// ended. Nothing here reads a screen or asks whether the session is idle.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"
	"unicode/utf16"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// waitingStateName is this queue's document in the state directory.
const waitingStateName = "waiting"

// The values of a send's `turn` field.
const (
	turnStart = "start"
	turnNext  = "next"
)

// waitingReason is what a waiting message's receipt says.
const waitingReason = "waiting for the session's next turn: it is delivered inside a turn that something else starts, " +
	"and never starts one"

// waitingEndedFor is how long an ended waiting message stays listed, so its
// sender can read how it ended.
const waitingEndedFor = 24 * time.Hour

// waitingMaxEnded bounds the ended list, oldest dropped first.
const waitingMaxEnded = 500

// What builds up in a waiting queue is bounded. A held send goes as soon as the
// session can take it; a waiting one lasts until the session has a turn of its
// own, which may be a day, and each send rewrites the queue's document.
const (
	// waitingMaxPerSession and waitingMaxBytesPerSession bound what waits for one
	// session.
	waitingMaxPerSession      = 50
	waitingMaxBytesPerSession = 256 << 10
	// waitingMaxShare and waitingMaxBytesShare bound what one sender has of
	// that: half, so that one sender cannot shut the others out.
	waitingMaxShare      = waitingMaxPerSession / 2
	waitingMaxBytesShare = waitingMaxBytesPerSession / 2
	// waitingMaxPerSender and waitingMaxBytesPerSender bound what one sender has
	// waiting, across sessions.
	waitingMaxPerSender      = 100
	waitingMaxBytesPerSender = 512 << 10
)

// waitingExpiryGrace is how long past its expiry a message the driver has
// already taken is given to report before it is ended `unknown`.
const waitingExpiryGrace = time.Minute

// endedHold is a waiting message that ended, without its text.
type endedHold struct {
	Principal string     `json:"principal,omitempty"`
	EndedAt   time.Time  `json:"endedAt"`
	Hold      fleet.Hold `json:"hold"`
}

func newWaitingStore() *holdStore {
	hs := newHoldStore()
	hs.name = waitingStateName
	return hs
}

// addWaiting queues r unless that would pass a bound, which refusal then names.
// The bounds are counted and the record added under one lock, so two sends at
// once cannot both take the last place.
func (hs *holdStore) addWaiting(r holdRecord, began time.Time) (added holdRecord, refusal string) {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	r = hs.followRenamesLocked(r, began)
	var session, sender, share, sessionBytes, senderBytes, shareBytes int
	for _, o := range hs.recs {
		if o.Session == r.Session {
			session, sessionBytes = session+1, sessionBytes+o.Bytes
			if o.Principal == r.Principal {
				share, shareBytes = share+1, shareBytes+o.Bytes
			}
		}
		if o.Principal == r.Principal {
			sender, senderBytes = sender+1, senderBytes+o.Bytes
		}
	}
	over := func(what string, n int, unit string) (holdRecord, string) {
		return holdRecord{}, fmt.Sprintf("%s %d %s, the most: nothing was delivered or kept", what, n, unit)
	}
	switch {
	case share >= waitingMaxShare:
		return over("you would have more messages waiting for this session than one sender's share of", waitingMaxShare, "messages")
	case shareBytes+r.Bytes > waitingMaxBytesShare:
		return over("your messages waiting for this session would pass one sender's share of", waitingMaxBytesShare, "bytes")
	case session >= waitingMaxPerSession:
		return over("this session would have more waiting messages than", waitingMaxPerSession, "messages")
	case sessionBytes+r.Bytes > waitingMaxBytesPerSession:
		return over("the messages waiting for this session would pass", waitingMaxBytesPerSession, "bytes")
	case sender >= waitingMaxPerSender:
		return over("you would have more messages waiting, across sessions, than", waitingMaxPerSender, "messages")
	case senderBytes+r.Bytes > waitingMaxBytesPerSender:
		return over("your waiting messages, across sessions, would pass", waitingMaxBytesPerSender, "bytes")
	}
	return hs.addLocked(r), ""
}

// markStaged records, durably, that a driver is about to be given this message:
// from then on only the driver can say it was never written.
func (hs *holdStore) markStaged(id string) bool {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	r, ok := hs.recs[id]
	if !ok {
		return false
	}
	r.Staged = true
	hs.saveLocked()
	return true
}

// carry keeps a message, taken back from its run, for the run a paced relaunch
// starts in its place.
func (hs *holdStore) carry(id string) {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	if r, ok := hs.recs[id]; ok {
		r.Carrying, r.Staged, r.Instance = true, false, ""
		hs.saveLocked()
	}
}

// land gives a carried message to the new run, under its number there.
func (hs *holdStore) land(id, instance, handle string, reply *fleet.ReplyReceipt) (holdRecord, bool) {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	r, ok := hs.recs[id]
	if !ok {
		return holdRecord{}, false
	}
	r.Carrying, r.Instance, r.TargetHandle, r.Reply = false, instance, handle, reply
	hs.saveLocked()
	return *r, true
}

// noteEndedLocked records how a waiting message ended. The caller saves.
func (hs *holdStore) noteEndedLocked(e endedHold) {
	hs.ended = append(hs.ended, e)
	hs.pruneEndedLocked()
}

func (hs *holdStore) pruneEndedLocked() {
	now := hs.now()
	hs.ended = slices.DeleteFunc(hs.ended, func(e endedHold) bool { return now.Sub(e.EndedAt) > waitingEndedFor })
	if n := len(hs.ended) - waitingMaxEnded; n > 0 {
		hs.ended = slices.Delete(hs.ended, 0, n)
	}
}

// openAndEnded reads, at one moment, the messages principal sent to session:
// those still in the queue, head first, and those that ended lately.
func (hs *holdStore) openAndEnded(session, principal string) (open []holdRecord, ended []fleet.Hold) {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	hs.pruneEndedLocked()
	for _, r := range hs.queueLocked(session) {
		if r.Principal == principal {
			open = append(open, r)
		}
	}
	for _, e := range hs.ended {
		if e.Hold.Ref.ID == session && e.Principal == principal {
			ended = append(ended, e.Hold)
		}
	}
	return open, ended
}

func utf16Len(s string) int { return len(utf16.Encode([]rune(s))) }

func waitingTooLong(n, limit int) string {
	return fmt.Sprintf("a message that waits for the next turn may be at most %d characters with its sender's line "+
		"on this session, and this one is %d: nothing was delivered or kept", limit, n)
}

// storeOf is the queue a record lives in.
func (s *Service) storeOf(h holdRecord) *holdStore {
	if h.Turn == turnNext {
		return s.waiting
	}
	return s.holds
}

// openWaiting reports whether any message is waiting.
func (s *Service) openWaiting() bool {
	s.waiting.mu.Lock()
	defer s.waiting.mu.Unlock()
	return len(s.waiting.recs) > 0
}

// nextTurnCheck says whether session can take a waiting message of this length
// now, and which run of it would. A refusal is the receipt's reason; the error is
// a failure to answer.
func (s *Service) nextTurnCheck(ctx context.Context, d driver.Driver, ref fleet.SessionRef, block string) (instance, refusal string, err error) {
	nd, ok := d.(driver.NextTurnDeliverer)
	if !ok || !d.Capabilities().DeliversNextTurn {
		return "", "", driver.ErrUnsupported
	}
	target, refusal, err := nd.NextTurnCheck(ctx, ref)
	if err != nil || refusal != "" {
		return target.Instance, refusal, err
	}
	if n := utf16Len(block); target.MaxChars > 0 && n > target.MaxChars {
		return target.Instance, waitingTooLong(n, target.MaxChars), nil
	}
	return target.Instance, "", nil
}

// takeBack takes a message back from its driver. True means it was never written
// and now never will be. One no driver was ever given was not.
func takeBack(nd driver.NextTurnDeliverer, ref fleet.SessionRef, h holdRecord) bool {
	return !h.Staged || nd.WithdrawNextTurn(ref, h.Instance, h.ID)
}

// finishDelivered ends a message with what its driver reports about it.
func (s *Service) finishDelivered(nd driver.NextTurnDeliverer, ref fleet.SessionRef, h holdRecord, r driver.NextTurnResult) {
	s.finishHold(h, fleet.HoldReleased, r.Outcome, r.Reason)
	nd.ForgetNextTurn(ref, h.Instance, h.ID)
}

// finishUnsure ends a message that may have reached its session.
func (s *Service) finishUnsure(nd driver.NextTurnDeliverer, ref fleet.SessionRef, h holdRecord, reason string) {
	s.finishHold(h, fleet.HoldReleased, fleet.OutcomeUnknown, reason+"; it may have reached the session and is not sent again")
	if nd != nil {
		nd.ForgetNextTurn(ref, h.Instance, h.ID)
	}
}

// nextTurnPolled is what one poll of one run said.
type nextTurnPolled struct {
	results      map[string]driver.NextTurnResult
	gone, unsure bool
}

// pollNextTurn asks once per run what has ended, and whether the run is there.
func pollNextTurn(ctx context.Context, nd driver.NextTurnDeliverer, ref fleet.SessionRef, instance string, polls map[string]*nextTurnPolled) *nextTurnPolled {
	if p := polls[instance]; p != nil {
		return p
	}
	ended, err := nd.NextTurnPoll(ctx, ref, instance)
	p := &nextTurnPolled{results: map[string]driver.NextTurnResult{}, gone: errors.Is(err, fleet.ErrNoSuchSession)}
	p.unsure = err != nil && !p.gone
	for _, r := range ended {
		p.results[r.ID] = r
	}
	polls[instance] = p
	return p
}

// passWaiting makes one pass over the waiting messages: what has ended is
// finished, what has expired is withdrawn, and the rest is staged with its
// session's driver, oldest first.
func (s *Service) passWaiting() {
	for _, session := range s.waiting.sessions() {
		s.waitMu.Lock()
		s.passWaitingSession(session)
		s.waitMu.Unlock()
	}
}

// passWaitingSession runs under waitMu, which a cancel and a close take too:
// a message withdrawn there is not staged again here.
func (s *Service) passWaitingSession(session string) {
	// A close is taking them back, and will end them.
	if s.waitClosing[session] > 0 {
		return
	}
	req := fleet.Request{}
	ctx := driver.WithPassReason(context.Background(), driver.PassHold)
	var (
		ref   = fleet.SessionRef{Machine: s.self, ID: session}
		polls = map[string]*nextTurnPolled{}
		// blocked stops staging once one message could not be: staging a later
		// one first would deliver it first.
		blocked bool
		// marked is a paced relaunch closing and resuming the session: what is
		// kept waits for the new run (muster #714).
		marked = s.relaunch.markedID(session)
	)
	for _, h := range s.waiting.queueOf(session) {
		now := s.waiting.now()
		// A runtime that registers late, or is configured no longer, leaves
		// nobody to ask. The message still expires, and gives up its place.
		if !s.hasLocalDriver(h.Runtime) {
			blocked = true
			switch {
			case now.Before(h.ExpiresAt):
			case h.Staged:
				s.finishUnsure(nil, ref, h, "it was being delivered when it expired and its arrival could not be confirmed")
			default:
				s.endHold(h, fleet.HoldExpired, "", "the message expired before the session had another turn; nothing was written")
			}
			continue
		}
		if h.Carrying {
			switch {
			case !now.Before(h.ExpiresAt):
				s.endHold(h, fleet.HoldExpired, "", "the message expired before the session had another turn; nothing was written")
				continue
			case marked:
				blocked = true
				continue
			}
			next, ok := s.landCarried(ctx, req, h)
			if !ok {
				blocked = true
				continue
			}
			h = next
		}
		// A numbered message stays with the session it was addressed to,
		// whatever that session is now called. One that has expired is not
		// followed: a handle that cannot be verified must not keep it.
		if h.TargetHandle != "" && !marked && now.Before(h.ExpiresAt) {
			next, ok := s.followWaitingTarget(ctx, req, h)
			if !ok {
				continue
			}
			h = next
		}
		d, _, _, resErr := s.resolveSessionDriver(ctx, req, s.self, h.Session, h.Runtime, 0)
		if resErr != nil {
			return
		}
		callCtx, cancel := context.WithTimeout(ctx, effectiveDeadline(d.Capabilities().DeadlineMs, 0))
		func() {
			defer cancel()
			nd, ok := d.(driver.NextTurnDeliverer)
			if !ok {
				s.endHold(h, fleet.HoldRefused, fleet.OutcomeRefused, "this session's runtime cannot deliver a waiting message")
				return
			}
			p := pollNextTurn(callCtx, nd, ref, h.Instance, polls)
			if r, done := p.results[h.ID]; done {
				s.finishDelivered(nd, ref, h, r)
				return
			}
			if marked {
				blocked = true
				return
			}
			if p.gone {
				// A rename since this pass read the queue says nothing about
				// the session: a later pass finds it under its new name.
				if s.waiting.now().Before(h.ExpiresAt) && s.movedSince(callCtx, req, h) {
					blocked = true
					return
				}
				// Already offered to a turn of a run that is now gone: it may
				// well have arrived, so it is not reported as never sent.
				if !takeBack(nd, ref, h) {
					s.finishUnsure(nd, ref, h, "the session ended while this message was being delivered")
					return
				}
				s.endGoneHold(h)
				return
			}
			if now := s.waiting.now(); !now.Before(h.ExpiresAt) {
				switch {
				case takeBack(nd, ref, h):
					s.endHold(h, fleet.HoldExpired, "", "the message expired before the session had another turn; nothing was written")
				case now.Sub(h.ExpiresAt) > waitingExpiryGrace:
					s.finishUnsure(nd, ref, h, "it was being delivered when it expired and its arrival could not be confirmed")
				}
				return
			}
			// A session that could not be looked at is not given anything, and
			// is not taken to be gone either.
			if blocked || p.unsure {
				return
			}
			if !h.Staged {
				if !s.waiting.markStaged(h.ID) {
					return
				}
				h.Staged = true
			}
			err := nd.StageNextTurn(callCtx, ref, driver.NextTurnMessage{
				ID: h.ID, Seq: h.Seq, ExpiresAt: h.ExpiresAt, Delivery: h.Audit.ID, Instance: h.Instance,
				Text: driver.LabelledBlock(h.Text, h.From, h.Person, h.replyNumber()),
			})
			var ferr *fleet.Error
			switch {
			case err == nil:
			case errors.Is(err, fleet.ErrNoSuchSession):
				if !s.movedSince(callCtx, req, h) {
					s.endGoneHold(h)
				}
				blocked = true
			case errors.As(err, &ferr) && ferr.Kind == fleet.ErrorUnsupported:
				s.endHold(h, fleet.HoldRefused, fleet.OutcomeRefused, ferr.Message)
			default:
				blocked = true
			}
		}()
	}
}

// movedSince reports whether "no session under this name" is explained by a
// rename rather than an end: one through this service that is under way or has
// already moved the record, or, for a message addressed to one session, one made
// anywhere, which its handle shows. A handle that cannot be resolved right now
// is not proof of an end either.
func (s *Service) movedSince(ctx context.Context, req fleet.Request, h holdRecord) bool {
	if s.waiting.movedOrRenaming(h.ID, h.Session) {
		return true
	}
	if h.TargetHandle == "" || s.sessionCredentialStore() == nil {
		return false
	}
	target, ferr := s.resolveSender(ctx, req, h.TargetHandle, 0)
	if ferr != nil {
		return ferr.Reason != fleet.ReasonSenderClosed
	}
	return target.ID != h.Session
}

// landCarried gives a message kept through a relaunch to the run now under the
// session's name. ok is false when it cannot be staged: it ended, or the session
// cannot be looked at yet.
func (s *Service) landCarried(ctx context.Context, req fleet.Request, h holdRecord) (holdRecord, bool) {
	d, runtime, _, resErr := s.resolveSessionDriver(ctx, req, s.self, h.Session, h.Runtime, 0)
	if resErr != nil {
		return h, false
	}
	nd, ok := d.(driver.NextTurnDeliverer)
	if !ok {
		s.endHold(h, fleet.HoldRefused, fleet.OutcomeRefused, "this session's runtime cannot deliver a waiting message")
		return h, false
	}
	callCtx, cancel := context.WithTimeout(ctx, effectiveDeadline(d.Capabilities().DeadlineMs, 0))
	defer cancel()
	target, refusal, err := nd.NextTurnCheck(callCtx, fleet.SessionRef{Machine: s.self, ID: h.Session})
	switch {
	case errors.Is(err, fleet.ErrNoSuchSession):
		s.endHold(h, fleet.HoldEnded, "", "the session was relaunched and did not come back; nothing was written")
		return h, false
	case err != nil:
		return h, false
	case refusal != "" && target.Instance == "":
		s.endHold(h, fleet.HoldRefused, fleet.OutcomeRefused, refusal)
		return h, false
	}
	handle, reply := s.renumber(h, runtime)
	next, ok := s.waiting.land(h.ID, target.Instance, handle, reply)
	return next, ok
}

// renumber gives a carried message its number in the new run, whose credential
// is another one. It keeps the number it has when the relaunch moved its record
// (muster #766), and is numbered again when it did not. A message that cannot have
// one goes without.
func (s *Service) renumber(h holdRecord, runtime fleet.RuntimeId) (handle string, reply *fleet.ReplyReceipt) {
	if h.TargetHandle == "" {
		return "", h.Reply
	}
	if h.Runtime != "" {
		runtime = h.Runtime
	}
	creds := s.sessionCredentialStore()
	if h.replyNumber() == 0 {
		// muster #750: a reply with no number still follows the session it
		// answers. The handle it had is dead after a paced relaunch, so it
		// takes the new run's, or none.
		if creds == nil {
			return "", h.Reply
		}
		handle, ok := creds.HandleOf(runtime, h.Session)
		if !ok {
			return "", h.Reply
		}
		return handle, h.Reply
	}
	unbound := func() (string, *fleet.ReplyReceipt) {
		return "", &fleet.ReplyReceipt{Reason: "the session was relaunched, so this message carries no reply number"}
	}
	if creds == nil {
		return unbound()
	}
	handle, ok := creds.HandleOf(runtime, h.Session)
	switch {
	case !ok:
		return unbound()
	case handle == h.TargetHandle:
		return h.TargetHandle, h.Reply
	}
	inbound, found := s.requests.numbered(h.replyNumber())
	switch {
	case found && inbound.Handle == handle:
		s.renumberStop(inbound.Origin, inbound.Request, handle, inbound.Number)
		return handle, h.Reply
	case !found || inbound.Handle != h.TargetHandle:
		return unbound()
	}
	number, err := s.requests.assign(handle, inbound.Origin, inbound.Sender, inbound.Request)
	if err != nil {
		return unbound()
	}
	s.renumberStop(inbound.Origin, inbound.Request, handle, number)
	next := *h.Reply
	next.Number = number
	return handle, &next
}

// followWaitingTarget finds the session a numbered message was addressed to.
// ok is false when the message is not this pass's to stage: it ended, it moved,
// or the session cannot be verified right now.
func (s *Service) followWaitingTarget(ctx context.Context, req fleet.Request, h holdRecord) (holdRecord, bool) {
	creds := s.sessionCredentialStore()
	if creds == nil {
		return s.waiting.unbind(h, "session credentials are switched off, so this message carries no reply number"), true
	}
	target, ferr := s.resolveSender(ctx, req, h.TargetHandle, 0)
	switch {
	case ferr != nil && ferr.Reason == fleet.ReasonSenderClosed:
		s.endWaitingHold(h, "the session this was sent to has closed")
		return h, false
	case ferr != nil:
		return h, false
	case target.ID != h.Session:
		s.waiting.move(h.ID, target.ID)
		return h, false
	}
	if now, ok := creds.HandleOf(target.Runtime, target.ID); !ok || now != h.TargetHandle {
		return h, false
	}
	return h, true
}

// closingWaiting is a close of a session taking its waiting messages back before
// the driver closes, while it still knows which of them were already taken.
type closingWaiting struct {
	s       *Service
	session string
	nd      driver.NextTurnDeliverer
	// ids are the messages there were, taken those the driver had started to
	// deliver.
	ids   []string
	taken map[string]bool
}

// closeWaiting records what the driver already knows about a session's waiting
// messages and takes back the rest. Nothing is staged for the session until the
// close ends, with exactly one of abort, ended and carried.
func (s *Service) closeWaiting(ctx context.Context, d driver.Driver, session string) *closingWaiting {
	c := &closingWaiting{s: s, session: session, taken: map[string]bool{}}
	c.nd, _ = d.(driver.NextTurnDeliverer)
	s.waitMu.Lock()
	defer s.waitMu.Unlock()
	s.waitClosing[session]++
	if c.nd == nil {
		return c
	}
	ref := fleet.SessionRef{Machine: s.self, ID: session}
	polls := map[string]*nextTurnPolled{}
	for _, h := range s.waiting.queueOf(session) {
		if h.Carrying {
			c.ids = append(c.ids, h.ID)
			continue
		}
		// A session that cannot be seen is the close's to report.
		if r, done := pollNextTurn(ctx, c.nd, ref, h.Instance, polls).results[h.ID]; done {
			s.finishDelivered(c.nd, ref, h, r)
			continue
		}
		c.ids = append(c.ids, h.ID)
		if !takeBack(c.nd, ref, h) {
			c.taken[h.ID] = true
		}
	}
	return c
}

// done lifts the close's mark and settles what it found, under waitMu.
func (c *closingWaiting) done(settle func(ref fleet.SessionRef, h holdRecord)) {
	s := c.s
	s.waitMu.Lock()
	defer s.waitMu.Unlock()
	if s.waitClosing[c.session]--; s.waitClosing[c.session] <= 0 {
		delete(s.waitClosing, c.session)
	}
	if settle == nil {
		return
	}
	ref := fleet.SessionRef{Machine: s.self, ID: c.session}
	for _, h := range s.waiting.queueOf(c.session) {
		if slices.Contains(c.ids, h.ID) {
			settle(ref, h)
		}
	}
}

// abort is a close that did not happen: the messages go on waiting.
func (c *closingWaiting) abort() { c.done(nil) }

// ended is a close that happened.
func (c *closingWaiting) ended() {
	c.done(func(ref fleet.SessionRef, h holdRecord) {
		if c.taken[h.ID] {
			c.s.finishUnsure(c.nd, ref, h, "the session was closed while this message was being delivered")
			return
		}
		c.s.endHold(h, fleet.HoldEnded, "", "the session was closed")
	})
}

// carried is a paced relaunch's close: what was not yet taken waits for the run
// that replaces this one (muster #714).
func (c *closingWaiting) carried() {
	c.done(func(ref fleet.SessionRef, h holdRecord) {
		if c.taken[h.ID] {
			c.s.finishUnsure(c.nd, ref, h, "the session was relaunched while this message was being delivered")
			return
		}
		c.s.waiting.carry(h.ID)
	})
}

// dropCarried ends what was kept for a relaunched session that did not come back.
func (s *Service) dropCarried(session string) {
	s.waitMu.Lock()
	defer s.waitMu.Unlock()
	for _, h := range s.waiting.queueOf(session) {
		if h.Carrying {
			s.endHold(h, fleet.HoldEnded, "", "the session was relaunched and did not come back; nothing was written")
		}
	}
}

// endWaitingHold ends one waiting message because its session is over: withdrawn
// when it can be, and reported for what it is.
func (s *Service) endWaitingHold(h holdRecord, reason string) {
	ref := fleet.SessionRef{Machine: s.self, ID: h.Session}
	if d, _, _, resErr := s.resolveSessionDriver(context.Background(), fleet.Request{}, s.self, h.Session, h.Runtime, 0); resErr == nil {
		if nd, ok := d.(driver.NextTurnDeliverer); ok && !takeBack(nd, ref, h) {
			s.finishUnsure(nd, ref, h, reason+" while this message was being delivered")
			return
		}
	}
	s.endHold(h, fleet.HoldEnded, "", reason)
}

// cancelWaiting takes a waiting message back. found is false when it is no
// longer waiting; taken when the driver has already started to write it.
func (s *Service) cancelWaiting(ctx context.Context, id string) (rec holdRecord, found, taken bool) {
	s.waitMu.Lock()
	defer s.waitMu.Unlock()
	s.waiting.mu.Lock()
	r, ok := s.waiting.recs[id]
	if ok {
		rec = *r
	}
	s.waiting.mu.Unlock()
	if !ok {
		return holdRecord{}, false, false
	}
	d, _, _, resErr := s.resolveSessionDriver(ctx, fleet.Request{}, s.self, rec.Session, rec.Runtime, 0)
	switch {
	case resErr != nil:
		// Nobody to ask: one that was never staged can still be taken back.
		if rec.Staged {
			return rec, true, true
		}
	default:
		if nd, ok := d.(driver.NextTurnDeliverer); ok &&
			!takeBack(nd, fleet.SessionRef{Machine: s.self, ID: rec.Session}, rec) {
			return rec, true, true
		}
	}
	if _, ok := s.waiting.remove(id, s.cancelledBySender()); !ok {
		return holdRecord{}, false, false
	}
	return rec, true, false
}
