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

// nonASCIILiveRig is a private multiplexer server behind a wrapper that
// removes every locale variable and does NOT add -u. What happens to
// non-ASCII text is therefore exactly what the driver's own argv decides
// (#540), instead of what the test wrapper forced. bin is the real
// multiplexer, used to create the UTF-8 session the driver then reads.
type nonASCIILiveRig struct {
	bin     string
	wrapper string
	socket  string
	log     string
	t       *testing.T
}

func newNonASCIILiveRig(t *testing.T) *nonASCIILiveRig {
	t.Helper()
	if os.Getenv("FLEET_TMUX_INTEGRATION") != "1" {
		t.Skip("set FLEET_TMUX_INTEGRATION=1 to run against a real multiplexer")
	}
	bin, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("no multiplexer on PATH")
	}
	dir := t.TempDir()
	socket := filepath.Join("/tmp", "fl-utf8-"+randomNonce())
	t.Cleanup(func() { _ = os.Remove(socket) })
	r := &nonASCIILiveRig{
		bin:     bin,
		wrapper: filepath.Join(dir, "mux"),
		socket:  socket,
		log:     filepath.Join(dir, "invocations.log"),
		t:       t,
	}
	script := "#!/bin/sh\necho \"$@\" >> '" + r.log + "'\n" +
		"exec env -u LANG -u LC_ALL -u LC_CTYPE '" + bin + "' -S '" + socket + "' \"$@\"\n"
	if err := os.WriteFile(r.wrapper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = exec.Command(bin, "-S", socket, "kill-server").Run() })
	return r
}

// newSession creates the session with a UTF-8 locale and -u, so the name the
// server holds is the intended non-ASCII one; the driver under test then
// talks to that server through the locale-free wrapper.
func (r *nonASCIILiveRig) newSession(name, body string) {
	r.t.Helper()
	cmd := exec.Command(r.bin, "-u", "-S", r.socket,
		"new-session", "-d", "-x", "80", "-y", "24", "-s", name, "sh", "-c", body)
	cmd.Env = append(os.Environ(), "LANG=en_US.UTF-8", "LC_ALL=en_US.UTF-8")
	if out, err := cmd.CombinedOutput(); err != nil {
		r.t.Skipf("could not start a private multiplexer server: %v (%s)", err, out)
	}
}

// #540: a session whose name is outside ASCII, with no locale in the client's
// environment, is listed intact and then written to by the name that listing
// reported. On trunk the control client is not UTF-8 capable, lists `build__`,
// and the write built from it targets a session that does not exist; with -u
// it lists and writes `build✨ü`.
func TestNonASCIINameWithNoLocaleLiveLinux(t *testing.T) {
	r := newNonASCIILiveRig(t)
	const name = "build✨ü"
	r.newSession(name, "exec cat")

	d := New("h", WithBinary(r.wrapper), WithCommandChannel())
	t.Cleanup(d.CloseCommandChannel)
	if !cmdWaitFor(10*time.Second, func() bool { d.cmdPool.ensure(); return d.cmdPool.pick() != nil }) {
		t.Fatalf("the control client never attached; counters %v", d.counters.Snapshot())
	}

	ctx := context.Background()
	listed, err := d.run(ctx, d.bin, "list-sessions", "-F", "#{session_name}")
	if err != nil {
		t.Fatalf("list-sessions over the control client: %v", err)
	}
	if got := strings.TrimSpace(string(listed)); got != name {
		t.Fatalf("control client listed session %q, want %q; without -u the client is not\n"+
			"UTF-8 capable and writes every non-ASCII character as \"_\" (#540)", got, name)
	}

	// The write uses the name the READ produced, which is the regression's
	// shape: a mangled read makes this target a session that does not exist.
	if _, err := d.run(ctx, d.bin, "send-keys", "-t", name, "-l", "hello"); err != nil {
		t.Fatalf("send-keys to %q (the name the control client reported): %v", name, err)
	}
	if !cmdWaitFor(5*time.Second, func() bool {
		got, err := d.run(ctx, d.bin, "capture-pane", "-p", "-t", name)
		return err == nil && strings.Contains(string(got), "hello")
	}) {
		got, gerr := d.run(ctx, d.bin, "capture-pane", "-p", "-t", name)
		t.Fatalf("capture from %q never showed the keys; got %q err %v", name, got, gerr)
	}
}
