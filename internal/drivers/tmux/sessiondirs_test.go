package tmux

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// muster #755: a session's directories belong to the command it was started
// with, not to the name it has now.

// sessionCreatedAt is when every session these tests start was made: the fixed
// clock the environment begins on.
const sessionCreatedAt = 1785760000

// start creates spec and puts the session it started on the multiplexer f, with
// the command it was started with. It returns that command.
func (e *cleanupEnv) start(f *fakeMux, key, pane string, spec fleet.SessionSpec) string {
	e.t.Helper()
	var argv []string
	e.mu.Lock()
	before := e.mux
	e.mu.Unlock()
	e.setMux(func(ctx context.Context, args []string) ([]byte, error, bool) {
		if slices.Contains(args, "new-session") {
			argv = args
		}
		if before != nil {
			return before(ctx, args)
		}
		return nil, nil, false
	})
	s, err := e.d.Create(context.Background(), testCaller, key, spec)
	e.setMux(before)
	if err != nil || s.ID != spec.Name {
		e.t.Fatalf("create %q = %q, %v", spec.Name, s.ID, err)
	}
	cmd := strings.Join(argv, " ")
	f.addSession(fakeSession{name: s.ID, paneID: pane, cwd: e.cwd, pid: 900, created: sessionCreatedAt,
		title: "2_1_220", startCmd: cmd}, idleFixtureFor("gamma"))
	return cmd
}

func startedRequest() fleet.Request {
	started := time.Unix(sessionCreatedAt, 0)
	req := testCaller
	req.Expect.StartedAt = &started
	return req
}

func refOf(name string) fleet.SessionRef {
	return fleet.SessionRef{Machine: "testbox", ID: name, Name: name}
}

func (e *cleanupEnv) rename(from, to string) {
	e.t.Helper()
	if _, err := e.d.Rename(context.Background(), startedRequest(), refOf(from), to); err != nil {
		e.t.Fatalf("rename %q to %q: %v", from, to, err)
	}
}

func (e *cleanupEnv) close(name string) {
	e.t.Helper()
	if _, err := e.d.Close(context.Background(), startedRequest(), refOf(name)); err != nil {
		e.t.Fatalf("close %q: %v", name, err)
	}
}

// restarted is a new service over the same state and multiplexer.
func (e *cleanupEnv) restarted() *Driver {
	return New("testbox", withExec(e.exec), withNonce(func() string { return testNonce }),
		withClock(func() time.Time { e.mu.Lock(); defer e.mu.Unlock(); return e.now }),
		WithLoginShell(testShell), WithState(e.d.store), WithSandbox(SandboxOptions{Home: e.home}),
		WithRecordRoot(filepath.Join(e.cfg, agentProjectsDir)), WithStatusLineRelay("/opt/muster/muster", true))
}

// named is the directories a start command names, under every root.
func (e *cleanupEnv) named(cmd string) []string {
	e.t.Helper()
	var m dirMentions
	m.add(cmd)
	if len(m.all) != 1 {
		e.t.Fatalf("the start command names %v, want one id:\n%s", m.all, cmd)
	}
	var dirs []string
	for _, root := range e.d.dirRoots() {
		dirs = append(dirs, filepath.Join(root, m.all[0]))
	}
	return dirs
}

func assertDirs(t *testing.T, dirs []string, kept bool, why string) {
	t.Helper()
	for _, dir := range dirs {
		_, err := os.Stat(dir)
		if kept && err != nil {
			t.Errorf("%s: %s is gone: %v", why, dir, err)
		}
		if !kept && !os.IsNotExist(err) {
			t.Errorf("%s: %s is still there (%v)", why, dir, err)
		}
	}
}

// ageAll puts every session directory past the sweep's grace period.
func (e *cleanupEnv) ageAll() {
	e.t.Helper()
	e.mu.Lock()
	old := e.now.Add(-time.Hour)
	e.mu.Unlock()
	for _, root := range e.d.dirRoots() {
		entries, err := os.ReadDir(root)
		if err != nil {
			e.t.Fatal(err)
		}
		for _, entry := range entries {
			if err := os.Chtimes(filepath.Join(root, entry.Name()), old, old); err != nil {
				e.t.Fatal(err)
			}
		}
	}
}

