package service

import (
	"context"
	"log"
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/logtext"
)

// The service finishes its own stranded delivery — muster #589, item 6 of the
// contract in #587.
//
// A delivery the service made can be left in a session's composer: the submit
// was never confirmed (an `unknown` on the terminal path), or the runtime queued
// the text and handed it back unsent. The driver's own memory then proves the
// text is the service's, not a person's. Finishing it used to be the sender's
// retry (`resumeIfStranded`), and the senders that matter keep no loop that
// outlives the send. This loop is that retry, made by the service.
//
// # What it does, and what it never does
//
// It asks each local driver that keeps such a memory (driver.StrandFinisher)
// which sessions it holds one for, and asks the driver to finish each one. The
// driver acts only on a session that reads as holding its own proven delivery
// (waiting_input / unsent-input with strandedDelivery) and submits what its
// memory recorded through the same guarded path a caller's retry takes. It never
// writes anything new, never touches text it cannot prove, and says "not
// handled" for a person's draft of any length. The session state is the same
// either way: it says strandedDelivery exactly while this has something to do.
//
// The hold queue (#588) needs nothing from here beyond the composer clearing:
// holds behind the stranded text were deferred because the composer was busy,
// and the release loop sends them once it is not. A finish kicks that loop.
//
// # Cost
//
// The question "which sessions?" is a read of the driver's in-memory records. A
// session is read from the terminal only when it has one, and a session that
// has one but is not ready (working, or the text not proven this instant) is
// asked again after a longer wait each time, up to strandMaxBackoff. A machine
// that has no stranded delivery does no terminal work at all.
//
// # Bounded
//
// A finish that is attempted and does not resolve (unknown, refused) is tried
// again a limited number of times, then left: the record stays, the session
// keeps saying strandedDelivery, and a sender's resumeIfStranded still works.
// Nothing here is a loop that resends.

const (
	strandPollInterval = 2 * time.Second
	strandMinBackoff   = 2 * time.Second
	strandMaxBackoff   = 30 * time.Second
	// strandMaxAttempts is how many times an attempt that wrote and did not
	// resolve is repeated for one stranded delivery before it is left alone.
	strandMaxAttempts = 3
)

type strandKey struct {
	rt      fleet.RuntimeId
	session string
}

type strandTrack struct {
	next     time.Time
	backoff  time.Duration
	attempts int
	gaveUp   bool
}

type strandStore struct {
	mu     sync.Mutex
	tracks map[strandKey]*strandTrack
	poll   time.Duration
	// minWait and maxWait bound how long a session that has a memory but nothing
	// to finish yet is left alone; retryWait is the wait after an attempt that
	// did not resolve.
	minWait, maxWait, retryWait time.Duration
	running                     bool
	closed                      bool
	wake                        chan struct{}
	now                         func() time.Time
}

func newStrandStore() *strandStore {
	return &strandStore{
		tracks:  map[strandKey]*strandTrack{},
		poll:    strandPollInterval,
		minWait: strandMinBackoff, maxWait: strandMaxBackoff, retryWait: strandMinBackoff * 5,
		wake: make(chan struct{}, 1),
		now:  time.Now,
	}
}

// startStrands makes sure the finisher loop is running. It starts when a driver
// that can finish strands is registered, and ends with the service.
func (s *Service) startStrands() {
	st := s.strands
	st.mu.Lock()
	if st.closed || st.running {
		st.mu.Unlock()
		return
	}
	st.running = true
	st.mu.Unlock()
	go s.strandLoop()
}

func (s *Service) stopStrands() {
	st := s.strands
	st.mu.Lock()
	st.closed = true
	st.mu.Unlock()
	select {
	case st.wake <- struct{}{}:
	default:
	}
}

func (s *Service) strandLoop() {
	st := s.strands
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		s.finishStrands()
		st.mu.Lock()
		if st.closed {
			st.running = false
			st.mu.Unlock()
			return
		}
		poll := st.poll
		st.mu.Unlock()
		timer.Reset(poll)
		select {
		case <-timer.C:
		case <-st.wake:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		}
	}
}

