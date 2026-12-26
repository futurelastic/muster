package tmux

// muster #871: what this driver remembers about a session is about the RUN, not
// the name. When something outside this service renames a session, the memory
// must follow it to the new name, so the name it left answers "no such session"
// rather than `dead`.

import (
	"context"
	"errors"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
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
