package service

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"sort"
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/state"
)

// Who typed the input a session is now acting on — muster #605. See
// docs/adr/605-a-session-reads-who-typed-its-turn.md for the decisions.
//
// # The rule
//
// The harmful error is naming a person who did not send the text. So a name
// needs positive evidence (a valid human proof, and a driver that said it was
// writing), keeping an older name needs positive evidence that nothing was
// written, and every other case answers no name.
//
// # Why not the input audit
//
// An audit record has a session id and no runtime and no run, and it is never
// rekeyed: a new session under a closed one's name would read the old speaker,
// and a rename would lose it. The audit is evidence; this is the present state,
// kept with the lifecycle of the labels.
//
// # The three calls around a write
//
// begin runs before the driver is asked, announce from the driver just before it
// writes (driver.SendOptions.OnWrite), and finish once the driver has answered.
// A send in flight is already counted, so a tool that reacts to the text never
// reads the person before it.

// speakerStateName is this store's document in the state directory.
const speakerStateName = "speakers"

// speakerEntry is one input handed to a session. Person is "" when no valid
// proof named one; Issuer is then "" too.
type speakerEntry struct {
	Person  string
	Issuer  string
	InputID string
	At      time.Time
	// Handle names the session credential under the key when the input was
	// handed over, "" when there is none. A different one at read is another
	// run under the name.
	Handle string
}

// speakerWho is who an entry names. The same person under another signing key
// reads as another: the safe direction.
type speakerWho struct{ person, issuer string }

func (e *speakerEntry) who() speakerWho { return speakerWho{e.Person, e.Issuer} }

// speakerTicket is a send in flight.
type speakerTicket struct {
	speakerEntry
	rec *speakerRecord
	// announced: the driver said it was writing.
	announced bool
	// spoiled: another writer's text may have reached the session around this
	// one, so it names nobody.
	spoiled bool
	// done: finished, or ended with its session.
	done bool
	// ended: its session ended, so nothing it says any more counts.
	ended bool
}

type speakerRecord struct {
	// cur is the last input handed over, nil when it names nobody.
	cur      *speakerEntry
	inflight []*speakerTicket
	// settledAt is when a send that wrote, or may have, last finished.
	settledAt time.Time
}

// speakerVerdict is what became of a send, as far as this store cares.
type speakerVerdict int

const (
	// speakerNothingWritten: the text is known not to have reached the session.
	speakerNothingWritten speakerVerdict = iota
	// speakerAccepted: the runtime took the text.
	speakerAccepted
	// speakerUncertain: it may have, or may not have.
	speakerUncertain
)

// speakerVerdictOf reads a Send's answer.
func speakerVerdictOf(receipt fleet.DeliveryReceipt, err error) speakerVerdict {
	if err != nil {
		var fe *fleet.Error
		if errors.Is(err, driver.ErrSessionNotReady) || errors.Is(err, fleet.ErrNoSuchSession) ||
			errors.Is(err, driver.ErrUnsupported) ||
			(errors.As(err, &fe) && (fe.Kind == fleet.ErrorUnsupported || fe.Kind == fleet.ErrorNotFound)) {
			return speakerNothingWritten
		}
		return speakerUncertain
	}
	if receipt.NothingWritten {
		return speakerNothingWritten
	}
	return speakerVerdictOfOutcome(receipt.Outcome)
}

func speakerVerdictOfOutcome(outcome fleet.Outcome) speakerVerdict {
	switch outcome {
	case fleet.OutcomeRefused, fleet.OutcomeStalled, fleet.OutcomeDenied, fleet.OutcomeExpired,
		fleet.OutcomeDropped, fleet.OutcomeDeferred:
		return speakerNothingWritten
	case fleet.OutcomeSubmitted, fleet.OutcomeQueued, fleet.OutcomeDelivered:
		return speakerAccepted
	}
	return speakerUncertain
}

type speakerStore struct {
	mu   sync.Mutex
	recs map[labelKey]*speakerRecord
	// prompts are the create prompts in flight, by input id: their outcome
	// arrives later, on its own (driver.PromptOutcomes).
	prompts map[string]*speakerTicket
	st      *state.Store
	// persisted is what the document holds.
	persisted map[labelKey]speakerEntry
	saved     saveStanding
}

func newSpeakerStore() *speakerStore {
	return &speakerStore{
		recs:      map[labelKey]*speakerRecord{},
		prompts:   map[string]*speakerTicket{},
		persisted: map[labelKey]speakerEntry{},
	}
}

