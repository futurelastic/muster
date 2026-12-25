package service

import (
	"fmt"
	"log"
	"sort"
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/state"
)

// turnLimitStateName is the state document this store keeps: one record per
// receiving session, so a bound counted before a restart still counts after
// it (muster #750). The holds are the precedent for keeping it in the state
// directory; unlike a hold, the count carries no text.
const turnLimitStateName = "session-turns"

// DefaultSessionMessagesPerHour is the bound in force when the operator sets
// none (muster #750). Twenty is low enough that a runaway peer cannot start a
// session's turns on every send, and high enough for ordinary work.
const DefaultSessionMessagesPerHour = 20

// turnLimitWindow is how long a kept message counts against the receiving
// session. The issue asks for a per-hour bound, so the window is an hour.
const turnLimitWindow = time.Hour

// turnLimitEntry is one counted message from another session.
type turnLimitEntry struct {
	// ID is the delivery's audit id, so a message that did not arrive can give
	// its place back. It is not the hold id: the hold is created after the
	// reservation and may be seen by a caller.
	ID string    `json:"id"`
	At time.Time `json:"at"`
}

// turnLimitRec is one receiving session's counted messages and the occurrence
// of the bound being reached, if one is open.
type turnLimitRec struct {
	Entries []turnLimitEntry `json:"entries,omitempty"`
	// ReachedAt is when the open occurrence began; zero when none is open.
	ReachedAt time.Time `json:"reachedAt,omitempty"`
	// LastAt is when the open occurrence last stopped a message.
	LastAt time.Time `json:"lastAt,omitempty"`
}

type turnLimitDoc struct {
	Sessions map[string]*turnLimitRec `json:"sessions"`
}

// turnLimitStore counts messages from other sessions against the session that
// receives them and remembers an open occurrence of the bound being reached.
//
// It is deliberately not the same thing as the waiting queue: the queue holds
// the message and knows how many are waiting, while this store answers how many
// messages started turns recently and when the bound was reached. The two are
// stamped together into SessionState by stampMessageLimit.
type turnLimitStore struct {
	mu sync.Mutex
	// recs is keyed by "h\x00<handle>" when the session's credential has a
	// handle, so a renamed session keeps one count, and by "i\x00<runtime>\x00<id>"
	// otherwise. The two forms are adopted into each other as handles come and
	// go (a relaunch replaces the credential) — see keyLocked, spare and rekey.
	recs map[string]*turnLimitRec
	st   *state.Store
	// perHour is the bound; 0 means off.
	perHour int
	// handleOf reads the session's current credential handle. It is set by the
	// service so a rename or a paced relaunch is followed without the store
	// knowing anything about credentials.
	handleOf func(rt fleet.RuntimeId, id string) (string, bool)
	// now is time.Now except in tests.
	now func() time.Time
}

func newTurnLimitStore() *turnLimitStore {
	return &turnLimitStore{
		recs:    map[string]*turnLimitRec{},
		perHour: DefaultSessionMessagesPerHour,
		now:     time.Now,
	}
}

// load adopts the persisted counts. An open occurrence comes back open, so a
// restart does not send session.limited a second time for the same one.
func (s *turnLimitStore) load(st *state.Store) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.st = st
	var doc turnLimitDoc
	found, err := st.Load(turnLimitStateName, &doc)
	if err != nil || !found {
		return err
	}
	for k, r := range doc.Sessions {
		if r == nil || (len(r.Entries) == 0 && r.ReachedAt.IsZero()) {
			continue
		}
		s.recs[k] = r
	}
	return nil
}

// setPerHour changes the bound. Switching it off also drops every count and
// occurrence: a bound that is off cannot be "reached", and a later switch back
// on starts a clean hour rather than inheriting an old one.
func (s *turnLimitStore) setPerHour(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if n < 0 {
		n = 0
	}
	s.perHour = n
	if n == 0 && len(s.recs) > 0 {
		s.recs = map[string]*turnLimitRec{}
		s.saveLocked()
	}
}

func (s *turnLimitStore) bound() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.perHour
}

func (s *turnLimitStore) nowTime() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// forHour reports whether the bound is on.
func (s *turnLimitStore) forHour() bool { return s.bound() > 0 }

func idTurnKey(rt fleet.RuntimeId, id string) string {
	return "i\x00" + string(rt) + "\x00" + id
}

func handleTurnKey(handle string) string { return "h\x00" + handle }

