package tmux

// muster #876: one read answers a whole address — is this id live, and what are
// the other ids the caller is holding — in at most one pane pass. These pin the
// pass count and the three absences a caller can be told apart: `dead` for a run
// this process saw end, `no such session` for one it never had, and the run that
// kept going under a name this service did not choose.

import (
	"context"
	"errors"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/telemetry"
)

func alsoHas(read driver.SessionRead, id string) bool {
	for _, s := range read.Also {
		if s.ID == id {
			return true
		}
	}
	return false
}

// One read of a live session is one listing, filed under "state", capturing only
// the pane asked about.
func TestReadingASessionByIDCostsOneListing(t *testing.T) {
	f := threeSessions()
	reg := telemetry.New()
	d := countedDriver(f, reg)

	read, err := d.ReadSession(context.Background(), testCaller, betaRef(), nil)
	if err != nil {
		t.Fatalf("ReadSession: %v", err)
	}
	if read.Session == nil || read.Session.ID != "beta" {
		t.Fatalf("Session = %+v, want beta", read.Session)
	}
	if read.Session.State.Status == fleet.StatusDead {
		t.Errorf("a live session read dead: %+v", read.Session.State)
	}

	calls := f.callsSnapshot()
	if n := listings(calls); n != 1 {
		t.Errorf("listings = %d, want one", n)
	}
	byReason, _ := passesOf(t, reg)
	if got := byReason["state"]; got.passes != 1 || got.panes != 1 {
		t.Errorf("state pass = %+v, want one pass reading beta's pane alone", got)
	}
}

// The ids the caller is holding come back in the same pass, live ones only.
func TestAReadAlsoAnswersTheOtherIdsInOnePass(t *testing.T) {
	f := threeSessions()
	d := countedDriver(f, telemetry.New())

	read, err := d.ReadSession(context.Background(), testCaller, betaRef(),
		[]string{"alpha💬", "gamma", "nobody"})
	if err != nil {
		t.Fatalf("ReadSession: %v", err)
	}
	if read.Session == nil || read.Session.ID != "beta" {
		t.Fatalf("Session = %+v, want beta", read.Session)
	}
	if !alsoHas(read, "alpha💬") || !alsoHas(read, "gamma") {
		t.Errorf("Also = %+v, want alpha💬 and gamma", read.Also)
	}
	if alsoHas(read, "nobody") {
		t.Errorf("Also carries a session that is not live: %+v", read.Also)
	}
	if n := listings(f.callsSnapshot()); n != 1 {
		t.Errorf("listings = %d, want one shared by every id", n)
	}
}

// An id this process watched end reads `dead`, naming where it was — never
// "no such session", and never a second pass.
func TestAnEndedSessionReadsDeadFromOneListing(t *testing.T) {
	f := twoSessions()
	d := countedDriver(f, telemetry.New())
	ctx := context.Background()
	if _, err := d.List(ctx, testCaller, listAll()); err != nil {
		t.Fatal(err)
	}

	f.mu.Lock()
	f.sessions = f.sessions[:1] // beta's process is gone
	f.mu.Unlock()

	before := len(f.callsSnapshot())
	read, err := d.ReadSession(ctx, testCaller, betaRef(), nil)
	if err != nil {
		t.Fatalf("ReadSession: %v", err)
	}
	if read.Session != nil {
		t.Errorf("Session = %+v, want none", read.Session)
	}
	if read.State.Status != fleet.StatusDead {
		t.Errorf("state = %+v, want dead", read.State)
	}

	calls := f.callsSnapshot()[before:]
	if n := listings(calls); n != 1 {
		t.Errorf("an ended session cost %d listings, want one", n)
	}
}

// An id this machine has never had is one pass and a plain not-found — the
// absence a caller can safely retry.
func TestAnUnknownIDCostsOneListingAndIsNoSuchSession(t *testing.T) {
	f := twoSessions()
	d := countedDriver(f, telemetry.New())

	read, err := d.ReadSession(context.Background(), testCaller,
		fleet.SessionRef{Machine: "testbox", ID: "nobody"}, nil)
	if !errors.Is(err, fleet.ErrNoSuchSession) {
		t.Fatalf("err = %v, want ErrNoSuchSession", err)
	}
	if read.Session != nil {
		t.Errorf("Session = %+v, want none", read.Session)
	}
	if n := listings(f.callsSnapshot()); n != 1 {
		t.Errorf("an unknown id cost %d listings, want one", n)
	}
}

// A name an outside actor moved a run away from answers "no such session",
// while the run's new name answers live: the two reads never disagree about
// what the old name means (#871 and #876 together).
func TestAnOldNameReadsNoSuchSessionWhileTheNewNameIsLive(t *testing.T) {
	f := twoSessions()
	d := countedDriver(f, telemetry.New())
	ctx := context.Background()
	if _, err := d.List(ctx, testCaller, listAll()); err != nil {
		t.Fatal(err)
	}

	renameOutside(f, "beta", "delta")

	old, err := d.ReadSession(ctx, testCaller, betaRef(), nil)
	if !errors.Is(err, fleet.ErrNoSuchSession) {
		t.Fatalf("the old name: err = %v, want ErrNoSuchSession", err)
	}
	if old.Session != nil {
		t.Errorf("the old name resolved to a session: %+v", old.Session)
	}

	fresh, err := d.ReadSession(ctx, testCaller,
		fleet.SessionRef{Machine: "testbox", ID: "delta"}, nil)
	if err != nil {
		t.Fatalf("the new name: %v", err)
	}
	if fresh.Session == nil || fresh.Session.ID != "delta" {
		t.Errorf("the new name = %+v, want the live run", fresh.Session)
	}
}

// The second half of a read may rename a drifted session back to the name the
// caller asked about (#97). The first read's answer was built before that
// repair, so the read takes one more pass to find it — the one retry the one-pass
// bound allows.
func TestAReadRepairsADriftAndStillFindsTheSession(t *testing.T) {
	ctx := context.Background()
	f := twoSessions()
	d := stateDriver(t, f, t.TempDir())
	started := time.Unix(1785600001, 0) // beta's own created time
	req := testCaller
	req.Expect.StartedAt = &started

	if _, err := d.List(ctx, testCaller, listAll()); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Rename(ctx, req, betaRef(), "delta"); err != nil {
		t.Fatalf("rename: %v", err)
	}
	// A second actor moves the run off the name this service asked for.
	renameOutside(f, "delta", "zeta")

	read, err := d.ReadSession(ctx, testCaller, fleet.SessionRef{Machine: "testbox", ID: "delta"}, nil)
	if err != nil {
		t.Fatalf("ReadSession: %v", err)
	}
	if read.Session == nil || read.Session.ID != "delta" {
		t.Errorf("the drifted session was not repaired and re-read: %+v", read.Session)
	}
}