// speakerDoc is one row of the persisted document.
type speakerDoc struct {
	Runtime fleet.RuntimeId `json:"runtime,omitempty"`
	ID      string          `json:"id"`
	Person  string          `json:"person"`
	Issuer  string          `json:"issuer,omitempty"`
	InputID string          `json:"inputId,omitempty"`
	At      time.Time       `json:"at"`
	Handle  string          `json:"handle,omitempty"`
}

func (ss *speakerStore) load(st *state.Store) error {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	ss.st = st
	var docs []speakerDoc
	found, err := st.Load(speakerStateName, &docs)
	if err != nil || !found {
		return err
	}
	for _, d := range docs {
		if d.ID == "" || d.Person == "" {
			continue
		}
		k := labelKey{d.Runtime, d.ID}
		e := speakerEntry{Person: d.Person, Issuer: d.Issuer, InputID: d.InputID, At: d.At, Handle: d.Handle}
		ss.recs[k] = &speakerRecord{cur: &e}
		ss.persisted[k] = e
	}
	return nil
}

// begin records a send that is about to be handed to a driver.
func (ss *speakerStore) begin(k labelKey, e speakerEntry) *speakerTicket {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	t := ss.beginLocked(k, e)
	ss.saveLocked()
	return t
}

func (ss *speakerStore) beginLocked(k labelKey, e speakerEntry) *speakerTicket {
	if e.Person == "" {
		e.Issuer = ""
	}
	rec := ss.recs[k]
	if rec == nil {
		rec = &speakerRecord{}
		ss.recs[k] = rec
	}
	t := &speakerTicket{speakerEntry: e, rec: rec}
	rec.inflight = append(rec.inflight, t)
	return t
}

// beginPrompt records a create's opening prompt, whose outcome arrives by its
// input id (settlePrompt). A new session has no earlier input to confuse it
// with, so it is announced from the start. since is the time read before the
// create: a send that finished at the key after it may have overtaken the
// prompt.
func (ss *speakerStore) beginPrompt(k labelKey, e speakerEntry, since time.Time) {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	t := ss.beginLocked(k, e)
	t.announced = true
	if t.rec.settledAt.After(since) && (t.rec.cur == nil || t.rec.cur.who() != t.who()) {
		t.spoiled = true
	}
	ss.prompts[e.InputID] = t
	ss.saveLocked()
}

// announce says the driver is writing t's text now. A send that has already
// finished (a caller that gave up while another kept the write going) still
// wrote, so a name it does not agree with goes. Nil is ignored.
func (ss *speakerStore) announce(t *speakerTicket, now time.Time) {
	if t == nil {
		return
	}
	ss.mu.Lock()
	defer ss.mu.Unlock()
	switch {
	case t.ended:
		return
	case t.done:
		t.rec.wroteLocked(t.who(), t, now)
	default:
		t.announced = true
	}
	ss.saveLocked()
}

// wroteLocked takes into account that who's text reached the session, or may
// have, apart from except: the older name goes if it is another's, and every
// send already writing for another names nobody.
func (rec *speakerRecord) wroteLocked(who speakerWho, except *speakerTicket, now time.Time) {
	if rec.cur != nil && rec.cur.who() != who {
		rec.cur = nil
	}
	for _, other := range rec.inflight {
		if other != except && other.announced && other.who() != who {
			other.spoiled = true
		}
	}
	rec.settledAt = now
}

// finish gives a send its verdict. It is idempotent, and nil is ignored.
func (ss *speakerStore) finish(t *speakerTicket, v speakerVerdict, now time.Time) {
	if t == nil {
		return
	}
	ss.mu.Lock()
	defer ss.mu.Unlock()
	ss.finishLocked(t, v, now)
	ss.saveLocked()
}

func (ss *speakerStore) finishLocked(t *speakerTicket, v speakerVerdict, now time.Time) {
	if t.done {
		return
	}
	t.done = true
	delete(ss.prompts, t.InputID)
	rec := t.rec
	rec.inflight = slices.DeleteFunc(rec.inflight, func(x *speakerTicket) bool { return x == t })
	switch v {
	case speakerNothingWritten:
		return
	case speakerAccepted:
		if t.announced && !t.spoiled && t.Person != "" {
			e := t.speakerEntry
			rec.cur = &e
		} else {
			rec.cur = nil
		}
		// cur is this send's or nobody's, so only the others are judged.
		for _, other := range rec.inflight {
			if other.announced && other.who() != t.who() {
				other.spoiled = true
			}
		}
		rec.settledAt = now
	default:
		// The older name stays only if it is this send's own.
		rec.wroteLocked(t.who(), t, now)
	}
}

