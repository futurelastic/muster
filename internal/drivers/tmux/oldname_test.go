package tmux

// muster #871: what this driver remembers about a session is about the RUN, not
// the name. When something outside this service renames a session, the memory
// must follow it to the new name, so the name it left answers "no such session"
// rather than `dead`.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/service"
	"github.com/futurelastic/muster/internal/telemetry"
)

// renameOutside changes a live session's name directly against the fake, the
// way a second actor on the machine — something this service does not own —
// would touch the real multiplexer. The pane and start time are unchanged, so
// it is the same run under a new name.
func renameOutside(f *fakeMux, from, to string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.sessions {
		if f.sessions[i].name == from {
			f.sessions[i].name = to
			return
		}
	}
}

// observedName reports whether the driver remembers a run by this name.
func observedName(d *Driver, name string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, ok := d.observed[name]
	return ok
}

// fakeHolds reports whether the fake multiplexer still has a live session under
// this name — used to prove a refused verb touched nothing.
func fakeHolds(f *fakeMux, name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.sessions {
		if s.name == name {
			return true
		}
	}
	return false
}

func TestAnOutsideRenameMovesTheDriversMemory(t *testing.T) {
	ctx := context.Background()
	f := twoSessions()
	d := newTestDriver(f)
	if _, err := d.List(ctx, testCaller, listAll()); err != nil {
		t.Fatal(err)
	}

	renameOutside(f, "beta", "delta")
	if _, err := d.List(ctx, testCaller, listAll()); err != nil {
		t.Fatal(err)
	}

	if observedName(d, "beta") {
		t.Error("the old name is still remembered after the runtime renamed the session")
	}
	if !observedName(d, "delta") {
		t.Error("the memory did not follow the session to the name the runtime now carries")
	}

	// The name the run left answers "no such session", never `dead`: nothing
	// here ever saw it end.
	if _, err := d.State(ctx, testCaller, fleet.SessionRef{Machine: "testbox", ID: "beta"}); !errors.Is(err, fleet.ErrNoSuchSession) {
		t.Errorf("reading the old name: want no-such-session, got %v", err)
	}
	// The name it carries now reads as the same live session.
	st, err := d.State(ctx, testCaller, fleet.SessionRef{Machine: "testbox", ID: "delta"})
	if err != nil {
		t.Fatalf("reading the new name: %v", err)
	}
	if st.Status == fleet.StatusDead {
		t.Errorf("the renamed session reads dead: %+v", st)
	}
}

// A drift repair renames a session the runtime reverted, and must carry the
// run's memory with it rather than dropping it: the session is the same one, so
// its age is its own. Checked with a clock that moves, so a reset `since` would
// be visible.
func TestADriftRepairKeepsTheRunsSince(t *testing.T) {
	ctx := context.Background()
	f := twoSessions()
	d := stateDriver(t, f, t.TempDir())
	started := time.Unix(1785600001, 0) // beta's own created time
	req := testCaller
	req.Expect.StartedAt = &started

	if _, err := d.List(ctx, testCaller, listAll()); err != nil {
		t.Fatal(err)
	}
	// Assert a name, so the listing below reads the runtime's revert as drift.
	if _, err := d.Rename(ctx, req, fleet.SessionRef{Machine: "testbox", ID: "beta"}, "delta"); err != nil {
		t.Fatalf("rename: %v", err)
	}
	before, err := d.State(ctx, testCaller, fleet.SessionRef{Machine: "testbox", ID: "delta"})
	if err != nil {
		t.Fatal(err)
	}
	if before.Since == nil {
		t.Fatal("setup: no since to carry")
	}

	d.now = func() time.Time { return time.Unix(1785760000, 0).Add(5 * time.Hour) }
	renameOutside(f, "delta", "beta")                             // a second actor reverts it
	if _, err := d.List(ctx, testCaller, listAll()); err != nil { // repairs, and must carry the memory
		t.Fatal(err)
	}

	if !observedName(d, "delta") {
		t.Error("the repair left the run unremembered under the name it put back")
	}
	after, err := d.State(ctx, testCaller, fleet.SessionRef{Machine: "testbox", ID: "delta"})
	if err != nil {
		t.Fatal(err)
	}
	if after.Since == nil || !after.Since.Equal(*before.Since) {
		t.Errorf("the drift repair reset since: %v then %v", before.Since, after.Since)
	}
}

