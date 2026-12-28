package tmux

// Fixed session ids (muster #873, ADR 870).
//
// A session made while the setting is on has an id the service made, and its
// multiplexer session keeps the readable name. The id is kept in two places,
// either one enough to find the session again:
//
//   - a user option on the multiplexer session itself (sessionIDOption), read
//     by the listing in the same invocation as everything else;
//   - this service's own state (sessionIDsFile), a document apart from the
//     session records, so that a build which does not know it never rewrites it.
//
// # Where the id takes effect
//
// One place: resolveIDs, where a listed row is turned into a session. From there
// on paneRow.session is the session's ADDRESS (the fixed id, or the name for a
// session whose id is its name) and everything this driver keeps by id stays
// where it is through a rename. paneRow.muxName is what the multiplexer calls
// it, and only what hands a name to the multiplexer or to the agent reads that.
//
// The setting turns MAKING ids on. Resolving them always runs, so turning it off
// again loses no session that has one.

import (
	"context"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/logtext"
)

// sessionIDOption is the user option a session's fixed id is kept in.
const sessionIDOption = "@colab-session-id"

const sessionIDsFile = "session-ids"

// idReserveWindow is how long an id written for a create that has not been seen
// yet waits for its session: as long as a create whose outcome is unknown keeps
// its name.
const idReserveWindow = 10 * time.Minute

// WithFixedIDs makes every new session's id one this service mints, separate
// from its name (muster #873). Off by default.
func WithFixedIDs() Option { return func(d *Driver) { d.fixedOn = true } }

// idEntry is one fixed id and the run it belongs to.
type idEntry struct {
	ID string `json:"id"`
	// Name is what the multiplexer last called the session.
	Name string `json:"name"`
	// Default, SessionID, Pane and Created identify the run. All empty while the
	// entry only reserves the id for a create whose session is not seen yet.
	Default    bool      `json:"default,omitempty"`
	SessionID  string    `json:"sessionId,omitempty"`
	Pane       string    `json:"pane,omitempty"`
	Created    time.Time `json:"created,omitzero"`
	ReservedAt time.Time `json:"reservedAt,omitzero"`
	// seq orders this binding against the listings in progress (idStore.seq).
	seq uint64
}

func (e idEntry) bound() bool { return !e.Created.IsZero() }

// sameRun reports whether e's run is the one row is. The multiplexer's own
// session id survives a rename and a pane change; a row listed without one is
// matched by its pane.
func (e idEntry) sameRun(r paneRow) bool {
	if !e.bound() || e.Created.Unix() != r.created.Unix() || e.Default != strings.HasPrefix(r.paneID, defaultPanePrefix) {
		return false
	}
	if e.SessionID != "" && r.sessionID != "" {
		return e.SessionID == r.sessionID
	}
	return e.Pane == r.paneID
}

func (e *idEntry) bind(r paneRow) {
	e.Name = r.muxName()
	e.Default = strings.HasPrefix(r.paneID, defaultPanePrefix)
	e.SessionID, e.Pane, e.Created = r.sessionID, r.paneID, r.created
	e.ReservedAt = time.Time{}
}

type sessionIDsDoc struct {
	Sessions []idEntry `json:"sessions"`
}

// idStore is the fixed ids this driver knows. Its lock is a leaf: nothing is
// called under it that takes another of the driver's.
type idStore struct {
	mu      sync.Mutex
	entries map[string]idEntry
	// broken is set when the document exists and cannot be read. It is then
	// never written over, and no id is made.
	broken bool
	seq    uint64
	// listed is what the last listing of every session served each multiplexer
	// name under.
	listed map[string]string
}

// loadIDs reads the document once, when the driver is built.
func (d *Driver) loadIDs() {
	d.ids.entries = map[string]idEntry{}
	if d.store == nil {
		return
	}
	var doc sessionIDsDoc
	if _, err := d.store.Load(sessionIDsFile, &doc); err != nil {
		d.ids.broken = true
		log.Printf("tmux: the saved session ids could not be read, so none is made until they can: %s",
			logtext.Text(err.Error(), logErrorMax))
		return
	}
	for _, e := range doc.Sessions {
		if driver.ValidSessionID(e.ID) {
			d.ids.entries[e.ID] = e
		}
	}
}