// settlePrompt finishes the create prompt sent under inputID, if one is in
// flight.
func (ss *speakerStore) settlePrompt(inputID string, v speakerVerdict, now time.Time) {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	t := ss.prompts[inputID]
	if t == nil {
		return
	}
	ss.finishLocked(t, v, now)
	ss.saveLocked()
}

// wroteUnasked takes into account text a driver wrote on its own, outside any
// send (driver.UnaskedWriter): whose it is, the service cannot say.
func (ss *speakerStore) wroteUnasked(k labelKey, now time.Time) {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	rec := ss.recs[k]
	if rec == nil {
		return
	}
	rec.wroteLocked(speakerWho{}, nil, now)
	ss.saveLocked()
}

// readLocked answers for one record, false for no name.
func (rec *speakerRecord) readLocked() (speakerEntry, bool) {
	if len(rec.inflight) == 0 {
		if rec.cur == nil {
			return speakerEntry{}, false
		}
		return *rec.cur, true
	}
	who := rec.inflight[0].who()
	if who.person == "" {
		return speakerEntry{}, false
	}
	var written *speakerTicket
	for _, t := range rec.inflight {
		if t.spoiled || t.who() != who {
			return speakerEntry{}, false
		}
		if t.announced {
			written = t
		}
	}
	switch {
	case written != nil:
		return written.speakerEntry, true
	case rec.cur != nil && rec.cur.who() == who:
		return *rec.cur, true
	}
	return speakerEntry{}, false
}

// read returns the name under k, false for none. The caller still has to check
// that the entry belongs to the session now under the key.
func (ss *speakerStore) read(k labelKey) (speakerEntry, bool) {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	rec := ss.recs[k]
	if rec == nil {
		return speakerEntry{}, false
	}
	return rec.readLocked()
}

// rekey follows a session to a new id.
func (ss *speakerStore) rekey(runtime fleet.RuntimeId, from, to string) {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	rec := ss.recs[labelKey{runtime, from}]
	if rec == nil || from == to {
		return
	}
	delete(ss.recs, labelKey{runtime, from})
	ss.recs[labelKey{runtime, to}] = rec
	ss.saveLocked()
}

// end forgets what was written under the key up to at: the session that had it
// has ended. An entry newer than at belongs to a session that took the name.
func (ss *speakerStore) end(runtime fleet.RuntimeId, id string, at time.Time) {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	k := labelKey{runtime, id}
	rec := ss.recs[k]
	if rec == nil {
		return
	}
	ss.endLocked(k, rec, at)
	ss.saveLocked()
}

func (ss *speakerStore) endLocked(k labelKey, rec *speakerRecord, at time.Time) {
	if rec.cur != nil && !rec.cur.At.After(at) {
		rec.cur = nil
	}
	rec.inflight = slices.DeleteFunc(rec.inflight, func(t *speakerTicket) bool {
		if t.At.After(at) {
			return false
		}
		t.done, t.ended = true, true
		delete(ss.prompts, t.InputID)
		return true
	})
	if rec.cur == nil && len(rec.inflight) == 0 && !rec.settledAt.After(at) {
		delete(ss.recs, k)
	}
}

// retain drops what is kept for sessions a COMPLETE listing no longer holds.
// Its rule is the labels': unfiltered, answered in full, and not while the
// service is still reconciling.
func (ss *speakerStore) retain(runtime fleet.RuntimeId, live []fleet.Session, listedAt time.Time) {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	present := make(map[string]bool, len(live))
	for _, s := range live {
		present[s.ID] = true
	}
	for k, rec := range ss.recs {
		if k.runtime == runtime && !present[k.id] {
			ss.endLocked(k, rec, listedAt)
		}
	}
	ss.saveLocked()
}

// saveLocked writes the document when the set of names it should hold has
// changed: the keys whose last input names a person and whose read answers that
// same person. So a machine with no proofs never writes it, and a stop in the
// middle of a delivery leaves no name behind. A failed write is not fatal to the
// call that caused it; it is tried again with the next change or call (#776).
func (ss *speakerStore) saveLocked() {
	if ss.st == nil {
		return
	}
	next := map[labelKey]speakerEntry{}
	for k, rec := range ss.recs {
		if rec.cur == nil {
			continue
		}
		if e, ok := rec.readLocked(); ok && e.who() == rec.cur.who() {
			next[k] = *rec.cur
		}
	}
	if maps.Equal(next, ss.persisted) && ss.saved.since.Load() == nil {
		return
	}
	docs := make([]speakerDoc, 0, len(next))
	for k, e := range next {
		docs = append(docs, speakerDoc{Runtime: k.runtime, ID: k.id, Person: e.Person, Issuer: e.Issuer,
			InputID: e.InputID, At: e.At, Handle: e.Handle})
	}
	sort.Slice(docs, func(i, j int) bool {
		if docs[i].Runtime != docs[j].Runtime {
			return docs[i].Runtime < docs[j].Runtime
		}
		return docs[i].ID < docs[j].ID
	})
	err := ss.st.Save(speakerStateName, docs)
	ss.saved.note(speakerStateName, time.Now(), err)
	if err == nil {
		ss.persisted = next
	}
}