// orphan makes a directory no session is started with.
func (e *cleanupEnv) orphan() []string {
	e.t.Helper()
	dir := filepath.Join(e.root, nameDirID("nobody"))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		e.t.Fatal(err)
	}
	return []string{dir}
}

func TestARenamedSessionKeepsItsDirectoriesAndIsListedWithItsSandbox(t *testing.T) {
	e := newCleanupEnv(t)
	e.start(e.f, "k1", "%10", e.spec("gamma"))
	before := e.files("gamma")
	listed := sandboxOf(t, e.d, "gamma")
	if len(before) == 0 || listed == nil {
		t.Fatalf("setup: %d files, sandbox %+v", len(before), listed)
	}

	e.rename("gamma", "delta")
	e.ageAll()
	e.list()

	if got := e.files("gamma"); !reflect.DeepEqual(got, before) {
		t.Errorf("the renamed session's files changed:\nbefore %v\nafter  %v", before, got)
	}
	if got := sandboxOf(t, e.d, "delta"); !reflect.DeepEqual(got, listed) {
		t.Errorf("after the rename it is listed with %+v, was %+v", got, listed)
	}
	d2 := e.restarted()
	if got := sandboxOf(t, d2, "delta"); !reflect.DeepEqual(got, listed) {
		t.Errorf("after a restart it is listed with %+v, was %+v", got, listed)
	}
	assertDirs(t, e.dirs("gamma"), true, "after a restart")
}

func TestACreateUnderARenamedSessionsOldNameLeavesItsDirectoriesAlone(t *testing.T) {
	e := newCleanupEnv(t)
	first := e.start(e.f, "k1", "%10", e.spec("gamma"))
	before := e.files("gamma")
	e.rename("gamma", "delta")

	second := e.spec("gamma")
	second.Sandbox = &fleet.SandboxSpec{Network: fleet.SandboxNetworkClosed}
	cmd := e.start(e.f, "k2", "%11", second)

	if got := e.files("gamma"); !reflect.DeepEqual(got, before) {
		t.Errorf("the renamed session's files changed:\nbefore %v\nafter  %v", before, got)
	}
	if a, b := e.named(first), e.named(cmd); slices.Equal(a, b) {
		t.Errorf("both sessions are started with %v", a)
	}
	e.ageAll()
	e.list()
	for name, network := range map[string]fleet.SandboxNetwork{"delta": fleet.SandboxNetworkOpen, "gamma": fleet.SandboxNetworkClosed} {
		if st := sandboxOf(t, e.d, name); st == nil || st.Network != network {
			t.Errorf("%q is listed with %+v, want its own sandbox with %s network", name, st, network)
		}
	}
	assertDirs(t, e.named(first), true, "the renamed session")
	assertDirs(t, e.named(cmd), true, "the new session")
}

// muster #717 clears what is left under a name; a renamed session's files are
// not left over, also for a create that keeps none of its own.
func TestAPlainCreateUnderARenamedSessionsOldNameLeavesItsDirectoriesAlone(t *testing.T) {
	e := newCleanupEnv(t)
	e.start(e.f, "k1", "%10", e.spec("gamma"))
	before := e.files("gamma")
	e.rename("gamma", "delta")

	off := false
	e.start(e.f, "k2", "%11", fleet.SessionSpec{
		Machine: "testbox", Cwd: fleet.AbsolutePath(e.cwd), Name: "gamma", StatusLinePlanLimits: &off,
	})

	if got := e.files("gamma"); !reflect.DeepEqual(got, before) {
		t.Errorf("the renamed session's files changed:\nbefore %v\nafter  %v", before, got)
	}
	if st := sandboxOf(t, e.d, "gamma"); st != nil {
		t.Errorf("an unsandboxed session is listed with %+v", st)
	}
	if sandboxOf(t, e.d, "delta") == nil {
		t.Error("the renamed session is listed as not confined")
	}
}

func TestACreateThatRunsInsideACloseKeepsItsOwnDirectories(t *testing.T) {
	e := newCleanupEnv(t)
	first := e.start(e.f, "k1", "%10", e.spec("gamma"))
	var second string
	e.setMux(func(_ context.Context, args []string) ([]byte, error, bool) {
		if args[0] != "kill-session" {
			return nil, nil, false
		}
		// The session is gone and its name free before the close is done.
		endWithoutClose(e.f, "gamma")
		e.setMux(nil)
		second = e.start(e.f, "k2", "%11", e.spec("gamma"))
		return nil, nil, true
	})
	e.close("gamma")
	if second == "" {
		t.Fatal("setup: the second create did not run")
	}
	assertDirs(t, e.named(second), true, "the session created while the close ran")
	assertDirs(t, e.named(first), false, "the closed session")
}