// saveIDsLocked writes the document. Caller holds d.ids.mu.
func (d *Driver) saveIDsLocked() error {
	if d.store == nil || d.ids.broken {
		return nil
	}
	doc := sessionIDsDoc{Sessions: make([]idEntry, 0, len(d.ids.entries))}
	for _, e := range d.ids.entries {
		doc.Sessions = append(doc.Sessions, e)
	}
	slices.SortFunc(doc.Sessions, func(a, b idEntry) int { return strings.Compare(a.ID, b.ID) })
	err := d.store.Save(sessionIDsFile, doc)
	if err != nil {
		log.Printf("tmux: the session ids could not be saved: %s", logtext.Text(err.Error(), logErrorMax))
	}
	return err
}

// mintsIDs reports whether new sessions are given an id. Without a state store
// the id would have one copy, on the session alone, so none is made.
func (d *Driver) mintsIDs() bool { return d.fixedOn && d.store != nil && !d.ids.broken }

// idSeq is taken before a listing is read, and handed to resolveIDs with it: a
// binding made after it is not judged gone by that listing.
func (d *Driver) idSeq() uint64 {
	d.ids.mu.Lock()
	defer d.ids.mu.Unlock()
	return d.ids.seq
}

// HandleName is driver.HandleNamer: the multiplexer name of the session with a
// fixed id.
func (d *Driver) HandleName(id string) (string, bool) {
	d.ids.mu.Lock()
	defer d.ids.mu.Unlock()
	e, ok := d.ids.entries[id]
	return e.Name, ok
}

// SessionOfHandle is driver.HandleNamer's other direction. What is already
// known is answered from memory; a listing is made only for a name the
// multiplexer holds and no listing has served yet.
func (d *Driver) SessionOfHandle(ctx context.Context, name string) (string, time.Time, bool) {
	if name == "" || strings.ContainsAny(name, ":\r\n") || reservedSignInName(name) {
		return "", time.Time{}, false
	}
	find := func() (idEntry, bool) {
		var best idEntry
		for _, e := range d.ids.entries {
			if e.bound() && e.Name == name && e.Created.After(best.Created) {
				best = e
			}
		}
		return best, best.ID != ""
	}
	d.ids.mu.Lock()
	e, found := find()
	_, isID := d.ids.entries[name]
	plain := d.ids.listed[name] == name
	unused := !d.mintsIDs() && len(d.ids.entries) == 0
	d.ids.mu.Unlock()
	switch {
	case found:
		return e.ID, e.Created, true
	case isID || plain || unused:
		return "", time.Time{}, false
	}
	ctx, cancel := d.bounded(ctx)
	defer cancel()
	if names, _ := d.liveNames(ctx); !names[name] {
		return "", time.Time{}, false
	}
	// The listing is what gives a session not seen before its id.
	if _, err := d.enumerateRows(ctx, driver.PassProbe); err != nil && !isDefaultUnread(err) {
		return "", time.Time{}, false
	}
	d.ids.mu.Lock()
	defer d.ids.mu.Unlock()
	e, found = find()
	return e.ID, e.Created, found
}

// muxNameFor is the name to hand the multiplexer for the session addressed by
// id: the id itself unless it is a fixed one.
func (d *Driver) muxNameFor(id string) string {
	if name, ok := d.HandleName(id); ok && name != "" {
		return name
	}
	return id
}

// idForRun is the fixed id of the run the multiplexer calls name and started at
// created, when one is known.
func (d *Driver) idForRun(name string, created time.Time) (string, bool) {
	d.ids.mu.Lock()
	defer d.ids.mu.Unlock()
	for _, e := range d.ids.entries {
		if e.bound() && e.Name == name && e.Created.Unix() == created.Unix() {
			return e.ID, true
		}
	}
	return "", false
}

