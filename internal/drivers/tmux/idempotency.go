package tmux

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/state"
)

// Durable idempotency (§10, defect D5).
//
// # Why in-memory was not merely incomplete
//
// §10 requires retention to "outlive the caller's retry window", and a service
// restart falls inside that window — it is one very good reason a reply went
// missing in the first place. So keys held only in memory failed exactly when
// the mechanism was needed, on a driver that correctly declares
// supportsResume: sessions survived the restart and the record of why they
// were created did not.
//
// # Intent is written before the side effect
//
// Persisting a key AFTER creating the session closes the restart window and
// leaves a smaller one: crash between the session starting and the key being
// recorded, and a retry creates a second agent in the same working directory.
// That is the same disaster, through a narrower door.
//
// So a key is recorded as PENDING before anything is started, and completed
// with the resulting reference afterwards. A pending record found at startup
// means exactly one thing — this driver was interrupted mid-create — and the
// honest response is to look for what it may have started rather than assume
// either way:
//
//   - the session this create started exists: adopt it and complete the
//     record. The caller retrying gets the session it already has.
//   - a successful look does not find it: after a quiet period, the create is
//     asked again under the recorded name (createadopt.go).
//
// A look that failed is neither: the record stays and the caller is told to
// retry (muster #757).
//
// The same record is what an outcome that was never learned leaves behind while
// the service keeps running: a start call whose answer was lost keeps its key.
//
// # What is deliberately not solved
//
// Two processes writing the same state directory would race, and nothing here
// prevents it. One service instance per machine is the design (§13: "a
// machine-local service"), and a second one would already be fighting over
// ports and control clients. A lock file would give the illusion of addressing
// a problem this shape does not have.

const idemFileName = "idempotency"

// idemPhase distinguishes a key that reserved a create from one that completed.
type idemPhase string

const (
	idemPending  idemPhase = "pending"
	idemComplete idemPhase = "complete"
)

type idemRecord struct {
	Phase   idemPhase `json:"phase"`
	Machine string    `json:"machine,omitempty"`
	ID      string    `json:"id,omitempty"`
	Name    string    `json:"name,omitempty"`
	// Cwd is kept for a pending record so an interrupted create can be
	// recognised by more than its name (§5.4's lesson: a name is not an
	// identity), and on a completed one so a repeat reads the create record the
	// first create wrote.
	Cwd string    `json:"cwd,omitempty"`
	At  time.Time `json:"at"`
	// BodyDigest is the FIRST create's Request.BodyDigest (muster #758). A
	// repeat carrying another one is refused. Empty on a record an older build
	// wrote, which is answered as before.
	BodyDigest string `json:"bodyDigest,omitempty"`

	// Version marks a record written by a build that stores the facts below.
	// A record without it comes from an older build, which did not say whether
	// its create carried a prompt.
	Version int `json:"v,omitempty"`
	// PromptCarried is whether any attempt under this key carried a prompt. It
	// outlives the attempts, so a repeat never reads a carried prompt as absent.
	PromptCarried bool `json:"promptCarried,omitempty"`
	// FirstAt and Labels are the FIRST create's, never a later attempt's or a
	// repeat's: they are what an adopted session is answered with, and FirstAt
	// is what tells its records from an earlier session's under the same name.
	FirstAt time.Time         `json:"firstAt,omitempty"`
	Labels  map[string]string `json:"labels,omitempty"`
	// Attempts are the start calls a pending key has made, oldest first.
	Attempts []idemAttempt `json:"attempts,omitempty"`
	// DeliveredBy is, on a completed record, the Request.DeliveryID of the call
	// whose prompt the session was handed (muster #751). Empty when no call's
	// was: none carried one, or the session was adopted, which types none.
	DeliveredBy string `json:"deliveredBy,omitempty"`
	// Account and AccountDigest are, on a completed record, the account the
	// session was started on (muster #795), so a repeat says the same one.
	Account       string `json:"account,omitempty"`
	AccountDigest string `json:"accountDigest,omitempty"`
}

// idemRecordVersion is the Version this build writes.
const idemRecordVersion = 1

