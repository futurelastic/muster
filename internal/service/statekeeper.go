package service

// What a closed record says about how a session ended (muster #993): the state
// last read of it, whether the end was found by the start-up read, and who
// asked for a close. This file holds the state a record keeps while its session
// lives, the once-a-minute reading that keeps it fresh, and the in-flight close
// that the runtime's own event can arrive ahead of.

import (
	"context"
	"log"
	"slices"
	"sort"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/logtext"
)

// stateDocName is the document holding the last state read of each live
// session. It is separate from the history document, which carries every closed
// record and is rewritten only when one of those facts changes.
const stateDocName = "session-states"

const (
	// stateKeepInterval is the pause between two passes of the keeper, and
	// stateFreshFor how recent a complete listing has to be for a pass to use
	// it instead of reading the runtime itself. Together they keep the saved
	// state at most about a minute old.
	stateKeepInterval = 50 * time.Second
	stateFreshFor     = 10 * time.Second
	// stateKeepCostFactor stretches the pause on a machine where a pass is
	// slow, so the keeper never takes more than a tenth of its time.
	stateKeepCostFactor = 10
	// stateKeepTimeout bounds one runtime's read.
	stateKeepTimeout = 30 * time.Second
	// endAnnounceWindow is how long after an end is recorded a runtime's
	// session.closed for it is still stamped from the record.
	endAnnounceWindow = 2 * time.Minute
)

type keptState struct {
	Runtime fleet.RuntimeId `json:"runtime,omitempty"`
	ID      string          `json:"id"`
	// FirstSeen is the history record's own, which tells one run of an id from
	// another.
	FirstSeen time.Time    `json:"firstSeen,omitzero"`
	Status    fleet.Status `json:"status"`
	At        time.Time    `json:"at"`
}

type stateDoc struct {
	States []keptState `json:"states"`
}

// noteStateLocked keeps one reading of a run's status. `unknown` says the state
// could not be read and `dead` that the session ended, so neither replaces a
// status that was read. Nothing is taken while the service is stopping: what a
// session does as its machine goes down is not how it was found.
func (h *historyStore) noteStateLocked(r *seenRecord, status fleet.Status, at time.Time) {
	if h.frozen || r == nil {
		return
	}
	switch status {
	case "", fleet.StatusUnknown, fleet.StatusDead:
		return
	}
	if r.State != nil && r.State.At.After(at) {
		return
	}
	r.State = &fleet.LastState{Status: status, At: at}
	h.statesDirty = true
}

// noteState is noteStateLocked for a reading that did not come with a listing:
// a state frame of a driver's stream, or the closer's own read. Either shows
// that this process has seen the session alive.
func (h *historyStore) noteState(rt fleet.RuntimeId, id string, status fleet.Status) {
	h.mu.Lock()
	defer h.mu.Unlock()
	r := h.seen[labelKey{rt, id}]
	if r == nil || status == fleet.StatusDead {
		return
	}
	r.restored = false
	h.noteStateLocked(r, status, h.now())
}

// loadStatesLocked joins the saved states to the records just loaded. The
// document is only a reading to report, so one that cannot be read is logged
// and the service starts: the records then say nothing about a state.
func (h *historyStore) loadStatesLocked() {
	var doc stateDoc
	found, err := h.st.Load(stateDocName, &doc)
	if err != nil {
		log.Printf("state: the %s document could not be read, so sessions ended while the service was down have no last state: %s (#993)",
			stateDocName, logtext.Text(err.Error(), auditErrorMax))
		return
	}
	if !found {
		return
	}
	for _, k := range doc.States {
		r := h.seen[labelKey{k.Runtime, k.ID}]
		if r == nil || !r.FirstSeen.Equal(k.FirstSeen) {
			continue
		}
		r.State = &fleet.LastState{Status: k.Status, At: k.At}
	}
}