// idsTaken adds every fixed id to taken: no session may be given one as a name
// (muster #873).
func (d *Driver) idsTaken(taken map[string]bool) {
	d.ids.mu.Lock()
	defer d.ids.mu.Unlock()
	for id := range d.ids.entries {
		taken[id] = true
	}
}

// newIDLocked draws an id no entry holds and no name in names equals. Caller
// holds d.ids.mu.
func (d *Driver) newIDLocked(ctx context.Context, names map[string]bool) (string, error) {
	for range 8 {
		id, err := driver.NewSessionID()
		if err != nil {
			return "", err
		}
		if _, used := d.ids.entries[id]; used || names[id] || !driver.ClaimName(ctx, id) {
			continue
		}
		return id, nil
	}
	return "", fmt.Errorf("no free session id after 8 draws")
}

// reserveID gives a create its id before the session is asked for, so that a
// listing which already shows the session knows it by that id. id is empty for
// a first attempt, and the earlier attempt's own for a retry.
func (d *Driver) reserveID(ctx context.Context, id, name string) (string, error) {
	d.ids.mu.Lock()
	defer d.ids.mu.Unlock()
	if id == "" {
		var err error
		if id, err = d.newIDLocked(ctx, map[string]bool{name: true}); err != nil {
			return "", err
		}
	}
	if have, ok := d.ids.entries[id]; ok && have.bound() {
		return id, nil // a listing has already found this attempt's session
	}
	d.ids.entries[id] = idEntry{ID: id, Name: name, ReservedAt: d.now()}
	if err := d.saveIDsLocked(); err != nil {
		delete(d.ids.entries, id)
		return "", err
	}
	return id, nil
}

// releaseID drops the reservation of a create that started nothing. A binding a
// listing has made stays.
func (d *Driver) releaseID(id string) {
	d.ids.mu.Lock()
	defer d.ids.mu.Unlock()
	if e, ok := d.ids.entries[id]; ok && !e.bound() {
		delete(d.ids.entries, id)
		_ = d.saveIDsLocked()
	}
}

// renameID records the multiplexer's new name for a fixed id.
func (d *Driver) renameID(id, name string) {
	d.ids.mu.Lock()
	defer d.ids.mu.Unlock()
	if e, ok := d.ids.entries[id]; ok && e.Name != name {
		e.Name = name
		d.ids.entries[id] = e
		_ = d.saveIDsLocked()
	}
}

// idPass says what a resolution may change beyond the rows themselves.
type idPass struct {
	// adopt makes an id for a session this service did not start. Only a listing
	// of every session does: a read of one session declines instead.
	adopt bool
	// complete is a listing that covered every server, so an id whose run it
	// does not show is gone. seq is idSeq as of before that listing.
	complete bool
	seq      uint64
}

