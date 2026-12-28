package opencode

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/sessionenv"
)

// muster #999: the list is at most a day old. The refresh is a server of the
// service's own that has just fetched a catalog; the stand-in leaves the same
// evidence the runtime does (fakeFetchCatalog), and `.fake-no-fetch` in the
// session root makes the refresh's own server one that could not.

// catalogOften refreshes over and over, so a test sees several in a second.
var catalogOften = withCatalogSchedule(50*time.Millisecond, 50*time.Millisecond, 10*time.Millisecond, 500*time.Millisecond)

func catalogAge(t *testing.T, state string) CatalogAge {
	t.Helper()
	age, err := ReadCatalogAge(state)
	if err != nil || age == nil {
		t.Fatalf("ReadCatalogAge: %v, %v", age, err)
	}
	return *age
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func linesSaying(sink *parkLog, want string) int {
	sink.mu.Lock()
	defer sink.mu.Unlock()
	n := 0
	for _, line := range sink.lines {
		if strings.Contains(line, want) {
			n++
		}
	}
	return n
}

func TestCatalogRefresh_AModelAddedUpstreamIsListedWithNoSessionRestarted(t *testing.T) {
	state := t.TempDir()
	_, root := stateLayout(state)
	cwd := t.TempDir()
	plantCatalog(t, root, map[string][]string{"openai": {"gpt-a"}}, nil)
	plantCatalog(t, cwd, map[string][]string{"openai": {"gpt-a"}}, nil)

	d := catalogDriver(t, state, catalogOften)
	refreshed(t, d)
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{Cwd: fleet.AbsolutePath(cwd)})
	before, ok := d.wasSeen(sess.ID)
	if !ok {
		t.Fatal("the session is not known after its create")
	}

	plantCatalog(t, root, map[string][]string{"openai": {"gpt-a", "gpt-new"}}, nil)
	waitFor(t, "a later refresh to list the new model", func() bool {
		return reflect.DeepEqual(modelsIDs(d.Models()), []string{"openai/gpt-a", "openai/gpt-new"})
	})
	after, _ := d.wasSeen(sess.ID)
	if after.srv != before.srv || d.phaseOf(after.srv) != phaseRunning {
		t.Error("the session's server was replaced or stopped by a refresh")
	}
}

func TestCatalogRefresh_AFailedRefreshKeepsTheListAndSaysSoOnce(t *testing.T) {
	state := t.TempDir()
	_, root := stateLayout(state)
	plantCatalog(t, root, map[string][]string{"openai": {"gpt-a"}}, nil)
	sink := &parkLog{}
	d := catalogDriver(t, state, catalogOften, WithLogf(sink.logf))
	refreshed(t, d)
	worked := catalogAge(t, state)
	if worked.FetchedAt.IsZero() || !worked.FailedAt.IsZero() {
		t.Fatalf("after a refresh that worked: %+v", worked)
	}

	// The runtime cannot fetch. What it would list now is another list, which must
	// not be taken for a fresh one. That no file was copied into the refresh's own
	// server is what makes this a failure at all.
	marker := filepath.Join(root, ".fake-no-fetch")
	mustWrite(t, marker, "")
	plantCatalog(t, root, map[string][]string{"openai": {"gpt-builtin"}}, nil)
	waitFor(t, "the failure to be recorded", func() bool { return !catalogAge(t, state).FailedAt.IsZero() })
	first := catalogAge(t, state).FailedAt
	waitFor(t, "another refresh to fail", func() bool { return catalogAge(t, state).FailedAt.After(first) })

	wantIDs(t, "while the fetch fails", d.Models(), "openai/gpt-a")
	if got := catalogAge(t, state); got.FetchedAt.Before(worked.FetchedAt) {
		t.Errorf("fetchedAt went back: %v, was %v", got.FetchedAt, worked.FetchedAt)
	}
	if n := linesSaying(sink, "could not be refreshed"); n != 1 {
		t.Errorf("the failure was said %d times, want once", n)
	}

	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "a refresh to work again", func() bool {
		return reflect.DeepEqual(modelsIDs(d.Models()), []string{"openai/gpt-builtin"})
	})
	waitFor(t, "the failure to be taken off", func() bool { return catalogAge(t, state).FailedAt.IsZero() })
	waitFor(t, "the recovery to be said", func() bool { return linesSaying(sink, "is being refreshed again") == 1 })
}

