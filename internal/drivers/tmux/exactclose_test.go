package tmux

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// A close ends the session it checked or nothing (muster #856, #863).

// muxKill ends a session the way the multiplexer resolves a kill's target: an id
// is that session; "=name" is that exact name; a bare name is the exact one, or
// else the only session whose name it begins.
func muxKill(f *fakeMux, target string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	var found []int
	exact, pinned := strings.CutPrefix(target, "=")
	for i, s := range f.sessions {
		if strings.HasPrefix(target, "$") && s.id == target || s.name == exact {
			found = []int{i}
			break
		}
		if !pinned && !strings.HasPrefix(target, "$") && strings.HasPrefix(s.name, target) {
			found = append(found, i)
		}
	}
	if len(found) != 1 {
		return errors.New("can't find session: " + exact)
	}
	f.sessions = append(f.sessions[:found[0]:found[0]], f.sessions[found[0]+1:]...)
	return nil
}

func sessionNames(f *fakeMux) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var names []string
	for _, s := range f.sessions {
		names = append(names, s.name)
	}
	return names
}

// listedRow is the row a listing gives the session called name.
func listedRow(t *testing.T, d *Driver, name string) paneRow {
	t.Helper()
	rows, err := d.enumerateRows(context.Background(), driver.PassVerb)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.session == name {
			return r
		}
	}
	t.Fatalf("%q is not listed", name)
	return paneRow{}
}

func setSessionID(f *fakeMux, name, id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.sessions {
		if f.sessions[i].name == name {
			f.sessions[i].id = id
		}
	}
}

func TestAListedSessionCarriesTheMultiplexersID(t *testing.T) {
	sep := "F"
	for created, want := range map[string]string{
		"1785600000$7": "$7",
		"1785600000":   "",
		"1785600000$":  "",
		"1785600000$x": "",
	} {
		row := strings.Join([]string{"a", "%1", "/w", "1", created, "0", "0", "t", ""}, sep)
		rows, err := parseRows(row+"R\n", sep, "R")
		if err != nil {
			t.Fatal(err)
		}
		if rows[0].sessionID != want || !rows[0].created.Equal(time.Unix(1785600000, 0)) {
			t.Errorf("%q: id %q, started %v; want id %q", created, rows[0].sessionID, rows[0].created, want)
		}
	}
	if f := New("testbox").rowFormat(sep, "R"); !strings.Contains(f, "#{session_created}#{session_id}") {
		t.Errorf("a listing does not ask for the id: %q", f)
	}
}

// The session ends after the close listed it, and only a name it begins is left.
func TestACloseOfAVanishedSessionLeavesAPrefixSiblingAlive(t *testing.T) {
	for how, id := range map[string]string{"by id": "$1", "by name": ""} {
		t.Run(how, func(t *testing.T) {
			f := &fakeMux{
				sessions: []fakeSession{
					{name: "probe", id: id, paneID: "%1", cwd: "/w", pid: 1, created: 1785600000},
					{name: "probe-2", paneID: "%2", cwd: "/w", pid: 2, created: 1785600000},
				},
				captures: map[string]string{},
			}
			d := New("testbox", withNonce(func() string { return testNonce }),
				withExec(func(ctx context.Context, name string, args ...string) ([]byte, error) {
					if args[0] != "kill-session" {
						return f.exec(ctx, name, args...)
					}
					endWithoutClose(f, "probe")
					return nil, muxKill(f, args[2])
				}))

			_, err := d.Close(context.Background(), expectStarted(1785600000), refOf("probe"))
			if !errors.Is(err, fleet.ErrNoSuchSession) {
				t.Errorf("a close that lost the race = %v, want no such session", err)
			}
			if got := sessionNames(f); !slices.Equal(got, []string{"probe-2"}) {
				t.Errorf("sessions left: %v, want the sibling", got)
			}
		})
	}
}

// gammaID is the id of the session called "gamma", or "" when there is none.
func gammaID(f *fakeMux) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.sessions {
		if s.name == "gamma" {
			return s.id
		}
	}
	return ""
}