func TestClosingARenamedSessionRemovesItsDirectories(t *testing.T) {
	e := newCleanupEnv(t)
	cmd := e.start(e.f, "k1", "%10", e.spec("gamma"))
	e.rename("gamma", "delta")
	e.close("delta")
	assertDirs(t, e.named(cmd), false, "after Close")
}

func TestACloseThatCannotReadTheStartCommandsLeavesTheDirectoriesToTheSweep(t *testing.T) {
	e := newCleanupEnv(t)
	cmd := e.start(e.f, "k1", "%10", e.spec("gamma"))
	e.f.startReadErr = errors.New("server exited unexpectedly")
	e.close("gamma")
	endWithoutClose(e.f, "gamma")
	assertDirs(t, e.named(cmd), true, "after a close that read nothing")

	e.f.startReadErr = nil
	e.ageAll()
	e.list()
	assertDirs(t, e.named(cmd), false, "after the next sweep")
}

// Unknown is not "no": without every start command, nothing is removed.
func TestASweepThatCannotReadEveryStartCommandRemovesNothing(t *testing.T) {
	cases := map[string]func(e *cleanupEnv){
		"the read fails": func(e *cleanupEnv) { e.f.startReadErr = errors.New("server exited unexpectedly") },
		"a listed session is missing from the read": func(e *cleanupEnv) {
			e.setMux(func(ctx context.Context, args []string) ([]byte, error, bool) {
				if args[0] != "list-panes" || !strings.Contains(args[len(args)-1], "#{pane_start_command}") {
					return nil, nil, false
				}
				out, err := e.f.exec(ctx, "tmux", args...)
				var kept []string
				for _, row := range strings.SplitAfter(string(out), testNonce+"R\n") {
					if !strings.HasPrefix(row, "delta"+testNonce) {
						kept = append(kept, row)
					}
				}
				return []byte(strings.Join(kept, "")), err, true
			})
		},
	}
	for name, breakRead := range cases {
		t.Run(name, func(t *testing.T) {
			e := newCleanupEnv(t)
			cmd := e.start(e.f, "k1", "%10", e.spec("gamma"))
			e.rename("gamma", "delta")
			orphan := e.orphan()
			e.ageAll()
			breakRead(e)
			e.list()
			assertDirs(t, e.named(cmd), true, "the renamed session")
			assertDirs(t, orphan, true, "a directory nobody may own")

			e.f.startReadErr = nil
			e.setMux(nil)
			e.list()
			assertDirs(t, e.named(cmd), true, "the renamed session")
			assertDirs(t, orphan, false, "an orphan, once the commands are read")
		})
	}
}

// With no session listed there is no row to miss from a failed read, so only
// the failure itself keeps what is there: a server that could not be read may
// hold sessions the listing did not show.
func TestASweepThatListsNobodyAndCannotReadRemovesNothing(t *testing.T) {
	e := newCleanupEnv(t)
	e.f.mu.Lock()
	e.f.sessions = nil // the listing has no row
	e.f.mu.Unlock()
	orphan := e.orphan() // the only directory there is
	old := e.now.Add(-time.Hour)
	if err := os.Chtimes(orphan[0], old, old); err != nil {
		t.Fatal(err)
	}
	e.f.startReadErr = errors.New("server exited unexpectedly")
	sweepListed(t, e.d)
	assertDirs(t, orphan, true, "a failed read")

	e.f.startReadErr = nil
	e.advance(sandboxSweepEvery + time.Second)
	sweepListed(t, e.d)
	assertDirs(t, orphan, false, "an orphan, once the commands are read")
}