// flushStates writes the states of the live records, when any was read since
// the last write: one write however many states changed.
func (h *historyStore) flushStates() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.statesDirty || h.st == nil {
		return
	}
	doc := stateDoc{States: []keptState{}}
	for k, r := range h.seen {
		if r.State != nil {
			doc.States = append(doc.States, keptState{Runtime: k.runtime, ID: k.id, FirstSeen: r.FirstSeen,
				Status: r.State.Status, At: r.State.At})
		}
	}
	sort.Slice(doc.States, func(i, j int) bool {
		a, b := doc.States[i], doc.States[j]
		if a.Runtime != b.Runtime {
			return a.Runtime < b.Runtime
		}
		return a.ID < b.ID
	})
	err := h.st.Save(stateDocName, doc)
	h.statesSaved.note(stateDocName, h.now(), err)
	h.statesDirty = err != nil
}

func (h *historyStore) listedWithin(rt fleet.RuntimeId, d time.Duration) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	at, ok := h.listed[rt]
	return ok && h.now().Sub(at) < d
}

func (h *historyStore) freeze() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.frozen = true
}

// stopping reports that the service is going down, so a listing may no longer
// end a session by its absence.
func (h *historyStore) stopping() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.frozen
}

// takeFoundAtStart returns the records written for sessions found gone from
// before this process started, once each, leaving out any that has since been
// withdrawn because the session turned out to live.
func (h *historyStore) takeFoundAtStart() []fleet.ClosedSession {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.foundEnds) == 0 {
		return nil
	}
	var out []fleet.ClosedSession
	for _, c := range h.foundEnds {
		if slices.ContainsFunc(h.closed, func(x fleet.ClosedSession) bool {
			return x.Runtime == c.Runtime && x.ID == c.ID && x.ClosedBy == c.ClosedBy && x.ClosedAt.Equal(c.ClosedAt)
		}) {
			out = append(out, c)
		}
	}
	h.foundEnds = nil
	return out
}

// closeIntent is one close that has been asked of a driver and not recorded
// yet.
type closeIntent struct {
	closedFor fleet.ClosedFor
	// announced says the runtime's session.closed already carried it.
	announced bool
}

// beginClose notes who asked for a close before the driver is asked, since a
// driver announces the end before its Close returns. The caller takes it back
// with endClose.
func (h *historyStore) beginClose(rt fleet.RuntimeId, id string, by fleet.ClosedFor) *closeIntent {
	h.mu.Lock()
	defer h.mu.Unlock()
	in := &closeIntent{closedFor: by}
	k := labelKey{rt, id}
	h.closing[k] = append(h.closing[k], in)
	return in
}

func (h *historyStore) endClose(rt fleet.RuntimeId, id string, in *closeIntent) {
	h.mu.Lock()
	defer h.mu.Unlock()
	k := labelKey{rt, id}
	h.closing[k] = slices.DeleteFunc(h.closing[k], func(x *closeIntent) bool { return x == in })
	if len(h.closing[k]) == 0 {
		delete(h.closing, k)
	}
}

// stampEnd fills a runtime's session.closed with what is known about that end:
// from the live record while the end is not recorded yet, else from the record
// written a moment ago; and who asked, when a close is in flight. A live record
// is preferred to an older one under the same id, since a missing fact is
// better than another run's.
func (h *historyStore) stampEnd(rt fleet.RuntimeId, p *fleet.SessionStatePayload) {
	h.mu.Lock()
	defer h.mu.Unlock()
	k := labelKey{rt, p.Ref.ID}
	alive := false
	if r := h.seen[k]; r != nil {
		p.LastState = copyOf(r.State)
		alive = !r.restored
	} else if list := h.ended[k]; len(list) > 0 {
		e := list[len(list)-1]
		if i := h.closedIndexLocked(e); i >= 0 && !e.announced && h.now().Sub(e.EndedAt) <= endAnnounceWindow {
			c := h.closed[i]
			p.LastState, p.FoundAtStart, p.ClosedFor = copyOf(c.LastState), copyOf(c.FoundAtStart), copyOf(c.ClosedFor)
			e.announced = true
		}
	}
	if list := h.closing[k]; len(list) > 0 {
		in := list[len(list)-1]
		p.ClosedFor = copyOf(&in.closedFor)
		in.announced = true
		alive = true
	}
	if alive && p.FoundAtStart == nil {
		p.FoundAtStart = new(bool)
	}
}