// keyLocked is the record key for a session right now, adopting a record left
// under the id key when its credential has since given it a handle.
func (s *turnLimitStore) keyLocked(rt fleet.RuntimeId, id string) string {
	ik := idTurnKey(rt, id)
	if s.handleOf == nil {
		return ik
	}
	h, ok := s.handleOf(rt, id)
	if !ok || h == "" {
		return ik
	}
	hk := handleTurnKey(h)
	if hk == ik {
		return ik
	}
	if rec, found := s.recs[ik]; found {
		s.mergeLocked(hk, rec)
		delete(s.recs, ik)
	}
	return hk
}

// mergeLocked folds src into dst. It only ever runs for the same session —
// adoption after a rename or a relaunch — so entries from both are real
// messages, and the later occurrence timestamps win.
func (s *turnLimitStore) mergeLocked(dst string, src *turnLimitRec) {
	if src == nil {
		return
	}
	r := s.recs[dst]
	if r == nil {
		s.recs[dst] = src
		return
	}
	r.Entries = append(r.Entries, src.Entries...)
	if src.ReachedAt.After(r.ReachedAt) {
		r.ReachedAt = src.ReachedAt
	}
	if src.LastAt.After(r.LastAt) {
		r.LastAt = src.LastAt
	}
}

// pruneLocked drops counted messages older than the window.
func (s *turnLimitStore) pruneLocked(rec *turnLimitRec, now time.Time) bool {
	kept := rec.Entries[:0]
	for _, e := range rec.Entries {
		if now.Sub(e.At) < turnLimitWindow {
			kept = append(kept, e)
		}
	}
	changed := len(kept) != len(rec.Entries)
	rec.Entries = kept
	return changed
}

// reserve takes one place in the receiving session's hour. ok is false when
// the bound stopped this message; the caller then keeps it and calls
// noteStopped, which opens the occurrence only once the message is really kept.
//
// release gives the place back when the message did not arrive. The caller
// gives it back only for an outcome that did not submit a turn (a refused or
// ended send), never for one that may have.
func (s *turnLimitStore) reserve(rt fleet.RuntimeId, id, deliveryID string) (release func(), ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	noop := func() {}
	if s.perHour <= 0 {
		return noop, true
	}
	now := s.nowTime()
	key := s.keyLocked(rt, id)
	rec := s.recs[key]
	if rec == nil {
		rec = &turnLimitRec{}
		s.recs[key] = rec
	}
	s.pruneLocked(rec, now)
	if len(rec.Entries) >= s.perHour {
		return noop, false
	}
	rec.Entries = append(rec.Entries, turnLimitEntry{ID: deliveryID, At: now})
	s.saveLocked()
	return func() { s.release(deliveryID) }, true
}

// noteStopped records that a message the bound stopped has now been kept for
// the session's next turn. It opens the occurrence (and so asks for one event)
// only for the first stopped message that was really kept; a message that
// could not be kept never opens one.
func (s *turnLimitStore) noteStopped(rt fleet.RuntimeId, id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.perHour <= 0 {
		return false
	}
	now := s.nowTime()
	key := s.keyLocked(rt, id)
	rec := s.recs[key]
	if rec == nil {
		rec = &turnLimitRec{}
		s.recs[key] = rec
	}
	// One occurrence: the first stopped message opens it, and it closes at a
	// person's message, the session's close, the setting being off, or an hour
	// after the last message it stopped.
	opened := rec.ReachedAt.IsZero() || now.Sub(rec.LastAt) >= turnLimitWindow
	if opened {
		rec.ReachedAt = now
	}
	rec.LastAt = now
	s.saveLocked()
	return opened
}

// release gives a counted message's place back. It searches every record by
// its delivery id because a rename or relaunch may have moved the record to
// another key since the reservation.
func (s *turnLimitStore) release(deliveryID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, rec := range s.recs {
		idx := -1
		for i := range rec.Entries {
			if rec.Entries[i].ID == deliveryID {
				idx = i
				break
			}
		}
		if idx < 0 {
			continue
		}
		rec.Entries = append(rec.Entries[:idx], rec.Entries[idx+1:]...)
		if len(rec.Entries) == 0 && rec.ReachedAt.IsZero() {
			delete(s.recs, k)
		}
		s.saveLocked()
		return
	}
}

