package opencode

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// muster #496: the list GET /v1/runtimes gives for the runtime survives a restart, and
// a restart reads it again without waiting for somebody to create a session.
//
// These tests use real per-session processes (the test binary standing in for the
// runtime, fakeopencode_test.go). A stand-in serves the catalog the marker file
// `.fake-providers.json` in its working directory holds, so one test can make a
// session's server say one thing and a server the service starts for itself say
// another, and change it between starts.

// catalogTiming keeps the start-up read's settle short: two answers that agree end it.
var catalogTiming = withCatalogTiming(300*time.Millisecond, 10*time.Millisecond)

// catalogOnce keeps a test to the start-up read: the next is an hour away, and a
// runtime that fetches nothing is given two seconds.
var catalogOnce = withCatalogSchedule(time.Hour, time.Hour, 10*time.Millisecond, 2*time.Second)

// plantCatalog is what a stand-in started in dir will say its catalog is.
func plantCatalog(t *testing.T, dir string, providers map[string][]string, defaults map[string]string) {
	t.Helper()
	type provider struct {
		ID     string              `json:"id"`
		Models map[string]struct{} `json:"models"`
	}
	out := struct {
		Providers []provider        `json:"providers"`
		Default   map[string]string `json:"default"`
	}{Providers: []provider{}, Default: defaults}
	names := make([]string, 0, len(providers))
	for p := range providers {
		names = append(names, p)
	}
	sort.Strings(names)
	for _, p := range names {
		models := map[string]struct{}{}
		for _, m := range providers[p] {
			models[m] = struct{}{}
		}
		out.Providers = append(out.Providers, provider{ID: p, Models: models})
	}
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".fake-providers.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func unplantCatalog(t *testing.T, dir string) {
	t.Helper()
	if err := os.Remove(filepath.Join(dir, ".fake-providers.json")); err != nil {
		t.Fatal(err)
	}
}

// plantCatalogWithVariants is plantCatalog with the reasoning-effort variants the
// stand-in serves for a model: provider id to model id to the effort values that
// model takes (muster #657).
func plantCatalogWithVariants(t *testing.T, dir string, providers map[string][]string, defaults map[string]string, variants map[string]map[string][]string) {
	t.Helper()
	plantCatalogWithFacts(t, dir, providers, defaults, variants, nil, nil)
}

// plantCatalogWithFacts is plantCatalog with the per-model facts the stand-in
// serves: the reasoning-effort variants (muster #657), the input modalities and
// the token limit (muster #665). A model with no entry for a fact is served with
// no key for it, like the runtime's own shape for a model whose fact it did not
// name.
func plantCatalogWithFacts(t *testing.T, dir string, providers map[string][]string, defaults map[string]string, variants map[string]map[string][]string, inputs map[string]map[string]map[string]bool, limits map[string]map[string]map[string]int) {
	t.Helper()
	type provider struct {
		ID     string         `json:"id"`
		Models map[string]any `json:"models"`
	}
	out := struct {
		Providers []provider        `json:"providers"`
		Default   map[string]string `json:"default"`
	}{Providers: []provider{}, Default: defaults}
	names := make([]string, 0, len(providers))
	for p := range providers {
		names = append(names, p)
	}
	sort.Strings(names)
	for _, p := range names {
		models := map[string]any{}
		for _, m := range providers[p] {
			entry := map[string]any{}
			if vals := variants[p][m]; len(vals) > 0 {
				vs := map[string]any{}
				for _, name := range vals {
					vs[name] = map[string]any{}
				}
				entry["variants"] = vs
			}
			if flags := inputs[p][m]; len(flags) > 0 {
				entry["capabilities"] = map[string]any{"input": flags}
			}
			if lim := limits[p][m]; len(lim) > 0 {
				entry["limit"] = lim
			}
			models[m] = entry
		}
		out.Providers = append(out.Providers, provider{ID: p, Models: models})
	}
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".fake-providers.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// catalogDriver is the service starting over state with the start-up read ON — the
// production default, which the other tests turn off.
func catalogDriver(t *testing.T, state string, extra ...Option) *Driver {
	t.Helper()
	d := newStateDriver(t, state, append([]Option{withCatalogRefresh(), catalogTiming, catalogOnce}, extra...)...)
	t.Cleanup(func() { _ = d.Shutdown() })
	return d
}

// storedDriver is the service starting over state with the start-up read OFF, so what
// Models says is only what the file said.
func storedDriver(t *testing.T, state string, extra ...Option) *Driver {
	t.Helper()
	d := newStateDriver(t, state, append([]Option{catalogTiming}, extra...)...)
	t.Cleanup(func() { _ = d.Shutdown() })
	return d
}

// refreshed waits for the start-up read to be over.
func refreshed(t *testing.T, d *Driver) {
	t.Helper()
	if d.refreshedOnce == nil {
		t.Fatal("the start-up read was not started")
	}
	select {
	case <-d.refreshedOnce:
	case <-time.After(wait):
		t.Fatal("timed out waiting for the start-up read to end")
	}
}

func modelsIDs(m fleet.RuntimeModels) []string {
	out := append([]string{}, m.IDs...)
	sort.Strings(out)
	return out
}

func wantIDs(t *testing.T, what string, m fleet.RuntimeModels, want ...string) {
	t.Helper()
	sort.Strings(want)
	if got := modelsIDs(m); !reflect.DeepEqual(got, want) {
		t.Errorf("%s: ids = %v, want %v (%+v)", what, got, want, m)
	}
}

// scopedDirs fails unless exactly want server directories are under root: the ones
// sessions own, and none left by a server started only to be asked.
func scopedDirs(t *testing.T, root string, want int) {
	t.Helper()
	entries, _ := os.ReadDir(root)
	n := 0
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "muster-opencode-") {
			n++
		}
	}
	if n != want {
		t.Errorf("%d server directories under the session root, want %d: a server started for the read was not cleaned up", n, want)
	}
}

