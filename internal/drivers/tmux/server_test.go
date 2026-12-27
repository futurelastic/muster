package tmux

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func TestQualifyDefaultPane(t *testing.T) {
	if got := qualifyDefaultPane("%5"); got != "%d5" {
		t.Fatalf("qualify: %q", got)
	}
	if got := qualifyDefaultPane("%d5"); got != "%d5" {
		t.Fatalf("qualifying twice must change nothing: %q", got)
	}
	if got, ok := unqualifyPane("%d12"); !ok || got != "%12" {
		t.Fatalf("unqualify: %q %v", got, ok)
	}
	for _, plain := range []string{"%5", "%", "%d", "%dx", "name", ""} {
		if _, ok := unqualifyPane(plain); ok {
			t.Errorf("%q is not a qualified id", plain)
		}
	}
}

// recordedRuns is a fake multiplexer runner that records what reached it.
type recordedRuns struct {
	mu    sync.Mutex
	calls [][]string
	fail  func(args []string) error
}

func (r *recordedRuns) run(_ context.Context, _ string, args ...string) ([]byte, error) {
	r.mu.Lock()
	r.calls = append(r.calls, append([]string(nil), args...))
	r.mu.Unlock()
	if r.fail != nil {
		if err := r.fail(args); err != nil {
			return nil, err
		}
	}
	return nil, nil
}

func (r *recordedRuns) last() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.calls) == 0 {
		return nil
	}
	return r.calls[len(r.calls)-1]
}

func newServerRoutedDriver(rr *recordedRuns, defaultNames ...string) *Driver {
	d := New("h", withExec(rr.run), WithServer("muster-x"))
	names := map[string]bool{}
	for _, n := range defaultNames {
		names[n] = true
	}
	d.def.setNames(names)
	return d
}

// Every invocation names the server, and a call meant for the default server
// names none and has the pane qualification removed.
func TestServerRouting(t *testing.T) {
	ctx := context.Background()
	named := []string{"-L", "muster-x"}
	cases := []struct {
		name string
		args []string
		want []string
	}{
		{"named pane", []string{"paste-buffer", "-t", "%5"}, append(named, "paste-buffer", "-t", "%5")},
		{"default pane", []string{"capture-pane", "-p", "-t", "%d5"}, []string{"capture-pane", "-p", "-t", "%5"}},
		{"default session by name", []string{"kill-session", "-t", "old"}, []string{"kill-session", "-t", "old"}},
		{"default session pinned", []string{"rename-session", "-t", "=old", "new"}, []string{"rename-session", "-t", "=old", "new"}},
		{"named session", []string{"kill-session", "-t", "fresh"}, append(named, "kill-session", "-t", "fresh")},
		{"no target", []string{"list-sessions", "-F", "#{session_name}"}, append(named, "list-sessions", "-F", "#{session_name}")},
		{"chain on the default server", []string{"load-buffer", "-b", "b", "-", ";", "paste-buffer", "-t", "%d9", "-d"}, []string{"load-buffer", "-b", "b", "-", ";", "paste-buffer", "-t", "%9", "-d"}},
		{"literal text that looks like a target", []string{"send-keys", "-t", "%5", "-l", "-t", "%d1"}, append(named, "send-keys", "-t", "%5", "-l", "-t", "%d1")},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rr := &recordedRuns{}
			d := newServerRoutedDriver(rr, "old")
			if _, err := d.run(ctx, d.bin, c.args...); err != nil {
				t.Fatal(err)
			}
			if got := rr.last(); !reflect.DeepEqual(got, c.want) {
				t.Fatalf("reached the runner as %q, want %q", got, c.want)
			}
		})
	}
}