// snapshot returns the occurrence open for a session, if any, with the number
// of messages the bound is currently holding for it. It closes an occurrence
// that is an hour past its last stopped message as it reads, so an expiry needs
// no timer — the state is computed when it is asked for.
func (s *turnLimitStore) snapshot(rt fleet.RuntimeId, id string, kept int) (fleet.MessageLimitState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.perHour <= 0 {
		return fleet.MessageLimitState{}, false
	}
	key := s.keyLocked(rt, id)
	rec := s.recs[key]
	if rec == nil {
		return fleet.MessageLimitState{}, false
	}
	now := s.nowTime()
	changed := s.pruneLocked(rec, now)
	if !rec.ReachedAt.IsZero() && now.Sub(rec.LastAt) >= turnLimitWindow {
		rec.ReachedAt, rec.LastAt = time.Time{}, time.Time{}
		changed = true
	}
	if rec.ReachedAt.IsZero() {
		if len(rec.Entries) == 0 {
			delete(s.recs, key)
			changed = true
		}
		if changed {
			s.saveLocked()
		}
		return fleet.MessageLimitState{}, false
	}
	st := fleet.MessageLimitState{PerHour: s.perHour, Kept: kept}
	reached, last := rec.ReachedAt, rec.LastAt
	st.ReachedAt = (*fleet.Timestamp)(&reached)
	st.LastAt = (*fleet.Timestamp)(&last)
	if changed {
		s.saveLocked()
	}
	return st, true
}

// clear ends an open occurrence and drops the count: a person's message is
// never counted and resets what sessions had used up.
func (s *turnLimitStore) clear(rt fleet.RuntimeId, id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.clearLocked(rt, id)
}

func (s *turnLimitStore) clearLocked(rt fleet.RuntimeId, id string) bool {
	keys := map[string]bool{idTurnKey(rt, id): true}
	if s.handleOf != nil {
		if h, ok := s.handleOf(rt, id); ok && h != "" {
			keys[handleTurnKey(h)] = true
		}
	}
	changed := false
	for k := range keys {
		if _, ok := s.recs[k]; ok {
			delete(s.recs, k)
			changed = true
		}
	}
	if changed {
		s.saveLocked()
	}
	return changed
}

// forget drops a session's record because the session ended.
func (s *turnLimitStore) forget(rt fleet.RuntimeId, id string) bool { return s.clear(rt, id) }

// forgetID drops only the runtime+id record.
func (s *turnLimitStore) forgetID(rt fleet.RuntimeId, id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := idTurnKey(rt, id)
	if _, ok := s.recs[k]; !ok {
		return false
	}
	delete(s.recs, k)
	s.saveLocked()
	return true
}

// forgetHandle drops only the record under a credential handle. A close reads
// the handle as it stood BEFORE the driver acted, so a session that has since
// claimed the same name keeps its own count (muster #750).
func (s *turnLimitStore) forgetHandle(handle string) bool {
	if handle == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	k := handleTurnKey(handle)
	if _, ok := s.recs[k]; !ok {
		return false
	}
	delete(s.recs, k)
	s.saveLocked()
	return true
}

// spare moves a closing session's record from its handle key to its id key, so
// a paced relaunch's new credential — which has a new handle — adopts the same
// count when it appears (muster #714, #750).
func (s *turnLimitStore) spare(rt fleet.RuntimeId, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.handleOf == nil {
		return
	}
	h, ok := s.handleOf(rt, id)
	if !ok || h == "" {
		return
	}
	hk := handleTurnKey(h)
	rec := s.recs[hk]
	if rec == nil {
		return
	}
	ik := idTurnKey(rt, id)
	s.mergeLocked(ik, rec)
	delete(s.recs, hk)
	s.saveLocked()
}

