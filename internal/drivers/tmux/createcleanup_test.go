package tmux

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// muster #717: a create's cleanup must only ever remove what that create owns.
// These run a create that makes all three: the sandbox, the agent definition and
// the status line relay.

// liveDeadline keeps a create's context alive under the fixed clocks these tests
// run on. That clock is in the past, so the default deadline has passed before a
// create starts, and every refusal would read as an outcome never learned.
func liveDeadline() Option { return WithDeadline(100 * 365 * 24 * time.Hour) }

type cleanupEnv struct {
	*sandboxEnv
	def fleet.AgentSpec
}

func newCleanupEnv(t *testing.T) *cleanupEnv {
	t.Helper()
	def, _ := defWithMemory(t, "remember this\n")
	return &cleanupEnv{sandboxEnv: newSandboxEnv(t, WithStatusLineRelay("/opt/muster/muster", true), liveDeadline()), def: def}
}

func (e *cleanupEnv) spec(name string) fleet.SessionSpec {
	def := e.def
	return fleet.SessionSpec{
		Machine: "testbox", Cwd: fleet.AbsolutePath(e.cwd), Name: name,
		Sandbox: &fleet.SandboxSpec{}, AgentSpec: &def,
	}
}

// dirs are the three directories the driver keeps for a session of this name.
func (e *cleanupEnv) dirs(name string) []string {
	agentRoot, _ := e.d.agentSpecRoot()
	statusRoot, _ := e.d.statusLineRoot()
	return []string{
		newSandboxLayout(e.root, name).dir,
		agentSpecDirFor(agentRoot, name),
		statusLineDirFor(statusRoot, name),
	}
}

// files is every file kept for a session, by path, with its content.
func (e *cleanupEnv) files(name string) map[string]string {
	e.t.Helper()
	got := map[string]string{}
	for _, dir := range e.dirs(name) {
		err := filepath.WalkDir(dir, func(p string, entry os.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			b, err := os.ReadFile(p)
			got[p] = string(b)
			return err
		})
		if err != nil {
			e.t.Errorf("%q has lost a directory: %v", name, err)
		}
	}
	return got
}

func (e *cleanupEnv) assertUntouched(name string, before map[string]string, state *fleet.SandboxState) {
	e.t.Helper()
	after := e.files(name)
	for p, content := range before {
		if after[p] != content {
			e.t.Errorf("%s changed:\nbefore %q\nafter  %q", p, content, after[p])
		}
	}
	if got := e.d.sandboxStateFor(name); !reflect.DeepEqual(got, state) {
		e.t.Errorf("%q's reported sandbox changed: %+v, was %+v", name, got, state)
	}
}

func (e *cleanupEnv) setMux(f func(ctx context.Context, args []string) ([]byte, error, bool)) {
	e.mu.Lock()
	e.mux = f
	e.mu.Unlock()
}

func (e *cleanupEnv) removeSession(name string) {
	e.f.mu.Lock()
	defer e.f.mu.Unlock()
	kept := e.f.sessions[:0]
	for _, s := range e.f.sessions {
		if s.name != name {
			kept = append(kept, s)
		}
	}
	e.f.sessions = kept
}

func (e *cleanupEnv) list() {
	e.t.Helper()
	e.advance(sandboxSweepEvery + time.Second)
	if _, err := e.d.List(context.Background(), testCaller, driver.ListFilter{}); err != nil {
		e.t.Fatal(err)
	}
}

// ageDirs puts the directories past every sweep's grace period.
func (e *cleanupEnv) ageDirs(name string) {
	e.t.Helper()
	e.mu.Lock()
	old := e.now.Add(-time.Hour)
	e.mu.Unlock()
	for _, dir := range e.dirs(name) {
		if err := os.Chtimes(dir, old, old); err != nil {
			e.t.Fatal(err)
		}
	}
}

func TestCreateLosingASameNameRaceLeavesTheWinnerAlone(t *testing.T) {
	e := newCleanupEnv(t)
	// A multiplexer that takes a name once, and holds the first new-session so
	// the second create runs while the first session is not yet listed.
	var mu sync.Mutex
	taken := map[string]bool{}
	inside, release := make(chan struct{}), make(chan struct{})
	e.setMux(func(_ context.Context, args []string) ([]byte, error, bool) {
		if args[0] != "new-session" {
			return nil, nil, false
		}
		name := sessionNameOf(args)
		mu.Lock()
		dup, first := taken[name], len(taken) == 0
		taken[name] = true
		mu.Unlock()
		if dup {
			return nil, errors.New("duplicate session: " + name), true
		}
		if first {
			close(inside)
			<-release
		}
		return nil, nil, true
	})

	type result struct {
		s   fleet.Session
		err error
	}
	winner := make(chan result, 1)
	go func() {
		s, err := e.d.Create(context.Background(), testCaller, "k1", e.spec("gamma"))
		winner <- result{s, err}
	}()
	<-inside
	before, state := e.files("gamma"), e.d.sandboxStateFor("gamma")
	if len(before) == 0 || state == nil {
		t.Fatalf("setup: the first create made no files (%d) or no state (%v)", len(before), state)
	}

	// A different request, so a rewritten profile would read differently.
	second := e.spec("gamma")
	second.Sandbox = &fleet.SandboxSpec{Network: fleet.SandboxNetworkClosed}
	loser, err := e.d.Create(context.Background(), testCaller, "k2", second)

	e.assertUntouched("gamma", before, state)
	close(release)
	first := <-winner
	if first.err != nil || first.s.ID != "gamma" {
		t.Fatalf("first create = %q, %v", first.s.ID, first.err)
	}
	if err != nil || loser.ID != "gamma-2" {
		t.Errorf("second create = %q, %v; want it numbered around the name being created", loser.ID, err)
	}
}

