package service

import (
	"log"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/logtext"
	"github.com/futurelastic/muster/internal/state"
)

// Session labels are stored here, by the service — muster #153.
//
// # Why the service and not each driver
//
// A label is caller data the service keeps, like the event cursor: no driver
// observes it and no substrate has anywhere to put it. Storing it per driver
// would mean writing it once per runtime and growing the Driver interface for
// a fact every driver would handle identically.
//
// # How a record finds its session again
//
// A record is keyed by (runtime, id) and carries the session's startedAt when
// it was known. An id alone is not enough, for §5.4's reason: ids are
// recyclable, and a new session under an old id must not inherit somebody
// else's labels. So a record whose startedAt disagrees with the live session's
// is not attached. A rename moves the record to the new id when it is accepted;
// a rename that later reverts is caught by retain, which re-attaches an
// orphaned record to the live session with the same startedAt.
//
// # When records go away
//
// A record belongs to one run (muster #611): a close removes only a record that
// was there before it, and a create drops one written before it began, so a new
// session under an old id inherits nothing.
//
// On a successful close through this service, and on retain — which runs only
// after an UNFILTERED listing a driver answered completely, and never while the
// service is still reconciling at startup (muster #547: a listing taken in that
// window is not proof of absence). A filtered or failed listing proves nothing
// about what is absent (§5.7), so it never deletes anything. Reads never delete:
// only retain and an explicit close/overwrite do.

// labelStateName is this store's document in the state directory.
const labelStateName = "labels"

type labelRecord struct {
	Runtime   fleet.RuntimeId   `json:"runtime,omitempty"`
	ID        string            `json:"id"`
	StartedAt *fleet.Timestamp  `json:"startedAt,omitempty"`
	Labels    map[string]string `json:"labels"`
	// UpdatedAt is when this record last changed on this machine's clock.
	// retain never drops a record newer than the listing it reconciles
	// against: a create that finished while that listing ran is not missing,
	// it is merely later than the snapshot.
	UpdatedAt time.Time `json:"updatedAt"`
	// CreatedAt is the time read before the create that wrote this record
	// (muster #611). Zero for a record a later write made.
	CreatedAt time.Time `json:"createdAt,omitzero"`
}

type labelKey struct {
	runtime fleet.RuntimeId
	id      string
}

type labelStore struct {
	mu    sync.Mutex
	recs  map[labelKey]*labelRecord
	st    *state.Store
	saved saveStanding
}

// saveStanding is whether one store's document is behind what the service holds
// (muster #776): what a save could not write is in force for this process and
// gone at the next start. The labels and the session history each have one.
//
// The store's mutex orders the writes. A reader takes only the atomic, so
// GET /v1/health never waits behind a write that hangs.
type saveStanding struct {
	// since is when the current run of failed saves began; nil while the last
	// save succeeded.
	since atomic.Pointer[time.Time]
}

// note records how one save of doc ended. It logs only when the outcome changes,
// so a disk that stays full says so once and not on every save.
func (s *saveStanding) note(doc string, at time.Time, err error) {
	since := s.since.Load()
	switch {
	case err != nil && since == nil:
		s.since.Store(&at)
		log.Printf("state: saving the %s document failed, so a restart now would lose what it lacks; GET /v1/health reports it until a save succeeds: %s (#776)",
			doc, logtext.Text(err.Error(), auditErrorMax))
	case err == nil && since != nil:
		s.since.Store(nil)
		log.Printf("state: the %s document is saved again; it had been behind since %s (#776)",
			doc, since.Format(time.RFC3339))
	}
}

// behindHealth is one document's entry under `stateBehind` on GET /v1/health.
type behindHealth struct {
	Since string `json:"since"`
}

// stateBehind names the state documents whose last save failed, and since when
// (muster #776). Nil when none is behind, so health omits the key.
func (s *Service) stateBehind() map[string]behindHealth {
	var out map[string]behindHealth
	for doc, saved := range map[string]*saveStanding{
		historyStateName: &s.history.saved,
		labelStateName:   &s.labels.saved,
		speakerStateName: &s.speakers.saved,
		stateDocName:     &s.history.statesSaved,
	} {
		since := saved.since.Load()
		if since == nil {
			continue
		}
		if out == nil {
			out = map[string]behindHealth{}
		}
		out[doc] = behindHealth{Since: since.Format(time.RFC3339Nano)}
	}
	return out
}

func newLabelStore() *labelStore {
	return &labelStore{recs: map[labelKey]*labelRecord{}}
}

