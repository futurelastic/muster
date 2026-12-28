package tmux

import (
	"context"
	"fmt"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// §12's reconciliation, made capable of its own job.
//
// # What was wrong with the previous implementation
//
// §12 says startup is reconciliation rather than initialisation, and requires
// every session found to be classified as **adopted** (matched with
// confidence), **orphaned** (exists, no record) or **vanished** (record
// exists, nothing found).
//
// The previous implementation enumerated faithfully and reported honestly —
// and could not produce two of those three answers. With no persisted records,
// everything found is orphaned by definition and nothing can ever be vanished.
// It looked implemented. It was structurally incapable of the distinction it
// exists to make, which is a worse failure than being absent, because absence
// is visible.
//
// # Records are written when the set changes, not on every read
//
// A read happens on every event trigger, many times a minute on a busy
// machine. Persisting each one would turn a cheap enumeration into a write
// amplifier for no benefit: what reconciliation needs is which sessions exist
// and when they were first seen, and that only changes when a session appears
// or disappears.
//
// # Rule 4 is absolute and is enforced by having no mechanism
//
// "Never destroy anything during reconciliation." This file contains no path
// that can destroy a session — not a guarded one, not a configurable one. A
// session this service cannot explain is a session for a human to look at, and
// the safest way to honour that is to give the code no way to do otherwise.

const sessionsFileName = "sessions"

type sessionRecord struct {
	Created   time.Time `json:"created"`
	Cwd       string    `json:"cwd"`
	FirstSeen time.Time `json:"firstSeen"`
	LastSeen  time.Time `json:"lastSeen"`

	// Status and StatusSince persist §8's `since` across a restart.
	//
	// Without them a restarted service stamps `now` the first time it
	// classifies, and every long-held state reads as freshly entered — a
	// 14-hour abandonment becomes "unchanged for 10m", which is the age of
	// the PROCESS. That number is what a rescue ladder and a sweep key on,
	// the error points the wrong way (always too fresh), and restarts are
	// how this service is deployed.
	//
	// A restored value is second-hand: this instance did not observe it, and
	// §5.2 forbids presenting inference as observation. So it is carried, and
	// the state says where the number came from.
	Status      string    `json:"status,omitempty"`
	StatusSince time.Time `json:"statusSince,omitempty"`

	// Pane is the id of this session's active pane at the last read.
	// Together with Created (above) it identifies a session RUN rather than
	// a session NAME — the same pairing conversationKey already uses
	// (conversation.go), for the same reason: a rename changes the name and
	// the map key that goes with it, but not the pane the session actually
	// runs in. Empty for a record this driver has not yet corroborated
	// against a live read (e.g. the stub Create writes before the session
	// has ever been enumerated) — every reader below treats an empty Pane
	// as "cannot corroborate", never as a match against another blank one.
	Pane string `json:"pane,omitempty"`

	// OwnServer says a listing saw this session on the server this service runs
	// its sessions on (muster #857). False is "not known", which includes every
	// default-server session and every record from before the field: while the
	// default server cannot be listed, only a record with it true may be judged
	// gone by its absence.
	OwnServer bool `json:"ownServer,omitempty"`

	// Name is the name THIS DRIVER last asserted for this session — set at
	// Create and at Rename, never re-derived from a read. The map key this
	// record sits under is whatever the runtime carried at the last read;
	// Name is what this driver believes it should carry. The two agreeing
	// is the ordinary case; identityDrift is what runs when they do not
	// (muster #97: a rename that is accepted and then, with no request
	// asking for it, no longer holds).
	Name string `json:"name,omitempty"`

	// Marker and MarkerApplied are muster #96's fact: whether THIS
	// driver appended marker to Name, recorded at the instant it decided
	// so rather than guessed afterwards from the string. Both empty/false
	// together means either no marker was ever asked for, or this record
	// predates the field — markerStateFor treats that the same as no
	// record at all (markerUnknown), never as a claim of "confirmed
	// absent".
	Marker        string `json:"marker,omitempty"`
	MarkerApplied bool   `json:"markerApplied,omitempty"`

	// SessionMarker is muster #165's published fact: the marker the
	// create that started this run carried AND the resolved name ended in —
	// what fleet.Session.Marker reports. Distinct from Marker/MarkerApplied
	// on purpose. Those answer a naming question about ONE string ("did this
	// driver append it to Name?") and are cleared by a rename, because the
	// caller dictated the new string. This answers what KIND of session the
	// run is, which a rename does not change — so noteRenamed carries it.
	SessionMarker string `json:"sessionMarker,omitempty"`

	// Reasserts counts how many times a List has already put Name back
	// after finding the runtime disagreeing with it (muster #97).
	// Durable, unlike the in-memory futile map Discard uses for a similar
	// bound (tmux.go) — a second actor on the machine that keeps reverting
	// a name is not a fact this service's own restart should forget, so the
	// count that stops the retries must survive one. Bounded by
	// maxNameReasserts (tmux.go): a repair already proven not to hold is
	// not attempted forever.
	Reasserts int `json:"reasserts,omitempty"`

	// NameAssertedAt is when Name was last SET — at a Create or a Rename,
	// never bumped by a reassert attempt. Evidence prose only; nothing in
	// this package branches on it.
	NameAssertedAt time.Time `json:"nameAssertedAt,omitempty"`
}

type sessionsFile struct {
	Sessions map[string]sessionRecord `json:"sessions"`
}

// Reconciliation is §12's classification of what exists against what was
// remembered.
type Reconciliation struct {
	// Adopted matched a persisted record and resumes normal management.
	Adopted []fleet.Session
	// Orphaned exists with no record. §12 requires it surfaced with
	// inferred confidence and whatever identifying evidence there is —
	// never dropped from listings, never destroyed.
	Orphaned []fleet.Session
	// Vanished was recorded and is no longer present. Marked dead, with
	// evidence noting it disappeared while unobserved.
	Vanished []fleet.Session
	// Live is everything found, whatever its classification.
	Live fleet.Collection[fleet.Session]
	// Unjudged counts live sessions whose start time this pass could not
	// read, so identity was NOT judged for them: a remembered one stays
	// remembered (it is in Adopted), an unremembered one is in Orphaned as
	// usual. Zero in the ordinary case. muster #321.
	Unjudged int
	// ReadErr is why the start-time read failed, empty when it did not. It is
	// carried on the result because this driver has no logger of its own; the
	// startup line that prints the result is what surfaces it.
	ReadErr string
	// Unread is why the default server was not listed, empty when every server
	// was. Its sessions were not judged: their records stay, and none of them is
	// in Vanished (muster #857).
	Unread string
	// Took is how long the whole pass took, and Phases says where it went: one
	// `phase.<name>=<ms>` token per step, in the order they finished, the listing's
	// own steps (`phase.list.*`) among them. Carried on the result for the same
	// reason as ReadErr: the startup line that prints it is the only reader. A
	// reconcile that holds the port closed for a minute used to say only that it
	// had finished; muster #508.
	Took   time.Duration
	Phases string
}

// BeginReconcile takes the baseline Reconcile will classify against, and from
// here until Reconcile has saved its result keeps every listing from writing the
// record store (muster #508).
//
// A service that opens its listeners before the reconcile has finished answers
// ordinary reads while it runs, and an ordinary read records the live set when it
// changes: exactly the trap F30 was about, now reachable from outside. So the
// rule is kept the way F30 states it — "before" is captured prior to anything that
// can write it — by moving the capture to before the first request can be
// accepted, and by making the reconcile the store's single writer until it is
// done. Call it before the listeners open; a Reconcile with no BeginReconcile
// before it reads the records itself, as it always did.
func (d *Driver) BeginReconcile() {
	base := d.loadRecords()
	d.reconcileMu.Lock()
	d.reconcileBase = base
	d.reconcileMu.Unlock()
	d.reconciling.Store(true)
}

// takeReconcileBase is the baseline BeginReconcile read, handed over once.
func (d *Driver) takeReconcileBase() (map[string]sessionRecord, bool) {
	d.reconcileMu.Lock()
	defer d.reconcileMu.Unlock()
	base := d.reconcileBase
	d.reconcileBase = nil
	return base, base != nil
}

// Reconcile performs §12's startup reconciliation.
func (d *Driver) Reconcile(ctx context.Context) (Reconciliation, error) {
	// Lifts the hold BeginReconcile put on the record store, on every way out: a
	// reconcile that failed saved nothing, and reads must be able to record again.
	// On the way out of the success path this runs after the save below.
	defer d.reconciling.Store(false)
	begun := time.Now()
	phases := &driver.Phases{}
	ctx = driver.WithPhases(ctx, phases)
	ctx = driver.WithPassReason(ctx, driver.PassReconcile) // #730
	// Read what was remembered BEFORE looking at what exists.
	//
	// An ordinary read records the live set when it changes, so enumerating
	// first would have reconciliation compare the world against records its
	// own first read had just written — every session adopted, nothing ever
	// orphaned or vanished. The bug is quiet and total: the classification
	// still runs and still produces an answer, and the answer is that
	// everything is fine.
	phase := time.Now()
	prior, based := d.takeReconcileBase()
	if !based {
		prior = d.loadRecords()
	}
	driver.NotePhase(ctx, "records", phase)

	phase = time.Now()
	live, gap, err := d.list(ctx, fleet.SystemRequest(), driver.ListFilter{})
	driver.NotePhase(ctx, "list", phase)
	if err != nil {
		return Reconciliation{}, err
	}
	// A listing that could not be read is not an empty one (§5.7). List
	// reports that in the source envelope and returns no error, so without
	// this check an unreachable multiplexer would read as "nothing is
	// running" and every remembered session would be classified vanished —
	// the same whole-set flip a failed start-time read caused (muster #321),
	// one read earlier. Nothing was classified and nothing is persisted: the
	// remembered set stands until a read can actually be made.
	for _, src := range live.Sources() {
		if src.Status == fleet.SourceUnreachable {
			return Reconciliation{}, fmt.Errorf(
				"reconcile: the session listing could not be read (%s); "+
					"no session was classified and the remembered set was left as it was", src.Error)
		}
	}
	out := Reconciliation{Live: live}
	now := d.now()
	seen := make(map[string]sessionRecord, len(live.Items()))

	// The start times are a second read, separate from the listing above, and
	// they are the whole of the identity test below. A failure of it is
	// retried once, then carried — never swallowed (muster #321: it used to
	// be dropped on the floor, and every session then compared a zero time
	// against its record).
	var (
		rows   []paneRow
		rowErr error
	)
	phase = time.Now()
	for attempt := 0; attempt < 2; attempt++ {
		ctxB, cancel := d.bounded(ctx)
		if gap.defaultUnread {
			ctxB = withoutDefaultRead(ctxB)
		}
		rows, rowErr = d.enumerateRows(ctxB, driver.PassReconcile)
		cancel()
		if rowErr == nil || ctx.Err() != nil {
			break
		}
	}
	driver.NotePhase(ctx, "starttimes", phase)
	phase = time.Now()
	created := map[string]time.Time{}
	cwds := map[string]string{}
	if rowErr == nil || isDefaultUnread(rowErr) {
		for _, r := range rows {
			created[r.session] = r.created
			cwds[r.session] = r.cwd
		}
	}
	switch {
	case isDefaultUnread(rowErr):
		out.Unread = rowErr.Error()
	case rowErr != nil:
		out.ReadErr = rowErr.Error()
	}
	if gap.defaultUnread {
		// The listing's own words for why: this read did not ask again.
		out.Unread = live.Sources()[0].Error
	}

	// muster #873: a build that does not know a session's fixed id records it
	// under its name. Run forward again, the same run is listed under the id,
	// and that record is its own: adopted, not one vanished and one orphaned.
	liveIDs := make(map[string]bool, len(live.Items()))
	for _, s := range live.Items() {
		liveIDs[s.ID] = true
	}
	for _, r := range rows {
		if r.name == "" {
			continue
		}
		if _, ok := prior[r.session]; ok {
			continue
		}
		for key, rec := range prior {
			if !liveIDs[key] && rec.Pane == r.paneID && rec.Created.Equal(r.created) {
				delete(prior, key)
				prior[r.session] = rec
				break
			}
		}
	}

	for _, s := range live.Items() {
		rec, had := prior[s.ID]
		start, cwd := created[s.ID], cwds[s.ID]

		// An absent start time is not a different start time. Identity is
		// judged only on a time that was actually read; without one the
		// session is neither the remembered run nor a recycled id, and
		// saying either would be an invention. A remembered record stands —
		// the next pass that can read the time makes the judgement — and a
		// session with no record is an orphan as it always was, held with a
		// zero start that noteSessionSet fills in at the next read. This is
		// also what stops one bad read closing every delivery lane on a
		// machine: only a session positively shown to be a different run
		// can reach Vanished through this branch. muster #321.
		if start.IsZero() {
			out.Unjudged++
			if had {
				rec.LastSeen = now
				seen[s.ID] = rec
				out.Adopted = append(out.Adopted, s)
			} else {
				s.State = fleet.InferredState(s.State.Status,
					s.State.Evidence+"; no prior record — this service did not start it", nil)
				out.Orphaned = append(out.Orphaned, s)
				seen[s.ID] = sessionRecord{Cwd: cwd, FirstSeen: now, LastSeen: now}
			}
			continue
		}

		switch {
		case had && rec.Created.Equal(start):
			// Same id, same start time: this is the session we remembered.
			rec.LastSeen = now
			seen[s.ID] = rec
			out.Adopted = append(out.Adopted, s)

		case had:
			// The id is remembered but now holds something that started at
			// a different time. Two facts, not one: the old session is gone
			// and a new one is here under a recycled name (§5.4). Reporting
			// only "adopted" would quietly attribute one session's history
			// to another.
			out.Vanished = append(out.Vanished, vanishedSession(d.machine, s.ID, rec,
				"id was reused by a session that started later"))
			s.State = fleet.InferredState(s.State.Status,
				s.State.Evidence+"; id reused since this service last recorded it", nil)
			out.Orphaned = append(out.Orphaned, s)
			seen[s.ID] = sessionRecord{Created: start, Cwd: cwd, FirstSeen: now, LastSeen: now}

		default:
			s.State = fleet.InferredState(s.State.Status,
				s.State.Evidence+"; no prior record — this service did not start it", nil)
			out.Orphaned = append(out.Orphaned, s)
			seen[s.ID] = sessionRecord{Created: start, Cwd: cwd, FirstSeen: now, LastSeen: now}
		}
	}

	for id, rec := range prior {
		if _, still := seen[id]; still {
			continue
		}
		// muster #857: it may be on the server that was not listed, so it is
		// unknown, not gone, and its record stays.
		if gap.defaultUnread && !rec.OwnServer {
			seen[id] = rec
			continue
		}
		out.Vanished = append(out.Vanished, vanishedSession(d.machine, id, rec,
			"present at "+rec.LastSeen.Format(time.RFC3339)+", absent now"))
	}

	driver.NotePhase(ctx, "classify", phase)

	// Vanished records are dropped only after being reported. Keeping them
	// forever would make every restart re-announce the same disappearance;
	// dropping them before reporting would lose it entirely.
	phase = time.Now()
	d.saveRecords(seen)
	driver.NotePhase(ctx, "save", phase)
	out.Took = time.Since(begun)
	out.Phases = phases.Fields()
	return out, nil
}

func vanishedSession(machine fleet.MachineId, id string, rec sessionRecord, why string) fleet.Session {
	started := rec.Created
	return fleet.Session{
		SessionRef: fleet.SessionRef{Machine: machine, ID: id, Name: id},
		Cwd:        fleet.AbsolutePath(rec.Cwd),
		StartedAt:  &started,
		Marker:     rec.publishedMarker(),
		State: fleet.InferredState(fleet.StatusDead,
			"disappeared while unobserved: "+why, nil),
	}
}

func (d *Driver) loadRecords() map[string]sessionRecord {
	var f sessionsFile
	if _, err := d.store.Load(sessionsFileName, &f); err != nil || f.Sessions == nil {
		return map[string]sessionRecord{}
	}
	return f.Sessions
}

func (d *Driver) saveRecords(recs map[string]sessionRecord) {
	_ = d.store.Save(sessionsFileName, sessionsFile{Sessions: recs})
}

// stoodBefore reports whether the record currently under name is the very one
// that was already in before — same Created, same asserted name, same
// assertion instant — rather than one another writer (a Create, a Rename, a
// concurrent listing) put there while this listing was in flight. A listing
// may drop or replace a record only when it stood before its read; otherwise
// it leaves the record as it is and the next listing settles it (muster #855).
//
// A stub a Create wrote before this session was ever enumerated (zero Created,
// Name/Marker already known — muster #96/#97) is one such record: only a stub
// that stood before the read may be completed from a row. A stub written
// mid-listing names a DIFFERENT run than the row this read matched, and
// stamping it with that row's start time is the recycled-name corruption
// muster #855 is about. See noteSessionSet's own cases.
func stoodBefore(before map[string]sessionRecord, name string, rec sessionRecord) bool {
	prior, ok := before[name]
	if !ok {
		return false
	}
	return prior.Created.Equal(rec.Created) &&
		prior.Name == rec.Name &&
		prior.NameAssertedAt.Equal(rec.NameAssertedAt)
}

// noteSessionSet records the live set when it CHANGES, so reconciliation has
// something to compare against without turning every read into a write.
//
// before is the caller's own snapshot, taken BEFORE it enumerated the runtime
// (muster #855) — the records that existed when the read began, not the ones
// the rest of the listing judges against (List reloads those after the
// enumeration, so a rename mid-read is seen at its new name — muster
// #96/#97). partial says the default server was not listed (muster #857): a
// record absent from rows is kept unless its session is known to be on the
// service's own.
//
// muster #855: the store is read again INSIDE the lock, and that current set is
// what the save is built from, so a record another writer — a Create, a Rename,
// a concurrent listing — wrote since `before` is carried into the save rather
// than overwritten by it. The one rule, for both a record absent from rows and
// a name live under a different run: this listing may drop or replace a record
// only when that SAME record was in `before` (same Created, Name and
// NameAssertedAt — see stoodBefore). Anything else, it leaves exactly as some
// other writer left it, and the next listing settles it.
func (d *Driver) noteSessionSet(rows []paneRow, before map[string]sessionRecord, partial bool) {
	if d.store == nil {
		return
	}
	d.recordsMu.Lock()
	defer d.recordsMu.Unlock()
	now := d.now()
	current := d.loadRecords()
	next := make(map[string]sessionRecord, len(current)+len(rows))
	for name, rec := range current {
		next[name] = rec
	}
	changed := false
	// Indexed once, for the case below where a row's own key carries no
	// record: the record for its RUN may still exist, filed under a
	// different key (muster #97 — a rename, or the runtime undoing
	// one, moves what name a session answers to without starting a new
	// run).
	byPaneCreated := indexByPaneCreated(current)
	listed := make(map[string]bool, len(rows))
	// rowRecs is the live set as this read leaves it, for the moved-run test
	// below: a record whose run is listed under another key has been renamed
	// and must not survive under its old key.
	rowRecs := make(map[string]sessionRecord, len(rows))
	for _, r := range rows {
		listed[r.session] = true
		rec, had := current[r.session]
		switch {
		case had && rec.Created.IsZero() && stoodBefore(before, r.session, rec):
			// A stub a Create wrote before this session was ever
			// enumerated (muster #96/#97: Name/Marker/MarkerApplied
			// were already known then; Created/Pane were not). Fill in
			// what only a live read can supply; keep what Create already
			// asserted.
			rec.Created = r.created
			rec.Cwd = r.cwd
			rec.Pane = r.paneID
			changed = true
		case had && rec.Created.IsZero():
			// A stub a Create wrote WHILE this listing was in flight
			// (muster #855). The row matched here is a different run under
			// the same name — the old occupant this listing actually read —
			// so filling the stub from it would stamp the new record with
			// the OLD run's start time. The next listing would then read
			// that as a recycled name and drop the asserted name and marker
			// the Create had just written. Leave the stub exactly as Create
			// wrote it; the next listing, which sees it in its own `before`,
			// completes it from the new run.
		case had && rec.Created.Equal(r.created):
			// Same id, same start time: this is the session we remembered.
			if rec.Pane != r.paneID {
				rec.Pane = r.paneID
				changed = true
			}
		case had && stoodBefore(before, r.session, rec):
			// The id is remembered but now holds something that started at
			// a different time: a recycled name (§5.4). Only a record this
			// listing actually READ may be replaced; one that stood before
			// the read is the old occupant, and nothing about it — including
			// any asserted-name fact — describes this one.
			changed = true
			rec = sessionRecord{Created: r.created, Cwd: r.cwd, Pane: r.paneID, FirstSeen: now}
		case had:
			// The record under this name was written WHILE this listing was
			// in flight — a Create's new run, or a record a concurrent
			// listing has since filled in. This listing's read never saw
			// it, so it may not replace it with an empty record for the run
			// it did read; the next listing settles it (muster #855).
		default:
			// No record under this exact key. Before minting a fresh one,
			// look for the SAME RUN under a DIFFERENT key — see
			// byPaneCreated's own comment.
			if carried, ok := byPaneCreated[paneCreatedOf(r.paneID, r.created)]; ok {
				rec = carried
				rec.Cwd = r.cwd
			} else {
				rec = sessionRecord{Created: r.created, Cwd: r.cwd, Pane: r.paneID, FirstSeen: now}
			}
			changed = true
		}
		if own := d.rowServer(r) == tagNamed; rec.OwnServer != own {
			rec.OwnServer = own
			changed = true
		}
		rec.LastSeen = now
		next[r.session] = rec
		rowRecs[r.session] = rec
	}
	moved := indexByPaneCreated(rowRecs)
	for name, rec := range current {
		if listed[name] {
			continue
		}
		if _, renamed := moved[paneCreatedOf(rec.Pane, rec.Created)]; renamed {
			// The run is live under another key now: this old key must not
			// survive beside it.
			delete(next, name)
			changed = true
			continue
		}
		if !stoodBefore(before, name, rec) {
			// The record under this name was written or replaced while this
			// listing was in flight — a Create's record, or one a concurrent
			// listing has since filled in. This listing's read never saw this
			// exact record and may not judge it gone (muster #855).
			continue
		}
		if partial && !rec.OwnServer {
			// The listing did not cover the server this record is on, so its
			// absence from the read is not evidence it is gone (muster #857).
			continue
		}
		// It existed before this read, is not the same run listed under
		// another name, and the read covered the server it is on: it left.
		delete(next, name)
		changed = true
	}
	if len(next) != len(current) {
		changed = true
	}
	if !changed {
		return
	}
	d.saveRecords(next)
}

// paneCreated identifies a session RUN rather than a session NAME — the
// same pairing conversationKey already uses (conversation.go), and for the
// identical reason: it survives a rename, where a map keyed by name does
// not. Created is reduced to Unix seconds so it can be a map key; every
// Created this package compares is already parsed from the runtime's own
// integer timestamp (parseRows), so this loses no precision anything here
// relies on.
type paneCreated struct {
	pane    string
	created int64
}

func paneCreatedOf(pane string, created time.Time) paneCreated {
	return paneCreated{pane: pane, created: created.Unix()}
}

// indexByPaneCreated builds a (pane, created) → record lookup over records
// that carry enough to be found this way. A record with an empty Pane
// (written before this field existed, or a stub Create wrote that no List
// has corroborated yet) is omitted rather than indexed under a zero key,
// which would let two unrelated blank records collide.
func indexByPaneCreated(recs map[string]sessionRecord) map[paneCreated]sessionRecord {
	out := make(map[paneCreated]sessionRecord, len(recs))
	for _, rec := range recs {
		if rec.Pane == "" {
			continue
		}
		out[paneCreatedOf(rec.Pane, rec.Created)] = rec
	}
	return out
}

// nameDrift is one live session whose name right now disagrees with the
// name this driver last asserted for it — muster #97's defect, made
// detectable rather than only measurable after the fact.
type nameDrift struct {
	live paneRow
	want string // the name this driver asserted; always != live.session
	rec  sessionRecord
}

// identityDrift compares what a pass just found against what this
// driver last asserted, matching by (pane, created) rather than by name so
// a rename — or a second actor on the machine undoing one — does not make
// the record unfindable (muster #96/#97). A row with no asserted-name
// record, or one whose asserted name already agrees with what is live, is
// not drift.
func identityDrift(rows []paneRow, prior map[string]sessionRecord) []nameDrift {
	if len(prior) == 0 {
		return nil
	}
	idx := indexByPaneCreated(prior)
	var out []nameDrift
	for _, r := range rows {
		rec, ok := idx[paneCreatedOf(r.paneID, r.created)]
		if !ok || rec.Name == "" || rec.Name == r.muxName() {
			continue
		}
		out = append(out, nameDrift{live: r, want: rec.Name, rec: rec})
	}
	return out
}

// driftSentence is the one wording for "this machine asserted X, the runtime
// now carries Y", used by both channels that report it — SessionState.
// Evidence's prose (§2.3, tmux.go's List) and IdentityAssertion.Evidence
// (muster #102, identityAssertionFor below) — so the two can never
// disagree about the same read. The wording, and the absence of a leading
// separator, are unchanged from what tmux.go published before #102: List's
// own call site supplies its own "; " so the published evidence string is
// byte-identical to what it was.
func driftSentence(asserted, carried string) string {
	return fmt.Sprintf(
		"this machine last asserted %q for this session and the runtime now carries %q",
		asserted, carried)
}

// heldSentence and uncorroboratedSentence are driftSentence's siblings for
// IdentityAssertion's other two present-but-not-drifted states — muster
// #102. Neither has a prose precedent to stay byte-identical to; both follow
// driftSentence's voice.
func heldSentence(asserted string) string {
	return fmt.Sprintf("this machine asserted %q for this session and the runtime carries it", asserted)
}

func uncorroboratedSentence(asserted string) string {
	return fmt.Sprintf(
		"this machine asserted %q for this session and no read has yet matched the record to a live run; not a claim the runtime disagrees",
		asserted)
}

// identityAssertionFor builds muster #102's machine-readable field from
// exactly the facts List already has in hand for this row — no detection of
// its own. byRun is indexByPaneCreated(prior), passed in rather than
// recomputed, because List builds it once per listing; prior is the same map
// identityDrift itself reads, used here only for the uncorroborated stub
// case indexByPaneCreated's own Pane=="" skip excludes from byRun.
//
// The run-match (byRun) is tried first, deliberately: it is the match that
// survives a rename, the entire reason indexByPaneCreated exists, and it
// must never be shadowed by the name-keyed fallback below it.
func identityAssertionFor(r paneRow, prior map[string]sessionRecord, byRun map[paneCreated]sessionRecord) *fleet.IdentityAssertion {
	if rec, ok := byRun[paneCreatedOf(r.paneID, r.created)]; ok && rec.Name != "" {
		if rec.Name == r.muxName() {
			return fleet.IdentityHeld(rec.Name, rec.NameAssertedAt, heldSentence(rec.Name))
		}
		evidence := driftSentence(rec.Name, r.muxName())
		if rec.Reasserts > 0 {
			evidence += fmt.Sprintf("; this machine has already put that name back %d time(s)", rec.Reasserts)
		}
		return fleet.IdentityDrifted(rec.Name, r.muxName(), rec.NameAssertedAt, evidence)
	}
	// No run match — either nothing was ever asserted for this session, or a
	// Create just wrote a stub (Name set, Pane not yet corroborated by a
	// List). Distinguish those by looking the live name up directly: a stub
	// is keyed under the name Create resolved, same as every other record,
	// until the first List's noteSessionSet fills in Pane/Created.
	if stub, ok := prior[r.session]; ok && stub.Name != "" && stub.Pane == "" {
		return fleet.IdentityUncorroborated(stub.Name, stub.NameAssertedAt, uncorroboratedSentence(stub.Name))
	}
	return nil
}

// carriedMarker is the value SessionMarker records for a create that asked
// for marker and resolved to name: the marker itself when the name ends in
// it — whether this call appended it or the name already carried it, since
// "carried, never stacked" makes those the same outcome for the caller —
// and empty otherwise. Otherwise means no marker was asked for, or the name
// kept a DIFFERENT marker it already carried (applyMarker never stacks), in
// which case this create applied nothing and must not claim it did.
//
// The suffix test is safe here where #90 found it unsafe: that defect was
// deciding whether to APPEND from the string alone. By now the decision is
// made, and the question is only whether the string the session carries
// ends in the marker this create asked for.
func carriedMarker(name, marker string) string {
	if marker == "" || !strings.HasSuffix(name, marker) {
		return ""
	}
	return marker
}

// publishedMarker is what a record publishes as fleet.Session.Marker. A
// record written before SessionMarker existed still answers when it can do
// so exactly: MarkerApplied is only ever true on a record no rename has
// touched (noteRenamed clears it), so its Marker is on the name for certain.
func (rec sessionRecord) publishedMarker() string {
	if rec.SessionMarker != "" {
		return rec.SessionMarker
	}
	if rec.MarkerApplied {
		return rec.Marker
	}
	return ""
}

// markerFor finds the record describing the live run r and returns its
// published marker. Matched the way identityAssertionFor matches — by run
// first, so a rename (ours, or a second actor reverting it) still finds it —
// then by name for a record not yet corroborated against a live read. That
// name match refuses a record whose Created disagrees with r's: the id was
// recycled by a different run, and the old run's type is not this one's.
func markerFor(r paneRow, prior map[string]sessionRecord, byRun map[paneCreated]sessionRecord) string {
	if rec, ok := byRun[paneCreatedOf(r.paneID, r.created)]; ok {
		return rec.publishedMarker()
	}
	if rec, ok := prior[r.session]; ok && rec.Pane == "" &&
		(rec.Created.IsZero() || rec.Created.Equal(r.created)) {
		return rec.publishedMarker()
	}
	return ""
}

// markerForCreate is markerFor for the Create-family returns, which have no
// live row to match: the record Create itself just wrote (or wrote on the
// original call a replay is answering), read back so the 201 and every later
// read report one fact rather than two that can drift.
func (d *Driver) markerForCreate(name string) string {
	if d.store == nil {
		return ""
	}
	return d.loadRecords()[name].publishedMarker()
}

// markerStateFor answers muster #96 exactly, when this driver has a
// record to answer from: whether the marker resolveName would apply to
// name is already there because THIS driver put it there — never guessed
// from the string. markerUnknown (naming.go's zero value) is the honest
// answer whenever there is nothing to go on: no state store, no marker
// asked for, no record under this exact string, or a record made for a
// different marker.
func (d *Driver) markerStateFor(name, marker string) markerState {
	if d.store == nil || marker == "" {
		return markerUnknown
	}
	recs := d.loadRecords()
	rec, ok := recs[name]
	if !ok {
		// muster #873: a session with a fixed id is recorded under it.
		for id, r := range recs {
			if _, fixed := d.HandleName(id); fixed && r.Name == name {
				rec, ok = r, true
				break
			}
		}
	}
	if !ok || rec.Marker != marker {
		return markerUnknown
	}
	if rec.MarkerApplied {
		return markerApplied
	}
	return markerAbsent
}

// identityAssertionForCreate answers muster #102 for every Create-family
// return — a fresh create, an idempotent replay of one already completed, or
// an adopted pending recovery. None of the three enumerate the runtime live,
// so none may claim more than "asserted, not yet corroborated": that
// stronger claim (held or drifted) is List's alone to make, once an actual
// read has matched this record against a live run (identityAssertionFor,
// above). Reads the durable record rather than reconstructing the values
// from the caller's own arguments, for the same "one fact, not two that can
// drift" reason noteCreateRecord's own comment already states for
// pins/surface/prompt.
func (d *Driver) identityAssertionForCreate(name string) *fleet.IdentityAssertion {
	if d.store == nil {
		return nil
	}
	rec, ok := d.loadRecords()[name]
	if !ok || rec.Name == "" {
		return nil
	}
	return fleet.IdentityUncorroborated(rec.Name, rec.NameAssertedAt, uncorroboratedSentence(rec.Name))
}

// createRun says which run of a name a create's facts are about, so that they
// are merged only into a record of that run (muster #843).
type createRun struct {
	// adopted: an earlier attempt under the key started the session, so what is
	// on file under its name may already be its own.
	adopted bool
	// started is the adopted session's start time, zero when unreadable.
	started time.Time
}

// owns reports whether rec, found under the name, is kept for this run. A record
// no listing has matched to a run yet is. For a session this call started, one
// with a start time is not: it describes an ended run, or a listing wrote it in
// the moments since the start and the next listing fills it in again.
func (c createRun) owns(rec sessionRecord) bool {
	switch {
	case rec.Created.IsZero():
		return true
	case !c.adopted:
		return false
	default:
		return c.started.IsZero() || rec.Created.Equal(c.started)
	}
}

// noteAssertedName records the identity a Create just resolved — muster
// #96's marker fact, and the first half of #97's durable record (the second
// half is a Rename actually changing it; see noteRenamed). Merged into what the
// store holds under key when that is this run's, so a later List's own
// Created/Pane/LastSeen fields (noteSessionSet, above) never race this and
// clobber it, or vice versa. Another run's record is replaced: kept, its start
// time would make the next listing drop what is asserted here (muster #843).
func (d *Driver) noteAssertedName(key, cwd, name, marker string, applied bool, run createRun) {
	if d.store == nil {
		return
	}
	d.recordsMu.Lock()
	defer d.recordsMu.Unlock()
	recs := d.loadRecords()
	rec := recs[key] // zero value if this is the session's first record
	if !run.owns(rec) {
		rec = sessionRecord{}
	}
	now := d.now()
	rec.Cwd = cwd
	rec.Name = name
	rec.Marker = marker
	rec.MarkerApplied = applied
	rec.SessionMarker = carriedMarker(name, marker)
	rec.Reasserts = 0
	rec.NameAssertedAt = now
	if rec.FirstSeen.IsZero() {
		rec.FirstSeen = now
	}
	rec.LastSeen = now
	// A create starts its session on the service's own server, so it is not one
	// of the default server's before any listing has said so (muster #857). One
	// of that name seen there is left to the listing.
	rec.OwnServer = d.server != "" && !d.def.hasName(name)
	recs[key] = rec
	d.saveRecords(recs)
}

// noteRenamed writes muster #97's durable half: a Rename this driver
// just issued, moved from the record's old key to the new one so the next
// read finds it either way — under the new key if the rename held, or via
// identityDrift's (pane, created) match if a second actor on the machine
// put the old name back.
//
// Marker/MarkerApplied are cleared rather than carried across: the caller
// dictated the whole new string, so whatever this driver knew about the OLD
// name's marker is not a fact about this one. SessionMarker is carried: it
// describes the run, not the string (muster #165).
func (d *Driver) noteRenamed(from, to, cwd, pane string, created time.Time) {
	d.noteRenamedAs(from, to, to, cwd, pane, created)
}

// noteRenamedAs is noteRenamed where the record's key and the multiplexer's new
// name differ: a fixed id stays the key (muster #873).
func (d *Driver) noteRenamedAs(from, to, name, cwd, pane string, created time.Time) {
	if d.store == nil {
		return
	}
	d.recordsMu.Lock()
	defer d.recordsMu.Unlock()
	recs := d.loadRecords()
	rec := recs[from]
	delete(recs, from)
	now := d.now()
	rec.Cwd = cwd
	rec.Pane = pane
	rec.Created = created
	rec.Name = name
	rec.Marker = ""
	rec.MarkerApplied = false
	rec.Reasserts = 0
	rec.NameAssertedAt = now
	if rec.FirstSeen.IsZero() {
		rec.FirstSeen = now
	}
	rec.LastSeen = now
	recs[to] = rec
	d.saveRecords(recs)
}

// recordReassertAttempt persists what reassertNames just did for one drift
// entry — durable, because a second actor that keeps reverting a name must
// not get a fresh budget of attempts every time this service restarts.
// fromKey is the live name the drift was detected against; on success the
// record moves to the name that is now live (cur.Name), the same shape
// noteRenamed already uses.
func (d *Driver) recordReassertAttempt(fromKey string, fallback sessionRecord, succeeded bool) {
	if d.store == nil {
		return
	}
	d.recordsMu.Lock()
	defer d.recordsMu.Unlock()
	recs := d.loadRecords()
	cur, ok := recs[fromKey]
	if !ok {
		cur = fallback
	}
	cur.Reasserts++
	cur.LastSeen = d.now()
	// muster #873: a fixed id's record stays under it, whatever the name.
	if _, fixed := d.HandleName(fromKey); succeeded && !fixed {
		delete(recs, fromKey)
		recs[cur.Name] = cur
	} else {
		recs[fromKey] = cur
	}
	d.saveRecords(recs)
}

// recordContested persists that reassertNames will not try again for this
// record: either the wanted name is itself live under a different session
// right now, or maxNameReasserts is already spent. Setting Reasserts to the
// bound — not merely leaving its last value — means a restart does not
// re-earn attempts already proven futile, same durability reasoning as
// recordReassertAttempt.
func (d *Driver) recordContested(key string, fallback sessionRecord) {
	if d.store == nil {
		return
	}
	d.recordsMu.Lock()
	defer d.recordsMu.Unlock()
	recs := d.loadRecords()
	cur, ok := recs[key]
	if !ok {
		cur = fallback
	}
	cur.Reasserts = maxNameReasserts
	cur.LastSeen = d.now()
	recs[key] = cur
	d.saveRecords(recs)
}

// noteStatuses persists each session's status and the time it was first seen
// to hold, so §8's `since` survives a restart.
//
// Written only when something CHANGED, exactly like noteSessionSet: a status
// that has not moved needs no write, and a fleet at rest must not turn every
// read into a disk write. Status transitions are rare — they are the same
// events the event plane publishes — so this costs a write per transition
// rather than per read.
func (d *Driver) noteStatuses(obs map[string]observation) {
	if d.store == nil {
		return
	}
	d.recordsMu.Lock()
	defer d.recordsMu.Unlock()
	prior := d.loadRecords()
	next := make(map[string]sessionRecord, len(prior))
	changed := false
	for id, rec := range prior {
		o, live := obs[id]
		// Only an observation that read a screen replaces the kept status. A
		// sighting (noteSighting) read none, and neither did a capture that
		// failed before this process had read one: its `unknown` is the
		// driver's malfunction, not the session's status, and saving it would
		// restart the age at the next good read (muster #842). Both have no
		// digest.
		// And a status seen on another run of the name is not this record's: a
		// listing that read only other sessions still holds the old run's
		// (muster #771).
		if !live || o.digest == "" || !o.created.Equal(rec.Created) {
			// Keep the record: a session missing from THIS read may simply
			// have been filtered out, and §12 decides what absence means, not
			// this function.
			next[id] = rec
			continue
		}
		if rec.Status != string(o.status) || !rec.StatusSince.Equal(o.statusSince) {
			rec.Status = string(o.status)
			rec.StatusSince = o.statusSince
			changed = true
		}
		next[id] = rec
	}
	if !changed {
		return
	}
	d.saveRecords(next)
}

// String renders a reconciliation for a startup log line.
func (r Reconciliation) String() string {
	out := fmt.Sprintf("adopted=%d orphaned=%d vanished=%d",
		len(r.Adopted), len(r.Orphaned), len(r.Vanished))
	if r.Unjudged > 0 {
		out += fmt.Sprintf(" unjudged=%d", r.Unjudged)
	}
	// Before the free-text tail below, so that stays the end of the line.
	if r.Took > 0 {
		out += fmt.Sprintf(" took=%d", driver.Millis(r.Took))
	}
	if r.Phases != "" {
		out += " " + r.Phases
	}
	if r.Unread != "" {
		out += fmt.Sprintf(" (not judged gone: %s)", r.Unread)
	}
	if r.ReadErr != "" {
		out += fmt.Sprintf(" (start-time read failed, identity not judged: %s)", r.ReadErr)
	}
	return out
}
