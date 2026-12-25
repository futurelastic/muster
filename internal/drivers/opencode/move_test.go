package opencode

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// muster #770, point 3a: a 2.x server answers `/api/info` BEFORE it has finished
// moving a 1.x history into its own store, and until that move completes a session
// that was just moved reads as not found (a measured 78 s window). So the
// readiness wait reads the experimental migration route and only calls the server
// ready once that route stops saying the move is still running. These drive
// waitReadyWire against stand-ins that control the migration route, so the whole
// wait runs with no real binary.

// migrationStandIn is a 2.x server whose `/api/info` is always 200 and reports the
// version the wait checks, and whose migration route answers as the test directs.
func migrationStandIn(t *testing.T, migration http.HandlerFunc) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/info", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"version":"2.6.6"}`))
	})
	mux.HandleFunc(migrationRoute, migration)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func migrationJSON(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(body))
}

// The wait is not ready while the route says the move is running, and is ready
// the moment it stops.
func TestWaitReadyWire_2xWaitsForTheMove(t *testing.T) {
	var calls atomic.Int32
	srv := migrationStandIn(t, func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) <= 3 {
			migrationJSON(w, `{"status":"running"}`)
			return
		}
		migrationJSON(w, `{"status":"completed"}`)
	})

	shortenReady(t, 5*time.Second)
	start := time.Now()
	if err := waitReadyWire(context.Background(), srv.URL, "u", "p", wire2, "2.6.6", make(chan struct{})); err != nil {
		t.Fatalf("waitReadyWire = %v, want ready once the move completed", err)
	}
	if got := calls.Load(); got < 4 {
		t.Errorf("migration route read %d times, want at least 4: the wait returned before the move completed", got)
	}
	if took := time.Since(start); took < 3*readyPollInterval {
		t.Errorf("took %v, want the wait to have polled while the move ran", took)
	}
}

// A `{data: ...}` wrapper around the status is read the same as a bare one.
func TestWaitReadyWire_2xReadsAWrappedStatus(t *testing.T) {
	var calls atomic.Int32
	srv := migrationStandIn(t, func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) <= 2 {
			migrationJSON(w, `{"data":{"status":"running"}}`)
			return
		}
		migrationJSON(w, `{"data":{"status":"completed"}}`)
	})

	shortenReady(t, 5*time.Second)
	if err := waitReadyWire(context.Background(), srv.URL, "u", "p", wire2, "2.6.6", make(chan struct{})); err != nil {
		t.Fatalf("waitReadyWire = %v, want ready once the wrapped move completed", err)
	}
	if got := calls.Load(); got < 3 {
		t.Errorf("migration route read %d times, want at least 3: a wrapped status was not read", got)
	}
}

// The route is experimental: a 404 must not hold a start.
func TestWaitReadyWire_2xReadyWhenTheRouteIsAbsent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/info" {
			migrationJSON(w, `{"version":"2.6.6"}`)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)

	shortenReady(t, 2*time.Second)
	start := time.Now()
	if err := waitReadyWire(context.Background(), srv.URL, "u", "p", wire2, "2.6.6", make(chan struct{})); err != nil {
		t.Fatalf("waitReadyWire = %v, want ready: an experimental route's 404 must not hold a start", err)
	}
	if took := time.Since(start); took > time.Second {
		t.Errorf("took %v, want ready at once with the route absent", took)
	}
}

// Any other status or body is ready too: only an explicit "running" holds a start.
func TestWaitReadyWire_2xReadyOnOtherAnswers(t *testing.T) {
	cases := []struct {
		name   string
		answer http.HandlerFunc
	}{
		{"a non-200", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}},
		{"another status word", func(w http.ResponseWriter, _ *http.Request) {
			migrationJSON(w, `{"status":"completed"}`)
		}},
		{"a body of another shape", func(w http.ResponseWriter, _ *http.Request) {
			migrationJSON(w, `[1,2,3]`)
		}},
		{"an empty body", func(w http.ResponseWriter, _ *http.Request) {}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := migrationStandIn(t, tc.answer)
			shortenReady(t, 2*time.Second)
			start := time.Now()
			if err := waitReadyWire(context.Background(), srv.URL, "u", "p", wire2, "2.6.6", make(chan struct{})); err != nil {
				t.Fatalf("waitReadyWire = %v, want ready", err)
			}
			if took := time.Since(start); took > time.Second {
				t.Errorf("took %v, want ready at once", took)
			}
		})
	}
}