// #543's `-c` goes after the sub-command even when -L comes first.
func TestSendKeysClientFlagFollowsServerSelection(t *testing.T) {
	args := []string{"-L", "s", "send-keys", "-t", "%1", "C-m"}
	if !isSendKeys(args) {
		t.Fatal("a send with a server selection first is still a send")
	}
	got := withoutTargetClient(args)
	want := []string{"-L", "s", "send-keys", "-c", noTargetClient, "-t", "%1", "C-m"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	if got := withoutTargetClient([]string{"send-keys", "-t", "%1"}); got[0] != "send-keys" || got[1] != "-c" {
		t.Fatalf("no server selection: %q", got)
	}
}

func TestChainAcrossServersIsRefused(t *testing.T) {
	rr := &recordedRuns{}
	d := newServerRoutedDriver(rr, "old")
	_, err := d.run(context.Background(), d.bin,
		"capture-pane", "-p", "-t", "%d1", ";", "capture-pane", "-p", "-t", "%2")
	if err == nil || !strings.Contains(err.Error(), "both multiplexer servers") {
		t.Fatalf("a chain naming both servers must be refused, got %v", err)
	}
	if rr.last() != nil {
		t.Fatalf("nothing may reach the multiplexer: %q", rr.last())
	}
}

// A name the set has not seen (a restart before the first listing) is tried on
// the named server, then once on the default server while it holds sessions.
func TestUnknownSessionNameFallsBackToTheDefaultServer(t *testing.T) {
	rr := &recordedRuns{fail: func(args []string) error {
		if len(args) > 1 && args[0] == "-L" {
			return errors.New("can't find session: stray")
		}
		return nil
	}}
	d := newServerRoutedDriver(rr)
	if _, err := d.run(context.Background(), d.bin, "kill-session", "-t", "stray"); err != nil {
		t.Fatalf("the default server had it: %v", err)
	}
	if got := rr.last(); !reflect.DeepEqual(got, []string{"kill-session", "-t", "stray"}) {
		t.Fatalf("last call %q", got)
	}
	// Once the default server has drained there is nothing to fall back to.
	d.def.drained.Store(true)
	if _, err := d.run(context.Background(), d.bin, "kill-session", "-t", "stray"); err == nil {
		t.Fatal("after the default server drained the error must stand")
	}
}

func TestAttachHintNamesTheServerOfTheSession(t *testing.T) {
	d := New("h", WithBinary("/bin/tmux"), WithServer("muster-x"))
	d.def.setNames(map[string]bool{"old": true})
	if got := d.attachHint("fresh").Command; !reflect.DeepEqual(got, []string{"/bin/tmux", "-L", "muster-x", "attach-session", "-t", "fresh"}) {
		t.Fatalf("named session: %q", got)
	}
	if got := d.attachHint("fresh").ReadOnly; !reflect.DeepEqual(got, []string{"/bin/tmux", "-L", "muster-x", "attach-session", "-r", "-t", "fresh"}) {
		t.Fatalf("named session read-only: %q", got)
	}
	if got := d.attachHint("old").Command; !reflect.DeepEqual(got, []string{"/bin/tmux", "attach-session", "-t", "old"}) {
		t.Fatalf("a session still on the default server: %q", got)
	}
	plain := New("h", WithBinary("/bin/tmux"))
	if got := plain.attachHint("x").Command; !reflect.DeepEqual(got, []string{"/bin/tmux", "attach-session", "-t", "x"}) {
		t.Fatalf("a driver with no server keeps the old command: %q", got)
	}
}

func TestEnvScriptUnsetsTheMultiplexerAddress(t *testing.T) {
	i := strings.Index(envRecordScript, "unset TMUX TMUX_PANE")
	if i < 0 {
		t.Fatal("the wrapper must unset TMUX and TMUX_PANE")
	}
	if rec := strings.Index(envRecordScript, `> "$1.part"`); rec < i {
		t.Fatal("the record of what the agent gets must be written after the unset")
	}
	if ex := strings.Index(envRecordScript, `exec "$@"`); ex < i {
		t.Fatal("the unset must come before the agent starts")
	}
}