// A session on the default server of a driver that has its own (muster #545).
func TestASweepReadsTheStartCommandsOfBothServers(t *testing.T) {
	def, _ := defWithMemory(t, "x")
	e := &cleanupEnv{sandboxEnv: newSandboxEnv(t, WithStatusLineRelay("/opt/muster/muster", true), liveDeadline(), WithServer("muster-x")), def: def}
	named := &fakeMux{captures: map[string]string{}}
	var defaultReadErr error
	serve := func(ctx context.Context, args []string) ([]byte, error, bool) {
		if args[0] == "-L" {
			out, err := named.exec(ctx, "tmux", args[2:]...)
			return out, err, true
		}
		if defaultReadErr != nil && args[0] == "list-panes" && strings.Contains(args[len(args)-1], "#{pane_start_command}") {
			return nil, defaultReadErr, true
		}
		return nil, nil, false
	}
	e.setMux(serve)
	// Started on the default server, as one made before the service had its own.
	cmd := e.start(e.f, "k1", "%10", e.spec("gamma"))
	e.list()
	e.rename("gamma", "delta")
	orphan := e.orphan()
	e.ageAll()

	d2 := New("testbox", withExec(e.exec), withNonce(func() string { return testNonce }),
		withClock(func() time.Time { e.mu.Lock(); defer e.mu.Unlock(); return e.now }),
		WithState(e.d.store), WithSandbox(SandboxOptions{Home: e.home}), WithServer("muster-x"),
		WithStatusLineRelay("/opt/muster/muster", true))
	defaultReadErr = errors.New("server exited unexpectedly")
	sweepListed(t, d2)
	assertDirs(t, e.named(cmd), true, "the default server could not be read")
	assertDirs(t, orphan, true, "the default server could not be read")

	defaultReadErr = nil
	e.advance(sandboxSweepEvery + time.Second)
	sweepListed(t, d2)
	assertDirs(t, e.named(cmd), true, "a renamed session on the default server")
	assertDirs(t, orphan, false, "an orphan, once both servers are read")
}

// The directories are written before the session exists, so no start command
// names them yet.
func TestAListingWhileASessionStartsLeavesItsDirectories(t *testing.T) {
	e := newCleanupEnv(t)
	ran := false
	e.setMux(func(_ context.Context, args []string) ([]byte, error, bool) {
		if args[0] != "new-session" {
			return nil, nil, false
		}
		ran = true
		e.ageAll()
		e.list()
		return nil, nil, false
	})
	cmd := e.start(e.f, "k1", "%10", e.spec("gamma"))
	if !ran {
		t.Fatal("setup: no listing ran during the start")
	}
	assertDirs(t, e.named(cmd), true, "a session that was starting")
}

// muster #838 left this: a hand-made session under an ended session's name kept
// what that one left, for as long as it lived.
func TestAHandMadeSessionDoesNotKeepAnEndedSessionsDirectories(t *testing.T) {
	e := newCleanupEnv(t)
	cmd := e.start(e.f, "k1", "%10", e.spec("gamma"))
	endWithoutClose(e.f, "gamma")
	e.f.addSession(fakeSession{name: "gamma", paneID: "%11", cwd: e.cwd, pid: 901, created: sessionCreatedAt,
		title: "2_1_220", startCmd: "-zsh"}, idleFixtureFor("gamma"))
	e.ageAll()
	e.list()
	assertDirs(t, e.named(cmd), false, "an ended session's leftovers")
}

func TestARenamedRelayedSessionsConversationStillRecordsTheOptIn(t *testing.T) {
	e := newCleanupEnv(t)
	on := true
	e.start(e.f, "k1", "%10", fleet.SessionSpec{
		Machine: "testbox", Cwd: fleet.AbsolutePath(e.cwd), Name: "gamma", StatusLinePlanLimits: &on,
	})
	writeRecord(t, filepath.Join(e.cfg, agentProjectsDir), e.cwd, "conv-renamed", "gamma", time.Unix(sessionCreatedAt+1, 0))
	e.rename("gamma", "delta")
	if _, err := e.d.List(context.Background(), testCaller, driver.ListFilter{}); err != nil {
		t.Fatal(err)
	}
	if !e.d.statusLineOptInFor("conv-renamed") {
		t.Error("a renamed session started with the relay was not remembered")
	}
}

