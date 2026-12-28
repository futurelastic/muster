package tmux

import (
	"context"
	"errors"
	"os/exec"
	"reflect"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/sessionslice"
	"github.com/futurelastic/muster/internal/sessionslice/slicetest"
)

// muster #706: the call that starts the multiplexer server goes through the
// session slice. systemd-run is a stand-in for the probe, and the multiplexer is
// a fake runner, so nothing is started.

const testSliceServer = "muster-slicetest"

// sliceMux is a runner that answers list-sessions and has-session as told and
// records every new-session call, wherever it came from.
type sliceMux struct {
	t          *testing.T
	running    bool
	refuse     bool  // the placed new-session fails
	has        error // what has-session answers
	onPlaced   func()
	newCalls   [][]string // program first
	hasAsked   int
	unexpected []string
}

// exitError is a real *exec.ExitError carrying stderr, which is what the
// multiplexer's own "no server" is read from.
func exitError(t *testing.T, stderr string) error {
	t.Helper()
	_, err := exec.Command("sh", "-c", `printf '%s\n' "$1" >&2; exit 1`, "sh", stderr).Output()
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		t.Skip("no shell to make an exit error with")
	}
	return err
}

func (m *sliceMux) exec(_ context.Context, name string, args ...string) ([]byte, error) {
	rest := args[globalFlagLen(args):]
	sub := ""
	if len(rest) > 0 {
		sub = rest[0]
	}
	placed := name != "tmux"
	switch {
	case placed || sub == "new-session":
		m.newCalls = append(m.newCalls, append([]string{name}, args...))
		if placed && m.refuse {
			if m.onPlaced != nil {
				m.onPlaced()
			}
			return nil, errors.New("refused")
		}
		return nil, nil
	case sub == "list-sessions":
		if m.running {
			return []byte("$0\n"), nil
		}
		return nil, exitError(m.t, "no server running on /tmp/x")
	case sub == "has-session":
		m.hasAsked++
		return nil, m.has
	}
	m.unexpected = append(m.unexpected, strings.Join(args, " "))
	return nil, nil
}

func sliceDriver(t *testing.T, m *sliceMux, mode slicetest.Mode, extra ...Option) (*Driver, slicetest.Stub) {
	t.Helper()
	stub := slicetest.New(t, mode)
	slice := sessionslice.New(sessionslice.DefaultName,
		sessionslice.WithGOOS("linux"), sessionslice.WithSystemdRun(stub.Path))
	opts := append([]Option{withExec(m.exec), withRefusalProven(), WithServer(testSliceServer), WithSessionSlice(slice)}, extra...)
	return New("testbox", opts...), stub
}

var newSessionArgs = []string{"new-session", "-d", "-s", "work", "--", "agent", "$$", "${HOME}"}

func TestTheCallThatStartsTheServerGoesThroughTheSlice(t *testing.T) {
	m := &sliceMux{t: t}
	d, stub := sliceDriver(t, m, slicetest.OK)
	if _, err := d.newSession(context.Background(), "work", newSessionArgs); err != nil {
		t.Fatal(err)
	}
	if len(m.newCalls) != 1 {
		t.Fatalf("calls = %q, want one", m.newCalls)
	}
	call := m.newCalls[0]
	if call[0] != stub.Path {
		t.Fatalf("program = %q, want systemd-run", call[0])
	}
	joined := strings.Join(call, " ")
	want := "-- tmux -L " + testSliceServer + " " + strings.Join(newSessionArgs, " ")
	if !strings.Contains(joined, "--slice="+sessionslice.DefaultName) || !strings.HasSuffix(joined, want) {
		t.Fatalf("call = %q, want the slice and then %q", joined, want)
	}
}

func TestARunningServerOrNoSliceIsTheSameCallAsBefore(t *testing.T) {
	plain := append([]string{"tmux", "-L", testSliceServer}, newSessionArgs...)
	for name, c := range map[string]struct {
		running bool
		mode    slicetest.Mode
	}{
		"a server is running": {true, slicetest.OK},
		"the slice refuses":   {false, slicetest.Refuse},
	} {
		t.Run(name, func(t *testing.T) {
			m := &sliceMux{t: t, running: c.running}
			d, _ := sliceDriver(t, m, c.mode)
			if _, err := d.newSession(context.Background(), "work", newSessionArgs); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(m.newCalls, [][]string{plain}) {
				t.Fatalf("calls = %q, want only %q", m.newCalls, plain)
			}
		})
	}
	m := &sliceMux{t: t}
	d := New("testbox", withExec(m.exec), WithServer(testSliceServer))
	if _, err := d.newSession(context.Background(), "work", newSessionArgs); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(m.newCalls, [][]string{plain}) {
		t.Fatalf("slice off: calls = %q, want only %q", m.newCalls, plain)
	}
}