// finishStrands makes one pass over every local driver that can finish a strand.
func (s *Service) finishStrands() {
	st := s.strands
	seen := map[strandKey]bool{}
	s.mu.RLock()
	type seat struct {
		rt fleet.RuntimeId
		d  driver.Driver
	}
	var seats []seat
	for rt, d := range s.local {
		if _, ok := d.(driver.StrandFinisher); ok {
			seats = append(seats, seat{rt, d})
		}
	}
	s.mu.RUnlock()

	for _, sd := range seats {
		f := sd.d.(driver.StrandFinisher)
		for _, id := range f.StrandedSessions() {
			k := strandKey{sd.rt, id}
			seen[k] = true
			st.mu.Lock()
			closed := st.closed
			tr := st.tracks[k]
			if tr == nil {
				tr = &strandTrack{backoff: st.minWait}
				st.tracks[k] = tr
			}
			due := !tr.gaveUp && !st.now().Before(tr.next)
			st.mu.Unlock()
			if closed {
				return
			}
			if due {
				s.finishOne(sd.d, f, k)
			}
		}
	}

	// A session that no longer holds a memory (finished, forgotten, closed) starts
	// afresh if it ever strands again.
	st.mu.Lock()
	for k := range st.tracks {
		if !seen[k] {
			delete(st.tracks, k)
		}
	}
	st.mu.Unlock()
}

// finishOne asks the driver to finish one session's stranded delivery.
func (s *Service) finishOne(d driver.Driver, f driver.StrandFinisher, k strandKey) {
	st := s.strands
	ctx, cancel := context.WithTimeout(context.Background(), effectiveDeadline(d.Capabilities().DeadlineMs, 0))
	defer cancel()
	ref := fleet.SessionRef{Machine: s.self, ID: k.session}
	// muster #605: what it submits is text an earlier send left, so from its
	// write on the session's turn is nobody's. A look that writes nothing
	// touches nothing.
	var (
		spokenMu sync.Mutex
		spoken   *speakerTicket
	)
	unnamed := func() *speakerTicket {
		spokenMu.Lock()
		defer spokenMu.Unlock()
		if spoken == nil {
			spoken = s.beginSpeaker(k.rt, k.session, "", "", "")
		}
		return spoken
	}
	receipt, handled, err := f.FinishStranded(ctx, fleet.Request{}, ref, func() {
		s.speakers.announce(unnamed(), s.history.now())
	})
	spokenMu.Lock()
	wrote := spoken != nil
	spokenMu.Unlock()
	switch {
	case (handled || wrote) && receipt.Outcome != fleet.OutcomeRefused && receipt.Outcome != fleet.OutcomeStalled:
		// Also when it wrote nothing itself: a composer that emptied under it
		// means something else has just submitted that text.
		t := unnamed()
		s.speakers.announce(t, s.history.now())
		s.speakers.finish(t, speakerAccepted, s.history.now())
	case wrote:
		s.speakers.finish(unnamed(), speakerNothingWritten, s.history.now())
	}

	st.mu.Lock()
	tr := st.tracks[k]
	if tr == nil {
		st.mu.Unlock()
		return
	}
	defer st.mu.Unlock()
	switch {
	case err == nil && !handled:
		// Nothing to finish this instant: not idle yet, or not provable. Ask less often.
		tr.next = st.now().Add(tr.backoff)
		if tr.backoff *= 2; tr.backoff > st.maxWait {
			tr.backoff = st.maxWait
		}
		return
	case err == nil && (receipt.Outcome == fleet.OutcomeQueued || receipt.Outcome == fleet.OutcomeSubmitted ||
		receipt.Outcome == fleet.OutcomeDelivered):
		delete(st.tracks, k)
		s.noteStrandFinished(k, receipt)
		return
	}
	// It wrote (or tried to) and did not resolve.
	tr.attempts++
	if tr.attempts >= strandMaxAttempts {
		tr.gaveUp = true
	}
	tr.next = st.now().Add(st.retryWait)
	s.noteStrandFinished(k, receipt)
	if err != nil {
		log.Printf("strands: finishing session %q failed: %s", k.session, logtext.Text(err.Error(), auditErrorMax))
	}
}

// noteStrandFinished writes the audit record of a delivery the service finished
// on its own, and lets the release loop go on to what was held behind it.
func (s *Service) noteStrandFinished(k strandKey, receipt fleet.DeliveryReceipt) {
	rec := InputRecord{
		At:        s.strands.now(),
		Machine:   s.self,
		Session:   k.session,
		Direction: "finished",
		Route:     string(fleet.RouteTerminal),
	}
	id := s.inputAudit.begin(rec)
	outcome := string(receipt.Outcome)
	if outcome == "" {
		outcome = "error"
	}
	s.inputAudit.finish(id, outcome)
	s.kickHolds()
}

// setStrandPoll changes how often the finisher loop looks; tests only.
func (s *Service) setStrandPoll(d time.Duration) {
	s.strands.mu.Lock()
	s.strands.poll = d
	s.strands.mu.Unlock()
}

// setStrandWaits shortens the waits between looks; tests only.
func (s *Service) setStrandWaits(min, max, retry time.Duration) {
	s.strands.mu.Lock()
	s.strands.minWait, s.strands.maxWait, s.strands.retryWait = min, max, retry
	s.strands.mu.Unlock()
}