func TestDirMentions(t *testing.T) {
	a, b := nameDirID("a"), nameDirID("b")
	for name, c := range map[string]struct {
		command                string
		all, confined, relayed []string
	}{
		"a sandbox": {
			command: "/usr/bin/env TMPDIR=/s/sandbox/" + a + "/work/tmp sandbox-exec -f /s/sandbox/" + a + "/profile.sb agent",
			all:     []string{a}, confined: []string{a},
		},
		"a quoted path with a space": {
			command: `env sandbox-exec -f "/two words/sandbox/` + a + `/profile.sb" agent`,
			all:     []string{a}, confined: []string{a},
		},
		"the Linux launcher": {
			command: "muster __sandbox-exec --policy-file /s/sandbox/" + a + "/policy.json -- agent",
			all:     []string{a}, confined: []string{a},
		},
		"a working directory in another session's temporary directory": {
			command: "sh /s/sandbox/" + a + "/work/tmp/job sandbox-exec -f /s/sandbox/" + b + "/profile.sb agent",
			all:     []string{a, b}, confined: []string{b},
		},
		"a temporary directory alone": {
			command: "/usr/bin/env TMPDIR=/s/sandbox/" + a + "/work/tmp agent",
			all:     []string{a},
		},
		"a directory called like a policy file": {
			command: "agent /s/sandbox/" + a + "/profile.sb/job /s/sandbox/" + a + "/policy.json.d",
			all:     []string{a},
		},
		"a definition as the last argument": {
			command: "agent --plugin-dir /s/agentspec/" + a,
			all:     []string{a},
		},
		"a relay is not a sandbox": {
			command: "agent --settings /s/statusline/" + b + "/settings.json --plugin-dir /s/agentspec/" + a + `"`,
			all:     []string{b, a}, relayed: []string{b},
		},
		"not an id": {
			command: "agent --x /s/" + a + "0 /s/s-short /s/s-" + strings.Repeat("z", dirIDDigits) + " " + a,
		},
	} {
		var m dirMentions
		m.add(c.command)
		if !slices.Equal(m.all, c.all) || !slices.Equal(m.confined, c.confined) || !slices.Equal(m.relayed, c.relayed) {
			t.Errorf("%s: %+v, want all %v confined %v relayed %v", name, m, c.all, c.confined, c.relayed)
		}
	}
}

// A sweep must not remove what a close has read and not yet removed: the close
// would free the id in the middle, a create would take it, and the sweep's older
// answer does not name that session.
func TestASweepLeavesAClosingSessionsDirectoriesToTheClose(t *testing.T) {
	e := newCleanupEnv(t)
	e.start(e.f, "k1", "%10", e.spec("gamma"))
	e.ageAll()

	killed, finishKill, closed := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var second string
	swept := false
	finish := func() {
		close(finishKill)
		<-closed
		second = e.start(e.f, "k2", "%11", e.spec("gamma"))
	}
	reads := 0
	e.setMux(func(ctx context.Context, args []string) ([]byte, error, bool) {
		switch {
		case args[0] == "kill-session":
			endWithoutClose(e.f, "gamma")
			close(killed)
			<-finishKill // the server has done it; its client answers late
			return nil, nil, true
		case isStartRead(args):
			if reads++; reads == 1 {
				return nil, nil, false // the close's own read, before the kill
			}
			// Only a sweep that collected the directories gets here.
			swept = true
			out, err := e.f.exec(ctx, "tmux", args...)
			e.setMux(nil)
			finish()
			return out, err, true
		}
		return nil, nil, false
	})
	go func() {
		defer close(closed)
		if _, err := e.d.Close(context.Background(), startedRequest(), refOf("gamma")); err != nil {
			t.Errorf("close: %v", err)
		}
	}()
	<-killed
	e.list()
	if !swept {
		e.setMux(nil)
		finish()
	}
	assertDirs(t, e.named(second), true, "the session created after the close")
}

// The close holds its ids from before the kill, so a sweep that runs while the
// kill is out neither removes them nor frees the id for the next create.
func TestACreateDuringACloseAndASweepKeepsItsDirectories(t *testing.T) {
	e := newCleanupEnv(t)
	first := e.start(e.f, "k1", "%10", e.spec("gamma"))
	e.ageAll()
	var second string
	e.setMux(func(_ context.Context, args []string) ([]byte, error, bool) {
		if args[0] != "kill-session" {
			return nil, nil, false
		}
		endWithoutClose(e.f, "gamma")
		e.setMux(nil)
		e.list()
		second = e.start(e.f, "k2", "%11", e.spec("gamma"))
		return nil, nil, true
	})
	e.close("gamma")
	assertDirs(t, e.named(second), true, "the session created while the close ran")
	assertDirs(t, e.named(first), false, "the closed session")
}