func TestCatalogRefresh_AnOlderAnswerAtACreateDoesNotShrinkTheList(t *testing.T) {
	state := t.TempDir()
	_, root := stateLayout(state)
	plantCatalog(t, root, map[string][]string{"openai": {"gpt-a", "gpt-b"}}, nil)
	d := catalogDriver(t, state)
	refreshed(t, d)
	fetched := catalogAge(t, state).FetchedAt

	// A server answering with an older list, as one that has just started can.
	old := t.TempDir()
	plantCatalog(t, old, map[string][]string{"openai": {"gpt-a"}}, nil)
	mustCreate(t, d, "k1", fleet.SessionSpec{Cwd: fleet.AbsolutePath(old)})
	wantIDs(t, "after a create that listed less", d.Models(), "openai/gpt-a", "openai/gpt-b")

	// One that lists more, and another provider's, is newer and is recorded.
	more := t.TempDir()
	plantCatalog(t, more, map[string][]string{"openai": {"gpt-a", "gpt-b", "gpt-c"}, "local": {"m"}}, nil)
	mustCreate(t, d, "k2", fleet.SessionSpec{Cwd: fleet.AbsolutePath(more)})
	wantIDs(t, "after a create that listed more", d.Models(), "local/m", "openai/gpt-a", "openai/gpt-b", "openai/gpt-c")
	if got := catalogAge(t, state).FetchedAt; !got.Equal(fetched) {
		t.Errorf("fetchedAt = %v after creates, want the refresh's %v: a create fetches nothing", got, fetched)
	}
}

func TestCatalogRefresh_ANewSessionGetsTheFetchedCatalog(t *testing.T) {
	state := t.TempDir()
	_, root := stateLayout(state)
	plantCatalog(t, root, map[string][]string{"openai": {"gpt-a"}}, nil)
	mustWrite(t, filepath.Join(root, ".fake-upstream"), `{"fetched":"by the refresh"}`)
	d := catalogDriver(t, state)
	refreshed(t, d)

	cwd := t.TempDir()
	plantCatalog(t, cwd, map[string][]string{"openai": {"gpt-a"}}, nil)
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{Cwd: fleet.AbsolutePath(cwd)})
	known, ok := d.wasSeen(sess.ID)
	if !ok {
		t.Fatal("the session is not known after its create")
	}
	file := filepath.Join(sessionCatalogDir(known.srv.dir), "models.json")
	raw, err := os.ReadFile(file)
	if err != nil || string(raw) != `{"fetched":"by the refresh"}` {
		t.Fatalf("the session's catalog file = %q, %v; want the refresh's", raw, err)
	}
	kept, err := os.Stat(filepath.Join(catalogSourceIn(state), "models.json"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if !got.ModTime().Equal(kept.ModTime()) {
		t.Errorf("mtime = %v, want the fetch's %v: the runtime judges by it whether to fetch again", got.ModTime(), kept.ModTime())
	}
}

func TestCatalogRefresh_NothingIsWrittenThroughALinkInASessionsDirectory(t *testing.T) {
	skipOnWindows(t, "plants a symbolic link")
	source, dir, outside := t.TempDir(), t.TempDir(), t.TempDir()
	mustWrite(t, filepath.Join(source, "models.json"), "{}")
	if err := os.MkdirAll(filepath.Join(dir, "xdg"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "xdg", "cache")); err != nil {
		t.Fatal(err)
	}
	sink := &parkLog{}
	d := &Driver{catalogSource: source, logf: sink.logf}
	d.seedCatalogSource(t.Context(), dir)
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Errorf("%d entries written outside the session's directory", len(entries))
	}
	if linesSaying(sink, "was not copied") != 1 {
		t.Error("the refusal was not said")
	}
}

func TestCatalogRefresh_AnOperatorsOwnCatalogIsNotWaitedFor(t *testing.T) {
	state := t.TempDir()
	_, root := stateLayout(state)
	plantCatalog(t, root, map[string][]string{"openai": {"gpt-a"}}, nil)
	mustWrite(t, filepath.Join(root, ".fake-no-fetch"), "")
	value := filepath.Join(t.TempDir(), "value")
	mustWrite(t, value, "1")
	d := catalogDriver(t, state, WithSessionEnv([]sessionenv.Entry{{Name: disableModelsFetchEnv, FromFile: value}}))
	refreshed(t, d)
	wantIDs(t, "with fetching turned off", d.Models(), "openai/gpt-a")
	if got := catalogAge(t, state); got.FetchedAt.IsZero() || !got.FailedAt.IsZero() {
		t.Errorf("age = %+v, want a refresh that worked: there was nothing to fetch", got)
	}
}

func TestCatalogRefresh_A2xServerHasFetchedOnlyWhenItStoredTheRow(t *testing.T) {
	dir := t.TempDir()
	data := filepath.Join(scopedEnv(dir)["XDG_DATA_HOME"], "opencode")
	if wire2CatalogStored(dir) {
		t.Error("stored, with no database")
	}
	if err := os.MkdirAll(data, 0o700); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(data, "opencode.db"), "SQLite format 3 and no catalog")
	if wire2CatalogStored(dir) {
		t.Error("stored, with a database that holds no catalog row")
	}
	mustWrite(t, filepath.Join(data, "opencode.db-wal"), "\x00models-dev:v9:catalog:cc9f\x00")
	if !wire2CatalogStored(dir) {
		t.Error("not stored, with the row in the write-ahead log")
	}
}