// resolveIDs turns listed rows, in place, from what the multiplexer calls each
// session into the address it is served under. wouldAdopt reports that a row has
// no id and would be given one by a listing that adopts.
func (d *Driver) resolveIDs(ctx context.Context, rows []paneRow, pass idPass) (wouldAdopt bool) {
	d.ids.mu.Lock()
	defer d.ids.mu.Unlock()
	if len(d.ids.entries) == 0 && !d.mintsIDs() && !slices.ContainsFunc(rows, func(r paneRow) bool { return r.optionID != "" }) {
		return false // nothing anywhere has a fixed id
	}

	byRun := func(r paneRow) string {
		for id, e := range d.ids.entries {
			if e.sameRun(r) {
				return id
			}
		}
		return ""
	}

	want := make([]string, len(rows))     // the id each row is to be served under
	mapped := make([]string, len(rows))   // the id this service's state gives its run
	conflict := make([]string, len(rows)) // why a row's copies are not believed
	missing := make([]bool, len(rows))    // the session's own copy is to be written
	var unknown []int
	for i, r := range rows {
		mapped[i] = byRun(r)
		switch opt := r.optionID; {
		case opt != "" && mapped[i] != "" && opt != mapped[i]:
			conflict[i] = fmt.Sprintf("the session carries the id %q and this service recorded %q for the same run, "+
				"so neither is served", opt, mapped[i])
		case opt != "":
			want[i] = opt
		case mapped[i] != "":
			want[i], missing[i] = mapped[i], true
		default:
			unknown = append(unknown, i)
		}
	}

	// A create whose session is now listed: its reservation holds this name.
	for _, i := range unknown {
		r := rows[i]
		for id, e := range d.ids.entries {
			if !e.bound() && e.Name == r.muxName() && !r.created.Before(e.ReservedAt.Truncate(time.Second)) &&
				r.created.Before(e.ReservedAt.Add(idReserveWindow)) && !slices.Contains(want, id) {
				want[i], missing[i] = id, true
				break
			}
		}
	}

	// One id on two runs: the run this service recorded it for keeps it, and
	// without one neither is believed.
	holders := map[string][]int{}
	for i, id := range want {
		if id != "" {
			holders[id] = append(holders[id], i)
		}
	}
	for id, at := range holders {
		if len(at) < 2 {
			continue
		}
		for _, i := range at {
			if mapped[i] != id {
				conflict[i] = fmt.Sprintf("more than one session carries the id %q", id)
				want[i], missing[i] = "", false
			}
		}
	}

	changed := false
	var minted []int
	var known func(paneRow) bool
	names := make(map[string]bool, len(rows))
	for _, r := range rows {
		names[r.muxName()] = true
	}
	for _, i := range unknown {
		r := rows[i]
		if want[i] != "" || conflict[i] != "" || r.managed || r.dead || !d.mintsIDs() {
			continue
		}
		if known == nil {
			known = d.recordedRuns()
		}
		if known(r) {
			continue // listed before it could be given one: its id stays its name
		}
		wouldAdopt = true
		if !pass.adopt {
			continue
		}
		id, err := d.newIDLocked(ctx, names)
		if err != nil {
			log.Printf("tmux: session %q could not be given an id: %s", r.muxName(), logtext.Text(err.Error(), logErrorMax))
			continue
		}
		want[i], missing[i] = id, true
		minted = append(minted, i)
		d.ids.entries[id] = idEntry{ID: id}
	}

	for i := range rows {
		id := want[i]
		if id == "" {
			if conflict[i] != "" {
				rows[i].idConflict = conflict[i]
			}
			continue
		}
		prior, had := d.ids.entries[id]
		next := idEntry{ID: id, seq: prior.seq}
		if had && prior.sameRun(rows[i]) && prior.Name == rows[i].muxName() && prior.Pane == rows[i].paneID {
			next = prior
		} else {
			next.bind(rows[i])
			d.ids.seq++
			next.seq = d.ids.seq
			d.ids.entries[id] = next
			changed = true
		}
		rows[i].name, rows[i].session, rows[i].needsIDOption = rows[i].muxName(), id, missing[i]
	}

	if pass.complete {
		d.ids.listed = make(map[string]string, len(rows))
		for _, r := range rows {
			d.ids.listed[r.muxName()] = r.session
		}
		listed := func(e idEntry) bool { return slices.ContainsFunc(rows, e.sameRun) }
		for id, e := range d.ids.entries {
			switch {
			case e.bound() && e.seq <= pass.seq && !listed(e):
			case !e.bound() && d.now().Sub(e.ReservedAt) > idReserveWindow:
			default:
				continue
			}
			delete(d.ids.entries, id)
			changed = true
		}
	}

	if changed {
		if err := d.saveIDsLocked(); err != nil {
			// An id that could not be saved is not shown: the session keeps its
			// name until one can.
			for _, i := range minted {
				delete(d.ids.entries, rows[i].session)
				rows[i].session, rows[i].name, rows[i].needsIDOption = rows[i].muxName(), "", false
			}
		}
	}
	return wouldAdopt
}

