package service

import (
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// One record, one run — muster #611.
//
// A session's id is its name, and names are used again. Everything the service
// keeps about a session (what it was asked to run with, what it was switched to,
// what it was seen to run, how it was launched) is about ONE run, so every event
// that reaches a record first has to show it is about that run. sameRun is the
// only place that is decided. The rule throughout: a missing value is better
// than a wrong one.
//
// # After the end
//
// A listing reads the runtime, then is folded in later; a session can end in
// between, and the fold must not undo that. Nor is every recorded end true: a
// close can be accepted and not take, and a session can be missing from one
// listing and back in the next. So the live record is not thrown away when its
// run ends. It moves whole to the `ended` list with the time the end was
// recorded, and stays there for endedRetention:
//
//   - an event that began at or before that time changes nothing;
//   - one that began after it, for a run closed by request or found absent,
//     proves the run lives: the closed record goes and the kept record comes back
//     with all it held;
//   - a run that ended with its own captured exit stays ended.
//
// The list is internal: no route shows it.

// endedRetention is how long the record of an ended run is kept — far longer
// than any listing can run. It is checked when a record is used, not only when
// the document is written, since an idle service prunes nothing.
const endedRetention = time.Hour

// endedRecord is a live record kept after its run ended.
type endedRecord struct {
	seenRecord
	// EndedAt is when the end was recorded here: after the driver answered, not
	// when the close was asked or the exit captured, since a listing can begin
	// between those and still read the row.
	EndedAt time.Time `json:"endedAt"`
	// ClosedAt and By name the closed record written for this run.
	ClosedAt time.Time         `json:"closedAt"`
	By       fleet.ClosureKind `json:"closedBy"`
	// announced says a session.closed already carried this end (muster #993).
	announced bool
}

// revivedRun is a run that turned out to live after its end was recorded. The
// caller puts its labels back in the label store.
type revivedRun struct {
	runtime   fleet.RuntimeId
	id        string
	startedAt *fleet.Timestamp
	labels    map[string]string
}

// movedRun is a run a listing showed under a new id — a rename this service did
// not see the request for (it happened on the machine itself). The caller moves
// whatever it keys by session id along with it: labels, holds, turn limits.
type movedRun struct {
	runtime fleet.RuntimeId
	from    string
	to      string
}

// sameRun reports whether an event is about the run r holds. start is the
// session's start time when the event carries it; at is the event's own time,
// read before the driver was asked, zero for an event with none (a listing row).
//
//	known                                    same run when
//	both start times                         they are equal
//	the event's start; record has CreatedAt  the start is not before CreatedAt, cut
//	                                         to the second (one runtime reports
//	                                         whole seconds), and not after
//	                                         FirstSeen: the record was written once
//	                                         the session existed, so one that started
//	                                         later is another
//	no event start; record has CreatedAt     at is not before CreatedAt
//	no event start; record has a start       at is not before that start
//	neither time on the record or the event  always: the id is all there is
//
// An event that has both a start and its own time (an exit) passes on both.
func sameRun(r *seenRecord, start *fleet.Timestamp, at time.Time) bool {
	if start != nil {
		switch {
		case r.StartedAt != nil:
			if !r.StartedAt.Equal(*start) {
				return false
			}
		case !r.CreatedAt.IsZero():
			if start.Before(r.CreatedAt.Truncate(time.Second)) {
				return false
			}
			if !r.FirstSeen.IsZero() && start.After(r.FirstSeen) {
				return false
			}
		}
	}
	if !at.IsZero() {
		switch {
		case !r.CreatedAt.IsZero():
			return !at.Before(r.CreatedAt)
		case r.StartedAt != nil:
			return !at.Before(*r.StartedAt)
		}
	}
	return true
}

// earlierRun reports whether a record found under the id of a session being
// created belongs to a run before it: it was first written, or its session
// started, before the create began. A record with no FirstSeen is older than any
// create.
func earlierRun(r *seenRecord, createdAt time.Time) bool {
	if createdAt.IsZero() {
		return false
	}
	if r.FirstSeen.Before(createdAt) {
		return true
	}
	return r.StartedAt != nil && r.StartedAt.Before(createdAt.Truncate(time.Second))
}

// model is what Session.Model reports for the run: the last confirmed switch,
// else what the create asked. A launch stored from a repeated create is not the
// session's own request (history.go, created).
func (r *seenRecord) model() string {
	if r.SetModel != "" {
		return r.SetModel
	}
	if l := r.ownLaunch(); l != nil {
		return l.Recipe.Model
	}
	return ""
}

func (r *seenRecord) effort() string {
	if r.SetEffort != "" {
		return r.SetEffort
	}
	if l := r.ownLaunch(); l != nil {
		return l.Recipe.Effort
	}
	return ""
}

// ownLaunch is the launch with a recipe from the create that made the session.
func (r *seenRecord) ownLaunch() *launchFacts {
	if r.Launch == nil || r.Launch.FromRepeat || r.Launch.Recipe == nil {
		return nil
	}
	return r.Launch
}

// keepLocked holds on to the record of a run whose closed record c was just
// written.
func (h *historyStore) keepLocked(r *seenRecord, c fleet.ClosedSession, now time.Time) {
	k := labelKey{r.Runtime, r.ID}
	h.ended[k] = append(h.ended[k], &endedRecord{seenRecord: *r, EndedAt: now, ClosedAt: c.ClosedAt, By: c.ClosedBy})
}

// keptLocked returns the newest kept record of the run an event is about.
func (h *historyStore) keptLocked(k labelKey, start *fleet.Timestamp, at, now time.Time) *endedRecord {
	list := h.ended[k]
	for i := len(list) - 1; i >= 0; i-- {
		e := list[i]
		if now.Sub(e.EndedAt) > endedRetention {
			continue
		}
		if start != nil && start.After(e.EndedAt) {
			continue // a session that started after the end is another one
		}
		if sameRun(&e.seenRecord, start, at) {
			return e
		}
	}
	return nil
}

func (h *historyStore) dropKeptLocked(k labelKey, gone *endedRecord) {
	list := h.ended[k]
	for i, e := range list {
		if e == gone {
			list = append(list[:i:i], list[i+1:]...)
			break
		}
	}
	if len(list) == 0 {
		delete(h.ended, k)
		return
	}
	h.ended[k] = list
}

func (h *historyStore) pruneEndedLocked(now time.Time) {
	for k, list := range h.ended {
		kept := list[:0]
		for _, e := range list {
			if now.Sub(e.EndedAt) <= endedRetention {
				kept = append(kept, e)
			}
		}
		if len(kept) == 0 {
			delete(h.ended, k)
			continue
		}
		h.ended[k] = kept
	}
}

// closedIndexLocked is the position of the closed record written for a kept run,
// or -1.
func (h *historyStore) closedIndexLocked(e *endedRecord) int {
	for i := len(h.closed) - 1; i >= 0; i-- {
		h.scanned++
		c := h.closed[i]
		if c.Runtime == e.Runtime && c.ID == e.ID && c.ClosedBy == e.By && c.ClosedAt.Equal(e.ClosedAt) {
			return i
		}
	}
	return -1
}

// completeLocked writes what was learned about the end of a run already recorded
// as absent into that record, instead of adding a second one.
func (h *historyStore) completeLocked(e *endedRecord, closedAt time.Time, by fleet.ClosureKind, evidence string, exit *fleet.SessionExit, now time.Time) bool {
	i := h.closedIndexLocked(e)
	if i < 0 {
		return false
	}
	c := &h.closed[i]
	c.ClosedAt, c.ClosedBy, c.Evidence, c.Exit = closedAt, by, evidence, exit
	if u := h.takeFinalLocked(e.Runtime, e.ID); u != nil {
		c.Usage = u
	}
	e.ClosedAt, e.By, e.EndedAt = closedAt, by, now
	h.closedChangedLocked()
	return true
}

// afterEndVerdict says what an event about a run with no live record may do.
type afterEndVerdict int

const (
	// endUnknown: no end of this run is recorded.
	endUnknown afterEndVerdict = iota
	// endIgnore: the event began at or before the end, so it changes nothing.
	endIgnore
	// endRevived: the run really lives; its record is live again.
	endRevived
	// endStands: the run ended with its own exit; the event starts a record of
	// its own.
	endStands
)

// afterEndLocked applies the "after the end" rule to an event that began at
// began, for a session with no live record.
func (h *historyStore) afterEndLocked(k labelKey, start *fleet.Timestamp, at, began, now time.Time) (afterEndVerdict, *revivedRun) {
	if e := h.keptLocked(k, start, at, now); e != nil {
		switch {
		case !began.After(e.EndedAt):
			return endIgnore, nil
		case e.By == fleet.ClosedByExit:
			return endStands, nil
		}
		if i := h.closedIndexLocked(e); i >= 0 {
			h.closed = append(h.closed[:i], h.closed[i+1:]...)
			h.closedChangedLocked()
		}
		h.dropKeptLocked(k, e)
		r := e.seenRecord
		r.restored = false
		h.seen[k] = &r
		return endRevived, revivedOf(&r)
	}
	// No kept record: it is older than endedRetention, or the closed record was
	// written by an earlier build. Its closedAt stands in for EndedAt, and the
	// session gets back what that record holds — the recipe is not in it.
	i := h.closedByRunLocked(k, start)
	if i < 0 {
		return endUnknown, nil
	}
	c := h.closed[i]
	switch {
	case !began.After(c.ClosedAt):
		return endIgnore, nil
	case c.ClosedBy == fleet.ClosedByExit:
		return endStands, nil
	}
	h.closed = append(h.closed[:i], h.closed[i+1:]...)
	h.closedChangedLocked()
	r := &seenRecord{
		Runtime: c.Runtime, ID: c.ID, Name: c.Name, Cwd: c.Cwd, Agent: c.Agent, Account: c.Account,
		Labels: fleet.CopyLabels(c.Labels), StartedAt: c.StartedAt, Conversation: c.Conversation,
		LastSeen: c.LastSeenAt,
		SetModel: c.Model, SetEffort: c.Effort, ObservedModel: c.ModelObserved,
		OpenedBy: c.OpenedBy, Parent: c.Parent,
		State: copyOf(c.LastState),
	}
	h.seen[k] = r
	return endRevived, revivedOf(r)
}

func revivedOf(r *seenRecord) *revivedRun {
	return &revivedRun{runtime: r.Runtime, id: r.ID, startedAt: r.StartedAt, labels: fleet.CopyLabels(r.Labels)}
}

// closedByRunLocked finds the closed record of the run that started at start, or
// -1. The index answers the common case — no such record — without walking the
// retained history (#415).
func (h *historyStore) closedByRunLocked(k labelKey, start *fleet.Timestamp) int {
	if start == nil {
		return -1
	}
	if _, ok := h.closeKeysLocked()[tombKey{k.runtime, k.id, start.UnixNano()}]; !ok {
		return -1
	}
	for i := len(h.closed) - 1; i >= 0; i-- {
		h.scanned++
		c := h.closed[i]
		if c.Runtime == k.runtime && c.ID == k.id && c.StartedAt != nil && c.StartedAt.Equal(*start) {
			return i
		}
	}
	return -1
}

// resume brings back the record of a run an event shows is still running, when
// its end had been recorded. It is what a label write, a switch and a revive do
// before they act, since each answers before any listing has restored it. began
// is when the operation started.
func (h *historyStore) resume(rt fleet.RuntimeId, id string, startedAt *fleet.Timestamp, began time.Time) *revivedRun {
	h.mu.Lock()
	defer h.mu.Unlock()
	k := labelKey{rt, id}
	if _, live := h.seen[k]; live {
		return nil
	}
	now := h.now()
	v, back := h.afterEndLocked(k, startedAt, began, began, now)
	if v != endRevived {
		return nil
	}
	h.saveLocked(now)
	return back
}

// switched records a model or effort switch the driver confirmed on the run that
// started at startedAt. It goes to that run's record or nowhere: a newer session
// under the id inherits nothing.
func (h *historyStore) switched(rt fleet.RuntimeId, id string, startedAt *fleet.Timestamp, kind switchKind, value string, began time.Time) *revivedRun {
	return h.switchedAt(rt, id, startedAt, kind, value, time.Time{}, began)
}

// switchedAt is switched for a command whose typing time is known (muster #775).
func (h *historyStore) switchedAt(rt fleet.RuntimeId, id string, startedAt *fleet.Timestamp, kind switchKind, value string, typedAt, began time.Time) *revivedRun {
	return h.onRun(rt, id, startedAt, began, func(r *seenRecord) { r.setSwitch(kind, value, typedAt) })
}

// awaitSwitch keeps a switch that was typed into a run and not answered yet, on
// that run's record or nowhere (muster #775).
func (h *historyStore) awaitSwitch(rt fleet.RuntimeId, id string, p fleet.TypedSwitch, began time.Time) *revivedRun {
	return h.onRun(rt, id, &p.StartedAt, began, func(r *seenRecord) {
		_, setAt, pending := r.switchSlots(switchKind(p.Kind))
		if p.TypedAt.Before(*setAt) || (*pending != nil && p.TypedAt.Before((*pending).TypedAt)) {
			return
		}
		*pending = &p
	})
}

// onRun applies write to the record of the run that started at startedAt, for an
// operation that began at began.
func (h *historyStore) onRun(rt fleet.RuntimeId, id string, startedAt *fleet.Timestamp, began time.Time, write func(*seenRecord)) *revivedRun {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.now()
	k := labelKey{rt, id}
	var back *revivedRun
	r, live := h.seen[k]
	switch {
	case live && !sameRun(r, startedAt, began):
		return nil
	case !live:
		v, rv := h.afterEndLocked(k, startedAt, began, began, now)
		if v == endIgnore {
			return nil
		}
		back = rv
		if r = h.seen[k]; r == nil {
			// Never sighted: a thin record holds the one fact there is.
			r = &seenRecord{Runtime: rt, ID: id, StartedAt: startedAt, FirstSeen: now, LastSeen: now}
			h.seen[k] = r
		}
	}
	write(r)
	h.saveLocked(now)
	return back
}

// switchSlots is where a record keeps what it knows about one kind of switch.
func (r *seenRecord) switchSlots(kind switchKind) (set *string, setAt *time.Time, pending **fleet.TypedSwitch) {
	if kind == switchModel {
		return &r.SetModel, &r.SetModelAt, &r.PendingModel
	}
	return &r.SetEffort, &r.SetEffortAt, &r.PendingEffort
}

// setSwitch stores a confirmed value. It replaces an unanswered command typed no
// later than this one, and is dropped itself when a later-typed one has already
// answered. typedAt zero means unknown: the value is the newest.
func (r *seenRecord) setSwitch(kind switchKind, value string, typedAt time.Time) {
	set, setAt, pending := r.switchSlots(kind)
	if *pending != nil && (typedAt.IsZero() || !(*pending).TypedAt.After(typedAt)) {
		*pending = nil
	}
	if !typedAt.IsZero() {
		if typedAt.Before(*setAt) {
			return
		}
		*setAt = typedAt
	}
	*set = value
}

// unansweredSwitch is one kept command and what the service knows of its session.
type unansweredSwitch struct {
	id           string
	cwd          fleet.AbsolutePath
	conversation string
	typed        fleet.TypedSwitch
}

// unanswered lists the commands this runtime's live records still wait on, of
// the session id only unless it is empty.
func (h *historyStore) unanswered(rt fleet.RuntimeId, id string) []unansweredSwitch {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []unansweredSwitch
	for k, r := range h.seen {
		if k.runtime != rt || (id != "" && k.id != id) {
			continue
		}
		for _, p := range []*fleet.TypedSwitch{r.PendingModel, r.PendingEffort} {
			if p == nil {
				continue
			}
			w := unansweredSwitch{id: k.id, cwd: r.Cwd, typed: *p}
			if r.Conversation != nil {
				w.conversation = r.Conversation.ID
			}
			out = append(out, w)
		}
	}
	return out
}

// answered stores what a read found for the command was; now is it with its read
// position moved. It does nothing when the record no longer waits on that very
// command, and reports whether what the record says about the session changed.
func (h *historyStore) answered(rt fleet.RuntimeId, id string, was, now fleet.TypedSwitch, v driver.SwitchVerdict) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	r := h.seen[labelKey{rt, id}]
	if r == nil {
		return false
	}
	kind := switchKind(was.Kind)
	_, _, pending := r.switchSlots(kind)
	if *pending == nil || !(*pending).TypedAt.Equal(was.TypedAt) || !(*pending).StartedAt.Equal(was.StartedAt) {
		return false
	}
	switch v {
	case driver.SwitchApplied:
		r.setSwitch(kind, was.Value, was.TypedAt)
	case driver.SwitchNotApplied:
		*pending = nil
	default:
		// Only the read position moved: kept in memory, written with whatever
		// is saved next. A restart reads again from the stored one.
		*pending = &now
		return false
	}
	h.saveLocked(h.now())
	return true
}