func TestAPlacedStartThatFailed(t *testing.T) {
	for name, c := range map[string]struct {
		has     func(t *testing.T) error
		retried bool
	}{
		"no server": {func(t *testing.T) error { return exitError(t, "no server running on /tmp/x") }, true},
		"no socket": {func(t *testing.T) error {
			return exitError(t, "error connecting to /tmp/x (No such file or directory)")
		}, true},
		"no such session":    {func(*testing.T) error { return errors.New("can't find session: =work") }, true},
		"the session exists": {func(*testing.T) error { return nil }, false},
		"no clear answer":    {func(*testing.T) error { return errors.New("permission denied") }, false},
	} {
		t.Run(name, func(t *testing.T) {
			m := &sliceMux{t: t, refuse: true, has: c.has(t)}
			d, _ := sliceDriver(t, m, slicetest.OK)
			_, err := d.newSession(context.Background(), "work", newSessionArgs)
			want := 1
			if c.retried {
				want = 2
			}
			if len(m.newCalls) != want {
				t.Fatalf("new-session calls = %d, want %d: %q", len(m.newCalls), want, m.newCalls)
			}
			if c.retried != (err == nil) {
				t.Fatalf("err = %v with retried %v", err, c.retried)
			}
			if c.retried && m.newCalls[1][0] != "tmux" {
				t.Fatalf("the retry was %q, want the plain call", m.newCalls[1])
			}
		})
	}
}

func TestAPlacedStartWhoseContextEndedIsNotRetried(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m := &sliceMux{t: t, refuse: true, onPlaced: cancel}
	d, _ := sliceDriver(t, m, slicetest.OK)
	if _, err := d.newSession(ctx, "work", newSessionArgs); err == nil {
		t.Fatal("want the placed call's error")
	}
	if len(m.newCalls) != 1 || m.hasAsked != 0 {
		t.Fatalf("after the context ended: %d new-session calls, has-session asked %d times", len(m.newCalls), m.hasAsked)
	}
}

// A create uses the placed call: the wiring, not only the helper.
func TestCreateStartsTheServerInTheSlice(t *testing.T) {
	f := &fakeMux{}
	var placed []string
	stub := slicetest.New(t, slicetest.OK)
	slice := sessionslice.New(sessionslice.DefaultName,
		sessionslice.WithGOOS("linux"), sessionslice.WithSystemdRun(stub.Path))
	d := New("testbox", WithSessionSlice(slice), withNonce(func() string { return testNonce }), withRefusalProven(),
		withExec(func(ctx context.Context, name string, args ...string) ([]byte, error) {
			if name == stub.Path {
				placed = args
				return nil, nil
			}
			if len(args) > 0 && args[0] == "list-sessions" && placed == nil {
				return nil, exitError(t, "no server running on /tmp/x")
			}
			return f.exec(ctx, name, args...)
		}))
	_, err := d.Create(context.Background(), testCaller, "k1", fleet.SessionSpec{Name: "work", Cwd: fleet.AbsolutePath(t.TempDir())})
	if placed == nil {
		t.Fatalf("no placed new-session (create: %v)", err)
	}
	if !strings.Contains(strings.Join(placed, " "), " tmux new-session -d -s work ") {
		t.Fatalf("placed call = %q", placed)
	}
}

// muster #757: a placed start that failed after the session was seen, or could
// not be ruled out, is marked so: the create keeps its key.
func TestAPlacedStartThatMayHaveStartedIsMarkedUnsure(t *testing.T) {
	for name, has := range map[string]error{
		"the session is there": nil,
		"it cannot be told":    errors.New("server exited unexpectedly"),
	} {
		t.Run(name, func(t *testing.T) {
			m := &sliceMux{t: t, has: has, refuse: true}
			d, _ := sliceDriver(t, m, slicetest.OK)
			_, err := d.newSession(context.Background(), "work", newSessionArgs)
			if err == nil {
				t.Fatal("setup: the placed call was expected to fail")
			}
			if got := classifyStart(context.Background(), true, err); got != startUnknown {
				t.Errorf("classified %d for %v, want unknown", got, err)
			}
		})
	}
}
