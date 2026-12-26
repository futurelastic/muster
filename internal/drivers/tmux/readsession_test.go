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
	"github.com/futurelastic/muster/internal/state"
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

// Section 2's trap: the second half of a read may rename a drifted session back
// to the name the caller asked about (#97). The first read's answer was built
// before that repair, so the read takes one more pass to find it — the one retry
// the one-pass bound allows, and no more.
func TestReadSession_NamePutBackIsLive(t *testing.T) {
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

	before := listings(f.callsSnapshot())
	read, err := d.ReadSession(ctx, testCaller, fleet.SessionRef{Machine: "testbox", ID: "delta"}, nil)
	if err != nil {
		t.Fatalf("ReadSession: %v", err)
	}
	if read.Session == nil || read.Session.ID != "delta" {
		t.Errorf("the drifted session was not repaired and re-read: %+v", read.Session)
	}
	if n := listings(f.callsSnapshot()) - before; n != 2 {
		t.Errorf("the trap cost %d listings, want exactly two (the read and its one retry)", n)
	}
}

// A session whose process ended and whose name a NEW run then took is answered
// as the new run, never as the old one: an id is recyclable (§5.4), and a read
// that carried the old run's age would hand a caller a session it never saw.
func TestReadSession_ReplacedUnderTheSameName(t *testing.T) {
	ctx := context.Background()
	f := twoSessions()
	d := countedDriver(f, telemetry.New())
	if _, err := d.List(ctx, testCaller, listAll()); err != nil {
		t.Fatal(err)
	}

	// beta's process is gone and a different run now holds the name: a new
	// pane, a new pid, a later start time.
	f.mu.Lock()
	for i := range f.sessions {
		if f.sessions[i].name == "beta" {
			f.sessions[i].paneID = "%9"
			f.sessions[i].pid = 999
			f.sessions[i].created = 1785600999
		}
	}
	f.captures["%9"] = idleFixtureFor("beta again")
	f.mu.Unlock()

	read, err := d.ReadSession(ctx, testCaller, betaRef(), nil)
	if err != nil {
		t.Fatalf("ReadSession: %v", err)
	}
	if read.Session == nil || read.Session.ID != "beta" {
		t.Fatalf("Session = %+v, want the new beta", read.Session)
	}
	if read.Session.StartedAt == nil || !read.Session.StartedAt.Equal(time.Unix(1785600999, 0)) {
		t.Errorf("the read answered the old run: StartedAt = %v, want the new run's start", read.Session.StartedAt)
	}
}

// A pane the runtime reused for a different run is not taken for the session
// that held it before: the old name reads `dead`, and the new run reads live
// with its own start time.
func TestReadSession_RecycledPane(t *testing.T) {
	ctx := context.Background()
	f := twoSessions()
	d := countedDriver(f, telemetry.New())
	if _, err := d.List(ctx, testCaller, listAll()); err != nil {
		t.Fatal(err)
	}

	// alpha💬's process ended and the runtime reused its pane for a new run
	// under a new name, with a different start time.
	f.mu.Lock()
	f.sessions[0] = fakeSession{name: "gamma", paneID: "%1", cwd: "/work/gamma", pid: 700, created: 1785600999, title: "2_1_220"}
	f.captures["%1"] = idleFixtureFor("gamma")
	f.mu.Unlock()

	// A listing sees the recycled pane; the old name must not be moved onto it.
	if _, err := d.List(ctx, testCaller, listAll()); err != nil {
		t.Fatal(err)
	}

	old, err := d.ReadSession(ctx, testCaller, fleet.SessionRef{Machine: "testbox", ID: "alpha💬"}, nil)
	if err != nil {
		t.Fatalf("the old name: %v", err)
	}
	if old.Session != nil {
		t.Errorf("the recycled pane was taken for the old session: %+v", old.Session)
	}
	if old.State.Status != fleet.StatusDead {
		t.Errorf("the old name = %+v, want dead", old.State)
	}

	fresh, err := d.ReadSession(ctx, testCaller, fleet.SessionRef{Machine: "testbox", ID: "gamma"}, nil)
	if err != nil {
		t.Fatalf("the new name: %v", err)
	}
	if fresh.Session == nil || fresh.Session.ID != "gamma" {
		t.Fatalf("the new name = %+v, want gamma", fresh.Session)
	}
	if fresh.Session.StartedAt == nil || !fresh.Session.StartedAt.Equal(time.Unix(1785600999, 0)) {
		t.Errorf("the new run inherited the old pane's age: StartedAt = %v", fresh.Session.StartedAt)
	}
}

// An absent id costs one pass and nothing else: the second half of a listing —
// the process-table read, the session-set write, the reap — is skipped, because
// no row and no record names the id.
func TestReadSession_AbsentSkipsTheListingBody(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	f := twoSessions()
	st, err := state.Open(dir)
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	psReads := 0
	d := New("testbox",
		withExec(f.exec),
		withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return time.Unix(1785760000, 0) }),
		WithState(st),
		WithProcessAgent(),
		withPSExec(func(ctx context.Context, name string, args ...string) ([]byte, error) {
			psReads++
			return nil, nil
		}),
	)
	if _, err := d.List(ctx, testCaller, listAll()); err != nil {
		t.Fatal(err)
	}
	// The full listing is the control: it wrote the session set and read the
	// process table, so a read that changed either would be visible.
	setAfterList := statMod(t, dir)
	if setAfterList.IsZero() {
		t.Fatal("setup: the full listing wrote no session set")
	}
	psAfterList := psReads
	if psAfterList == 0 {
		t.Fatal("setup: the full listing read no process table")
	}

	before := len(f.callsSnapshot())
	read, err := d.ReadSession(ctx, testCaller, fleet.SessionRef{Machine: "testbox", ID: "nobody"}, nil)
	if !errors.Is(err, fleet.ErrNoSuchSession) {
		t.Fatalf("err = %v, want ErrNoSuchSession", err)
	}
	if read.Session != nil {
		t.Errorf("Session = %+v, want none", read.Session)
	}
	calls := f.callsSnapshot()[before:]
	if n := listings(calls); n != 1 {
		t.Errorf("an absent read cost %d listings, want one", n)
	}
	for _, call := range calls {
		if call[0] == "kill-session" {
			t.Errorf("an absent read reaped a session: %v", call)
		}
	}
	if psReads != psAfterList {
		t.Errorf("an absent read read the process table: %d then %d", psAfterList, psReads)
	}
	if got := statMod(t, dir); !got.Equal(setAfterList) {
		t.Errorf("an absent read wrote the session set: %v then %v", setAfterList, got)
	}
	if exits := d.DrainExits(); len(exits) != 0 {
		t.Errorf("an absent read reaped %+v", exits)
	}
}
