package tmux

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// muster #838: a report is kept under a session's name, and a name is reused. A
// listing says a session is confined only when that session was started under
// the report's private directory, which its pane's start command names.

// confinedGamma creates gamma sandboxed and puts the session the create started
// on the multiplexer, with the start command the create asked for.
func confinedGamma(t *testing.T) (*sandboxEnv, string) {
	t.Helper()
	e := newSandboxEnv(t)
	if _, err := e.create("k1", "gamma", &fleet.SandboxSpec{}); err != nil {
		t.Fatal(err)
	}
	cmd := strings.Join(launchArgv(t, e.f), " ")
	e.f.addSession(fakeSession{name: "gamma", paneID: "%10", cwd: e.cwd, pid: 900, created: 1785760000,
		title: "2_1_220", startCmd: cmd}, idleFixtureFor("gamma"))
	return e, cmd
}

// restartedDriver is a new service over the same state and multiplexer.
func restartedDriver(e *sandboxEnv) *Driver {
	return New("testbox", withExec(e.exec), withNonce(func() string { return testNonce }), WithState(e.d.store),
		WithSandbox(SandboxOptions{Home: e.home}), WithRecordRoot(filepath.Join(e.cfg, agentProjectsDir)))
}

// sandboxOf is what both reads say of name, which must agree.
func sandboxOf(t *testing.T, d *Driver, name string) *fleet.SandboxState {
	t.Helper()
	col, err := d.List(context.Background(), testCaller, driver.ListFilter{})
	if err != nil {
		t.Fatal(err)
	}
	var listed *fleet.SandboxState
	found := false
	for _, s := range col.Items() {
		if s.ID == name {
			listed, found = s.State.Sandbox, true
		}
	}
	if !found {
		t.Fatalf("%q is not listed", name)
	}
	st, err := d.State(context.Background(), testCaller, fleet.SessionRef{Machine: "testbox", ID: name, Name: name})
	if err != nil {
		t.Fatal(err)
	}
	if (st.Sandbox == nil) != (listed == nil) {
		t.Errorf("%q: the listing says %v and the state read says %v", name, listed, st.Sandbox)
	}
	return listed
}

// endWithoutClose takes a session off the multiplexer the way one that ended by
// itself leaves it: nothing removes what is kept under its name.
func endWithoutClose(f *fakeMux, name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	kept := f.sessions[:0]
	for _, s := range f.sessions {
		if s.name != name {
			kept = append(kept, s)
		}
	}
	f.sessions = kept
}

func TestAHandMadeSessionUnderAnEndedConfinedSessionsNameIsNotListedAsConfined(t *testing.T) {
	// A shell someone opened, started later or within the very same second.
	for when, created := range map[string]int64{"later": 1785760100, "in the same second": 1785760000} {
		for _, listedFirst := range []bool{true, false} {
			t.Run(when+map[bool]string{true: ", listed before it ended", false: ", never listed"}[listedFirst], func(t *testing.T) {
				e, _ := confinedGamma(t)
				if listedFirst && sandboxOf(t, e.d, "gamma") == nil {
					t.Fatal("setup: the confined session is not listed as confined")
				}
				endWithoutClose(e.f, "gamma")
				e.f.addSession(fakeSession{name: "gamma", paneID: "%11", cwd: e.cwd, pid: 901, created: created,
					title: "2_1_220", startCmd: "-zsh"}, idleFixtureFor("gamma"))
				if st := sandboxOf(t, e.d, "gamma"); st != nil {
					t.Errorf("a hand-made session is listed as confined: %+v", st)
				}
				e.advance(2 * sandboxDirGrace)
				if st := sandboxOf(t, e.d, "gamma"); st != nil {
					t.Errorf("after the grace period it is listed as confined: %+v", st)
				}
				if st := sandboxOf(t, restartedDriver(e), "gamma"); st != nil {
					t.Errorf("after a restart it is listed as confined: %+v", st)
				}
			})
		}
	}
}

func TestAConfinedSessionThisServiceStartedStaysListedAsConfined(t *testing.T) {
	e, cmd := confinedGamma(t)
	if sandboxOf(t, e.d, "gamma") == nil {
		t.Fatal("a confined session is listed as not confined")
	}
	if sandboxOf(t, restartedDriver(e), "gamma") == nil {
		t.Error("after a restart a confined session is listed as not confined")
	}

	// Somebody attached and opened another window: the listing now shows that
	// pane, and the agent is still confined in the other one.
	e.f.mu.Lock()
	for i := range e.f.sessions {
		if s := &e.f.sessions[i]; s.name == "gamma" {
			s.paneID, s.pid, s.startCmd, s.otherCmds = "%12", 902, "-zsh", []string{cmd}
			e.f.captures["%12"] = e.f.captures["%10"]
		}
	}
	e.f.mu.Unlock()
	if sandboxOf(t, e.d, "gamma") == nil {
		t.Error("with a second window active a confined session is listed as not confined")
	}
	if sandboxOf(t, restartedDriver(e), "gamma") == nil {
		t.Error("with a second window active, after a restart, it is listed as not confined")
	}
}

// The start commands are read once for a run of a session, not on every read.
func TestTheStartCommandsAreReadOnceForARun(t *testing.T) {
	e, _ := confinedGamma(t)
	for i := 0; i < 3; i++ {
		if sandboxOf(t, e.d, "gamma") == nil {
			t.Fatal("a confined session is listed as not confined")
		}
	}
	e.f.mu.Lock()
	defer e.f.mu.Unlock()
	if e.f.startReads != 1 {
		t.Errorf("the start commands were read %d times over three listings and state reads, want 1", e.f.startReads)
	}
}

// A read that fails shows nothing about the session, so nothing is claimed and
// nothing is remembered: the next read asks again.
func TestAStartCommandReadThatFailsClaimsNothingAndIsNotRemembered(t *testing.T) {
	e, _ := confinedGamma(t)
	e.f.mu.Lock()
	e.f.startReadErr = errors.New("lost server")
	e.f.mu.Unlock()
	if st := sandboxOf(t, e.d, "gamma"); st != nil {
		t.Errorf("confinement is claimed without having been read: %+v", st)
	}
	e.f.mu.Lock()
	e.f.startReadErr = nil
	e.f.mu.Unlock()
	if sandboxOf(t, e.d, "gamma") == nil {
		t.Error("a failed read was remembered as not confined")
	}
}

// A confined session on the default server, from before the service had a server
// of its own, is read from that server.
func TestAConfinedSessionOnTheDefaultServerIsListedAsConfined(t *testing.T) {
	e := newSandboxEnv(t, WithServer("muster-x"), liveDeadline())
	named := &fakeMux{captures: map[string]string{}}
	e.mux = func(ctx context.Context, args []string) ([]byte, error, bool) {
		if args[0] == "-L" {
			out, err := named.exec(ctx, "tmux", args[2:]...)
			return out, err, true
		}
		return nil, nil, false
	}
	if _, err := e.create("k1", "gamma", &fleet.SandboxSpec{}); err != nil {
		t.Fatal(err)
	}
	// The create went to the named server; move its session to the default one.
	cmd := strings.Join(launchArgv(t, named), " ")
	e.f.addSession(fakeSession{name: "gamma", paneID: "%10", cwd: e.cwd, pid: 900, created: 1785760000,
		title: "2_1_220", startCmd: cmd}, idleFixtureFor("gamma"))
	if sandboxOf(t, e.d, "gamma") == nil {
		t.Error("a confined session on the default server is listed as not confined")
	}
}