func TestCreateWhoseContextEndedKeepsItsDirectoriesUntilTheSessionIsGone(t *testing.T) {
	e := newCleanupEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The session starts; the caller goes away before the answer arrives.
	var started string
	e.setMux(func(_ context.Context, args []string) ([]byte, error, bool) {
		if args[0] != "new-session" {
			return nil, nil, false
		}
		started = strings.Join(args, " ")
		cancel()
		return nil, errors.New("signal: killed"), true
	})
	if _, err := e.d.Create(ctx, testCaller, "k1", e.spec("gamma")); err == nil {
		t.Fatal("setup: the create was expected to fail")
	}
	before, state := e.files("gamma"), e.d.sandboxStateFor("gamma")
	if len(before) == 0 || state == nil {
		t.Fatalf("a create with an unknown outcome kept %d files and state %v", len(before), state)
	}

	// Listed: it did start, and everything stays however old.
	e.f.addSession(fakeSession{name: "gamma", paneID: "%gamma", cwd: e.cwd, pid: 900, created: 1785760000,
		title: "2_1_220", startCmd: started}, idleFixtureFor("gamma"))
	e.ageDirs("gamma")
	e.list()
	e.assertUntouched("gamma", before, state)

	// Gone: the next listing removes all of it.
	e.removeSession("gamma")
	e.ageDirs("gamma")
	e.list()
	for _, dir := range e.dirs("gamma") {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Errorf("%s outlived a session that is known to be gone: %v", dir, err)
		}
	}
	if st := e.d.sandboxStateFor("gamma"); st != nil {
		t.Errorf("a gone session still reports a sandbox: %+v", st)
	}
}

// What a timed-out create left must not describe the next session of that name:
// an unconfined one would be reported as confined, and the sweep would keep the
// report for as long as it lived.
func TestCreateDoesNotInheritWhatAnEarlierCreateLeftUnderItsName(t *testing.T) {
	e := newCleanupEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.setMux(func(_ context.Context, args []string) ([]byte, error, bool) {
		if args[0] != "new-session" {
			return nil, nil, false
		}
		cancel()
		return nil, errors.New("signal: killed"), true
	})
	if _, err := e.d.Create(ctx, testCaller, "k1", e.spec("gamma")); err == nil {
		t.Fatal("setup: the create was expected to fail")
	}
	e.setMux(nil)

	off := false
	s, err := e.d.Create(context.Background(), testCaller, "k2", fleet.SessionSpec{
		Machine: "testbox", Cwd: fleet.AbsolutePath(e.cwd), Name: "gamma", StatusLinePlanLimits: &off,
	})
	if err != nil || s.ID != "gamma" {
		t.Fatalf("create = %q, %v; a finished create must not still hold its name", s.ID, err)
	}
	e.f.addSession(fakeSession{name: "gamma", paneID: "%gamma", cwd: e.cwd, pid: 900, created: 1785760000,
		title: "2_1_220", startCmd: strings.Join(launchArgv(t, e.f), " ")}, idleFixtureFor("gamma"))
	if st := sandboxOf(t, e.d, "gamma"); st != nil {
		t.Errorf("an unsandboxed session is listed with a sandbox: %+v", st)
	}
	// What the earlier create left is nobody's, and goes after the grace period.
	e.ageDirs("gamma")
	e.list()
	for _, dir := range e.dirs("gamma") {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Errorf("%s was kept for a session that is not started with it: %v", dir, err)
		}
	}
}

// With the session names unreadable a create cannot number around a live
// session, so it must look before it writes over that session's directories.
func TestCreateThatCannotReadTheNamesLeavesALiveSessionAlone(t *testing.T) {
	cases := []struct {
		name      string
		listFails bool
		want      fleet.ErrorKind
	}{
		{"the session is listed", false, fleet.ErrorConflict},
		{"the listing fails too", true, fleet.ErrorUnreachable},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newCleanupEnv(t)
			if _, err := e.d.Create(context.Background(), testCaller, "k1", e.spec("gamma")); err != nil {
				t.Fatal(err)
			}
			e.f.addSession(fakeSession{name: "gamma", paneID: "%gamma", cwd: e.cwd, pid: 900, created: 1785760000, title: "2_1_220"}, idleFixtureFor("gamma"))
			before, state := e.files("gamma"), e.d.sandboxStateFor("gamma")
			e.setMux(func(_ context.Context, args []string) ([]byte, error, bool) {
				switch {
				case args[0] == "list-sessions":
					return nil, errors.New("lost server"), true
				case args[0] == "list-panes" && c.listFails:
					return nil, errors.New("lost server"), true
				case args[0] == "new-session":
					return nil, errors.New("duplicate session: gamma"), true
				}
				return nil, nil, false
			})

			_, err := e.d.Create(context.Background(), testCaller, "k2", e.spec("gamma"))
			var fe *fleet.Error
			if !errors.As(err, &fe) || fe.Kind != c.want {
				t.Errorf("create = %v, want %s", err, c.want)
			}
			e.assertUntouched("gamma", before, state)
		})
	}
}