// replaced is a confined session "gamma" that ends, and another takes its name,
// while the close is reading the start commands.
func replaced(t *testing.T, startedLater int64, readFails bool) (*cleanupEnv, *[]string, []string) {
	t.Helper()
	e := newCleanupEnv(t)
	cmd := e.start(e.f, "k1", "%10", e.spec("gamma"))
	setSessionID(e.f, "gamma", "$1")
	kills := &[]string{}
	done := false
	e.setMux(func(ctx context.Context, args []string) ([]byte, error, bool) {
		switch {
		case args[0] == "kill-session":
			*kills = append(*kills, args[2])
			return nil, muxKill(e.f, args[2]), true
		case isStartRead(args) && !done:
			done = true
			endWithoutClose(e.f, "gamma")
			e.f.addSession(fakeSession{name: "gamma", id: "$2", paneID: "%11", cwd: e.cwd, pid: 901,
				created: sessionCreatedAt + startedLater, title: "2_1_220", startCmd: "-zsh"}, idleFixtureFor("gamma"))
			if readFails {
				return nil, errors.New("server exited unexpectedly"), true
			}
		}
		return nil, nil, false
	})
	return e, kills, e.named(cmd)
}

func TestACloseIsRefusedWhenTheNameWasTakenDuringItsRead(t *testing.T) {
	e, kills, first := replaced(t, 30, false)
	_, err := e.d.Close(context.Background(), startedRequest(), refOf("gamma"))
	if !errors.Is(err, fleet.ErrAmbiguousTarget) {
		t.Fatalf("close = %v, want a refusal of a changed session", err)
	}
	if len(*kills) != 0 {
		t.Errorf("killed %v", *kills)
	}
	if id := gammaID(e.f); id != "$2" {
		t.Errorf("the session under the name has id %q, want the new one", id)
	}
	assertDirs(t, first, true, "a refused close removes nothing")
}

// Where the start time cannot tell the two apart, or cannot be read at all, the
// id still does: the kill names a session that is gone.
func TestAClosesKillCannotReachTheSessionThatTookTheName(t *testing.T) {
	for name, c := range map[string]struct {
		startedLater int64
		readFails    bool
	}{
		"started in the same second":   {0, false},
		"the read failed, later start": {30, true},
		"the read failed, same second": {0, true},
	} {
		t.Run(name, func(t *testing.T) {
			e, kills, first := replaced(t, c.startedLater, c.readFails)
			_, err := e.d.Close(context.Background(), startedRequest(), refOf("gamma"))
			if !errors.Is(err, fleet.ErrNoSuchSession) {
				t.Fatalf("close = %v, want no such session", err)
			}
			if !slices.Equal(*kills, []string{"$1"}) {
				t.Errorf("killed %v, want the checked session's id", *kills)
			}
			if id := gammaID(e.f); id != "$2" {
				t.Errorf("the session under the name has id %q, want the new one", id)
			}
			assertDirs(t, first, true, "a close that killed nothing leaves them to the sweep")
		})
	}
}

// A read that fails does not stop the close of the session that is still there.
func TestACloseWhoseReadFailsStillEndsTheSessionByID(t *testing.T) {
	e := newCleanupEnv(t)
	e.start(e.f, "k1", "%10", e.spec("gamma"))
	setSessionID(e.f, "gamma", "$1")
	e.f.startReadErr = errors.New("server exited unexpectedly")
	e.setMux(func(_ context.Context, args []string) ([]byte, error, bool) {
		if args[0] != "kill-session" {
			return nil, nil, false
		}
		return nil, muxKill(e.f, args[2]), true
	})
	e.close("gamma")
	if slices.Contains(sessionNames(e.f), "gamma") {
		t.Error("the session is still there")
	}
}

// A dead session is reaped by the same kill, so one that was replaced between
// the listing and the kill takes nothing with it and reports no exit.
func TestAReapCannotReachTheSessionThatTookTheName(t *testing.T) {
	f := &fakeMux{
		sessions: []fakeSession{{name: "ours", id: "$1", paneID: "%1", cwd: "/w", pid: 1,
			created: 1785600000, dead: true, managed: true}},
		captures: map[string]string{},
	}
	d := New("testbox", withNonce(func() string { return testNonce }),
		withExec(func(ctx context.Context, name string, args ...string) ([]byte, error) {
			if args[0] != "kill-session" {
				return f.exec(ctx, name, args...)
			}
			endWithoutClose(f, "ours")
			f.addSession(fakeSession{name: "ours", id: "$2", paneID: "%2", cwd: "/w", pid: 2,
				created: 1785600000}, "")
			return nil, muxKill(f, args[2])
		}))
	if _, err := d.List(context.Background(), testCaller, driver.ListFilter{}); err != nil {
		t.Fatal(err)
	}
	if got := sessionNames(f); !slices.Equal(got, []string{"ours"}) {
		t.Errorf("sessions left: %v, want the new one", got)
	}
	if exits := d.DrainExits(); len(exits) != 0 {
		t.Errorf("an exit was reported for a kill that did not land: %+v", exits)
	}
}