// ---------------------------------------------------------------------------
// The service's side
// ---------------------------------------------------------------------------

// speakerEntryFor is the entry of an input about to go to (runtime, id). person
// is the id a valid human proof established for it, "" for anything else.
func (s *Service) speakerEntryFor(runtime fleet.RuntimeId, id, inputID, person, issuer string) speakerEntry {
	e := speakerEntry{Person: person, Issuer: issuer, InputID: inputID, At: s.history.now()}
	// Only an entry that names somebody is compared with the credential at a
	// read. The lookup waits for the credential store, and a send sits between
	// its check of who it goes to and its write here: an unproven one, a held
	// reply above all, must not be delayed in that gap.
	if person != "" {
		e.Handle, _ = s.sessionCredentialStore().HandleOf(runtime, id)
	}
	return e
}

func (s *Service) beginSpeaker(runtime fleet.RuntimeId, id, inputID, person, issuer string) *speakerTicket {
	return s.speakers.begin(labelKey{runtime, id}, s.speakerEntryFor(runtime, id, inputID, person, issuer))
}

// onWrite is the callback a driver announces its write with.
func (s *Service) onWrite(t *speakerTicket) func() {
	if t == nil {
		return nil
	}
	return func() { s.speakers.announce(t, s.history.now()) }
}

func (s *Service) finishSpeaker(t *speakerTicket, receipt fleet.DeliveryReceipt, err error) {
	s.speakers.finish(t, speakerVerdictOf(receipt, err), s.history.now())
}

// speakCreatePrompt records the opening prompt of a session this machine just
// made, under the input-audit record of the create. since is the time read
// before the driver was asked.
//
// The entry is begun first and the record's outcome read after it: an outcome
// the driver reports before, between or after ends the entry once.
func (s *Service) speakCreatePrompt(runtime fleet.RuntimeId, session, inputID string, since time.Time) {
	rec, ok := s.inputAudit.record(inputID)
	if !ok {
		return
	}
	// At is when the entry begins, not the record's: that one was read before
	// the session started, and the read would take the session for a later one.
	s.speakers.beginPrompt(labelKey{runtime, session},
		s.speakerEntryFor(runtime, session, inputID, rec.provenPerson(), rec.Issuer), since)
	if rec, ok = s.inputAudit.record(inputID); ok && rec.Outcome != inputOutcomePending {
		s.speakers.settlePrompt(inputID, speakerVerdictOfOutcome(fleet.Outcome(rec.Outcome)), s.history.now())
	}
}

// promptOutcomes is what a driver is told a create's prompt outcome through:
// the input audit first, then the speaker store.
type promptOutcomes struct{ s *Service }

func (p promptOutcomes) PromptSettled(deliveryID string, outcome fleet.Outcome) {
	if deliveryID == "" || outcome == "" {
		return
	}
	p.s.inputAudit.PromptSettled(deliveryID, outcome)
	p.s.speakers.settlePrompt(deliveryID, speakerVerdictOfOutcome(outcome), p.s.history.now())
}

// ---------------------------------------------------------------------------
// The read
// ---------------------------------------------------------------------------

// speakerPattern is the route, named because sessionGate admits it for a
// session's own id only.
const speakerPattern = "GET /v1/machines/{machine}/sessions/{id}/speaker"

// ownSpeakerRequest reports whether a session credential may read the speaker
// this request names: its own session, on this machine, under its own runtime.
func (s *Service) ownSpeakerRequest(p Principal, r *http.Request) bool {
	if p.session == nil || fleet.MachineId(r.PathValue("machine")) != s.Self() || r.PathValue("id") != p.session.ID {
		return false
	}
	if q := r.URL.Query(); q.Has("runtime") && fleet.RuntimeId(q.Get("runtime")) != p.session.Runtime {
		return false
	}
	handle, ok := s.sessionCredentialStore().HandleOf(p.session.Runtime, p.session.ID)
	return ok && handle == p.session.Handle
}

