//go:build !windows

package tmux

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/state"
)

// serverRig is a private multiplexer machine: its own socket directory, so its
// "default server" is not the machine's. The binary the driver is given names no
// server, which is exactly the situation the driver is in on a real machine, and
// every process inside it inherits the directory, so a bare command in a pane
// meets the same default server a person's bare command would.
type serverRig struct {
	t       *testing.T
	wrapper string
	name    string
}

func newServerRig(t *testing.T) *serverRig {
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
	tmp := filepath.Join("/tmp", "fl-srv-"+randomNonce())
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	r := &serverRig{t: t, name: "muster-t" + randomNonce()[:6]}
	r.wrapper = filepath.Join(t.TempDir(), "mux")
	// env -i is what keeps the caller's own $TMUX out, as the compat harness does.
	script := "#!/bin/sh\nexec env -i HOME=" + os.Getenv("HOME") + " PATH=" + os.Getenv("PATH") +
		" LANG=C.UTF-8 TMUX_TMPDIR=" + tmp + " " + bin + " \"$@\"\n"
	if err := os.WriteFile(r.wrapper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = exec.Command(r.wrapper, "kill-server").Run()
		_ = exec.Command(r.wrapper, "-L", r.name, "kill-server").Run()
	})
	return r
}

func (r *serverRig) mux(args ...string) (string, error) {
	out, err := exec.Command(r.wrapper, args...).CombinedOutput()
	return string(out), err
}

func waitForFile(path string, d time.Duration) bool {
	return cmdWaitFor(d, func() bool { _, err := os.Stat(path); return err == nil })
}

// A session's process runs the three commands that ended every session in
// practice, with no flags, in the environment it was given (#545). The
// service's server must still be running afterwards, with the session in it,
// and none of the three may have seen it.
func TestBareMultiplexerCommandsInASessionDoNotReachItsServer(t *testing.T) {
	for _, bare := range []bool{false, true} {
		name := "login shell wrapper"
		if bare {
			name = "bare exec"
		}
		t.Run(name, func(t *testing.T) {
			r := newServerRig(t)
			out := t.TempDir()
			script := strings.Join([]string{
				"while [ ! -e " + out + "/go ]; do sleep 0.1; done",
				"env > " + out + "/env",
				"tmux new-session -d -s decoy sleep 600 > " + out + "/new 2>&1",
				"tmux list-clients > " + out + "/clients 2>&1",
				"tmux kill-server > " + out + "/kill 2>&1",
				"touch " + out + "/done",
				"exec sleep 600",
			}, "; ")
			opts := []Option{
				WithBinary(r.wrapper), WithServer(r.name), WithLoginShell("/bin/sh"),
				WithCommandBuilder(func(fleet.SessionSpec, string) []string { return []string{"sh", "-c", script} }),
			}
			if bare {
				opts = append(opts, WithBareExec())
			}
			d := New("testbox", opts...)
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			if _, err := d.Create(ctx, testCaller, "k1", fleet.SessionSpec{Name: "keep", Cwd: fleet.AbsolutePath(out)}); err != nil {
				t.Fatalf("create: %v", err)
			}

			// The session is on the named server, and nothing is on the default one.
			if o, err := r.mux("-L", r.name, "has-session", "-t", "=keep"); err != nil {
				t.Skipf("the session did not start on the named server: %v %s", err, o)
			}
			if _, err := r.mux("list-sessions"); err == nil {
				t.Fatal("the default server must not hold the session")
			}
			// A real client on the service's server, for list-clients to leak.
			watch := exec.Command(r.wrapper, "-L", r.name, "-C", "attach-session", "-r", "-t", "=keep")
			stdin, err := watch.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := watch.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = stdin.Close(); _ = watch.Wait() })
			if !cmdWaitFor(5*time.Second, func() bool {
				o, _ := r.mux("-L", r.name, "list-clients", "-F", "#{client_name}")
				return strings.TrimSpace(o) != ""
			}) {
				t.Fatal("the client never attached")
			}
			clients, _ := r.mux("-L", r.name, "list-clients", "-F", "#{client_name}")
			if err := os.WriteFile(filepath.Join(out, "go"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if !waitForFile(filepath.Join(out, "done"), 20*time.Second) {
				t.Fatal("the session's commands never finished")
			}

			// THE ASSERTIONS.
			if o, err := r.mux("-L", r.name, "has-session", "-t", "=keep"); err != nil {
				t.Fatalf("a bare kill-server in the session ended the service's server: %v %s", err, o)
			}
			if sessions, _ := r.mux("-L", r.name, "list-sessions", "-F", "#{session_name}"); strings.Contains(sessions, "decoy") {
				t.Fatalf("a bare new-session in the session created a session on the service's server: %q", sessions)
			}
			seen, _ := os.ReadFile(filepath.Join(out, "clients"))
			for _, c := range strings.Fields(clients) {
				if strings.Contains(string(seen), c) {
					t.Fatalf("a bare list-clients in the session saw the service's client %q: %q", c, seen)
				}
			}
			env, _ := os.ReadFile(filepath.Join(out, "env"))
			for _, line := range strings.Split(string(env), "\n") {
				if strings.HasPrefix(line, "TMUX=") || strings.HasPrefix(line, "TMUX_PANE=") {
					t.Fatalf("the session's process inherited the multiplexer's address: %q", line)
				}
			}
		})
	}
}

