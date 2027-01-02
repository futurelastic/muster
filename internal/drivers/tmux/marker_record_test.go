package tmux

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
)

// muster #935: `marker` is gone from the session and from the driver's
// records. A record an older build left loads, its name keeps the icon it
// already carried, and the next save drops the old marker keys.

const markerTestCreated = int64(1785700000)

// addLive makes a session the fake multiplexer will enumerate. The fake's
// own new-session records nothing, so a test that wants Create's session to
// appear in a List has to put it there.
func addLive(f *fakeMux, name, pane string, created int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sessions = append(f.sessions, fakeSession{
		name: name, paneID: pane, cwd: "/work/new", pid: 300, created: created, title: "2_1_220",
	})
	f.captures[pane] = idleFixtureFor(name)
}

// removeLive ends a session the fake multiplexer enumerates.
func removeLive(f *fakeMux, name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sessions = slices.DeleteFunc(f.sessions, func(s fakeSession) bool { return s.name == name })
}

func TestAnUpgradedMarkerRecordLoadsWithItsNameAndDropsTheMarker(t *testing.T) {
	ctx := context.Background()
	f := twoSessions()
	dir := t.TempDir()
	// What a build before #935 wrote: the name carried its icon and the record
	// held three marker fields.
	old := `{"sessions":{"work💬":{"created":"2026-08-02T00:00:00Z","cwd":"/work","firstSeen":"2026-08-02T00:00:00Z",` +
		`"lastSeen":"2026-08-02T00:01:00Z","name":"work💬","nameAssertedAt":"2026-08-02T00:00:00Z",` +
		`"marker":"💬","markerApplied":true,"sessionMarker":"💬"}}}`
	if err := os.WriteFile(filepath.Join(dir, sessionsFileName+".json"), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	addLive(f, "work💬", "%9", markerTestCreated)
	d := stateDriver(t, f, dir)

	col, err := d.List(ctx, testCaller, listAll())
	if err != nil {
		t.Fatal(err)
	}
	s, ok := sessionByID(col, "work💬")
	if !ok {
		t.Fatalf("the upgraded session is missing from the read: %v", idsOf(col))
	}
	if s.Name != "work💬" {
		t.Errorf("name = %q, want work💬 unchanged", s.Name)
	}
	// Nothing on the wire carries a marker key.
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"marker"`) {
		t.Errorf("a marker key was written on the session: %s", raw)
	}
	// The record is rewritten without the old keys.
	saved, err := os.ReadFile(filepath.Join(dir, sessionsFileName+".json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(saved), `"marker`) {
		t.Errorf("the saved record still carries marker keys: %s", saved)
	}
}

func TestCreateDoesNotAppendAMarker(t *testing.T) {
	ctx := context.Background()
	f := twoSessions()
	d := stateDriver(t, f, t.TempDir())
	created, err := d.Create(ctx, testCaller, "key-1", fleet.SessionSpec{Name: "fresh", Cwd: "/work/new"})
	if err != nil {
		t.Fatal(err)
	}
	if created.ID != "fresh" {
		t.Fatalf("resolved id = %q, want fresh", created.ID)
	}
	addLive(f, created.ID, "%9", markerTestCreated)
	col, err := d.List(ctx, testCaller, listAll())
	if err != nil {
		t.Fatal(err)
	}
	s, ok := sessionByID(col, created.ID)
	if !ok {
		t.Fatalf("created session missing from list: %v", idsOf(col))
	}
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"marker"`) {
		t.Errorf("a marker key was written on the session: %s", raw)
	}
	// The name the caller gave stays as given, icon and all.
	f2 := twoSessions()
	d2 := stateDriver(t, f2, t.TempDir())
	again, err := d2.Create(ctx, testCaller, "key-1", fleet.SessionSpec{Name: "release📋", Cwd: "/work/new"})
	if err != nil {
		t.Fatal(err)
	}
	if again.ID != "release📋" {
		t.Errorf("id = %q, want release📋", again.ID)
	}
}

// muster #843: a session ends, no listing runs, and a create takes its name. The
// old run's record is still on file. The new session must not merge into it, or
// the next listing, which sees another start time, drops the new session's facts.
func TestACreateThatReusesANameKeepsItsFacts(t *testing.T) {
	for _, restart := range []bool{false, true} {
		name := "same process"
		if restart {
			name = "after a restart"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			f := twoSessions()
			dir := t.TempDir()
			d := stateDriver(t, f, dir)
			spec := fleet.SessionSpec{Name: "fresh", Cwd: "/work/new"}

			old, err := d.Create(ctx, testCaller, "key-1", spec)
			if err != nil {
				t.Fatal(err)
			}
			addLive(f, old.ID, "%9", markerTestCreated)
			if _, err := d.List(ctx, testCaller, listAll()); err != nil {
				t.Fatal(err)
			}
			removeLive(f, old.ID)
			if restart {
				d = stateDriver(t, f, dir)
			}

			created, err := d.Create(ctx, testCaller, "key-2", spec)
			if err != nil {
				t.Fatal(err)
			}
			if created.ID != old.ID {
				t.Fatalf("setup: the name was not reused: %q then %q", old.ID, created.ID)
			}
			addLive(f, created.ID, "%10", markerTestCreated+50)

			for _, read := range []string{"the first listing", "a later listing"} {
				col, err := d.List(ctx, testCaller, listAll())
				if err != nil {
					t.Fatal(err)
				}
				s, ok := sessionByID(col, created.ID)
				if !ok {
					t.Fatalf("%s: session missing: %v", read, idsOf(col))
				}
				if a := s.IdentityAssertion; a == nil || a.Asserted != created.ID {
					t.Errorf("%s: identity assertion = %+v, want %q asserted", read, a, created.ID)
				}
			}
		})
	}
}