// recordedRuns answers whether the session records already hold a row's run,
// which is what says it was here before this listing. Records that cannot be
// read answer yes to everything: unknown is not "new".
func (d *Driver) recordedRuns() func(paneRow) bool {
	var f sessionsFile
	if _, err := d.store.Load(sessionsFileName, &f); err != nil {
		return func(paneRow) bool { return true }
	}
	byRun := indexByPaneCreated(f.Sessions)
	return func(r paneRow) bool {
		if _, ok := byRun[paneCreatedOf(r.paneID, r.created)]; ok {
			return true
		}
		rec, ok := f.Sessions[r.muxName()]
		return ok && (rec.Created.IsZero() || rec.Created.Unix() == r.created.Unix())
	}
}

// writeIDOption writes the session's own copy of its id. Best effort, like every
// other option: the copy in state still finds the session, and the next listing
// writes this one again.
func (d *Driver) writeIDOption(ctx context.Context, r paneRow) {
	target := r.sessionID
	if target == "" {
		target = r.muxName()
	}
	if tag := d.rowServer(r); tag != 0 {
		ctx = pinnedToServer(ctx, tag)
	}
	if _, err := d.run(ctx, d.bin, "set-option", "-t", target, sessionIDOption, r.session); err != nil {
		log.Printf("tmux: session %q: could not record its id on it: %s", r.muxName(), logtext.Text(err.Error(), logErrorMax))
	}
}

// withIDConflict replaces what a screen said about a session whose two copies of
// an id disagree: which session this is, is not proven (ADR 870).
func withIDConflict(st fleet.SessionState, why string) fleet.SessionState {
	out := fleet.InferredState(fleet.StatusUnknown, why, st.Since)
	out.ScreenDigest = st.ScreenDigest
	return out
}

// selectByName lets want, which is asked about addresses, pick panes among rows
// still carrying the multiplexer's names: the screens are read before the rows
// are resolved.
func (d *Driver) selectByName(want paneSelect) paneSelect {
	if want == nil {
		return nil
	}
	return func(r paneRow) bool {
		if id := d.peekID(r); id != "" {
			r.name, r.session = r.muxName(), id
		}
		return want(r)
	}
}

// peekID is the id a row will most likely be served under, changing nothing.
func (d *Driver) peekID(r paneRow) string {
	if r.optionID != "" {
		return r.optionID
	}
	d.ids.mu.Lock()
	defer d.ids.mu.Unlock()
	for id, e := range d.ids.entries {
		if e.sameRun(r) || !e.bound() && e.Name == r.muxName() {
			return id
		}
	}
	return ""
}

// answersTo reports whether the session a targeted read showed is the one id
// addresses. The row carries no pane, so a binding is matched by the
// multiplexer's session id, or by name and start time where it gave none.
func (d *Driver) answersTo(r paneRow, id string) bool {
	d.ids.mu.Lock()
	e, fixed := d.ids.entries[id]
	mapped := ""
	for other, o := range d.ids.entries {
		if o.bound() && o.Created.Unix() == r.created.Unix() &&
			(o.SessionID != "" && o.SessionID == r.sessionID || o.SessionID == "" && o.Name == r.session) {
			mapped = other
			break
		}
	}
	d.ids.mu.Unlock()
	switch {
	case fixed && e.bound():
		return mapped == id && (r.optionID == "" || r.optionID == id)
	case r.optionID != "":
		return r.optionID == id && (mapped == "" || mapped == id)
	case mapped != "" || r.session != id:
		return false
	case !d.mintsIDs():
		return true
	}
	// Making ids: only a session the records already hold keeps its name as
	// its id. Any other is left to a listing, which gives it one.
	rec, ok := d.loadRecords()[r.session]
	return ok && (rec.Created.IsZero() || rec.Created.Unix() == r.created.Unix())
}