// An update over a machine whose sessions are on the default server keeps every
// one of them listed, readable and sendable, tells their panes apart from the
// named server's (the same %N is a different pane on each), and stops reading
// the default server once it is empty (#545).
func TestSessionsOnTheDefaultServerSurviveTheMove(t *testing.T) {
	r := newServerRig(t)
	for _, n := range []string{"legacy-a", "legacy-b"} {
		if o, err := r.mux("new-session", "-d", "-x", "80", "-y", "24", "-s", n, "exec cat"); err != nil {
			t.Skipf("could not start the default server: %v %s", err, o)
		}
	}
	d := New("testbox", WithBinary(r.wrapper), WithServer(r.name),
		WithCommandBuilder(func(fleet.SessionSpec, string) []string { return []string{"sh", "-c", "exec cat"} }))
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	ids := func() map[string]bool {
		got, err := d.List(ctx, testCaller, driver.ListFilter{})
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		m := map[string]bool{}
		for _, s := range got.Items() {
			m[s.ID] = true
		}
		return m
	}
	if got := ids(); !got["legacy-a"] || !got["legacy-b"] || len(got) != 2 {
		t.Fatalf("sessions on the default server are not all listed: %v", got)
	}
	ref, err := d.Create(ctx, testCaller, "u1", fleet.SessionSpec{Name: "fresh", Cwd: fleet.AbsolutePath(t.TempDir())})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if got := ids(); !got["legacy-a"] || !got["legacy-b"] || !got[ref.ID] || len(got) != 3 {
		t.Fatalf("after one create the list is %v", got)
	}
	if _, err := r.mux("-L", r.name, "has-session", "-t", "="+ref.ID); err != nil {
		t.Fatalf("the new session is not on the named server: %v", err)
	}

	// Panes: each server's first pane is %0; the driver tells them apart.
	rows, err := d.enumerateRows(ctx, driver.PassOther)
	if err != nil {
		t.Fatal(err)
	}
	paneOf := map[string]string{}
	for _, row := range rows {
		paneOf[row.session] = row.paneID
	}
	if paneOf["legacy-a"] == "" || paneOf["legacy-a"] == paneOf[ref.ID] {
		t.Fatalf("pane ids collide across servers: %v", paneOf)
	}
	if !strings.HasPrefix(paneOf["legacy-a"], defaultPanePrefix) {
		t.Fatalf("a default-server pane must carry the qualified id: %q", paneOf["legacy-a"])
	}

	// Readable and sendable: a keystroke sent to the qualified id reaches the
	// default server's pane and no other.
	if _, err := d.run(ctx, d.bin, "send-keys", "-t", paneOf["legacy-a"], "-l", "marker545"); err != nil {
		t.Fatalf("send to a default-server pane: %v", err)
	}
	if _, err := d.run(ctx, d.bin, "send-keys", "-t", paneOf["legacy-a"], "Enter"); err != nil {
		t.Fatalf("send to a default-server pane: %v", err)
	}
	if !cmdWaitFor(5*time.Second, func() bool {
		o, err := d.run(ctx, d.bin, "capture-pane", "-p", "-t", paneOf["legacy-a"])
		return err == nil && strings.Contains(string(o), "marker545")
	}) {
		t.Fatal("the keystrokes never reached the default server's pane")
	}
	if o, _ := r.mux("capture-pane", "-p", "-t", "legacy-b"); strings.Contains(o, "marker545") {
		t.Fatal("the keystrokes reached the wrong default-server session")
	}
	if o, _ := d.run(ctx, d.bin, "capture-pane", "-p", "-t", paneOf[ref.ID]); strings.Contains(string(o), "marker545") {
		t.Fatal("the keystrokes reached the named server's pane of the same number")
	}

	// A person attaching by hand: the command carries the server only where needed.
	if hint := d.attachHint("legacy-a").Command; len(hint) < 2 || hint[1] != "attach-session" {
		t.Fatalf("a default-server session's attach command: %q", hint)
	}
	if hint := d.attachHint(ref.ID).Command; len(hint) < 4 || hint[1] != "-L" || hint[2] != r.name {
		t.Fatalf("a named-server session's attach command: %q", hint)
	}

	// Rename and close reach the right server, and the default server drains.
	if _, err := d.Rename(ctx, testCaller, fleet.SessionRef{Machine: "testbox", ID: "legacy-b"}, "legacy-c"); err != nil {
		t.Fatalf("rename on the default server: %v", err)
	}
	if got := ids(); !got["legacy-c"] || got["legacy-b"] {
		t.Fatalf("after the rename the list is %v", got)
	}
	for _, id := range []string{"legacy-a", "legacy-c"} {
		if _, err := d.Close(ctx, testCaller, fleet.SessionRef{Machine: "testbox", ID: id}); err != nil {
			t.Fatalf("close %s: %v", id, err)
		}
	}
	if got := ids(); !got[ref.ID] || len(got) != 1 {
		t.Fatalf("after closing the legacy sessions the list is %v", got)
	}
	if !d.def.drained.Load() {
		t.Fatal("the default server was empty and was not given up")
	}
}