// A route that never answers keeps the wait polling rather than deciding on a
// failure to reach it; the readiness budget still ends it, named as the budget.
func TestWaitReadyWire_2xKeepsPollingWhileTheRouteIsUnreachable(t *testing.T) {
	srv := migrationStandIn(t, func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done() // never answers
	})

	shortenReady(t, 400*time.Millisecond)
	err := waitReadyWire(context.Background(), srv.URL, "u", "p", wire2, "2.6.6", make(chan struct{}))
	st := stepTimeoutOf(t, err)
	if st.Step != stepReady {
		t.Errorf("step = %q, want the readiness wait", st.Step)
	}
}

// A 1.x wait never reads the migration route: the move is a 2.x concern.
func TestWaitReadyWire_1xNeverReadsTheMigrationRoute(t *testing.T) {
	var migrationHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/session" {
			migrationJSON(w, `[]`)
			return
		}
		migrationHits.Add(1)
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)

	shortenReady(t, 2*time.Second)
	if err := waitReadyWire(context.Background(), srv.URL, "u", "p", wire1, "", make(chan struct{})); err != nil {
		t.Fatalf("waitReadyWire = %v, want ready on the 1.x session list", err)
	}
	if got := migrationHits.Load(); got != 0 {
		t.Errorf("a 1.x wait read the migration route %d times, want none", got)
	}
}

// migrationStatus reads either wrapper, and reads an unrecognised body as "".
func TestMigrationStatus(t *testing.T) {
	cases := map[string]string{
		`{"status":"running"}`:            "running",
		`{"data":{"status":"running"}}`:   "running",
		`{"status":"completed"}`:          "completed",
		`{"data":{"status":"completed"}}`: "completed",
		`[1,2,3]`:                         "",
		`{}`:                              "",
		``:                                "",
		`not json`:                        "",
	}
	for body, want := range cases {
		if got := migrationStatus([]byte(body)); got != want {
			t.Errorf("migrationStatus(%q) = %q, want %q", body, got, want)
		}
	}
}

// ---- muster #770, point 3b: the move's budget and lifecycle ----------------
//
// These drive the move machinery without a runtime: moveBudget and the pure
// sizers are exercised directly, and the detached start is stood in for through
// the moveStart seam. A full 2.x relaunch is not needed, which is what makes
// them run in this sandbox (the fake runtime serves only 1.x routes).