// moveMovedNames acts only when the memory is unchanged since the note was
// taken. A note taken before the driver's own rename is stale by the time the
// listing ends, and must not undo that rename.
func TestAMoveIgnoresAStaleNote(t *testing.T) {
	d := newTestDriver(twoSessions())
	run := time.Unix(1785600001, 0)
	at := time.Unix(1785760000, 0)

	d.mu.Lock()
	d.observed["old"] = observation{pane: "%2", created: run, at: at}
	d.mu.Unlock()

	noted := d.noteNamesForMove()

	// The driver's own rename moves the memory while the listing is in flight.
	d.mu.Lock()
	moved := d.observed["old"]
	delete(d.observed, "old")
	moved.at = at.Add(time.Second)
	d.observed["new"] = moved
	d.mu.Unlock()

	// The listing then shows the run under yet another name.
	d.moveMovedNames(noted, []paneRow{{session: "other", paneID: "%2", created: run}})

	if observedName(d, "other") {
		t.Error("a stale note moved a renamed entry: the run's memory was clobbered")
	}
	if !observedName(d, "new") {
		t.Error("a stale note dropped the memory the driver's own rename had just written")
	}
}

// A note with no pane (a probe sighting alone) cannot be matched to a listed
// row, so it must not move.
func TestAMoveLeavesASightingWithNoPaneAlone(t *testing.T) {
	d := newTestDriver(twoSessions())
	run := time.Unix(1785600001, 0)

	d.mu.Lock()
	d.observed["old"] = observation{created: run} // no pane: a sighting, not a screen read
	d.mu.Unlock()

	d.moveMovedNames(d.noteNamesForMove(), []paneRow{{session: "new", paneID: "%2", created: run}})

	if !observedName(d, "old") {
		t.Error("a sighting with no pane was moved to a name it cannot be tied to")
	}
	if observedName(d, "new") {
		t.Error("a sighting with no pane was written over a run it does not identify")
	}
}

// A rename seen from OUTSIDE this service counts on the terminal runtime: the
// next listing folds it into the name history, so the name the session left
// reads the present id, a changing verb by that old name is refused, and once
// the run is gone the old name is no longer found (muster #871).
func TestOldName_OutsideRenameOnTheTerminalRuntime(t *testing.T) {
	const token = "t871-outside"
	f := twoSessions()
	d := countedDriver(f, telemetry.New())
	svc := service.New("testbox")
	if err := svc.RegisterLocalDriver("tmux", d); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(service.NewMux(svc, service.Config{Token: token, AllowLocalMutations: true}))
	t.Cleanup(srv.Close)

	// Fold the machine's sessions into the name history, then rename beta to
	// delta the way a second actor on the machine would touch the multiplexer.
	listSessions(t, srv, token)
	renameOutside(f, "beta", "delta")
	listSessions(t, srv, token)

	// The name beta left answers the present id, carrying the name it left.
	code, raw := getSession(t, srv, token, "beta")
	if code != http.StatusOK {
		t.Fatalf("GET beta = %d %s, want 200", code, raw)
	}
	var s fleet.Session
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatalf("decoding %s: %v", raw, err)
	}
	if s.ID != "delta" {
		t.Errorf("GET beta answered for %q, want delta", s.ID)
	}
	if len(s.PreviousNames) != 1 || s.PreviousNames[0] != "beta" {
		t.Errorf("GET beta previousNames = %v, want [beta]", s.PreviousNames)
	}
	if s.StartedAt == nil {
		t.Fatal("GET beta carried no startedAt")
	}

	// A changing verb by the old name is refused, and touches nothing.
	code, raw = deleteSession(t, srv, token, "beta")
	if code != http.StatusConflict {
		t.Fatalf("DELETE beta = %d %s, want 409 stale-name", code, raw)
	}
	if !fakeHolds(f, "delta") {
		t.Error("DELETE beta ended the session it was only warned about")
	}

	// Close by the present id, corroborated by the start time the read carried.
	started := url.QueryEscape(s.StartedAt.Format(time.RFC3339Nano))
	code, raw = deleteSession(t, srv, token, "delta?startedAt="+started)
	if code != http.StatusAccepted {
		t.Fatalf("DELETE delta = %d %s, want 202", code, raw)
	}

	// The runtime removes the session; the next listing folds that in. The fake
	// multiplexer's kill-session is a no-op, so the end is simulated the way
	// the other rigs do it.
	f.dropSession("delta")
	listSessions(t, srv, token)

	code, raw = getSession(t, srv, token, "beta")
	if code != http.StatusNotFound {
		t.Fatalf("GET beta after the close = %d %s, want 404 not_found", code, raw)
	}
}
