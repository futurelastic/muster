package tmux

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// muster #717, the faults the first fix brought with it: holding a name must not
// let one idempotency key start two sessions, must not make a create wait past
// its caller's deadline, and what a create keeps or clears must still be right
// when the context has ended or a server's names cannot be read.

// startingMux is a multiplexer that lists what it started. before runs ahead of
// each new-session, with the number of that attempt.
func startingMux(e *cleanupEnv, before func(n int) error) (started func() []string) {
	var mu sync.Mutex
	var names []string
	attempts := 0
	e.setMux(func(_ context.Context, args []string) ([]byte, error, bool) {
		if args[0] != "new-session" {
			return nil, nil, false
		}
		mu.Lock()
		attempts++
		n := attempts
		mu.Unlock()
		if before != nil {
			if err := before(n); err != nil {
				return nil, err, true
			}
		}
		name := sessionNameOf(args)
		e.f.addSession(fakeSession{name: name, paneID: "%" + name, cwd: e.cwd, pid: 900, created: 1785760000, title: "2_1_220"}, idleFixtureFor(name))
		mu.Lock()
		names = append(names, name)
		mu.Unlock()
		return nil, nil, true
	})
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), names...)
	}
}

// Spec section 10: a repeat of a key returns the existing session. A repeat that
// arrives while the first create is still running is a repeat too.
func TestCreateWithTheSameKeyWhileTheFirstRunsStartsOneSession(t *testing.T) {
	e := newCleanupEnv(t)
	inside, release := make(chan struct{}), make(chan struct{})
	started := startingMux(e, func(n int) error {
		if n == 1 {
			close(inside)
			<-release
		}
		return nil
	})
	first := make(chan error, 1)
	go func() {
		_, err := e.d.Create(context.Background(), testCaller, "one-key", e.spec("gamma"))
		first <- err
	}()
	<-inside
	time.AfterFunc(200*time.Millisecond, func() { close(release) })
	second, err := e.d.Create(context.Background(), testCaller, "one-key", e.spec("gamma"))
	if ferr := <-first; ferr != nil {
		t.Fatalf("first create: %v", ferr)
	}
	if err != nil || second.ID != "gamma" || !second.Replayed {
		t.Errorf("second create = %q replayed=%v, %v; want the first one's session", second.ID, second.Replayed, err)
	}
	if got := started(); len(got) != 1 {
		t.Errorf("one key started %v", got)
	}
}

// liveUnconfined is a session named gamma that nothing confines, on a
// multiplexer whose list-sessions is answered by names.
func liveUnconfined(e *cleanupEnv, names func(ctx context.Context) ([]byte, error, bool), start func() error) {
	e.f.addSession(fakeSession{name: "gamma", paneID: "%gamma", cwd: e.cwd, pid: 900, created: 1785760000, title: "2_1_220"}, idleFixtureFor("gamma"))
	e.setMux(func(ctx context.Context, args []string) ([]byte, error, bool) {
		switch args[0] {
		case "list-sessions":
			return names(ctx)
		case "new-session":
			return nil, start(), true
		}
		// What exec.CommandContext does with an ended context.
		if ctx.Err() != nil {
			return nil, ctx.Err(), true
		}
		return nil, nil, false
	})
}

func (e *cleanupEnv) assertUnconfined(name string) {
	e.t.Helper()
	if st := e.d.sandboxStateFor(name); st != nil {
		e.t.Errorf("the live unconfined session %q is reported as sandboxed: %s", name, st.Mechanism)
	}
	for _, dir := range e.dirs(name) {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			e.t.Errorf("%s was left under a live session that did not make it: %v", dir, err)
		}
	}
}