// load adopts a persisted document. A store that will not parse is an error
// the operator sees — state.Store's own rule, not recovered from here.
func (ls *labelStore) load(st *state.Store) error {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	ls.st = st
	var recs []labelRecord
	found, err := st.Load(labelStateName, &recs)
	if err != nil || !found {
		return err
	}
	for i := range recs {
		r := recs[i]
		if r.ID == "" || len(r.Labels) == 0 {
			continue
		}
		ls.recs[labelKey{r.Runtime, r.ID}] = &r
	}
	return nil
}

// saveLocked writes the whole document. Callers hold ls.mu. A failed write is
// deliberately not fatal to the request that caused it: the labels are in
// force for this process either way, and the next successful write carries
// them. Until then saved says the document is behind (#776).
func (ls *labelStore) saveLocked() {
	if ls.st == nil {
		return
	}
	recs := make([]labelRecord, 0, len(ls.recs))
	for _, r := range ls.recs {
		recs = append(recs, *r)
	}
	sort.Slice(recs, func(i, j int) bool {
		if recs[i].Runtime != recs[j].Runtime {
			return recs[i].Runtime < recs[j].Runtime
		}
		return recs[i].ID < recs[j].ID
	})
	ls.saved.note(labelStateName, time.Now(), ls.st.Save(labelStateName, recs))
}

// findLocked returns the record for a live session, or nil. An empty runtime
// matches a record of any runtime carrying this id — the event plane knows a
// session's id but not always which local driver produced it. A record whose
// startedAt contradicts the live session's is a recycled id: it is not this
// session's record, so nothing is returned.
//
// It deliberately does NOT delete on that mismatch (muster #547). A read has no
// business forgetting durable state: one wrong or transient startedAt on a
// listing, a single-session GET, an event or a replay used to erase the record
// permanently, which is how a restart that re-observed a session could lose
// labels for a session that never changed. retain is the only place that drops
// a record, and only from a complete listing that positively shows the run is
// gone or the id now holds a different one.
func (ls *labelStore) findLocked(runtime fleet.RuntimeId, id string, startedAt *fleet.Timestamp) (labelKey, *labelRecord) {
	k := labelKey{runtime, id}
	r, ok := ls.recs[k]
	if !ok && runtime == "" {
		for rk, rr := range ls.recs {
			if rk.id == id {
				k, r, ok = rk, rr, true
				break
			}
		}
	}
	if !ok {
		return k, nil
	}
	if r.StartedAt != nil && startedAt != nil && !r.StartedAt.Equal(*startedAt) {
		return k, nil
	}
	if r.startedAfterWrite(startedAt) {
		return k, nil
	}
	return k, r
}

// startedAfterWrite reports that start is of a later session than the one a
// create wrote this record for, while the record knows no start time of its own.
// The record was written once that session existed (muster #611).
func (r *labelRecord) startedAfterWrite(start *fleet.Timestamp) bool {
	return r.StartedAt == nil && !r.CreatedAt.IsZero() && start != nil && start.After(r.UpdatedAt)
}

// get returns a copy of a session's labels, never nil.
func (ls *labelStore) get(runtime fleet.RuntimeId, id string, startedAt *fleet.Timestamp) map[string]string {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	_, r := ls.findLocked(runtime, id, startedAt)
	if r == nil {
		return map[string]string{}
	}
	return fleet.CopyLabels(r.Labels)
}

// setIfAbsent stores a create's labels. "If absent" because a create retried
// under the same idempotency key answers with the SAME session, and must not
// overwrite labels written to it since.
//
// createdAt is the time read before the driver was asked, zero for a repeat or a
// caller that restores labels. A record under this id last written before then
// is an earlier session's: it is dropped, whether or not this one has labels
// (muster #611). The closed record of that session has its own copy.
func (ls *labelStore) setIfAbsent(runtime fleet.RuntimeId, id string, startedAt *fleet.Timestamp, labels map[string]string, createdAt time.Time) (map[string]string, bool) {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	k := labelKey{runtime, id}
	if r, ok := ls.recs[k]; ok && !createdAt.IsZero() && r.UpdatedAt.Before(createdAt) {
		delete(ls.recs, k)
		ls.saveLocked()
	}
	if _, r := ls.findLocked(runtime, id, startedAt); r != nil {
		return fleet.CopyLabels(r.Labels), false
	}
	if len(labels) == 0 {
		return map[string]string{}, false
	}
	ls.recs[labelKey{runtime, id}] = &labelRecord{
		Runtime: runtime, ID: id, StartedAt: startedAt, Labels: fleet.CopyLabels(labels),
		UpdatedAt: time.Now(), CreatedAt: createdAt,
	}
	ls.saveLocked()
	return fleet.CopyLabels(labels), true
}