// muster #857: a service restarted while an empty server runs on the default
// socket still lists, reads and writes to its own sessions.
func TestRestartBesideARunningEmptyDefaultServer(t *testing.T) {
	r := newServerRig(t)
	// A default server that stays up with no session.
	for _, args := range [][]string{
		{"new-session", "-d", "-s", "seed", "exec cat"},
		{"set-option", "-s", "exit-empty", "off"},
		{"kill-session", "-t", "=seed"},
	} {
		if o, err := r.mux(args...); err != nil {
			t.Skipf("could not leave an empty default server running: %v: %v %s", args, err, o)
		}
	}
	// What this multiplexer version answers there, for the log.
	for _, cmd := range []string{"list-panes", "list-sessions"} {
		o, err := r.mux(cmd, "-a")
		if cmd == "list-sessions" {
			o, err = r.mux(cmd)
		}
		t.Logf("empty server, %s: err=%v %q", cmd, err, strings.TrimSpace(o))
	}
	version, _ := r.mux("-V")
	t.Logf("multiplexer: %s", strings.TrimSpace(version))

	start := func() *Driver {
		return New("testbox", WithBinary(r.wrapper), WithServer(r.name),
			WithCommandBuilder(func(fleet.SessionSpec, string) []string { return []string{"sh", "-c", "exec cat"} }))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	ref, err := start().Create(ctx, testCaller, "u1", fleet.SessionSpec{Name: "kept", Cwd: fleet.AbsolutePath(t.TempDir())})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	d := start() // the restart
	got, err := d.List(ctx, testCaller, driver.ListFilter{})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(got.Items()) != 1 || got.Items()[0].ID != ref.ID || !got.Complete() {
		t.Fatalf("listed %+v, sources %+v", got.Items(), got.Sources())
	}
	if _, err := d.State(ctx, testCaller, ref.SessionRef); err != nil {
		t.Errorf("state by id: %v", err)
	}
	if _, err := d.run(ctx, d.bin, "send-keys", "-t", ref.ID, "-l", "marker857"); err != nil {
		t.Errorf("send by id: %v", err)
	}
	if _, err := d.serverStartCommands(ctx, tagDefault); err != nil {
		t.Errorf("start commands of the empty server: %v", err)
	}
}

// The client of a stopped server leaves its output pipe with that server. A
// read gives up on the pipe once its own time is over; this needs no
// multiplexer: a child that keeps the pipe stands for the server.
func TestAbandonedReadDoesNotWaitForAHeldPipe(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := runExec(forDefaultServer(ctx, []string{"list-sessions"}), "sh", "-c", "sleep 5 & wait")
	if err == nil {
		t.Error("a read that was killed read as done")
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Errorf("the read took %s", took)
	}

	// Ended well, with the pipe still held: the answer may be cut short.
	start = time.Now()
	_, err = runExec(forDefaultServer(context.Background(), []string{"list-sessions"}), "sh", "-c", "sleep 5 & echo x")
	if !errors.Is(err, exec.ErrWaitDelay) {
		t.Errorf("err = %v, want exec.ErrWaitDelay", err)
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Errorf("the read took %s", took)
	}
}

// A default server that is running and answers nothing (#857): its process is
// stopped, so a client connects and waits. Listing, reconcile and create must
// come back in their own time with the service's sessions, and a new session
// must not take the name of one that lives there.
func TestStoppedDefaultServerDoesNotBlockTheService(t *testing.T) {
	r := newServerRig(t)
	if o, err := r.mux("new-session", "-d", "-s", "old1", "exec cat"); err != nil {
		t.Fatalf("default server: %v %s", err, o)
	}
	o, err := r.mux("display-message", "-p", "#{pid} #{socket_path}")
	if err != nil {
		t.Fatalf("%v %s", err, o)
	}
	f := strings.Fields(o)
	pid, _ := strconv.Atoi(f[0])
	if pid < 2 || !strings.Contains(f[1], "fl-srv-") {
		t.Fatalf("not the private server: %q", o)
	}
	resume := func() { _ = syscall.Kill(pid, syscall.SIGCONT) }
	// Registered after the rig's cleanup, so it runs before it: ending a
	// stopped server would hang.
	t.Cleanup(resume)

	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const limit = 4 * time.Second
	start := func() *Driver {
		return New("testbox", WithBinary(r.wrapper), WithServer(r.name), WithState(st), WithDeadline(limit),
			WithCommandBuilder(func(fleet.SessionSpec, string) []string { return []string{"sh", "-c", "exec cat"} }))
	}
	ctx := context.Background()
	create := func(d *Driver, key, name string) fleet.Session {
		t.Helper()
		s, err := d.Create(ctx, testCaller, key, fleet.SessionSpec{Name: name, Cwd: fleet.AbsolutePath(t.TempDir())})
		if err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		return s
	}
	before := start()
	create(before, "k1", "own1")
	if ids, src := listedIDs(t, before); !slices.Equal(ids, []string{"old1", "own1"}) {
		t.Fatalf("before: %v %+v", ids, src)
	}

	if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	watchdog := time.AfterFunc(60*time.Second, resume) // so this test always ends
	defer watchdog.Stop()

	within := func(what string, most time.Duration, run func()) {
		t.Helper()
		begun := time.Now()
		run()
		took := time.Since(begun)
		t.Logf("%s took %s", what, took.Round(100*time.Millisecond))
		if took > most {
			t.Errorf("%s took %s with a limit of %s on each call", what, took.Round(100*time.Millisecond), limit)
		}
	}
	d := start() // the restart
	d.BeginReconcile()
	within("reconcile", limit+2*time.Second, func() {
		got, err := d.Reconcile(ctx)
		if err != nil || got.Unread == "" || len(got.Vanished) != 0 || len(got.Adopted) != 1 {
			t.Errorf("reconcile = %v err=%v", got, err)
		}
	})
	within("list", limit+2*time.Second, func() {
		ids, src := listedIDs(t, d)
		if !slices.Equal(ids, []string{"own1"}) || src.Status != fleet.SourceDegraded {
			t.Errorf("listed %v %+v", ids, src)
		}
	})
	within("create, list and close", 2*limit+2*time.Second, func() {
		s := create(d, "k2", "old1")
		if s.ID == "old1" {
			t.Error("the new session took the name of one on the unread server")
		}
		col, err := d.List(ctx, testCaller, driver.ListFilter{})
		if err != nil {
			t.Fatal(err)
		}
		req := testCaller
		for _, x := range col.Items() {
			if x.ID == s.ID {
				req.Expect.StartedAt = x.StartedAt
			}
		}
		if _, err := d.Close(ctx, req, s.SessionRef); err != nil {
			t.Errorf("close %s: %v", s.ID, err)
		}
	})

	resume()
	if ids, src := listedIDs(t, d); !slices.Equal(ids, []string{"old1", "own1"}) || src.Status != fleet.SourceOK {
		t.Errorf("after: %v %+v", ids, src)
	}
}
