//go:build !windows

package tmux

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// cmdLiveRig is a private multiplexer server behind a wrapper that logs every
// invocation, so the number of client processes a driver starts is counted
// from the log instead of inferred.
type cmdLiveRig struct {
	wrapper string
	log     string
	t       *testing.T
}

func newCmdLiveRig(t *testing.T) *cmdLiveRig {
	t.Helper()
	if os.Getenv("FLEET_TMUX_INTEGRATION") != "1" {
		t.Skip("set FLEET_TMUX_INTEGRATION=1 to run against a real multiplexer")
	}
	bin := os.Getenv("FLEET_TMUX_BIN")
	if bin == "" {
		var err error
		if bin, err = exec.LookPath("tmux"); err != nil {
			t.Skip("no multiplexer on PATH")
		}
	}
	dir := t.TempDir()
	socket := filepath.Join("/tmp", "fl-cmdch-"+randomNonce())
	t.Cleanup(func() { _ = os.Remove(socket) })
	r := &cmdLiveRig{wrapper: filepath.Join(dir, "mux"), log: filepath.Join(dir, "invocations.log"), t: t}
	script := "#!/bin/sh\necho \"$@\" >> '" + r.log + "'\nexec " + bin + " -u -S " + socket + " \"$@\"\n"
	if err := os.WriteFile(r.wrapper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = exec.Command(r.wrapper, "kill-server").Run() })
	return r
}

func (r *cmdLiveRig) newSession(name, body string) {
	r.t.Helper()
	cmd := exec.Command(r.wrapper, "new-session", "-d", "-x", "80", "-y", "24", "-s", name, "sh", "-c", body)
	cmd.Env = append(os.Environ(), "LANG=en_US.UTF-8", "LC_ALL=en_US.UTF-8")
	if out, err := cmd.CombinedOutput(); err != nil {
		r.t.Skipf("could not start a private multiplexer server: %v (%s)", err, out)
	}
}

// invocations is how many times the wrapper has been started so far.
func (r *cmdLiveRig) invocations() int {
	raw, _ := os.ReadFile(r.log)
	return strings.Count(string(raw), "\n")
}

func (r *cmdLiveRig) waitChannel(d *Driver) {
	r.t.Helper()
	if !cmdWaitFor(10*time.Second, func() bool { d.cmdPool.ensure(); return d.cmdPool.pick() != nil }) {
		r.t.Fatalf("the control client never attached; counters %v", d.counters.Snapshot())
	}
}

// What the channel prints must be what exec prints, byte for byte: the
// classifier reads dim attributes (-e), UTF-8, blank trailing rows, and a line
// a pane prints that looks like a block end.
func TestCmdChannelParityLiveLinux(t *testing.T) {
	r := newCmdLiveRig(t)
	r.newSession("parity", `printf '\033[2mdim\033[0m plain\n%%end 0 0 1\n%%begin 1 2 3\nüñí 日本語\n'; exec sleep 600`)
	time.Sleep(500 * time.Millisecond)

	plain := New("h", WithBinary(r.wrapper))
	ch := New("h", WithBinary(r.wrapper), WithCommandChannel())
	t.Cleanup(ch.CloseCommandChannel)
	r.waitChannel(ch)

	ctx := context.Background()
	rows := []string{"list-panes", "-a", "-F", "#{session_name}|#{pane_id}|#{pane_current_path}|#{pane_dead}|#{pane_current_command}"}
	capture := append([]string{"display-message", "-t", "%0", "-p", "MARK0 #{pane_height}", ";"},
		classifyCaptureArgs("%0", 200)...)
	for _, args := range [][]string{rows, capture} {
		want, werr := plain.run(ctx, plain.bin, args...)
		before := ch.counters.Snapshot()[counterCmdRequest]
		got, gerr := ch.run(ctx, ch.bin, args...)
		if (werr == nil) != (gerr == nil) {
			t.Fatalf("%v: exec err = %v, channel err = %v", args[0], werr, gerr)
		}
		if ch.counters.Snapshot()[counterCmdRequest] != before+1 {
			t.Fatalf("%v was not served by the channel", args[0])
		}
		if string(got) != string(want) {
			t.Fatalf("%v differs.\nexec:    %q\nchannel: %q", args[0], want, got)
		}
	}
	if ch.counters.Snapshot()[counterCmdPoisoned] != 0 {
		t.Fatal("the literal block-end line in the pane desynchronised the channel")
	}
}

