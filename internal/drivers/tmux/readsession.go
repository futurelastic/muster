package tmux

import (
	"context"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

var _ driver.SessionReader = (*Driver)(nil)

// ReadSession answers, in at most one pane pass, whether one session is live
// and what the other ids asked for are (muster #876). It is the terminal
// runtime's driver.SessionReader: a caller that used to List and then State
// gets both answers from the same enumeration, and an id this machine has
// never had costs no second pass.
//
// The ids asked about are ref.ID plus also. A row carrying ref.ID is the
// session, whole. No row and no memory of the run is a plain not-found; a run
// this process saw before and no longer sees is `dead` — both from
// absentAnswer, the same ending State uses, so the two reads cannot disagree.
func (d *Driver) ReadSession(ctx context.Context, req fleet.Request, ref fleet.SessionRef, also []string) (driver.SessionRead, error) {
	ctx, cancel := d.bounded(ctx)
	defer cancel()
	return d.readSession(ctx, ref, also, true)
}

// readSession is ReadSession's body. allowRetry is false on the one retry the
// #876 trap may take, so the recursion is bounded to a single extra pass.
func (d *Driver) readSession(ctx context.Context, ref fleet.SessionRef, also []string, allowRetry bool) (driver.SessionRead, error) {
	ids := idsToRead(ref.ID, also)
	want := selectSessions(ids)
	seed := d.beginListing(ctx, driver.PassState, want)
	if seed.err != nil {
		// The listing itself failed: no answer either way, and the caller must
		// not read absence into it (§5.7).
		return driver.SessionRead{}, seed.err
	}

	// Nothing to read: no row names one of the ids and no record (as of the
	// start of this read) names one, so there is no second half to run — no
	// reap, no sweep, no record read, no process table, no session-set write.
	// This is the path that makes an absent id cost one pass instead of three.
	if !rowsNameAny(seed.rows, ids) && !recordsNameAny(seed.before, ids) {
		if seed.unread != nil {
			// The default server was not read and could hold the id: not
			// absence (foundDespiteUnread, #857).
			return driver.SessionRead{}, seed.unread
		}
		st, err := d.absentAnswer(ctx, seed.rows, ref.ID)
		return driver.SessionRead{State: st}, err
	}

	col, _, reasserted, err := d.finishListing(ctx, driver.ListFilter{}, want, seed)
	if err != nil {
		return driver.SessionRead{}, err
	}
	read := collectRead(col, ref.ID, also)

	// The second half may itself have renamed a drifted session back to ref.ID
	// (reassertNames). A read taken before that repair would answer `dead` for
	// a live session; the runtime holds it then, so one more pass still meets
	// the #876 bound.
	if read.Session == nil && allowRetry && containsString(reasserted, ref.ID) {
		return d.readSession(ctx, ref, also, false)
	}

	if read.Session != nil {
		d.fillOpenTasks(ctx, read.Session, seed.rows) // muster #963
		return read, nil
	}
	if seed.unread != nil {
		// Not in the rows and the default server was unread: it may be there.
		return driver.SessionRead{Also: read.Also}, foundDespiteUnread(seed.rows, ref.ID, seed.unread)
	}
	st, err := d.absentAnswer(ctx, seed.rows, ref.ID)
	read.State = st
	return read, err
}

// selectSessions selects the panes named by one of ids.
func selectSessions(ids []string) paneSelect {
	set := make(map[string]bool, len(ids))
	for _, id := range ids {
		set[id] = true
	}
	return func(r paneRow) bool { return set[r.session] }
}

// collectRead splits the sessions a read built into the one asked for by id
// (Session) and the ones asked for in also (Also, live rows only).
func collectRead(col fleet.Collection[fleet.Session], id string, also []string) driver.SessionRead {
	var read driver.SessionRead
	for _, s := range col.Items() {
		switch {
		case s.ID == id:
			cp := s
			read.Session = &cp
		case containsString(also, s.ID):
			read.Also = append(read.Also, s)
		}
	}
	return read
}

// idsToRead is ref.ID first, then the also ids, without duplicates.
func idsToRead(id string, also []string) []string {
	out := make([]string, 0, len(also)+1)
	out = append(out, id)
	seen := map[string]bool{id: true}
	for _, a := range also {
		if a == "" || seen[a] {
			continue
		}
		seen[a] = true
		out = append(out, a)
	}
	return out
}

func rowsNameAny(rows []paneRow, ids []string) bool {
	for _, r := range rows {
		if containsString(ids, r.session) {
			return true
		}
	}
	return false
}

func recordsNameAny(records map[string]sessionRecord, ids []string) bool {
	for _, id := range ids {
		if _, ok := records[id]; ok {
			return true
		}
	}
	return false
}
