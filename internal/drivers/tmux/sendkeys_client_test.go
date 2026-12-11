//go:build !windows

package tmux

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A send into a pane delivers while a read-only client is attached (#543). On
// tmux 3.7c a bare `send-keys` borrows the most recently active attached client
// as its target and is refused with "client is read-only"; a send that names no
// client is independent of who is attached. Two kinds of read-only client are
// attached here: the service's own control clients, and a second one standing
// in for a person's `attach -r` watch, which the driver does not start and
// cannot detach.
//
// Run it against a given multiplexer with FLEET_TMUX_BIN; CI runs it against
// 3.6 and 3.7c.
func TestSendKeysWithReadOnlyClientsAttachedLiveLinux(t *testing.T) {
	r := newCmdLiveRig(t)
	r.newSession("target", "exec cat")
	r.newSession("other", "exec sleep 600")

	d := New("h", WithBinary(r.wrapper), WithCommandChannel())
	t.Cleanup(d.CloseCommandChannel)
	r.waitChannel(d)

	// The watch: a client attached read-only that nothing in the driver owns.
	watch := exec.Command(r.wrapper, "-C", "attach-session", "-r", "-t", "other")
	stdin, err := watch.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := watch.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stdin.Close(); _ = watch.Wait() })
	if !cmdWaitFor(5*time.Second, func() bool {
		out, _ := exec.Command(r.wrapper, "list-clients", "-F", "#{client_readonly}").Output()
		return strings.Count(string(out), "1") >= 3 // two control clients and the watch
	}) {
		t.Fatalf("the read-only clients never all attached")
	}

	out, err := exec.Command(r.wrapper, "list-panes", "-t", "target", "-F", "#{pane_id}").Output()
	if err != nil {
		t.Fatalf("list-panes: %v", err)
	}
	pane := strings.TrimSpace(string(out))
	ctx := context.Background()

	for _, args := range [][]string{
		{"send-keys", "-t", pane, "-l", "probe543"},
		{"send-keys", "-t", pane, "C-m"},
	} {
		if _, err := d.run(ctx, d.bin, args...); err != nil {
			t.Fatalf("%v with read-only clients attached: %v", args, err)
		}
	}
	if _, err := d.submitKeys(ctx, pane); err != nil {
		t.Fatalf("submitKeys with read-only clients attached: %v", err)
	}
	if !cmdWaitFor(5*time.Second, func() bool {
		got, _ := exec.Command(r.wrapper, "capture-pane", "-p", "-t", pane).Output()
		return strings.Contains(string(got), "probe543")
	}) {
		t.Fatal("the keys were accepted but never reached the pane")
	}
}

// A multiplexer older than 3.4 has no -c on send-keys and refuses it. The send is then repeated without it, once, and remembered, so the
// next send on that binary does not pay the failed attempt.
func TestSendKeysRepeatsWithoutClientFlagOnOldMultiplexer(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "calls.log")
	bin := filepath.Join(dir, "oldmux")
	script := "#!/bin/sh\necho \"$@\" >> '" + log + "'\n" +
		"case \"$*\" in *' -c '*) echo 'command send-keys: unknown flag -c' >&2; exit 1;; esac\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if _, err := runReal(ctx, bin, "send-keys", "-t", "%1", "C-m"); err != nil {
			t.Fatalf("send %d: %v", i, err)
		}
	}
	raw, _ := os.ReadFile(log)
	got := strings.Split(strings.TrimSpace(string(raw)), "\n")
	want := []string{
		"send-keys -c " + noTargetClient + " -t %1 C-m", // first try, refused
		"send-keys -t %1 C-m",                           // repeated plain
		"send-keys -t %1 C-m",                           // second send skips the attempt
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("calls = %q, want %q", got, want)
	}
}

func TestOnlySendKeysGetsTheClientFlag(t *testing.T) {
	if got := withoutTargetClient([]string{"send-keys", "-t", "%1", "x"}); strings.Join(got, " ") != "send-keys -c "+noTargetClient+" -t %1 x" {
		t.Fatalf("send-keys: %q", got)
	}
	for _, args := range [][]string{{"paste-buffer", "-t", "%1"}, {"list-panes"}, nil} {
		if isSendKeys(args) {
			t.Fatalf("%q is not a send", args)
		}
	}
}