func TestCatalogStore_ARestartWithNoSessionsListsTheModelsWithNoCreate(t *testing.T) {
	state := t.TempDir()
	_, root := stateLayout(state)
	plantCatalog(t, root, map[string][]string{"openai": {"gpt-a", "gpt-b"}}, map[string]string{"openai": "gpt-a"})

	d := catalogDriver(t, state)
	waitFor(t, "the start-up read to list the models", func() bool { return d.Models().Source == fleet.ModelsFromRuntime })
	refreshed(t, d)

	got := d.Models()
	wantIDs(t, "after the start-up read", got, "openai/gpt-a", "openai/gpt-b")
	if got.Source != fleet.ModelsFromRuntime || got.ReadAt == nil || got.Stored {
		t.Errorf("after the start-up read: %+v, want a runtime list with a readAt that is not marked stored: this run read it", got)
	}
	if got.Default == nil || *got.Default != "openai/gpt-a" {
		t.Errorf("default = %v, want openai/gpt-a: the stored answer carries the runtime's own default", got.Default)
	}
	if n := liveCount(d); n != 0 {
		t.Errorf("%d servers tracked after the read, want none: the server started to ask is stopped once it has answered", n)
	}
	scopedDirs(t, root, 0)

	file := catalogFileIn(state)
	info, err := os.Stat(file)
	if err != nil {
		t.Fatalf("the read was not stored: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("stored catalog mode = %v, want 0600", info.Mode().Perm())
	}

	// The next start has no create, no marker and no server that could answer: all it
	// has is the file.
	if err := d.Shutdown(); err != nil {
		t.Fatal(err)
	}
	unplantCatalog(t, root)
	d2 := storedDriver(t, state)
	again := d2.Models()
	wantIDs(t, "after a restart", again, "openai/gpt-a", "openai/gpt-b")
	if again.Source != fleet.ModelsFromRuntime {
		t.Errorf("source after a restart = %q, want %q: a source of its own reads as none to every client that does not know it", again.Source, fleet.ModelsFromRuntime)
	}
	if !again.Stored {
		t.Errorf("after a restart: %+v, want stored set: this run has not read it", again)
	}
	if again.ReadAt == nil || !again.ReadAt.Equal(got.ReadAt.Truncate(time.Millisecond)) {
		t.Errorf("readAt after a restart = %v, want the original read's %v", again.ReadAt, got.ReadAt)
	}
	if again.Default == nil || *again.Default != "openai/gpt-a" {
		t.Errorf("default after a restart = %v, want openai/gpt-a", again.Default)
	}
}

// muster #999: the list is read from a server of the service's own, which has
// just fetched its catalog. A relaunched session's server holds whatever it
// started with, so it is asked only when no fetch worked and nothing is held.
func TestCatalogStore_ARelaunchedSessionsServerIsAskedOnlyWhenNothingElseCanBe(t *testing.T) {
	for _, tc := range []struct {
		name    string
		offline bool
		want    string
	}{
		{name: "the fetch works", want: "openai/gpt-c"},
		{name: "the fetch fails and nothing is stored", offline: true, want: "openai/gpt-b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := t.TempDir()
			_, root := stateLayout(state)
			cwd := t.TempDir()
			plantCatalog(t, cwd, map[string][]string{"openai": {"gpt-a"}}, nil)

			d1 := newStateDriver(t, state)
			sess := mustCreate(t, d1, "k1", fleet.SessionSpec{Cwd: fleet.AbsolutePath(cwd), Name: "survivor"})
			if err := d1.Shutdown(); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(catalogFileIn(state)); err != nil {
				t.Fatal(err)
			}

			// The runtime now says something else, to the session's server and to any other.
			plantCatalog(t, cwd, map[string][]string{"openai": {"gpt-b"}}, nil)
			plantCatalog(t, root, map[string][]string{"openai": {"gpt-c"}}, nil)
			if tc.offline {
				mustWrite(t, filepath.Join(root, ".fake-no-fetch"), "")
			}

			d2 := catalogDriver(t, state)
			refreshed(t, d2)
			wantIDs(t, "after the relaunch", d2.Models(), tc.want)
			if _, ok := listed(t, d2)[sess.ID]; !ok {
				t.Error("the session is not listed after the restart")
			}
			if n := liveCount(d2); n != 1 {
				t.Errorf("%d servers tracked, want only the relaunched session's", n)
			}
		})
	}
}