// idemAttempt is one start call: what proves a session is its own, and what
// adopting that session needs. Nothing here holds a prompt or a variable's
// value.
type idemAttempt struct {
	// Delivery is this call's Request.DeliveryID, so that an adoption can say
	// that its prompt will never be typed (muster #751).
	Delivery string `json:"delivery,omitempty"`
	// Mark is a string only this attempt's start command holds. Empty for an
	// attempt recorded by an older build, which is matched by name and
	// directory instead.
	Mark string `json:"mark,omitempty"`
	Name string `json:"name"`
	// SessionID is the fixed id this attempt's session is to have (muster
	// #873), and empty when its id is its name.
	SessionID string    `json:"sessionId,omitempty"`
	At        time.Time `json:"at"`
	// UnknownAt is when the outcome became unknown. Zero while the start call
	// runs.
	UnknownAt time.Time `json:"unknownAt,omitempty"`
	// EnvPath is the staged environment file, and RecordPath the file the
	// session writes its environment's names to.
	EnvPath    string `json:"envPath,omitempty"`
	RecordPath string `json:"recordPath,omitempty"`

	Agent            string             `json:"agent,omitempty"`
	Model            string             `json:"model,omitempty"`
	Effort           string             `json:"effort,omitempty"`
	SurfaceRequested bool               `json:"surfaceRequested,omitempty"`
	PromptCarried    bool               `json:"promptCarried,omitempty"`
	Resume           string             `json:"resume,omitempty"`
	ConversationId   string             `json:"conversationId,omitempty"`
	Marker           string             `json:"marker,omitempty"`
	MarkerApplied    bool               `json:"markerApplied,omitempty"`
	PermissionMode   string             `json:"permissionMode,omitempty"`
	TrustCwd         bool               `json:"trustCwd,omitempty"`
	Consents         []fleet.PromptKind `json:"consents,omitempty"`
	// LaunchRemoteControl, Credential and Account are the values of the
	// session options a start records (launchRemoteControlOption,
	// credentialOption, accountOption).
	LaunchRemoteControl string `json:"launchRemoteControl,omitempty"`
	Credential          string `json:"credential,omitempty"`
	Account             string `json:"account,omitempty"`
	// Confined is whether this attempt asked for a sandbox. Nothing here reads
	// it since muster #755; it stays written because an older build, run again
	// over this record, takes a false one as "this session has no sandbox" and
	// removes what is kept under its name.
	Confined bool `json:"confined,omitempty"`
	// NextTurnDir is the id of the folder this attempt's hooks write to (muster
	// #749), empty when it has none. While the key is pending and no hook has
	// run there, the sweep leaves that id: the start may still arrive.
	NextTurnDir string `json:"nextTurnDir,omitempty"`
}

// unknownSince is when the last outcome of a pending record became unknown.
func (r idemRecord) unknownSince() time.Time {
	var last time.Time
	for _, a := range r.Attempts {
		t := a.UnknownAt
		if t.IsZero() {
			t = a.At
		}
		if t.After(last) {
			last = t
		}
	}
	return last
}

type idemFile struct {
	Keys map[string]idemRecord `json:"keys"`
}

// idemStore is the driver's key table, backed by a file when one is configured.
type idemStore struct {
	mu        sync.Mutex
	store     *state.Store
	retention time.Duration
	now       func() time.Time
	keys      map[string]idemRecord
	// forget, when set, is given the staged environment file of an attempt whose
	// key was freed or expired.
	forget func(envPath string)
}

func newIdemStore(st *state.Store, retention time.Duration, now func() time.Time) (*idemStore, error) {
	s := &idemStore{store: st, retention: retention, now: now, keys: map[string]idemRecord{}}
	if st == nil {
		return s, nil
	}
	var f idemFile
	if _, err := st.Load(idemFileName, &f); err != nil {
		return nil, err
	}
	if f.Keys != nil {
		s.keys = f.Keys
	}
	s.settleAtStartLocked(now())
	s.sweepLocked(now())
	return s, s.saveLocked()
}

// settleAtStartLocked gives every pending record found at start-up an outcome
// that became unknown NOW: the multiplexer may have been stalled for as long as
// the service was down, so the quiet period, and the record's retention, count
// from start-up and not from the record's own time. A record an older build
// wrote gets the one attempt it stands for, with no mark.
func (s *idemStore) settleAtStartLocked(now time.Time) {
	for k, r := range s.keys {
		if r.Phase != idemPending {
			continue
		}
		if len(r.Attempts) == 0 {
			r.FirstAt = r.At
			r.Attempts = []idemAttempt{{Name: r.Name, At: r.At}}
		}
		for i := range r.Attempts {
			// A time later than now was written before the clock was set back.
			// Kept, it would hold the key for the size of that step.
			if t := r.Attempts[i].UnknownAt; t.IsZero() || t.After(now) {
				r.Attempts[i].UnknownAt = now
			}
		}
		s.keys[k] = r
	}
}