// A sweep holds what it may remove while it reads the start commands: whatever
// else removes it meanwhile, no create is given the id back before the sweep is
// done.
func TestACreateIsNotGivenAnIDASweepMayStillRemove(t *testing.T) {
	e := newCleanupEnv(t)
	first := e.start(e.f, "k1", "%10", e.spec("gamma"))
	endWithoutClose(e.f, "gamma")
	e.ageAll()
	var second string
	e.setMux(func(ctx context.Context, args []string) ([]byte, error, bool) {
		if !isStartRead(args) {
			return nil, nil, false
		}
		out, err := e.f.exec(ctx, "tmux", args...) // before the next session
		e.setMux(nil)
		for _, dir := range e.named(first) {
			if err := os.RemoveAll(dir); err != nil {
				t.Fatal(err)
			}
		}
		second = e.start(e.f, "k2", "%11", e.spec("gamma"))
		return out, err, true
	})
	e.list()
	if second == "" {
		t.Fatal("setup: the sweep read no start commands")
	}
	assertDirs(t, e.named(second), true, "the session created while the sweep read")
}

func TestACloseLeavesAnIDASweepHolds(t *testing.T) {
	e := newCleanupEnv(t)
	cmd := e.start(e.f, "k1", "%10", e.spec("gamma"))
	e.ageAll()
	ran := false
	e.setMux(func(ctx context.Context, args []string) ([]byte, error, bool) {
		if !isStartRead(args) {
			return nil, nil, false
		}
		out, err := e.f.exec(ctx, "tmux", args...)
		e.setMux(nil)
		ran = true
		e.close("gamma")
		endWithoutClose(e.f, "gamma") // the fake's kill removes no session
		assertDirs(t, e.named(cmd), true, "a close during a sweep that holds them")
		return out, err, true
	})
	// This service has not listed the session, so the sweep asks about it.
	sweepListed(t, e.d)
	if !ran {
		t.Fatal("setup: the sweep read no start commands")
	}
	e.advance(sandboxSweepEvery + time.Second)
	sweepListed(t, e.d)
	assertDirs(t, e.named(cmd), false, "the sweep after that")
}

// A hold ends with the party that took it, so the name's own id, the one an
// older build looks under, is used again.
func TestAnIDIsFreeAgainOnceItsDirectoriesAreRemoved(t *testing.T) {
	e := newCleanupEnv(t)
	first := e.start(e.f, "k1", "%10", e.spec("gamma"))
	e.close("gamma")
	endWithoutClose(e.f, "gamma") // the fake's kill removes no session
	second := e.start(e.f, "k2", "%11", e.spec("gamma"))
	if a, b := e.named(first), e.named(second); !slices.Equal(a, b) {
		t.Errorf("after a close the name's id is not used again: %v then %v", a, b)
	}

	// A kill that fails gives the hold up too, or nothing could remove them.
	e.setMux(func(_ context.Context, args []string) ([]byte, error, bool) {
		if args[0] == "kill-session" {
			return nil, errors.New("server exited unexpectedly"), true
		}
		return nil, nil, false
	})
	if _, err := e.d.Close(context.Background(), startedRequest(), refOf("gamma")); err == nil {
		t.Fatal("setup: the close did not fail")
	}
	e.setMux(nil)
	endWithoutClose(e.f, "gamma")
	e.ageAll()
	e.list()
	assertDirs(t, e.named(second), false, "an ended session, after a close that failed")
	third := e.start(e.f, "k3", "%12", e.spec("gamma"))
	if a, b := e.named(first), e.named(third); !slices.Equal(a, b) {
		t.Errorf("after a sweep the name's id is not used again: %v then %v", a, b)
	}
}