// The oracle for #525's first criterion: with ~30 sessions and callers reading
// them constantly, the multiplexer client processes the driver starts, counting
// the control clients' own start, stay under one a second.
func TestIdleExecRateLiveLinux(t *testing.T) {
	r := newCmdLiveRig(t)
	for i := 0; i < 30; i++ {
		r.newSession("idle-"+strconv.Itoa(i), "echo hello "+strconv.Itoa(i)+"; exec sleep 600")
	}
	time.Sleep(500 * time.Millisecond)

	d := New("h", WithBinary(r.wrapper), WithCommandChannel(), WithCaptureReuse(time.Second, time.Hour))
	t.Cleanup(d.CloseCommandChannel)
	ctx := context.Background()
	// The first calls start the clients and are answered by exec meanwhile.
	for i := 0; i < 5; i++ {
		_, _, _ = d.enumerate(ctx)
	}
	r.waitChannel(d)
	// Both clients: one more attempt each is allowed to land in the window.
	cmdWaitFor(5*time.Second, func() bool { d.cmdPool.ensure(); return d.cmdPool.pick() != nil })

	const window = 10 * time.Second
	start := r.invocations()
	end := time.Now().Add(window)
	calls := 0
	for time.Now().Before(end) {
		rows, caps, err := d.enumerate(ctx)
		if err != nil || len(rows) != 30 || len(caps) != 30 {
			t.Fatalf("enumerate: %d rows, %d captures, %v", len(rows), len(caps), err)
		}
		calls++
		time.Sleep(100 * time.Millisecond)
	}
	got := r.invocations() - start
	t.Logf("%d listings of 30 sessions in %v; %d multiplexer client process(es) started; counters %v",
		calls, window, got, d.counters.Snapshot())
	if rate := float64(got) / window.Seconds(); rate >= 1 {
		t.Fatalf("%.2f multiplexer client processes a second at idle, want under 1", rate)
	}
}

// A stalled server holds up what it holds up and nothing more: the call ends
// inside its own deadline, and once the server answers again the next call is
// complete, with no process per call and no redial.
func TestChannelStallLiveLinux(t *testing.T) {
	r := newCmdLiveRig(t)
	for i := 0; i < 5; i++ {
		r.newSession("stall-"+strconv.Itoa(i), "echo hi; exec sleep 600")
	}
	time.Sleep(500 * time.Millisecond)

	d := New("h", WithBinary(r.wrapper), WithCommandChannel(), WithDeadline(3*time.Second))
	t.Cleanup(d.CloseCommandChannel)
	ctx := context.Background()
	_, _, _ = d.enumerate(ctx)
	r.waitChannel(d)

	pidOut, err := exec.Command(r.wrapper, "display-message", "-p", "#{pid}").Output()
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(pidOut)))
	if err != nil {
		t.Fatalf("server pid %q: %v", pidOut, err)
	}
	execsBefore := r.invocations()

	if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	resumed := false
	resume := func() {
		if !resumed {
			resumed = true
			_ = syscall.Kill(pid, syscall.SIGCONT)
		}
	}
	t.Cleanup(resume)

	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	start := time.Now()
	_, _, _ = d.enumerate(cctx)
	cancel()
	if took := time.Since(start); took > 6*time.Second {
		t.Fatalf("a call against a stalled server took %v, want to end near its 3s deadline", took)
	}
	if got := r.invocations() - execsBefore; got != 0 {
		t.Fatalf("%d process(es) started against a stalled server, want none", got)
	}
	resume()

	if !cmdWaitFor(10*time.Second, func() bool {
		rows, caps, err := d.enumerate(ctx)
		return err == nil && len(rows) == 5 && len(caps) == 5
	}) {
		t.Fatalf("the channel never recovered; counters %v", d.counters.Snapshot())
	}
	if d.counters.Snapshot()[counterCmdLateReply] == 0 {
		t.Logf("note: no late reply was recorded (counters %v)", d.counters.Snapshot())
	}
}

// #537: the submit keystroke into a pane of a session created a moment ago,
// with the control clients attached, goes through. A pane that reads input
// (`cat`) shows the keys arrived; an error here would carry the multiplexer's
// own words now, not a bare "exit status 1".
func TestSubmitIntoFreshPaneWithChannelLiveLinux(t *testing.T) {
	r := newCmdLiveRig(t)
	r.newSession("seed", "exec sleep 600")
	d := New("h", WithBinary(r.wrapper), WithCommandChannel())
	t.Cleanup(d.CloseCommandChannel)
	r.waitChannel(d)
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		name := "fresh-" + strconv.Itoa(i)
		r.newSession(name, "exec cat")
		out, err := exec.Command(r.wrapper, "list-panes", "-t", name, "-F", "#{pane_id}").Output()
		if err != nil {
			t.Fatalf("list-panes: %v", err)
		}
		pane := strings.TrimSpace(string(out))
		if _, err := d.submitKeys(ctx, pane); err != nil {
			t.Fatalf("submit into the fresh pane of %s: %v", name, err)
		}
	}
}