func handleSpeaker(svc *Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		machine := fleet.MachineId(r.PathValue("machine"))
		if machine != svc.Self() {
			writeError(w, &fleet.Error{Kind: fleet.ErrorInvalid, Machine: machine,
				Message: "who typed a session's turn is machine-local: ask " + string(svc.Self()) +
					" for its own sessions, and the machine that owns a session for that one"})
			return
		}
		p := principalOrZero(r)
		if p.isSession() && !r.URL.Query().Has("runtime") {
			// The gate admitted the session's own id; resolve it in the
			// session's own runtime, so no other session's answer can be given.
			q := r.URL.Query()
			q.Set("runtime", string(p.session.Runtime))
			r.URL.RawQuery = q.Encode()
		}
		a, ok := svc.address(w, r, actsOnOldName)
		if !ok {
			return
		}
		defer a.Release()
		target := a.Target
		if p.isSession() && (target.Ref.ID != p.session.ID || target.Runtime != p.session.Runtime) {
			// The id names another session by now (a name it took).
			writeError(w, &fleet.Error{Kind: fleet.ErrorUnauthorized, Machine: machine, Reason: fleet.ReasonSessionCredential,
				Message: "a session credential reads who typed its own turn only, and this address is another session's"})
			return
		}

		d := target.Driver
		deadline := effectiveDeadline(d.Capabilities().DeadlineMs, parseDeadline(r))
		ctx, cancel := context.WithTimeout(a.Ctx, deadline)
		defer cancel()
		row, ferr := svc.speakerSession(ctx, r, target, machine)
		if ferr != nil {
			writeDriverError(w, machine, deadline, ferr)
			return
		}

		w.Header().Set("Cache-Control", "no-store")
		answer := fleet.Speaker{}
		if e, ok := svc.speakers.read(labelKey{target.Runtime, target.Ref.ID}); ok && svc.sameRunAs(e, target, row) {
			at := e.At
			answer = fleet.Speaker{Person: &e.Person, Issuer: e.Issuer, InputID: e.InputID, At: &at}
		}
		writeJSON(w, http.StatusOK, answer)
	}
}

// sameRunAs reports whether e was written to the session now under the key, not
// to an earlier one of the same name. row is nil when no read gave the
// session's own fields.
func (s *Service) sameRunAs(e speakerEntry, target sessionTarget, row *fleet.Session) bool {
	if row != nil && row.StartedAt != nil && row.StartedAt.After(e.At) {
		return false
	}
	if e.Handle != "" {
		if h, ok := s.sessionCredentialStore().HandleOf(target.Runtime, target.Ref.ID); !ok || h != e.Handle {
			return false
		}
	}
	return true
}

// speakerSession looks the addressed session up the way GET of one session does.
// No such session is not found, and a read that could not look is an error:
// neither is ever answered as "nobody". A nil row with a nil error is a session
// the driver knows and gave no fields for.
func (s *Service) speakerSession(ctx context.Context, r *http.Request, target sessionTarget, machine fleet.MachineId) (*fleet.Session, error) {
	d, req := target.Driver, requestFrom(r)
	ref := fleet.SessionRef{Machine: machine, ID: target.Ref.ID}
	gone := &fleet.Error{Kind: fleet.ErrorNotFound, Machine: machine, Session: &ref, Message: "no such session"}
	answer := func(read driver.SessionRead) (*fleet.Session, error) {
		if read.Session != nil {
			return read.Session, nil
		}
		if read.State.Status == fleet.StatusDead {
			return nil, gone
		}
		return nil, nil
	}
	if target.read != nil {
		if target.read.Err != nil {
			return nil, target.read.Err
		}
		if target.read.Read.Session != nil || deadAnswer(*target.read) {
			return answer(target.read.Read)
		}
	}
	if rd, ok := d.(driver.SessionReader); ok {
		read, err := rd.ReadSession(ctx, req, ref, nil)
		if err != nil {
			return nil, err
		}
		return answer(read)
	}
	col, err := d.List(ctx, req, driver.ListFilter{ID: ref.ID})
	if err != nil {
		return nil, err
	}
	if row, ok := listedSession(col.Items(), ref.ID, ""); ok {
		return &row, nil
	}
	if !allSourcesOK(col.Sources()) {
		return nil, &fleet.Error{Kind: fleet.ErrorUnreachable, Machine: machine, Session: &ref, Retryable: true,
			Message: "the session could not be read: its listing was not answered in full"}
	}
	state, err := d.State(ctx, req, ref)
	if err != nil {
		return nil, err
	}
	return answer(driver.SessionRead{State: state})
}