// describe fills what the service keeps about a local session into a row it is
// about to answer with (muster #611). Only a record of the same run is used: the
// live one, else the kept record of an ended one, for a row read before the end.
// A model the row observed just now is kept for later reads that observe none.
func (h *historyStore) describe(rt fleet.RuntimeId, s *fleet.Session) {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.now()
	k := labelKey{rt, s.ID}
	r, live := h.seen[k]
	if !live || !sameRun(r, s.StartedAt, time.Time{}) {
		e := h.keptLocked(k, s.StartedAt, time.Time{}, now)
		if e == nil {
			return
		}
		r, live = &e.seenRecord, false
	}
	if m := r.model(); m != "" {
		s.Model = m
	}
	if e := r.effort(); e != "" {
		s.Effort = e
	}
	if r.OpenedBy != nil {
		s.OpenedBy = r.OpenedBy
	}
	if r.Parent != nil {
		s.Parent = r.Parent
	}
	// muster #871: the names this run held earlier, newest first, so a caller
	// can still address it by one of them. A copy, so a later write to the
	// record cannot reach a row already handed out.
	if len(r.PreviousNames) > 0 {
		s.PreviousNames = append([]string(nil), r.PreviousNames...)
	}
	// muster #872: a held name wins over the one the runtime reports.
	if r.NameHeld {
		s.Name = r.Name
	}
	switch {
	case s.ModelObserved == "":
		s.ModelObserved = r.ObservedModel
	case live && s.ModelObserved != r.ObservedModel:
		r.ObservedModel = s.ModelObserved
		h.saveLocked(now)
	}
}