func TestCatalogStore_ParkedSessionsHaveNoServerToAskSoOneIsStartedAndStopped(t *testing.T) {
	cwd := t.TempDir()
	sess, state := parkedThenStopped(t, fleet.SessionSpec{Name: "sleeper", Cwd: fleet.AbsolutePath(cwd)})
	_, root := stateLayout(state)
	plantCatalog(t, root, map[string][]string{"openai": {"gpt-a"}}, nil)

	d2, _ := restartWith(t, state, parkBound, withCatalogRefresh(), catalogTiming)
	waitFor(t, "the start-up read to list the models", func() bool { return d2.Models().Source == fleet.ModelsFromRuntime })
	refreshed(t, d2)

	wantIDs(t, "after a restart with a session parked", d2.Models(), "openai/gpt-a")
	known, ok := d2.wasSeen(sess.ID)
	if !ok {
		t.Fatal("the session is not known after the restart")
	}
	if got := d2.phaseOf(known.srv); got != phaseParked {
		t.Errorf("phase = %d, want parked (%d): the read must not start the session it did not need", got, phaseParked)
	}
	if n := liveCount(d2); n != 0 {
		t.Errorf("%d servers tracked after the read, want none", n)
	}
	scopedDirs(t, root, 1) // the parked session's own, and none of the read's
}

func TestCatalogStore_AFreshReadReplacesTheStoredListAndIsStored(t *testing.T) {
	state := t.TempDir()
	cwd := t.TempDir()
	plantCatalog(t, cwd, map[string][]string{"openai": {"gpt-a"}}, nil)

	d1 := storedDriver(t, state)
	mustCreate(t, d1, "k1", fleet.SessionSpec{Cwd: fleet.AbsolutePath(cwd)})
	if err := d1.Shutdown(); err != nil {
		t.Fatal(err)
	}

	d2 := storedDriver(t, state)
	stored := d2.Models()
	wantIDs(t, "stored", stored, "openai/gpt-a")
	if !stored.Stored {
		t.Fatalf("stored list not marked stored: %+v", stored)
	}

	// Somebody creates a session: the runtime has changed what it lists.
	plantCatalog(t, cwd, map[string][]string{"openai": {"gpt-b"}}, nil)
	mustCreate(t, d2, "k2", fleet.SessionSpec{Cwd: fleet.AbsolutePath(cwd)})
	fresh := d2.Models()
	wantIDs(t, "after a create", fresh, "openai/gpt-b")
	if fresh.Stored {
		t.Errorf("after a create: %+v, want the stored marker gone: this run read it", fresh)
	}
	if fresh.ReadAt == nil || !fresh.ReadAt.After(*stored.ReadAt) {
		t.Errorf("readAt did not move forward: %v, was %v", fresh.ReadAt, stored.ReadAt)
	}
	if err := d2.Shutdown(); err != nil {
		t.Fatal(err)
	}

	// And what the next restart serves is the new one.
	d3 := storedDriver(t, state)
	next := d3.Models()
	wantIDs(t, "next restart", next, "openai/gpt-b")
	if !next.Stored {
		t.Errorf("next restart: %+v, want stored", next)
	}
}