// lookup returns a completed reference for a key, or a pending record that a
// caller must resolve first.
func (s *idemStore) lookup(key string) (fleet.SessionRef, idemRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweepLocked(s.now())
	rec, ok := s.keys[key]
	if !ok {
		return fleet.SessionRef{}, idemRecord{}, false
	}
	rec.Attempts = append([]idemAttempt(nil), rec.Attempts...)
	if rec.Phase == idemComplete {
		return fleet.SessionRef{Machine: fleet.MachineId(rec.Machine), ID: rec.ID, Name: rec.Name}, rec, true
	}
	return fleet.SessionRef{}, rec, true
}

// attempt records the intent to make one start call, immediately before it is
// made. A write that fails leaves the table as it was, and the call must then
// not be made.
func (s *idemStore) attempt(key, cwd, bodyDigest string, labels map[string]string, a idemAttempt) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	prev, had := s.keys[key]
	rec := prev
	if !had || rec.Phase != idemPending {
		rec = idemRecord{
			Phase: idemPending, Name: a.Name, Cwd: cwd, Version: idemRecordVersion,
			FirstAt: a.At, Labels: fleet.CopyLabels(labels), BodyDigest: bodyDigest,
		}
	}
	rec.At = a.At
	rec.PromptCarried = rec.PromptCarried || a.PromptCarried
	rec.Attempts = append(append([]idemAttempt(nil), rec.Attempts...), a)
	s.keys[key] = rec
	if err := s.saveLocked(); err != nil {
		if had {
			s.keys[key] = prev
		} else {
			delete(s.keys, key)
		}
		return err
	}
	return nil
}

// drop removes one attempt that demonstrably started nothing, and frees the key
// when no other attempt is recorded under it. It reports how many are left.
func (s *idemStore) drop(key, mark string) (left int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.keys[key]
	if !ok || rec.Phase != idemPending {
		return 0
	}
	kept := make([]idemAttempt, 0, len(rec.Attempts))
	for _, a := range rec.Attempts {
		if a.Mark != mark {
			kept = append(kept, a)
		}
	}
	rec.Attempts = kept
	if len(kept) == 0 {
		delete(s.keys, key)
	} else {
		s.keys[key] = rec
	}
	_ = s.saveLocked()
	return len(kept)
}

// unknown records that the answer of one attempt's start call never arrived.
func (s *idemStore) unknown(key, mark string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.keys[key]
	if !ok || rec.Phase != idemPending {
		return
	}
	attempts := append([]idemAttempt(nil), rec.Attempts...)
	for i := range attempts {
		if attempts[i].Mark == mark {
			attempts[i].UnknownAt = s.now()
		}
	}
	rec.Attempts = attempts
	s.keys[key] = rec
	_ = s.saveLocked()
}

// complete records what the create produced.
func (s *idemStore) complete(key string, ref fleet.SessionRef, deliveredBy, account, accountDigest string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec := s.keys[key]
	s.keys[key] = idemRecord{
		Phase: idemComplete, Machine: string(ref.Machine), ID: ref.ID,
		Name: ref.Name, At: s.now(),
		Cwd: rec.Cwd, Version: rec.Version, PromptCarried: rec.PromptCarried,
		FirstAt: rec.FirstAt, Labels: rec.Labels, BodyDigest: rec.BodyDigest,
		DeliveredBy: deliveredBy, Account: account, AccountDigest: accountDigest,
	}
	return s.saveLocked()
}

// release drops a reservation whose create demonstrably failed, so a caller
// retrying is not blocked by a record of something that never happened.
func (s *idemStore) release(key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.forgetLocked(s.keys[key])
	delete(s.keys, key)
	return s.saveLocked()
}

// pendingOn are the start calls on account id that no answer has settled: each
// may have started a session (muster #796).
func (s *idemStore) pendingOn(id string) []idemAttempt {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweepLocked(s.now())
	var out []idemAttempt
	for _, r := range s.keys {
		if r.Phase != idemPending {
			continue
		}
		for _, a := range r.Attempts {
			if a.Account == id {
				out = append(out, a)
			}
		}
	}
	return out
}