// merge applies a patch — a nil value deletes its key — and validates the
// RESULT, so a patch that removes keys can bring an over-full map back under
// the limit. On a validation failure nothing is changed.
func (ls *labelStore) merge(runtime fleet.RuntimeId, id string, startedAt *fleet.Timestamp, patch map[string]*string) (map[string]string, error) {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	k, r := ls.findLocked(runtime, id, startedAt)
	next := map[string]string{}
	if r != nil {
		next = fleet.CopyLabels(r.Labels)
	}
	for key, v := range patch {
		if v == nil {
			delete(next, key)
			continue
		}
		next[key] = *v
	}
	if err := fleet.ValidateLabels(next); err != nil {
		return nil, err
	}
	switch {
	case len(next) == 0:
		delete(ls.recs, k)
	case r != nil:
		r.Labels = next
		r.UpdatedAt = time.Now()
		if r.StartedAt == nil {
			r.StartedAt = startedAt
		}
	default:
		ls.recs[labelKey{runtime, id}] = &labelRecord{Runtime: runtime, ID: id, StartedAt: startedAt, Labels: next, UpdatedAt: time.Now()}
	}
	ls.saveLocked()
	return fleet.CopyLabels(next), nil
}

// clear deletes one key from a session's record, returning the resulting map,
// the record's own start time and whether anything changed. It is the one-lock
// form of a merge with a nil value, for the service's own clear-on-input
// (muster #609): a key the record does not carry is left alone, and nothing is
// written or announced. A record that is not found changes nothing either —
// there is no label to clear.
//
// The start time comes back from here (muster #683) because a record whose only
// label was the one cleared is DELETED: after that there is no record to read
// the start time from, and the clear event has to carry it so a subscriber can
// still tell a recycled id apart. It is nil when the record never knew one.
func (ls *labelStore) clear(runtime fleet.RuntimeId, id string, startedAt *fleet.Timestamp, key string) (map[string]string, *fleet.Timestamp, bool) {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	k, r := ls.findLocked(runtime, id, startedAt)
	if r == nil {
		return map[string]string{}, nil, false
	}
	if _, ok := r.Labels[key]; !ok {
		return fleet.CopyLabels(r.Labels), r.StartedAt, false
	}
	recordedAt := r.StartedAt
	next := fleet.CopyLabels(r.Labels)
	delete(next, key)
	switch {
	case len(next) == 0:
		delete(ls.recs, k)
	default:
		r.Labels = next
		r.UpdatedAt = time.Now()
	}
	ls.saveLocked()
	return next, recordedAt, true
}

// labelled is one stored record, copied out for a caller that must not hold
// the store's lock while it works.
type labelled struct {
	runtime   fleet.RuntimeId
	id        string
	startedAt *fleet.Timestamp
	labels    map[string]string
	updatedAt time.Time
}

// carrying returns a copy of every record that carries at least one of keys.
// It reads the store only: no driver is asked anything (muster #694).
func (ls *labelStore) carrying(keys ...string) []labelled {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	var out []labelled
	for _, r := range ls.recs {
		for _, k := range keys {
			if _, ok := r.Labels[k]; ok {
				out = append(out, labelled{
					runtime: r.Runtime, id: r.ID, startedAt: r.StartedAt,
					labels: fleet.CopyLabels(r.Labels), updatedAt: r.UpdatedAt,
				})
				break
			}
		}
	}
	return out
}

// rekey follows an accepted rename.
func (ls *labelStore) rekey(runtime fleet.RuntimeId, from, to string) {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	k, r := ls.findLocked(runtime, from, nil)
	if r == nil || from == to {
		return
	}
	delete(ls.recs, k)
	r.ID = to
	r.UpdatedAt = time.Now()
	ls.recs[labelKey{k.runtime, to}] = r
	ls.saveLocked()
}

// remove forgets a session closed through this service. at is the time read
// before the driver's close: a record of a session created or started after it
// belongs to one that took the name, and is left (muster #611).
func (ls *labelStore) remove(runtime fleet.RuntimeId, id string, at time.Time) {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	k, r := ls.findLocked(runtime, id, nil)
	if r == nil || r.CreatedAt.After(at) || (r.StartedAt != nil && r.StartedAt.After(at)) {
		return
	}
	delete(ls.recs, k)
	ls.saveLocked()
}