func TestCatalogStore_ThePolicyIsAppliedWhenTheListIsBuiltNotWhenItIsStored(t *testing.T) {
	state := t.TempDir()
	cwd := t.TempDir()
	plantCatalog(t, cwd, map[string][]string{"deepseek": {"m1"}, "other": {"m2"}}, nil)

	wide := []string{"deepseek", "other"}
	d1 := storedDriver(t, state, WithProviders(wide))
	mustCreate(t, d1, "k1", fleet.SessionSpec{Cwd: fleet.AbsolutePath(cwd), Model: "deepseek/m1"})
	wantIDs(t, "before the restart", d1.Models(), "deepseek/m1", "other/m2")
	if err := d1.Shutdown(); err != nil {
		t.Fatal(err)
	}

	// The operator narrowed the policy while the service was down.
	d2 := storedDriver(t, state, WithProviders([]string{"deepseek"}))
	narrow := d2.Models()
	wantIDs(t, "narrowed across the restart", narrow, "deepseek/m1")
	if !narrow.Stored || narrow.Source != fleet.ModelsFromRuntime {
		t.Errorf("narrowed: %+v, want the stored runtime list", narrow)
	}
	if err := d2.Shutdown(); err != nil {
		t.Fatal(err)
	}

	// Nothing was lost from the file by it: widened again, the list is whole.
	d3 := storedDriver(t, state, WithProviders(wide))
	wantIDs(t, "widened again", d3.Models(), "deepseek/m1", "other/m2")
}

func TestCatalogStore_AFileThatCannotBeUsedReadsAsNoneNeverAnError(t *testing.T) {
	good := catalogRecord{Version: catalogRecordVersion, ReadAtMs: time.Now().UnixMilli(), IDs: []string{"openai/gpt-a"}}
	with := func(f func(*catalogRecord)) []byte {
		r := good
		r.IDs = append([]string(nil), good.IDs...)
		f(&r)
		raw, _ := json.Marshal(r)
		return raw
	}
	cases := map[string][]byte{
		"not json":            []byte("{"),
		"empty":               {},
		"another version":     with(func(r *catalogRecord) { r.Version = 2 }),
		"an id with no /":     with(func(r *catalogRecord) { r.IDs = []string{"gpt-a"} }),
		"an id with no model": with(func(r *catalogRecord) { r.IDs = []string{"openai/"} }),
		"no time":             with(func(r *catalogRecord) { r.ReadAtMs = 0 }),
		"too large":           append([]byte(`{"version":1,"readAtMs":1,"ids":["a/b"],"pad":"`), make([]byte, catalogFileMax)...),
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			state := t.TempDir()
			file := catalogFileIn(state)
			if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, raw, 0o600); err != nil {
				t.Fatal(err)
			}
			sink := &parkLog{}
			d := storedDriver(t, state, WithLogf(sink.logf))
			if got := d.Models(); got.Source != fleet.ModelsNone || len(got.IDs) != 0 || got.IDs == nil {
				t.Errorf("Models = %+v, want none with an empty non-null list", got)
			}
			if !sink.has("stored model catalog could not be used") {
				t.Error("no notice that the stored catalog was not used")
			}
			// Whatever it was, the next read replaces it.
			cwd := t.TempDir()
			plantCatalog(t, cwd, map[string][]string{"openai": {"gpt-z"}}, nil)
			mustCreate(t, d, "k1", fleet.SessionSpec{Cwd: fleet.AbsolutePath(cwd)})
			wantIDs(t, "after a create", d.Models(), "openai/gpt-z")
			if snap, err := readCatalogFile(file); err != nil || snap == nil {
				t.Errorf("the file after a read = %v, %v, want a usable one", snap, err)
			}
		})
	}

	t.Run("a directory where the file would be", func(t *testing.T) {
		state := t.TempDir()
		if err := os.MkdirAll(catalogFileIn(state), 0o700); err != nil {
			t.Fatal(err)
		}
		sink := &parkLog{}
		d := storedDriver(t, state, WithLogf(sink.logf))
		if got := d.Models(); got.Source != fleet.ModelsNone {
			t.Errorf("Models = %+v, want none", got)
		}
		// A write that fails costs the next restart its list, never the read that was
		// made, and is said once however many reads follow.
		cwd := t.TempDir()
		plantCatalog(t, cwd, map[string][]string{"openai": {"gpt-z"}}, nil)
		mustCreate(t, d, "k1", fleet.SessionSpec{Cwd: fleet.AbsolutePath(cwd)})
		mustCreate(t, d, "k2", fleet.SessionSpec{Cwd: fleet.AbsolutePath(cwd)})
		wantIDs(t, "after creates that could not store", d.Models(), "openai/gpt-z")
		n := 0
		sink.mu.Lock()
		for _, ln := range sink.lines {
			if strings.Contains(ln, "could not store the model catalog") {
				n++
			}
		}
		sink.mu.Unlock()
		if n != 1 {
			t.Errorf("%d notices that the catalog could not be stored, want 1", n)
		}
	})
}