func TestACreateIsNotGivenAnIDThatIsInUse(t *testing.T) {
	e := newCleanupEnv(t)
	claim := func(name string) (string, func()) {
		t.Helper()
		id, release, err := e.d.claimDirID(name)
		if err != nil {
			t.Fatal(err)
		}
		return id, release
	}

	// A create still running, before it has made anything.
	id, release := claim("alpha")
	other, releaseOther := claim("alpha")
	if other == id {
		t.Errorf("two running creates were both given %s", id)
	}
	releaseOther()
	release()
	if again, done := claim("alpha"); again != nameDirID("alpha") {
		t.Errorf("a released id is not used again: %s", again)
	} else {
		done()
	}

	// A directory under any one root.
	for i, root := range e.d.dirRoots() {
		name := "root-" + strconv.Itoa(i)
		if err := os.MkdirAll(filepath.Join(root, nameDirID(name)), 0o700); err != nil {
			t.Fatal(err)
		}
		got, done := claim(name)
		done()
		if got == nameDirID(name) {
			t.Errorf("an id with a directory under %s was given out", root)
		}
	}

	// A session this service has read that names it, though its files are gone.
	cmd := e.start(e.f, "k1", "%10", e.spec("gamma"))
	e.list()
	for _, dir := range e.named(cmd) {
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
	}
	got, done := claim("gamma")
	done()
	if got == nameDirID("gamma") {
		t.Error("an id a listed session is started with was given out")
	}
}

// Confinement is running under a policy, not naming a directory: a session
// started below another one's private temporary directory names it too.
func TestAWorkingDirectoryInAnotherSessionsTmpDoesNotMakeASessionConfined(t *testing.T) {
	for name, own := range map[string]*fleet.SandboxSpec{
		"no sandbox": nil,
		"its own":    {Network: fleet.SandboxNetworkClosed},
	} {
		t.Run(name, func(t *testing.T) {
			e := newCleanupEnv(t)
			first := e.start(e.f, "k1", "%10", e.spec("gamma"))
			cwd := filepath.Join(newSandboxLayout(e.root, "gamma").tmp, "job")
			if err := os.MkdirAll(cwd, 0o700); err != nil {
				t.Fatal(err)
			}
			off := false
			e.start(e.f, "k2", "%11", fleet.SessionSpec{
				Machine: "testbox", Cwd: fleet.AbsolutePath(cwd), Name: "worker",
				Sandbox: own, StatusLinePlanLimits: &off,
			})

			got := sandboxOf(t, e.d, "worker")
			switch {
			case own == nil && got != nil:
				t.Errorf("an unconfined session is listed as confined: %+v", got)
			case own != nil && (got == nil || got.Network != own.Network):
				t.Errorf("a session confined with a %s network is listed with %+v", own.Network, got)
			}
			assertDirs(t, e.named(first), true, "the session it is started below")
		})
	}
}

// A build that named directories by session name let a create write over the
// report of a renamed session whose old name it took.
func TestAReportWrittenAfterASessionStartedIsNotItsOwn(t *testing.T) {
	e := newCleanupEnv(t)
	cmd := e.start(e.f, "k1", "%10", e.spec("gamma"))
	e.f.addSession(fakeSession{name: "delta", paneID: "%11", cwd: e.cwd, pid: 901, created: sessionCreatedAt - 3600,
		title: "2_1_220", startCmd: cmd}, idleFixtureFor("gamma"))
	// What that build writes carries no mark of a directory of its own, and this
	// service reads it from disk, started again since.
	report := sandboxLayoutAt(e.root, nameDirID("gamma")).report
	b, err := os.ReadFile(report)
	if err != nil {
		t.Fatal(err)
	}
	older := strings.Replace(string(b), `,"ownDirectory":true`, "", 1)
	if older == string(b) {
		t.Fatalf("setup: the report carries no mark: %s", b)
	}
	if err := os.WriteFile(report, []byte(older), 0o600); err != nil {
		t.Fatal(err)
	}
	d := e.restarted()
	if st := sandboxOf(t, d, "delta"); st != nil {
		t.Errorf("the older session is listed with the later create's report: %+v", st)
	}
	if sandboxOf(t, d, "gamma") == nil {
		t.Error("the session the report is for is listed as not confined")
	}
}