// pendingEnvPaths are the staged environment files a pending key still names.
func (s *idemStore) pendingEnvPaths() map[string]bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	named := map[string]bool{}
	for _, r := range s.keys {
		for _, a := range r.Attempts {
			if a.EnvPath != "" {
				named[a.EnvPath] = true
			}
		}
	}
	return named
}

// openNextTurnDirs are the hook folders of the starts no answer has come for.
func (s *idemStore) openNextTurnDirs() map[string]bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	named := map[string]bool{}
	for _, r := range s.keys {
		if r.Phase != idemPending {
			continue
		}
		for _, a := range r.Attempts {
			if a.NextTurnDir != "" {
				named[a.NextTurnDir] = true
			}
		}
	}
	return named
}

// sweep removes expired keys.
func (s *idemStore) sweep() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sweepLocked(s.now()) {
		_ = s.saveLocked()
	}
}

// sweepLocked drops keys past their retention, and reports whether it dropped
// any. A pending key is kept from the last moment an outcome became unknown; a
// failed look does not extend it.
func (s *idemStore) sweepLocked(now time.Time) (dropped bool) {
	for k, r := range s.keys {
		since := r.At
		if r.Phase == idemPending && len(r.Attempts) > 0 {
			since = r.unknownSince()
		}
		if now.Sub(since) > s.retention {
			s.forgetLocked(r)
			delete(s.keys, k)
			dropped = true
		}
	}
	return dropped
}

func (s *idemStore) forgetLocked(r idemRecord) {
	if s.forget == nil {
		return
	}
	for _, a := range r.Attempts {
		if a.EnvPath != "" {
			s.forget(a.EnvPath)
		}
	}
}

func (s *idemStore) saveLocked() error {
	if s.store == nil {
		return nil
	}
	return s.store.Save(idemFileName, idemFile{Keys: s.keys})
}

// sessionLive reports whether id currently names a live session on this
// machine — muster #234's mirror of the question lookForStarted asks for
// a PENDING record: did a COMPLETED create's session survive to be replayed
// against? A non-nil error means the listing itself failed, not that the
// session is absent (§5.7) — the caller must not treat the two alike.
func (d *Driver) sessionLive(ctx context.Context, id string) (bool, error) {
	rows, err := d.enumerateRowsOf(ctx, driver.PassCreate, id)
	if err != nil {
		return false, err
	}
	for _, r := range rows {
		if r.session == id {
			return true, nil
		}
	}
	return false, nil
}

// nameLive is sessionLive for a multiplexer name rather than an id: the two
// differ for a session with a fixed id (muster #873).
func (d *Driver) nameLive(ctx context.Context, name string) (bool, error) {
	rows, err := d.enumerateRows(ctx, driver.PassCreate)
	// Found is an answer even when the default server was not read (#857).
	if slices.ContainsFunc(rows, func(r paneRow) bool { return r.muxName() == name }) {
		return true, nil
	}
	return false, err
}

// keyHold is one idempotency key a running create has claimed (muster #717).
type keyHold struct {
	done    chan struct{} // closed when the create returns
	waiting int           // calls waiting for it, under keyMu
}

// holdKey claims key for one create, waiting while another holds it, for as long
// as ctx lasts. The record alone does not serialise them: it says "pending" both
// for a create that was interrupted and for one that is still running, and only
// the first is safe to resolve by looking.
func (d *Driver) holdKey(ctx context.Context, key string) (release func(), err error) {
	for {
		d.keyMu.Lock()
		other := d.heldKeys[key]
		if other == nil {
			mine := &keyHold{done: make(chan struct{})}
			if d.heldKeys == nil {
				d.heldKeys = map[string]*keyHold{}
			}
			d.heldKeys[key] = mine
			d.keyMu.Unlock()
			return func() {
				d.keyMu.Lock()
				defer d.keyMu.Unlock()
				delete(d.heldKeys, key)
				close(mine.done)
			}, nil
		}
		other.waiting++
		d.keyMu.Unlock()

		select {
		case <-other.done:
		case <-ctx.Done():
		}

		d.keyMu.Lock()
		other.waiting--
		d.keyMu.Unlock()
		if ctx.Err() != nil {
			return nil, &fleet.Error{
				Kind: fleet.ErrorUnreachable,
				Message: fmt.Sprintf("create: another create with idempotency key %q is still running, "+
					"and this call ran out of time waiting for it: %v", key, ctx.Err()),
				Machine:   d.machine,
				Retryable: true,
				// muster #757: a call that only waited asked for nothing.
				AskedNothing: true,
			}
		}
	}
}