func TestCatalogStore_AStoredReadFromAClockAheadOfThisOneDoesNotHoldTheListForEver(t *testing.T) {
	state := t.TempDir()
	cwd := t.TempDir()
	plantCatalog(t, cwd, map[string][]string{"openai": {"gpt-b"}}, nil)
	ahead := &catalogSnapshot{
		answer: catalogAnswer{ids: modelCatalog{"openai/gpt-a"}},
		readAt: time.Now().Add(24 * time.Hour).UTC(),
	}
	if err := writeCatalogFile(catalogFileIn(state), ahead); err != nil {
		t.Fatal(err)
	}
	d := storedDriver(t, state)
	if got := d.Models(); !got.Stored || len(got.IDs) != 1 || got.IDs[0] != "openai/gpt-a" {
		t.Fatalf("stored = %+v, want the stored list", got)
	}
	mustCreate(t, d, "k1", fleet.SessionSpec{Cwd: fleet.AbsolutePath(cwd)})
	got := d.Models()
	wantIDs(t, "after a create", got, "openai/gpt-b")
	if got.Stored || got.ReadAt.After(time.Now().Add(time.Hour)) {
		t.Errorf("after a create: %+v, want this run's read", got)
	}
}

func TestCatalogStore_AStartUpReadThatListsNothingEmptiesNoListThatHadModels(t *testing.T) {
	state := t.TempDir()
	_, root := stateLayout(state)
	cwd := t.TempDir()
	plantCatalog(t, cwd, map[string][]string{"openai": {"gpt-a"}}, nil)

	d1 := storedDriver(t, state)
	mustCreate(t, d1, "k1", fleet.SessionSpec{Cwd: fleet.AbsolutePath(cwd)})
	if err := d1.Shutdown(); err != nil {
		t.Fatal(err)
	}
	// The runtime answers, in its own shape, with no provider usable.
	plantCatalog(t, root, map[string][]string{}, nil)
	// Nor does the relaunched session's server list anything now.
	plantCatalog(t, cwd, map[string][]string{}, nil)

	d2 := catalogDriver(t, state)
	refreshed(t, d2)
	got := d2.Models()
	wantIDs(t, "after an empty start-up read", got, "openai/gpt-a")
	if !got.Stored {
		t.Errorf("after an empty start-up read: %+v, want the stored list still served as stored", got)
	}
}

func TestCatalogStore_AStartUpReadThatListsNothingIsKeptWhereNothingWasHeld(t *testing.T) {
	state := t.TempDir()
	_, root := stateLayout(state)
	plantCatalog(t, root, map[string][]string{}, nil)

	d := catalogDriver(t, state)
	waitFor(t, "the start-up read", func() bool { return d.Models().Source == fleet.ModelsFromRuntime })
	refreshed(t, d)
	got := d.Models()
	if got.Source != fleet.ModelsFromRuntime || len(got.IDs) != 0 || got.IDs == nil || got.Stored {
		t.Errorf("Models = %+v, want a runtime list that is empty: the runtime answered and listed nothing usable, which is not 'none'", got)
	}
}

func TestCatalogStore_ARuntimeThatCannotBeAskedLeavesTheStoredListAlone(t *testing.T) {
	state := t.TempDir()
	_, root := stateLayout(state)
	stored := &catalogSnapshot{
		answer: catalogAnswer{ids: modelCatalog{"openai/gpt-a"}},
		readAt: time.Now().Add(-time.Hour).UTC(),
	}
	if err := writeCatalogFile(catalogFileIn(state), stored); err != nil {
		t.Fatal(err)
	}
	// No marker anywhere: the stand-in answers 404 to the catalog, "could not tell".
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	d := catalogDriver(t, state)
	refreshed(t, d)
	got := d.Models()
	wantIDs(t, "after a read that could not tell", got, "openai/gpt-a")
	if !got.Stored {
		t.Errorf("Models = %+v, want the stored list, still stored", got)
	}
}

func TestCatalogStore_AParkedServerIsNotAskedForTheCatalog(t *testing.T) {
	// The read asks only a server that is running. A parked one has no process;
	// asking it would fail, or start the session it was parked to leave stopped.
	d := storedDriver(t, t.TempDir())
	parked := &server{}
	parked.park.Store(&parkNote{})
	d.markSeen("ses_parked", knownSession{srv: parked})
	_, root := stateLayout(d.stateDir)
	plantCatalog(t, root, map[string][]string{"openai": {"gpt-a"}}, nil)

	d.refreshCatalog(context.Background(), true)
	wantIDs(t, "after a read with only a parked session", d.Models(), "openai/gpt-a")
	if n := liveCount(d); n != 0 {
		t.Errorf("%d servers tracked, want none", n)
	}
}