func TestCreateNeverReportsALiveUnconfinedSessionAsSandboxed(t *testing.T) {
	t.Run("the listing runs past the deadline", func(t *testing.T) {
		e := newCleanupEnv(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		liveUnconfined(e, func(context.Context) ([]byte, error, bool) {
			cancel()
			return nil, errors.New("signal: killed"), true
		}, func() error { return errors.New("context canceled") })
		if _, err := e.d.Create(ctx, testCaller, "k", e.spec("gamma")); err == nil {
			t.Fatal("setup: the create was expected to fail")
		}
		e.assertUnconfined("gamma")
	})
	t.Run("the listing fails and new-session never answers", func(t *testing.T) {
		e := newCleanupEnv(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		liveUnconfined(e, func(context.Context) ([]byte, error, bool) {
			return nil, errors.New("server exited unexpectedly"), true
		}, func() error { cancel(); return errors.New("signal: killed") })
		_, err := e.d.Create(ctx, testCaller, "k", e.spec("gamma"))
		var fe *fleet.Error
		if !errors.As(err, &fe) || fe.Kind != fleet.ErrorConflict {
			t.Errorf("create = %v, want a conflict", err)
		}
		e.assertUnconfined("gamma")
	})
}

// A context that ended before new-session asked the multiplexer nothing, so
// nothing can have started and nothing is left.
func TestCreateWhoseContextEndedBeforeTheStartLeavesNothing(t *testing.T) {
	creds, store := credentialStoreForTest(t)
	def, _ := defWithMemory(t, "x")
	e := &cleanupEnv{sandboxEnv: newSandboxEnv(t, WithStatusLineRelay("/opt/muster/muster", true), liveDeadline(), WithSessionCredentials(store)), def: def}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.setMux(func(_ context.Context, args []string) ([]byte, error, bool) {
		switch args[0] {
		case "list-sessions":
			// Read, and then the caller goes away.
			cancel()
			return []byte("beta\n"), nil, true
		case "new-session":
			return nil, errors.New("context canceled"), true
		}
		return nil, nil, false
	})
	if _, err := e.d.Create(ctx, testCaller, "k", e.spec("gamma")); err == nil {
		t.Fatal("setup: the create was expected to fail")
	}
	e.assertUnconfined("gamma")
	if n := tokenFilesForTest(t, creds); n != 0 {
		t.Errorf("%d session token files left for a session nothing asked for", n)
	}
}

// twoServers puts gamma, sandboxed and live, on the default server of a driver
// that has its own.
func twoServers(t *testing.T) (*cleanupEnv, func(defaultNames error)) {
	t.Helper()
	def, _ := defWithMemory(t, "x")
	e := &cleanupEnv{sandboxEnv: newSandboxEnv(t, WithStatusLineRelay("/opt/muster/muster", true), liveDeadline(), WithServer("muster-x")), def: def}
	named := &fakeMux{captures: map[string]string{}}
	serve := func(defaultNames error) {
		e.setMux(func(ctx context.Context, args []string) ([]byte, error, bool) {
			if args[0] == "-L" {
				out, err := named.exec(ctx, "tmux", args[2:]...)
				return out, err, true
			}
			if args[0] == "list-sessions" && defaultNames != nil {
				return nil, defaultNames, true
			}
			return nil, nil, false
		})
	}
	serve(nil)
	if _, err := e.d.Create(context.Background(), testCaller, "k1", e.spec("gamma")); err != nil {
		t.Fatal(err)
	}
	e.f.addSession(fakeSession{name: "gamma", paneID: "%gamma", cwd: e.cwd, pid: 900, created: 1785760000, title: "2_1_220"}, idleFixtureFor("gamma"))
	return e, serve
}

func TestCreateThatCannotReadTheDefaultServersNamesLeavesItsSessionsAlone(t *testing.T) {
	e, serve := twoServers(t)
	before, state := e.files("gamma"), e.d.sandboxStateFor("gamma")
	serve(errors.New("server exited unexpectedly"))
	off := false
	_, err := e.d.Create(context.Background(), testCaller, "k2", fleet.SessionSpec{
		Machine: "testbox", Cwd: fleet.AbsolutePath(e.cwd), Name: "gamma", StatusLinePlanLimits: &off,
	})
	var fe *fleet.Error
	if !errors.As(err, &fe) || fe.Kind != fleet.ErrorConflict {
		t.Errorf("create = %v, want a conflict", err)
	}
	e.assertUntouched("gamma", before, state)
}

// A default server that is not running holds no names: that is an answer.
func TestNamesAreListedWhenNoDefaultServerIsRunning(t *testing.T) {
	e, serve := twoServers(t)
	serve(&exec.ExitError{Stderr: []byte("no server running on /x\n")})
	withRefusalProven()(e.d)
	claim, release, ok := e.d.claimName(context.Background(), "delta", "")
	if !ok || !claim.listed {
		t.Fatalf("claim = %+v ok=%v, want the names read", claim, ok)
	}
	release()
}

func TestCreateDoesNotWaitBehindAnotherCreatesListing(t *testing.T) {
	e := newCleanupEnv(t)
	inside, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	e.setMux(func(_ context.Context, args []string) ([]byte, error, bool) {
		if args[0] != "list-sessions" {
			return nil, nil, false
		}
		first := false
		once.Do(func() { first = true })
		if first {
			close(inside)
			<-release
		}
		return nil, nil, false
	})
	stuck := make(chan struct{})
	go func() {
		defer close(stuck)
		_, _ = e.d.Create(context.Background(), testCaller, "k1", e.spec("one"))
	}()
	<-inside

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := e.d.Create(ctx, testCaller, "k2", e.spec("two"))
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("second create: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("a create with a 2 s deadline is still waiting behind another create's listing")
	}
	close(release)
	<-stuck
}

// A repeat waits for the first create only as long as its own caller does.
func TestCreateWaitingOnItsKeyKeepsItsCallersDeadline(t *testing.T) {
	e := newCleanupEnv(t)
	inside, release := make(chan struct{}), make(chan struct{})
	started := startingMux(e, func(int) error {
		close(inside)
		<-release
		return nil
	})
	first := make(chan error, 1)
	go func() {
		_, err := e.d.Create(context.Background(), testCaller, "one-key", e.spec("gamma"))
		first <- err
	}()
	<-inside
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := e.d.Create(ctx, testCaller, "one-key", e.spec("gamma"))
	var fe *fleet.Error
	// muster #757: a call that only waited asked the runtime for nothing.
	if !errors.As(err, &fe) || fe.Kind != fleet.ErrorUnreachable || !fe.Retryable || !fe.AskedNothing {
		t.Errorf("waiting create = %v, want a retryable unreachable that asked nothing", err)
	}
	close(release)
	if ferr := <-first; ferr != nil {
		t.Fatalf("first create: %v", ferr)
	}
	if got := started(); len(got) != 1 {
		t.Errorf("one key started %v", got)
	}
}

// The first create's session started and its answer was lost, while a repeat of
// the key was already waiting: the repeat finds that session.
func TestCreateWaitingOnAKeyWhoseOutcomeWasLostFindsTheSession(t *testing.T) {
	e := newCleanupEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	inside, release := make(chan struct{}), make(chan struct{})
	starts, command := 0, ""
	e.setMux(func(_ context.Context, args []string) ([]byte, error, bool) {
		if format := args[len(args)-1]; args[0] == "list-panes" && strings.Contains(format, "#{pane_start_command}") {
			return []byte("gamma" + testNonce + "F1785760000" + testNonce + "F" + command + testNonce + "R\n"), nil, true
		}
		if args[0] != "new-session" {
			return nil, nil, false
		}
		starts++
		if starts > 1 {
			return nil, nil, true
		}
		close(inside)
		<-release
		e.f.addSession(fakeSession{name: "gamma", paneID: "%gamma", cwd: e.cwd, pid: 900, created: 1785760000, title: "2_1_220"}, idleFixtureFor("gamma"))
		// muster #757: a session is found by the mark in its start command.
		command = strings.Join(args, " ")
		cancel()
		return nil, errors.New("signal: killed"), true
	})
	first := make(chan error, 1)
	go func() {
		_, err := e.d.Create(ctx, testCaller, "one-key", e.spec("gamma"))
		first <- err
	}()
	<-inside
	go func() {
		for !e.d.keyAwaited("one-key") {
			time.Sleep(time.Millisecond)
		}
		close(release)
	}()
	second, err := e.d.Create(context.Background(), testCaller, "one-key", e.spec("gamma"))
	if ferr := <-first; ferr == nil {
		t.Fatal("setup: the first create was expected to fail")
	}
	if err != nil || second.ID != "gamma" || !second.Replayed || starts != 1 {
		t.Errorf("waiting create = %q replayed=%v, %v after %d starts; want the session already there", second.ID, second.Replayed, err, starts)
	}
}

// keyAwaited is whether a call is waiting on a held key.
func (d *Driver) keyAwaited(key string) bool {
	d.keyMu.Lock()
	defer d.keyMu.Unlock()
	h := d.heldKeys[key]
	return h != nil && h.waiting > 0
}