// An id, and a name, mean something on one server only: a kill never follows its
// target to the other one (installServerRoute's fallback for a name).
func TestACloseKillsOnTheRowsOwnServerOnly(t *testing.T) {
	for how, id := range map[string]string{"by id": "$1", "by name": ""} {
		t.Run(how, func(t *testing.T) {
			named := &fakeMux{captures: map[string]string{}, sessions: []fakeSession{
				{name: "probe", id: id, paneID: "%1", cwd: "/w", pid: 1, created: 1785600000},
			}}
			// Nothing of the default server is listed as "probe"; it has one of
			// its own under the same id.
			def := &fakeMux{captures: map[string]string{}, sessions: []fakeSession{
				{name: "other", id: id, paneID: "%1", cwd: "/w", pid: 2, created: 1785600000},
			}}
			var defaultKills []string
			d := New("testbox", WithServer("muster-x"), withNonce(func() string { return testNonce }),
				withExec(func(ctx context.Context, name string, args ...string) ([]byte, error) {
					if args[0] != "-L" {
						if args[0] == "kill-session" {
							defaultKills = append(defaultKills, args[2])
							return nil, muxKill(def, args[2])
						}
						return def.exec(ctx, name, args...)
					}
					if args[2] == "kill-session" {
						endWithoutClose(named, "probe")
						return nil, muxKill(named, args[4])
					}
					return named.exec(ctx, name, args[2:]...)
				}))
			_, err := d.Close(context.Background(), expectStarted(1785600000), refOf("probe"))
			if !errors.Is(err, fleet.ErrNoSuchSession) {
				t.Errorf("close = %v, want no such session", err)
			}
			if len(defaultKills) != 0 {
				t.Errorf("the default server was asked to kill %v", defaultKills)
			}
		})
	}
}

// muster #856: the clock is set back during a create, so its report is dated
// after the start of the session it describes.
func TestAClockSetBackDuringACreateKeepsTheSandboxListed(t *testing.T) {
	e := newCleanupEnv(t)
	e.advance(time.Hour) // what the clock reads as the report is written
	e.setMux(func(_ context.Context, args []string) ([]byte, error, bool) {
		if slices.Contains(args, "new-session") {
			e.advance(-time.Hour)
		}
		return nil, nil, false
	})
	e.start(e.f, "k1", "%10", e.spec("gamma"))
	if sandboxOf(t, e.d, "gamma") == nil {
		t.Error("the session is listed as not confined")
	}
	if sandboxOf(t, e.restarted(), "gamma") == nil {
		t.Error("after a restart the session is listed as not confined")
	}
}

// Only a report this build wrote into its own directory goes unchecked: one an
// older build wrote may be another session's.
func TestOnlyAnUnmarkedReportIsDatedAgainstTheStart(t *testing.T) {
	started := time.Unix(1785760000, 0)
	later := sandboxRecord{Created: started.Add(1500 * time.Millisecond)}
	if later.canBeOf(started) {
		t.Error("a later report with no mark is believed")
	}
	later.OwnDirectory = true
	if !later.canBeOf(started) {
		t.Error("a report written into its own directory is not believed")
	}
}

// Every kill-session the driver runs names its target exactly (muster #863).
func TestEveryKillSessionNamesItsTargetExactly(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	fset := token.NewFileSet()
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		src, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		file, err := parser.ParseFile(fset, path, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			for i, arg := range call.Args {
				lit, ok := arg.(*ast.BasicLit)
				if !ok || lit.Value != `"kill-session"` {
					continue
				}
				seen++
				exact := false
				if i+2 < len(call.Args) {
					if target, ok := call.Args[i+2].(*ast.CallExpr); ok {
						fn, _ := target.Fun.(*ast.Ident)
						exact = fn != nil && (fn.Name == "exactSession" || fn.Name == "killTarget")
					}
				}
				if !exact {
					t.Errorf("%s: a kill whose target is not exactSession or killTarget", fset.Position(lit.Pos()))
				}
			}
			return true
		})
	}
	if seen < 3 {
		t.Errorf("found %d kill-session calls, want the three the driver makes", seen)
	}
}