// restore puts a revived run's labels back (history.go), unless something has
// been written for it since, and returns what the session now carries.
func (ls *labelStore) restore(runtime fleet.RuntimeId, id string, startedAt *fleet.Timestamp, labels map[string]string) map[string]string {
	stored, _ := ls.setIfAbsent(runtime, id, startedAt, labels, time.Time{})
	return stored
}

// retain reconciles one runtime's records against a COMPLETE listing of its
// live sessions. Callers must only pass an unfiltered listing the driver
// answered with an ok source — see the type's doc comment — and must not call
// it while the service is still reconciling (muster #547; service.go supplies
// that gate).
//
// A record is dropped only on positive evidence:
//
//   - its id is live under a session that started at a different time — §5.4's
//     recycled id, which must not inherit the old run's labels; or
//   - its id is gone AND no live session carries its startedAt, so the run it
//     describes is not on this runtime any more.
//
// An orphan (an id that is gone) whose startedAt equals exactly one live,
// unlabelled session's is re-attached to it rather than dropped: that is a
// rename this service did not see through to its final id (a revert, or a name
// the driver adjusted). A match that is ambiguous — several live sessions share
// the start time, which tmux's second resolution makes ordinary — is kept where
// it is for a later listing, never guessed at: attaching it to the wrong
// session and dropping it are both worse than leaving it dormant.
//
// A record whose StartedAt is nil is backfilled when its id is live, so a later
// rename can carry it instead of losing it.
//
// Every drop is counted and logged (muster #547 asked for the line) so a loss
// shows up in the log next time instead of only in a lowered record count.
func (ls *labelStore) retain(runtime fleet.RuntimeId, live []fleet.Session, listedAt time.Time) {
	ls.mu.Lock()
	defer ls.mu.Unlock()

	byID := make(map[string]fleet.Session, len(live))
	for _, s := range live {
		byID[s.ID] = s
	}

	total := 0
	for k := range ls.recs {
		if k.runtime == runtime {
			total++
		}
	}
	dropped := 0
	changed := false
	var orphans []*labelRecord

	for k, r := range ls.recs {
		if k.runtime != runtime {
			continue
		}
		// A record written while this listing ran is not missing; it is
		// newer than the snapshot.
		if r.UpdatedAt.After(listedAt) {
			continue
		}
		if s, ok := byID[k.id]; ok {
			// The id is live. A different start time means the name now
			// holds a different run (§5.4): nothing about the old run —
			// including its labels — describes this one.
			if r.StartedAt != nil && s.StartedAt != nil && !r.StartedAt.Equal(*s.StartedAt) ||
				r.startedAfterWrite(s.StartedAt) {
				delete(ls.recs, k)
				dropped++
				changed = true
				continue
			}
			// A live read is the only source of a start time this record
			// was missing. Remember it, so a rename can carry the record.
			if r.StartedAt == nil && s.StartedAt != nil {
				r.StartedAt = s.StartedAt
				changed = true
			}
			continue
		}
		orphans = append(orphans, r)
	}

	for _, r := range orphans {
		if r.StartedAt == nil {
			// Nothing live can corroborate the run this record describes.
			delete(ls.recs, labelKey{runtime, r.ID})
			dropped++
			changed = true
			continue
		}
		var matches []fleet.Session
		for _, s := range live {
			if s.StartedAt != nil && s.StartedAt.Equal(*r.StartedAt) {
				matches = append(matches, s)
			}
		}
		if len(matches) == 0 {
			delete(ls.recs, labelKey{runtime, r.ID})
			dropped++
			changed = true
			continue
		}
		if len(matches) > 1 {
			// Several runs share this start time; which one the record
			// belongs to is not knowable from this listing.
			continue
		}
		dest := matches[0]
		destKey := labelKey{runtime, dest.ID}
		if existing, taken := ls.recs[destKey]; taken {
			// The live session already has a record. If it describes the
			// SAME run, this orphan is a duplicate and can go; otherwise
			// keep it — the destination's record belongs to a different
			// run (a recycled id retain will drop on a later listing) and
			// must not be overwritten with this one's labels.
			if existing.StartedAt != nil && existing.StartedAt.Equal(*r.StartedAt) {
				delete(ls.recs, labelKey{runtime, r.ID})
				dropped++
				changed = true
			}
			continue
		}
		delete(ls.recs, labelKey{runtime, r.ID})
		r.ID = dest.ID
		ls.recs[destKey] = r
		changed = true
	}

	if dropped > 0 {
		log.Printf("labels: retain dropped %d of %d record(s) for runtime %q", dropped, total, runtime)
	}
	if changed {
		ls.saveLocked()
	}
}