// moveDriver is a driver whose runtime speaks 2.x — so a 1.x record is a move —
// with a deadline small enough that any real history exceeds it.
func moveDriver(t *testing.T, extra ...Option) *Driver {
	t.Helper()
	opts := append([]Option{withSharedWire2(), WithDeadline(1)}, extra...)
	d, err := newDriverWithOptions(t, newFakeServer(t), opts...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return d
}

// moveHistory makes a session directory holding a 1.x-store database of size
// bytes (sparse), and returns the directory.
func moveHistory(t *testing.T, size int64) string {
	t.Helper()
	dir := t.TempDir()
	dst := filepath.Join(scopedEnv(dir)["XDG_DATA_HOME"], "opencode")
	if err := os.MkdirAll(dst, 0o700); err != nil {
		t.Fatal(err)
	}
	if size > 0 {
		f, err := os.Create(filepath.Join(dst, "opencode.db"))
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Truncate(size); err != nil {
			t.Fatal(err)
		}
		_ = f.Close()
	}
	return dir
}

func TestHistoryBytes(t *testing.T) {
	if got := historyBytes(""); got != 0 {
		t.Errorf("historyBytes(\"\") = %d, want 0", got)
	}
	if got := historyBytes(t.TempDir()); got != 0 {
		t.Errorf("historyBytes(empty dir) = %d, want 0", got)
	}

	dir := moveHistory(t, 1234)
	dst := filepath.Join(scopedEnv(dir)["XDG_DATA_HOME"], "opencode")
	if err := os.WriteFile(filepath.Join(dst, "opencode.db-wal"), make([]byte, 66), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, want := historyBytes(dir), int64(1234+66); got != want {
		t.Errorf("historyBytes = %d, want %d (db and wal)", got, want)
	}

	// A directory named opencode.db is not a database and is not counted.
	dir2 := moveHistory(t, 0)
	dst2 := filepath.Join(scopedEnv(dir2)["XDG_DATA_HOME"], "opencode")
	if err := os.Mkdir(filepath.Join(dst2, "opencode.db"), 0o700); err != nil {
		t.Fatal(err)
	}
	if got := historyBytes(dir2); got != 0 {
		t.Errorf("historyBytes with a directory named opencode.db = %d, want 0", got)
	}
}

func TestMoveBound(t *testing.T) {
	old := moveRateBytesPerSec
	t.Cleanup(func() { moveRateBytesPerSec = old })
	moveRateBytesPerSec = defaultMoveRateBytesPerSec

	if got := moveBound(0); got != 0 {
		t.Errorf("moveBound(0) = %v, want 0", got)
	}
	if got := moveBound(defaultMoveRateBytesPerSec); got != time.Second {
		t.Errorf("moveBound(rate) = %v, want 1s", got)
	}
	if got, want := moveBound(2*defaultMoveRateBytesPerSec+defaultMoveRateBytesPerSec/2), 2*time.Second+time.Second/2; got != want {
		t.Errorf("moveBound = %v, want %v", got, want)
	}
	// A history whose budget would run past moveCap is capped at it.
	if got := moveBound(int64(3) << 30); got != moveCap {
		t.Errorf("moveBound(3 GiB) = %v, want the cap %v", got, moveCap)
	}
	// A rate of zero or less falls back to the default rather than dividing by it.
	moveRateBytesPerSec = 0
	if got := moveBound(defaultMoveRateBytesPerSec); got != time.Second {
		t.Errorf("moveBound with a zero rate = %v, want 1s (the default rate)", got)
	}
}

func TestMoveBudget(t *testing.T) {
	ctx := context.Background()
	d := moveDriver(t)
	dir := moveHistory(t, 1<<20) // 1 MiB: a move at 1 ms of deadline
	rec := &sessionRecord{ID: "ses_move", Dir: dir, Wire: wire1RecordName}

	bound, size, moving := d.moveBudget(ctx, rec)
	if !moving {
		t.Fatalf("a 1.x record on a 2.x runtime with a history was not read as a move")
	}
	if size != 1<<20 {
		t.Errorf("size = %d, want %d", size, 1<<20)
	}
	if want := moveBound(1 << 20); bound != want {
		t.Errorf("bound = %v, want %v", bound, want)
	}

	cases := []struct {
		name string
		rec  *sessionRecord
		d    *Driver
	}{
		{"a 2.x record", &sessionRecord{ID: "x", Dir: dir, Wire: wire2RecordName}, d},
		{"an empty history", &sessionRecord{ID: "x", Dir: t.TempDir(), Wire: wire1RecordName}, d},
		{"no record", nil, d},
		{"a budget within the deadline", rec, moveDriver(t, WithDeadline(int64(moveBound(1<<20)/time.Millisecond)+1000))},
		{"a 1.x runtime", rec, func() *Driver {
			d3, err := newDriverWithOptions(t, newFakeServer(t), WithDeadline(1)) // no withSharedWire2
			if err != nil {
				t.Fatal(err)
			}
			return d3
		}()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, m := tc.d.moveBudget(ctx, tc.rec); m {
				t.Errorf("%s was read as a move, want not", tc.name)
			}
		})
	}
}

func TestMoveSlots(t *testing.T) {
	d := moveDriver(t)
	sem := d.moveSlots()
	if cap(sem) < 1 {
		t.Fatalf("moveSlots cap = %d, want at least 1", cap(sem))
	}
	if sem != d.moveSlots() {
		t.Error("moveSlots built a new channel on the second call")
	}
	if want := d.resumeSlots(); want >= 1 && cap(sem) != want {
		t.Errorf("moveSlots cap = %d, want the resume slots %d", cap(sem), want)
	}
}

func TestNoteMoving(t *testing.T) {
	d := moveDriver(t)
	srv := &server{}
	d.noteMoving(srv, 1234)
	if n := srv.park.Load(); n == nil || n.moving != 1234 {
		t.Errorf("noteMoving: %+v, want moving 1234", n)
	}
	d.noteReviveFailure(srv, "boom")
	if n := srv.park.Load(); n == nil || n.moving != 0 || n.reviveErr != "boom" {
		t.Errorf("noteReviveFailure = %+v, want moving cleared and the cause kept", n)
	}
}

// A move's finish runs and the entry is forgotten, so a waiter is never left
// hanging; a repeat joins the move under way.
func TestMove_FinishRunsAndTheMoveIsForgotten(t *testing.T) {
	d := moveDriver(t)
	d.markSeen("ses_a", knownSession{name: "a", startedAt: time.Now()})
	started, release := make(chan struct{}), make(chan struct{})
	d.moveStart = func(ctx context.Context, _ *sessionRecord, _ map[string]string) (*server, *fleet.TurnEnd, error) {
		close(started)
		select {
		case <-release:
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
		return &server{}, nil, nil
	}

	finished := make(chan error, 1)
	m := d.startMove(&sessionRecord{ID: "ses_a"}, nil, time.Minute, 4096, func(_ *server, _ *fleet.TurnEnd, err error) {
		finished <- err
	})
	if m == nil {
		t.Fatal("startMove returned nil")
	}
	<-started
	if m2 := d.startMove(&sessionRecord{ID: "ses_a"}, nil, time.Minute, 4096, func(*server, *fleet.TurnEnd, error) {}); m2 != m {
		t.Error("a repeat startMove did not join the move under way")
	}
	if d.moveFor("ses_a") != m {
		t.Error("moveFor did not find the move under way")
	}
	close(release)
	if out := waitMove(context.Background(), m); out.err != nil || out.timedOut {
		t.Fatalf("waitMove = %+v, want the move's own answer", out)
	}
	if err := <-finished; err != nil {
		t.Errorf("finish got %v, want nil", err)
	}
	if d.moveFor("ses_a") != nil {
		t.Error("the move was not forgotten after it settled")
	}
}

// A cancelled move still runs its finish (with a cancelled error) and is
// forgotten, so a close or a shutdown is never left waiting.
func TestMove_CancelledMoveStillFinishes(t *testing.T) {
	d := moveDriver(t)
	d.markSeen("ses_b", knownSession{name: "b", startedAt: time.Now()})
	d.moveStart = func(ctx context.Context, _ *sessionRecord, _ map[string]string) (*server, *fleet.TurnEnd, error) {
		<-ctx.Done()
		return nil, nil, ctx.Err()
	}
	finished := make(chan error, 1)
	if m := d.startMove(&sessionRecord{ID: "ses_b"}, nil, time.Minute, 4096, func(_ *server, _ *fleet.TurnEnd, err error) {
		finished <- err
	}); m == nil {
		t.Fatal("startMove returned nil")
	}
	d.cancelMoves()
	select {
	case err := <-finished:
		if !moveCancelled(err) {
			t.Errorf("finish got %v, want a cancelled move", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the cancelled move never finished")
	}
	if d.moveFor("ses_b") != nil {
		t.Error("the cancelled move was not forgotten")
	}
}

// A waiter whose own context ends first is told timedOut and reads nothing else.
func TestMove_WaitTimeoutDoesNotReadTheMove(t *testing.T) {
	d := moveDriver(t)
	d.markSeen("ses_c", knownSession{name: "c", startedAt: time.Now()})
	release := make(chan struct{})
	d.moveStart = func(_ context.Context, _ *sessionRecord, _ map[string]string) (*server, *fleet.TurnEnd, error) {
		<-release
		return &server{}, nil, nil
	}
	m := d.startMove(&sessionRecord{ID: "ses_c"}, nil, time.Minute, 4096, func(*server, *fleet.TurnEnd, error) {})
	if m == nil {
		t.Fatal("startMove returned nil")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if out := waitMove(ctx, m); !out.timedOut {
		t.Errorf("waitMove = %+v, want timedOut", out)
	}
	close(release)
	<-m.done
}

// startMove refuses once the driver is shutting down, so no move outlives it.
func TestMove_NoMoveAfterShutdown(t *testing.T) {
	d := moveDriver(t)
	d.mu.Lock()
	d.closed = true
	d.mu.Unlock()
	if m := d.startMove(&sessionRecord{ID: "ses_z"}, nil, time.Minute, 4096, func(*server, *fleet.TurnEnd, error) {}); m != nil {
		t.Error("startMove returned a move after the driver was closed")
	}
}

func TestCloseNamesMove(t *testing.T) {
	d := moveDriver(t)
	at := time.Now().Truncate(time.Second)
	d.markSeen("ses_d", knownSession{name: "d", startedAt: at})

	if !d.closeNamesMove(fleet.Request{}, fleet.SessionRef{ID: "ses_d"}) {
		t.Error("a close that named no start time did not name the move")
	}
	if !d.closeNamesMove(fleet.Request{Expect: fleet.Expectation{StartedAt: &at}}, fleet.SessionRef{ID: "ses_d"}) {
		t.Error("a close naming the session's own start time did not name the move")
	}
	other := at.Add(time.Hour)
	if d.closeNamesMove(fleet.Request{Expect: fleet.Expectation{StartedAt: &other}}, fleet.SessionRef{ID: "ses_d"}) {
		t.Error("a close naming another session's start time named this move")
	}
	if !d.closeNamesMove(fleet.Request{Expect: fleet.Expectation{StartedAt: &other}}, fleet.SessionRef{ID: "ses_unknown"}) {
		t.Error("a close of a session the driver does not hold did not name the move")
	}
}