func TestCatalogStore_ShutdownDuringTheReadEndsItAndLeavesNothingBehind(t *testing.T) {
	state := t.TempDir()
	_, root := stateLayout(state)
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	// The server the read starts is alive but not answering for 20 seconds.
	if err := os.WriteFile(filepath.Join(root, ".fake-slow-ready"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	d := catalogDriver(t, state)
	time.Sleep(300 * time.Millisecond) // the read is in its start by now

	began := time.Now()
	if err := d.Shutdown(); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(began); took > 5*time.Second {
		t.Errorf("Shutdown took %s with the read in its start, want it to end the read", took)
	}
	select {
	case <-d.refreshDone:
	default:
		t.Error("Shutdown returned while the read was still running")
	}
	if got := d.Models(); got.Source != fleet.ModelsNone {
		t.Errorf("Models = %+v, want none: nothing was read", got)
	}
	scopedDirs(t, root, 0)
}

func TestCatalogStore_NoStateDirectoryStoresNothingAndReadsNothingAtStart(t *testing.T) {
	d, _ := newIsolatedDriver(t, withCatalogRefresh())
	if d.refreshDone != nil {
		t.Error("a start-up read was started with no state directory")
	}
	if d.catalogFile != "" {
		t.Errorf("catalogFile = %q with no state directory", d.catalogFile)
	}
	cwd := t.TempDir()
	plantCatalog(t, cwd, map[string][]string{"openai": {"gpt-a"}}, nil)
	mustCreate(t, d, "k1", fleet.SessionSpec{Cwd: fleet.AbsolutePath(cwd)})
	wantIDs(t, "after a create", d.Models(), "openai/gpt-a")
}

func TestCatalogStore_TheFileHoldsNoCredentialPathOrSession(t *testing.T) {
	state := t.TempDir()
	cwd := t.TempDir()
	plantCatalog(t, cwd, map[string][]string{"openai": {"gpt-a"}}, map[string]string{"openai": "gpt-a"})
	d := storedDriver(t, state)
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{Cwd: fleet.AbsolutePath(cwd)})
	raw, err := os.ReadFile(catalogFileIn(state))
	if err != nil {
		t.Fatal(err)
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(raw, &keys); err != nil {
		t.Fatal(err)
	}
	var names []string
	for k := range keys {
		names = append(names, k)
	}
	sort.Strings(names)
	if want := []string{"defaults", "efforts", "ids", "readAtMs", "version"}; !reflect.DeepEqual(names, want) {
		t.Errorf("stored fields = %v, want %v", names, want)
	}
	for _, leak := range []string{cwd, state, sess.ID} {
		if strings.Contains(string(raw), leak) {
			t.Errorf("the stored catalog names %q", leak)
		}
	}
}

// muster #657: the reasoning-effort values a model takes survive the stored
// catalog, so a restart still reports them without a fresh read — and a model the
// runtime listed with no variants reads back as present-and-empty, not absent.
func TestCatalogStore_EffortValuesSurviveARestart(t *testing.T) {
	state := t.TempDir()
	_, root := stateLayout(state)
	plantCatalogWithVariants(t, root,
		map[string][]string{"openai": {"gpt-a", "gpt-b"}},
		map[string]string{"openai": "gpt-a"},
		map[string]map[string][]string{"openai": {"gpt-a": {"low", "high"}}})

	d := catalogDriver(t, state)
	waitFor(t, "the start-up read to list the models", func() bool { return d.Models().Source == fleet.ModelsFromRuntime })
	refreshed(t, d)
	if err := d.Shutdown(); err != nil {
		t.Fatal(err)
	}
	unplantCatalog(t, root)

	again := storedDriver(t, state).Models()
	wantIDs(t, "after a restart", again, "openai/gpt-a", "openai/gpt-b")
	if got := again.Efforts["openai/gpt-a"]; len(got) != 2 || got[0] != "high" || got[1] != "low" {
		t.Errorf("openai/gpt-a efforts after a restart = %v, want [high low]", got)
	}
	if got, ok := again.Efforts["openai/gpt-b"]; !ok || len(got) != 0 {
		t.Errorf("openai/gpt-b efforts after a restart = %v (present %v), want present and empty", got, ok)
	}
}

// wireModels is the per-model lists of a models block as GET /v1/runtimes encodes them.
func wireModels(t *testing.T, m fleet.RuntimeModels) map[string]map[string]json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	var block struct {
		Efforts map[string]json.RawMessage `json:"efforts"`
		Input   map[string]json.RawMessage `json:"input"`
	}
	if err := json.Unmarshal(raw, &block); err != nil {
		t.Fatal(err)
	}
	return map[string]map[string]json.RawMessage{"efforts": block.Efforts, "input": block.Input}
}

// muster #1000: a model that takes no effort is an empty list on the wire, never
// null — after a fresh read and after a restart.
func TestCatalogStore_NoEffortIsAnEmptyListOnTheWire(t *testing.T) {
	state := t.TempDir()
	_, root := stateLayout(state)
	plantCatalogWithVariants(t, root,
		map[string][]string{"openai": {"gpt-a", "gpt-b"}},
		map[string]string{"openai": "gpt-a"},
		map[string]map[string][]string{"openai": {"gpt-a": {"low"}}})
	check := func(what string, m fleet.RuntimeModels) {
		t.Helper()
		if got := string(wireModels(t, m)["efforts"]["openai/gpt-b"]); got != "[]" {
			t.Errorf("%s: the efforts of a model that takes none are %q, want []", what, got)
		}
	}

	d := catalogDriver(t, state)
	waitFor(t, "the start-up read to list the models", func() bool { return d.Models().Source == fleet.ModelsFromRuntime })
	refreshed(t, d)
	check("after a fresh read", d.Models())
	if err := d.Shutdown(); err != nil {
		t.Fatal(err)
	}
	unplantCatalog(t, root)

	again := storedDriver(t, state)
	check("after a restart", again.Models())
}

// muster #1000: a list an earlier build stored as null reads back as the empty list
// it stands for, and a model the read said nothing about stays absent.
func TestCatalogStore_AStoredNullListReadsBackEmpty(t *testing.T) {
	state := t.TempDir()
	path := catalogFileIn(state)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	stored := `{"version":1,"readAtMs":1700000000000,"ids":["openai/gpt-a","openai/gpt-b","openai/gpt-c"],
		"efforts":{"openai/gpt-a":null,"openai/gpt-b":[]},"input":{"openai/gpt-a":null}}`
	if err := os.WriteFile(path, []byte(stored), 0o600); err != nil {
		t.Fatal(err)
	}

	wire := wireModels(t, storedDriver(t, state).Models())
	for _, id := range []string{"openai/gpt-a", "openai/gpt-b"} {
		if got := string(wire["efforts"][id]); got != "[]" {
			t.Errorf("efforts of %s = %q, want []", id, got)
		}
	}
	if got, ok := wire["efforts"]["openai/gpt-c"]; ok {
		t.Errorf("a model the file says nothing about has efforts %s, want none", got)
	}
	if got, ok := wire["input"]["openai/gpt-a"]; ok {
		t.Errorf("input of a model that names no modality = %s, want the key absent", got)
	}
}

// muster #665: the input modalities and the largest input (context) a model
// takes survive the stored catalog, so a restart still reports them without a
// fresh read — and a model the runtime named none for is absent, which a client
// reads as "not known", never as "takes no image" or "no limit".
func TestCatalogStore_InputAndContextSurviveARestart(t *testing.T) {
	state := t.TempDir()
	_, root := stateLayout(state)
	plantCatalogWithFacts(t, root,
		map[string][]string{"openai": {"gpt-a", "gpt-b"}},
		map[string]string{"openai": "gpt-a"},
		nil,
		map[string]map[string]map[string]bool{"openai": {"gpt-a": {"text": true, "image": true}}},
		map[string]map[string]map[string]int{"openai": {"gpt-a": {"input": 160000, "context": 200000}}})

	d := catalogDriver(t, state)
	waitFor(t, "the start-up read to list the models", func() bool { return d.Models().Source == fleet.ModelsFromRuntime })
	refreshed(t, d)
	if err := d.Shutdown(); err != nil {
		t.Fatal(err)
	}
	unplantCatalog(t, root)

	again := storedDriver(t, state).Models()
	wantIDs(t, "after a restart", again, "openai/gpt-a", "openai/gpt-b")
	if got := again.Input["openai/gpt-a"]; len(got) != 2 || got[0] != "text" || got[1] != "image" {
		t.Errorf("openai/gpt-a input after a restart = %v, want [text image]", got)
	}
	if got, ok := again.Input["openai/gpt-b"]; ok {
		t.Errorf("openai/gpt-b input after a restart = %v present, want absent — the runtime named none", got)
	}
	if got, ok := again.Context["openai/gpt-a"]; !ok || got != 160000 {
		t.Errorf("openai/gpt-a context after a restart = %d (present %v), want 160000 — its input limit, not the 200000 window", got, ok)
	}
	if got, ok := again.Context["openai/gpt-b"]; ok {
		t.Errorf("openai/gpt-b context after a restart = %d present, want absent — the runtime named none", got)
	}
}

// plantNamedCatalog is plantCatalog for a catalog whose entries carry display
// names, written as the runtime sends them: no name, a blank one and one that is
// not a string among them.
func plantNamedCatalog(t *testing.T, dir, opus string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	raw := `{"providers":[{"id":"openrouter","models":{
		"anthropic/claude-opus-5.5":{"name":"` + opus + `"},
		"~openai/gpt-latest":{"name":"GPT Latest"},
		"anthropic/unnamed":{},
		"anthropic/blank":{"name":""},
		"anthropic/odd":{"name":7}}},
		{"id":"fireworks-ai","models":{"accounts/fireworks/models/deep":{"name":"Deep"}}},
		{"id":"openai","models":{"gpt-a":{"name":"GPT-A"}}}],"default":{}}`
	if err := os.WriteFile(filepath.Join(dir, ".fake-providers.json"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
}

// muster #997: each listed model carries the catalogue's name for it and who made
// it, both survive a restart, and a model the catalogue named nothing for has no
// name key.
func TestCatalogStore_NamesAndMakersSurviveARestart(t *testing.T) {
	state := t.TempDir()
	_, root := stateLayout(state)
	plantNamedCatalog(t, root, "Claude Opus 5.5")
	policy := WithProviders([]string{"openrouter", "fireworks-ai", "openai"})

	wantNames := map[string]string{
		"openrouter/anthropic/claude-opus-5.5":        "Claude Opus 5.5",
		"openrouter/~openai/gpt-latest":               "GPT Latest",
		"fireworks-ai/accounts/fireworks/models/deep": "Deep",
		"openai/gpt-a": "GPT-A",
	}
	wantMakers := map[string]string{
		"openrouter/anthropic/claude-opus-5.5":        "anthropic",
		"openrouter/~openai/gpt-latest":               "openai",
		"openrouter/anthropic/unnamed":                "anthropic",
		"openrouter/anthropic/blank":                  "anthropic",
		"openrouter/anthropic/odd":                    "anthropic",
		"fireworks-ai/accounts/fireworks/models/deep": "fireworks-ai",
		"openai/gpt-a":                                "openai",
	}

	d := catalogDriver(t, state, policy)
	waitFor(t, "the start-up read to list the models", func() bool { return d.Models().Source == fleet.ModelsFromRuntime })
	refreshed(t, d)
	fresh := d.Models()
	if !reflect.DeepEqual(fresh.Labels, wantNames) || !reflect.DeepEqual(fresh.Makers, wantMakers) {
		t.Errorf("fresh read: labels = %v, makers = %v", fresh.Labels, fresh.Makers)
	}
	if err := d.Shutdown(); err != nil {
		t.Fatal(err)
	}
	unplantCatalog(t, root)

	again := storedDriver(t, state, policy).Models()
	if !again.Stored || !reflect.DeepEqual(again.Labels, wantNames) || !reflect.DeepEqual(again.Makers, wantMakers) {
		t.Errorf("after a restart: stored = %v, labels = %v, makers = %v", again.Stored, again.Labels, again.Makers)
	}
}

// muster #997: a file written before names were kept still loads, with makers
// (the ids say them) and no names.
func TestCatalogStore_AFileWithoutNamesStillLoads(t *testing.T) {
	state := t.TempDir()
	file := catalogFileIn(state)
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	old := `{"version":1,"readAtMs":1767000000000,"ids":["openai/gpt-a"]}`
	if err := os.WriteFile(file, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	got := storedDriver(t, state).Models()
	wantIDs(t, "an older file", got, "openai/gpt-a")
	if got.Labels != nil || got.Makers["openai/gpt-a"] != "openai" {
		t.Errorf("labels = %v, makers = %v, want no names and the maker openai", got.Labels, got.Makers)
	}
}

// muster #997: two answers that differ only in a name are not the same answer.
func TestSameAnswer_ADifferentNameIsAChange(t *testing.T) {
	a := catalogAnswer{ids: modelCatalog{"openai/gpt-a"}, names: map[string]string{"openai/gpt-a": "GPT-A"}}
	b := catalogAnswer{ids: modelCatalog{"openai/gpt-a"}, names: map[string]string{"openai/gpt-a": "GPT A"}}
	none := catalogAnswer{ids: modelCatalog{"openai/gpt-a"}}
	if !sameAnswer(a, a) || sameAnswer(a, b) || sameAnswer(a, none) {
		t.Error("sameAnswer does not judge the names")
	}
}