func copyOf[T any](v *T) *T {
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}

// validCloseReason reports whether a close's reason is a label: one line, of
// bounded length.
func validCloseReason(s string) bool {
	return plainValue(s, fleet.MaxCloseReasonBytes) && !strings.ContainsAny(s, "\u2028\u2029")
}

// closedForOf is the closedFor of a close asked by the caller opener describes;
// an unknown one when nothing is known about who asked.
func closedForOf(opener *fleet.Opener, reason string) fleet.ClosedFor {
	if opener == nil {
		return fleet.ClosedFor{Kind: fleet.OpenerUnknown, Reason: reason}
	}
	return fleet.ClosedFor{Kind: opener.Kind, ID: opener.ID, Issuer: opener.Issuer, Machine: opener.Machine, Reason: reason}
}

// publishFoundAtStart puts on the feed a session.closed for each session found
// gone from before this process started. No driver announces them: a driver's
// stream starts from what is there when it is opened.
func (s *Service) publishFoundAtStart() {
	for _, c := range s.history.takeFoundAtStart() {
		s.events.observeSessions(s.self, []fleet.Session{{SessionRef: c.SessionRef, Cwd: c.Cwd}})
		s.events.publish(fleet.Event{Machine: s.self, Kind: fleet.EventSessionClosed, Payload: fleet.SessionStatePayload{
			Ref:        c.SessionRef,
			State:      fleet.InferredState(fleet.StatusDead, "found gone by this service's start-up read", nil),
			FinalUsage: c.Usage,
			LastState:  c.LastState, FoundAtStart: c.FoundAtStart,
		}})
	}
}

// keepStatesPass reads each local runtime that nothing else has just listed,
// and saves what is known of every live session's state.
func (s *Service) keepStatesPass(ctx context.Context) {
	s.mu.RLock()
	runtimes := make([]fleet.RuntimeId, 0, len(s.local))
	for rt := range s.local {
		runtimes = append(runtimes, rt)
	}
	s.mu.RUnlock()
	for _, rt := range runtimes {
		if ctx.Err() != nil {
			return
		}
		if s.history.listedWithin(rt, stateFreshFor) {
			continue
		}
		cctx, cancel := context.WithTimeout(driver.WithPassReason(ctx, driver.PassSweep), stateKeepTimeout)
		// A runtime that does not answer is reported in the listing's sources
		// and ends nothing; its states keep the time they were read at.
		_, _, _ = s.listNarrowed(cctx, fleet.SystemRequest(), rt, ScopeLocal, driver.ListFilter{}, 0)
		cancel()
	}
	s.history.flushStates()
}

// StartStateKeeper starts the reading that keeps each live session's last state
// no more than about a minute old, whether or not anyone is listing or
// subscribed (muster #993). Call it once, after the start-up sweep. It does
// nothing after StopSweeps.
func (s *Service) StartStateKeeper() {
	s.keeperMu.Lock()
	defer s.keeperMu.Unlock()
	if s.keeperCancel != nil || s.history.stopping() {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.keeperCancel = cancel
	go func() {
		wait := stateKeepInterval
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
			start := time.Now()
			s.keepStatesPass(ctx)
			wait = max(stateKeepInterval, stateKeepCostFactor*time.Since(start))
		}
	}()
}

func (s *Service) stopStateKeeper() {
	s.keeperMu.Lock()
	defer s.keeperMu.Unlock()
	if s.keeperCancel != nil {
		s.keeperCancel()
	}
}

// StopSweeps is called first when the service is told to stop (muster #993).
// Sessions that go away while the machine is going down are left for the next
// start to find, with the state they had before: no listing ends one by its
// absence any more, no state is taken, and nothing sweeps.
func (s *Service) StopSweeps() {
	s.history.freeze()
	s.stopStateKeeper()
}
