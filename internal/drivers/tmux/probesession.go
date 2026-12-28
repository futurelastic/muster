package tmux

import (
	"context"
	"strconv"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// The cheap "do you hold this id" read (muster #728).
//
// A bare-id request on a machine with several local runtimes asks each of them
// before it is routed, and the answer used to cost a whole pane pass whose
// result was thrown away: every session listed, then the asked one's screen
// captured and classified. This asks about the one session and reads no screen.

var _ driver.SessionProber = (*Driver)(nil)

// ProbeSession is driver.SessionProber: one listing targeted at the session. It
// answers true only for a session a full listing would also carry. Every other
// outcome is false, and State is left to say which it was: absent, ended,
// renamed, a conversation id, or a multiplexer that could not be read.
func (d *Driver) ProbeSession(ctx context.Context, _ fleet.Request, ref fleet.SessionRef) bool {
	// ':' splits a target into session and window, and no session name holds
	// one, so such an id is left to State's exact comparison.
	if ref.ID == "" || strings.ContainsAny(ref.ID, ":\r\n") || reservedSignInName(ref.ID) {
		return false
	}
	ctx, cancel := d.bounded(ctx)
	defer cancel()

	sep := d.nonce() + "F"
	// The path goes last: it is the one field whose text nobody here chose.
	format := strings.Join([]string{"#{session_name}", "#{session_created}#{session_id}",
		"#{" + sessionIDOption + "}", "#{pane_current_path}"}, sep)
	// muster #873: a fixed id is not what the multiplexer calls the session.
	mux := d.muxNameFor(ref.ID)
	// "=name:" is exactly that session's current window, and the filter its
	// active pane: the one row a full listing carries for it.
	out, err := d.run(ctx, d.bin, "list-panes", "-t", "="+mux+":", "-f", "#{pane_active}", "-F", format)
	if err != nil {
		return false
	}
	f := strings.SplitN(strings.TrimRight(string(out), "\n"), sep, 4)
	if len(f) != 4 || f[0] != mux {
		return false
	}
	createdText, idDigits, _ := strings.Cut(f[1], "$")
	created, err := strconv.ParseInt(createdText, 10, 64)
	if err != nil {
		return false
	}
	// muster #873: true only for the session whose address this is. One that a
	// listing would give an id first is left to State, which lists.
	row := paneRow{session: f[0], created: time.Unix(created, 0), cwd: f[3]}
	if idDigits != "" {
		row.sessionID = "$" + idDigits
	}
	if driver.ValidSessionID(f[2]) {
		row.optionID = f[2]
	}
	if !d.answersTo(row, ref.ID) {
		return false
	}
	d.noteSighting(ref.ID, row.created, row.cwd)
	return true
}

// noteSighting records that the multiplexer was seen holding id, by a read that
// did not look at its screen.
//
// The record is what later makes an ended session read `dead` rather than "no
// such session", and what Close and Rename corroborate against when the caller
// sends no start time. A record with no status is such a sighting: it says which
// session this is and nothing about what it was doing, so whatever reads a
// status or a screen treats it as no observation. A session already observed
// keeps what was seen on its screen; a different session under the same name
// starts again.
func (d *Driver) noteSighting(id string, created time.Time, cwd string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.noteRunLocked(id, created, cwd)
}

// noteRunLocked makes what is remembered under id describe the run that started
// at created. The same run keeps what was seen of it; anything remembered of
// another run under the name is dropped, so none of it (its status and since,
// its screen's age, its prompt) is read as the new session's (muster #771).
// Every read calls this before it reads the memory. Caller holds d.mu.
func (d *Driver) noteRunLocked(id string, created time.Time, cwd string) {
	if prior, ok := d.observed[id]; ok && prior.created.Equal(created) {
		prior.cwd = cwd
		d.observed[id] = prior
		return
	}
	d.observed[id] = observation{created: created, cwd: cwd, at: d.now()}
}