// A pane is read again when it shows another run: the multiplexer gives pane
// ids out again after it restarts.
func TestAnotherRunOnAListedPaneIsReadAgain(t *testing.T) {
	for name, run := range map[string]fakeSession{
		"another process":    {pid: 901, created: sessionCreatedAt},
		"another start time": {pid: 900, created: sessionCreatedAt + 5},
	} {
		t.Run(name, func(t *testing.T) {
			e := newCleanupEnv(t)
			e.start(e.f, "k1", "%10", e.spec("gamma"))
			if sandboxOf(t, e.d, "gamma") == nil {
				t.Fatal("setup: not listed as confined")
			}
			endWithoutClose(e.f, "gamma")
			run.name, run.paneID, run.cwd, run.title, run.startCmd = "gamma", "%10", e.cwd, "2_1_220", "-zsh"
			e.f.addSession(run, idleFixtureFor("gamma"))
			if st := sandboxOf(t, e.d, "gamma"); st != nil {
				t.Errorf("a session made by hand is listed with %+v", st)
			}
		})
	}
}

// A session replaced between the listing and the read of start commands: what
// the read shows is not this row's.
func TestStartCommandsOfAnotherRunUnderTheNameAreNotBelieved(t *testing.T) {
	e := newCleanupEnv(t)
	e.start(e.f, "k1", "%10", e.spec("gamma"))
	e.setMux(func(ctx context.Context, args []string) ([]byte, error, bool) {
		if !isStartRead(args) {
			return nil, nil, false
		}
		out, err := e.f.exec(ctx, "tmux", args...)
		at := testNonce + "F" + strconv.Itoa(sessionCreatedAt)
		return []byte(strings.ReplaceAll(string(out), at, testNonce+"F"+strconv.Itoa(sessionCreatedAt+9))), err, true
	})
	if st := sandboxOf(t, e.d, "gamma"); st != nil {
		t.Errorf("listed with another run's sandbox: %+v", st)
	}
	e.setMux(nil)
	if sandboxOf(t, e.d, "gamma") == nil {
		t.Error("the miss was remembered")
	}
}

// A grouped view, or a window somebody linked, is started with the same
// directories under another name.
func TestACloseKeepsWhatAnotherSessionNames(t *testing.T) {
	e := newCleanupEnv(t)
	cmd := e.start(e.f, "k1", "%10", e.spec("gamma"))
	e.f.addSession(fakeSession{name: "view", paneID: "%11", cwd: e.cwd, pid: 900, created: sessionCreatedAt,
		title: "2_1_220", startCmd: cmd}, idleFixtureFor("gamma"))
	e.close("gamma")
	assertDirs(t, e.named(cmd), true, "another session is started with them")
}

// muster #545: a session is closed on the server it is on, and its directories
// are read from that one.
func TestACloseRemovesTheDirectoriesOfASessionOnEitherServer(t *testing.T) {
	for _, onDefault := range []bool{false, true} {
		t.Run("default server "+strconv.FormatBool(onDefault), func(t *testing.T) {
			def, _ := defWithMemory(t, "x")
			e := &cleanupEnv{sandboxEnv: newSandboxEnv(t, WithStatusLineRelay("/opt/muster/muster", true), liveDeadline(), WithServer("muster-x")), def: def}
			named := &fakeMux{captures: map[string]string{}}
			e.setMux(func(ctx context.Context, args []string) ([]byte, error, bool) {
				if args[0] == "-L" {
					out, err := named.exec(ctx, "tmux", args[2:]...)
					return out, err, true
				}
				return nil, nil, false
			})
			on := named
			if onDefault {
				on = e.f
			}
			cmd := e.start(on, "k1", "%10", e.spec("gamma"))
			e.list()
			e.close("gamma")
			assertDirs(t, e.named(cmd), false, "after Close")
		})
	}
}

// An answer cut off inside a row is not all of it, so nothing is removed.
func TestASweepThatIsAnsweredInPartRemovesNothing(t *testing.T) {
	e := newCleanupEnv(t)
	cmd := e.start(e.f, "k1", "%10", e.spec("gamma"))
	orphan := e.orphan()
	e.ageAll()
	e.setMux(func(ctx context.Context, args []string) ([]byte, error, bool) {
		if !isStartRead(args) {
			return nil, nil, false
		}
		out, err := e.f.exec(ctx, "tmux", args...)
		s := string(out)
		return []byte(s[:strings.Index(s, "/"+nameDirID("gamma"))]), err, true
	})
	sweepListed(t, e.d)
	assertDirs(t, e.named(cmd), true, "a cut answer")
	assertDirs(t, orphan, true, "a cut answer")
}

func isStartRead(args []string) bool {
	return args[0] == "list-panes" && strings.Contains(args[len(args)-1], "#{pane_start_command}")
}