// rekey moves a session's record to a new id, as its holds do (muster #638).
// It reports whether a record moved.
func (s *turnLimitStore) rekey(rt fleet.RuntimeId, from, to string) bool {
	if from == to {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	fk, tk := idTurnKey(rt, from), idTurnKey(rt, to)
	rec := s.recs[fk]
	if rec == nil {
		return false
	}
	s.mergeLocked(tk, rec)
	delete(s.recs, fk)
	s.saveLocked()
	return true
}

// saveLocked writes the whole document. A failed write is logged and does not
// fail the send that caused it: the count is in force for this process either
// way, and the next write carries it.
func (s *turnLimitStore) saveLocked() {
	if s.st == nil {
		return
	}
	doc := turnLimitDoc{Sessions: make(map[string]*turnLimitRec, len(s.recs))}
	for k, r := range s.recs {
		doc.Sessions[k] = r
	}
	if err := s.st.Save(turnLimitStateName, doc); err != nil {
		log.Printf("turn limit: could not persist the count: %v", err)
	}
}

// turnLimitBoundReason names the bound itself, without saying what became of the
// message: the kept and the refused texts differ only there (muster #750).
func turnLimitBoundReason(perHour int) string {
	noun := "messages"
	if perHour == 1 {
		noun = "message"
	}
	return fmt.Sprintf("the receiving session is limited to %d %s from other sessions per hour", perHour, noun)
}

// turnLimitKeptReason is what a sender is told when the bound kept its message
// for the receiving session's next turn.
func turnLimitKeptReason(perHour int) string {
	return turnLimitBoundReason(perHour) + "; this one waits for its next turn"
}

// turnLimitRefusedReason is what a sender is told when the bound stopped its
// message but it could not be kept: the bound, that nothing happened to it, and
// the cause. It never says the message waits, because it does not.
func turnLimitRefusedReason(perHour int, cause string) string {
	why := turnLimitBoundReason(perHour) + "; this one was not delivered or kept"
	if cause != "" {
		why += "; " + cause
	}
	return why
}

// turnLimitEntries is the sorted view used by tests and diagnostics.
func turnLimitEntries(rec *turnLimitRec) []turnLimitEntry {
	if rec == nil {
		return nil
	}
	out := append([]turnLimitEntry(nil), rec.Entries...)
	sort.Slice(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
	return out
}

// messageLimitOf reads the occurrence open for a session, with the number of
// limited messages waiting for its next turn.
func (s *Service) messageLimitOf(rt fleet.RuntimeId, id string) (fleet.MessageLimitState, bool) {
	if s.turnLimit == nil {
		return fleet.MessageLimitState{}, false
	}
	return s.turnLimit.snapshot(rt, id, s.waiting.limitedOf(id))
}

// stampMessageLimit puts the open occurrence, if any, on a state the service is
// about to answer with (muster #750). It is called beside every place a local
// session's state leaves this service, so a client never reads `kept` from one
// path and a stale field from another.
func (s *Service) stampMessageLimit(rt fleet.RuntimeId, id string, st *fleet.SessionState) {
	if st == nil {
		return
	}
	if ml, ok := s.messageLimitOf(rt, id); ok {
		st.MessageLimit = &ml
		return
	}
	// A state built from a session the driver did not make (a sparse state in
	// a stream or a fallback answer) could still carry another occurrence.
	st.MessageLimit = nil
}

// clearMessageLimit closes an open occurrence and drops the count because a
// person's message was accepted for the session (muster #750).
func (s *Service) clearMessageLimit(rt fleet.RuntimeId, id string) {
	if s.turnLimit != nil && s.turnLimit.clear(rt, id) {
		s.lists.invalidate()
	}
}

// publishSessionLimited announces an occurrence that has just opened. It is
// called once per occurrence, after the first message the bound stopped has
// been queued, so the payload carries that message in Kept.
func (s *Service) publishSessionLimited(rt fleet.RuntimeId, id string) {
	ml, ok := s.messageLimitOf(rt, id)
	if !ok {
		return
	}
	s.events.publish(fleet.Event{
		Machine: s.self,
		Kind:    fleet.EventSessionLimited,
		Payload: fleet.SessionLimitedPayload{
			Ref:          fleet.SessionRef{Machine: s.self, ID: id},
			MessageLimit: ml,
		},
	})
	s.lists.invalidate()
}

// releaseTurnLimit gives a held message's place in the hour back when that
// hold ends without delivering it (muster #750): a refusal, a stall, an end, an
// expiry or a cancel. An accepted or unknown outcome keeps the place, because
// the turn may have started; a waiting message never took one, so the release
// is a no-op there. The audit id is the reservation's id, and it stays with the
// record through a rename or a relaunch.
func (s *Service) releaseTurnLimit(h holdRecord) {
	if s.turnLimit != nil && h.Audit.ID != "" {
		s.turnLimit.release(h.Audit.ID)
	}
}

// endTurnLimitAt removes the count for a session that ended, reading the
// credential handle as it stood at at — before the driver acted — so a session
// that has already claimed the same name keeps its own count (muster #750).
func (s *Service) endTurnLimitAt(rt fleet.RuntimeId, id string, at time.Time) {
	if s.turnLimit == nil {
		return
	}
	changed := false
	if creds := s.sessionCredentialStore(); creds != nil {
		if h, ok := creds.HandleAt(rt, id, at); ok {
			changed = s.turnLimit.forgetHandle(h)
		} else {
			changed = s.turnLimit.forgetID(rt, id)
		}
	} else {
		changed = s.turnLimit.forget(rt, id)
	}
	if changed {
		s.lists.invalidate()
	}
}
