//go:build !windows

package tmux

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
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

// listOnce reads the service's own server beside the default one and reports
// what came back, without failing the test: listedIDs calls t.Fatalf, which is
// illegal off the test goroutine, and the storm in
// TestStoppedDefaultServerStaysUnread runs these concurrently.
func listOnce(ctx context.Context, d *Driver) ([]string, fleet.SourceStatus, error) {
	col, err := d.List(ctx, testCaller, driver.ListFilter{})
	if err != nil {
		return nil, fleet.SourceStatus{}, err
	}
	var ids []string
	for _, s := range col.Items() {
		ids = append(ids, s.ID)
	}
	slices.Sort(ids)
	srcs := col.Sources()
	if len(srcs) != 1 {
		return nil, fleet.SourceStatus{}, fmt.Errorf("want one source, got %+v", srcs)
	}
	return ids, srcs[0], nil
}

// defaultServerPidAndSocket reads the rig's private default server's pid and
// socket path, and insists both are the rig's own: a SIGSTOP on any other pid
// would stop the machine's real multiplexer (muster #545).
func defaultServerPidAndSocket(t *testing.T, r *serverRig) (int, string) {
	t.Helper()
	o, err := r.mux("display-message", "-p", "#{pid} #{socket_path}")
	if err != nil {
		t.Fatalf("default server: %v %s", err, o)
	}
	f := strings.Fields(o)
	if len(f) < 2 {
		t.Fatalf("not the private server: %q", o)
	}
	pid, _ := strconv.Atoi(f[0])
	if pid < 2 || !strings.Contains(f[1], "fl-srv-") {
		t.Fatalf("not the private server: %q", o)
	}
	return pid, f[1]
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
	pid, _ := defaultServerPidAndSocket(t, r)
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
	// The gate reopens on the next read, not on the resume keystroke, so this
	// is a bounded poll rather than one listing (muster #868).
	if !cmdWaitFor(30*time.Second, func() bool {
		ids, src, err := listOnce(ctx, d)
		return err == nil && slices.Equal(ids, []string{"old1", "own1"}) && src.Status == fleet.SourceOK
	}) {
		ids, src, err := listOnce(ctx, d)
		t.Errorf("after: ids=%v src=%+v err=%v", ids, src, err)
	}
}

// muster #868: a default server that stays stopped is never read as empty,
// however many listings are made, one after another or at once, and its
// sessions come back once it answers. This is the real version of the measured
// macOS failure: after 124 listings the stopped server latched drained and its
// two sessions were given up for good.
func TestStoppedDefaultServerStaysUnread(t *testing.T) {
	r := newServerRig(t)
	for _, n := range []string{"old1", "old2"} {
		if o, err := r.mux("new-session", "-d", "-x", "80", "-y", "24", "-s", n, "exec cat"); err != nil {
			t.Fatalf("default server: %v %s", err, o)
		}
	}
	pid, _ := defaultServerPidAndSocket(t, r)
	resume := func() { _ = syscall.Kill(pid, syscall.SIGCONT) }
	// Registered after the rig's own cleanup, so it runs before it: ending a
	// stopped server would hang.
	t.Cleanup(resume)
	watchdog := time.AfterFunc(120*time.Second, resume) // so this test always ends
	defer watchdog.Stop()

	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// Short enough that a stopped server is given up in its own time many times
	// over, long enough not to race a healthy one.
	const limit = 400 * time.Millisecond
	d := New("testbox", WithBinary(r.wrapper), WithServer(r.name), WithState(st), WithDeadline(limit),
		WithCommandBuilder(func(fleet.SessionSpec, string) []string { return []string{"sh", "-c", "exec cat"} }))
	t.Cleanup(d.StopDefaultReads)
	ctx := context.Background()

	// own1 lives on the named server; old1 and old2 on the default one.
	if _, err := d.Create(ctx, testCaller, "k1", fleet.SessionSpec{Name: "own1", Cwd: fleet.AbsolutePath(t.TempDir())}); err != nil {
		t.Fatalf("create: %v", err)
	}
	// A reconcile records the sessions it sees, so old1 has a saved record to
	// keep.
	d.BeginReconcile()
	if got, err := d.Reconcile(ctx); err != nil || got.Unread != "" {
		t.Fatalf("reconcile before the stop: %+v err=%v", got, err)
	}
	if ids, src, err := listOnce(ctx, d); err != nil || !slices.Equal(ids, []string{"old1", "old2", "own1"}) || src.Status != fleet.SourceOK {
		t.Fatalf("before: ids=%v src=%+v err=%v", ids, src, err)
	}
	want := d.loadRecords()["old1"]
	if want.Created.IsZero() {
		t.Fatal("the first listing wrote no record for old1, so this cannot test that one is kept")
	}

	if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}

	// 140 listings one after another: each reports the stopped server unread,
	// never empty, and the service's own session stays listed.
	for i := 0; i < 140; i++ {
		ids, src, err := listOnce(ctx, d)
		if err != nil {
			t.Fatalf("listing %d: %v", i, err)
		}
		if !slices.Equal(ids, []string{"own1"}) || src.Status != fleet.SourceDegraded {
			t.Fatalf("listing %d read the stopped server as %v %+v", i, ids, src)
		}
	}
	if d.def.drained.Load() {
		t.Error("the stopped default server was latched drained by the listings in turn")
	}

	// 140 listings at once. The service's OWN server is asked 140 times at
	// once here, and on a loaded runner its listing can be killed at the
	// call's own deadline: that read did not happen at all. That is not the
	// #868 failure -- that one reads the stopped default server as EMPTY and
	// ANSWERS (status ok), which is caught, not retried -- so a listing that
	// did not happen is re-asked alone once the storm has passed.
	var wg sync.WaitGroup
	var mu sync.Mutex
	again := []int{}     // reads that did not happen: the own server lost the race
	gaveUp := []string{} // reads where the stopped server answered, so it was given up
	for i := 0; i < 140; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ids, src, err := listOnce(ctx, d)
			if err == nil && src.Status == fleet.SourceOK {
				// A stopped server cannot answer: status ok means it was read
				// as empty and given up for good (the #868 failure).
				mu.Lock()
				gaveUp = append(gaveUp, fmt.Sprintf("listing %d read the stopped server as %v %+v", i, ids, src))
				mu.Unlock()
				return
			}
			if err != nil || !slices.Equal(ids, []string{"own1"}) || src.Status != fleet.SourceDegraded {
				mu.Lock()
				again = append(again, i)
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	// A read that did not happen is re-asked alone: the own server only lost
	// the race for the runner. The stop is unchanged, so a re-ask that still
	// does not happen, or that reads the default server as empty, fails here.
	for _, i := range again {
		ids, src, err := listOnce(ctx, d)
		if err != nil {
			t.Errorf("listing %d did not happen even alone: %v", i, err)
			continue
		}
		if !slices.Equal(ids, []string{"own1"}) || src.Status != fleet.SourceDegraded {
			t.Errorf("listing %d re-asked read the stopped server as %v %+v", i, ids, src)
		}
	}
	for _, msg := range gaveUp {
		t.Error(msg)
	}
	if d.def.drained.Load() {
		t.Error("the stopped default server was latched drained by the burst")
	}

	// The cap holds: at most defaultReadCap of the stopped server's clients
	// exist, however many reads were made.
	if n := d.defaultReads.inflightCount(); n > defaultReadCap {
		t.Errorf("%d reads of the default server in flight, the cap is %d", n, defaultReadCap)
	}
	// The names of its sessions are kept, not given up.
	if !d.def.hasName("old1") {
		t.Error("the stopped server's session name was forgotten")
	}
	// And so is its saved record.
	if kept := d.loadRecords()["old1"]; !kept.Created.Equal(want.Created) || !kept.FirstSeen.Equal(want.FirstSeen) {
		t.Errorf("record changed: %+v, was %+v", kept, want)
	}

	// The server answers again: both servers' sessions come back, complete.
	resume()
	if !cmdWaitFor(30*time.Second, func() bool {
		ids, src, err := listOnce(ctx, d)
		return err == nil && slices.Equal(ids, []string{"old1", "old2", "own1"}) && src.Status == fleet.SourceOK
	}) {
		ids, src, err := listOnce(ctx, d)
		t.Fatalf("after resume: ids=%v src=%+v err=%v", ids, src, err)
	}
}

// fillAcceptQueue fills a stopped server's accept queue with raw connections. A
// dial that fails (macOS refuses) or times out (Linux waits) is the full signal.
// The closed clients keep their queue place until the server accepts, so the
// next connect still finds the queue full -- exactly the state a killed read
// leaves behind.
func fillAcceptQueue(t *testing.T, sock string) {
	t.Helper()
	conns := make([]net.Conn, 0, 256)
	const attempts = 512
	for i := 0; i < attempts; i++ {
		c, err := net.DialTimeout("unix", sock, 50*time.Millisecond)
		if err != nil {
			break
		}
		conns = append(conns, c)
	}
	t.Logf("the server's accept queue took %d raw connections before refusing or waiting", len(conns))
	for _, c := range conns {
		_ = c.Close()
	}
	// The queue must have filled: the first dial refused (the socket is gone,
	// not merely full), or every attempt succeeded (the backlog is too large).
	// Either makes the test unable to put the server in the state #868 found.
	if len(conns) == 0 || len(conns) >= attempts {
		t.Skipf("the accept queue did not fill: %d of %d connections", len(conns), attempts)
	}
}

// muster #868: with the default server's accept queue full -- the exact state
// that produced the false "empty" -- a listing still reads it as unread, never
// empty, and a restart does not change that. On Linux a full queue makes the
// connect wait (so the read times out); on macOS it refuses, and step 2's socket
// table tells the refusal from a server that is really gone.
func TestFullQueueReadsUnread(t *testing.T) {
	r := newServerRig(t)
	if o, err := r.mux("new-session", "-d", "-x", "80", "-y", "24", "-s", "legacy", "exec cat"); err != nil {
		t.Fatalf("default server: %v %s", err, o)
	}
	pid, sock := defaultServerPidAndSocket(t, r)
	resume := func() { _ = syscall.Kill(pid, syscall.SIGCONT) }
	t.Cleanup(resume)
	watchdog := time.AfterFunc(120*time.Second, resume)
	defer watchdog.Stop()

	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const limit = 400 * time.Millisecond
	start := func() *Driver {
		d := New("testbox", WithBinary(r.wrapper), WithServer(r.name), WithState(st), WithDeadline(limit),
			WithCommandBuilder(func(fleet.SessionSpec, string) []string { return []string{"sh", "-c", "exec cat"} }))
		t.Cleanup(d.StopDefaultReads)
		return d
	}
	ctx := context.Background()
	before := start()
	if _, err := before.Create(ctx, testCaller, "k1", fleet.SessionSpec{Name: "own1", Cwd: fleet.AbsolutePath(t.TempDir())}); err != nil {
		t.Fatal(err)
	}
	if ids, src, err := listOnce(ctx, before); err != nil || !slices.Equal(ids, []string{"legacy", "own1"}) || src.Status != fleet.SourceOK {
		t.Fatalf("before: ids=%v src=%+v err=%v", ids, src, err)
	}

	if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	fillAcceptQueue(t, sock)

	// A restart: a new driver, a fresh gate. The listing must read the stopped
	// server as unread, never empty.
	d := start()
	if !cmdWaitFor(20*time.Second, func() bool {
		ids, src, err := listOnce(ctx, d)
		return err == nil && slices.Equal(ids, []string{"own1"}) && src.Status == fleet.SourceDegraded
	}) {
		ids, src, err := listOnce(ctx, d)
		t.Fatalf("after a full queue: ids=%v src=%+v err=%v", ids, src, err)
	}
	if d.def.drained.Load() {
		t.Error("the stopped default server was latched drained with a full queue")
	}
}

// muster #868: a default server that is really gone -- killed, its socket file
// left behind -- is still given up. The leftover socket makes the multiplexer
// print `no server running on <path>`, and the refusal is believed once there
// is nothing in the kernel's socket table to say otherwise: drained, empty, ok.
func TestStaleSocketReadsEmpty(t *testing.T) {
	r := newServerRig(t)
	if o, err := r.mux("new-session", "-d", "-x", "80", "-y", "24", "-s", "legacy", "exec cat"); err != nil {
		t.Fatalf("default server: %v %s", err, o)
	}
	pid, sock := defaultServerPidAndSocket(t, r)
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if !cmdWaitFor(10*time.Second, func() bool { return syscall.Kill(pid, 0) != nil }) {
		t.Fatal("the default server's process did not die")
	}
	if _, err := os.Stat(sock); err != nil {
		t.Skipf("the socket file is gone, so this cannot test a stale one: %v", err)
	}

	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d := New("testbox", WithBinary(r.wrapper), WithServer(r.name), WithState(st), WithDeadline(4*time.Second),
		WithCommandBuilder(func(fleet.SessionSpec, string) []string { return []string{"sh", "-c", "exec cat"} }))
	t.Cleanup(d.StopDefaultReads)
	ctx := context.Background()
	if _, err := d.Create(ctx, testCaller, "k1", fleet.SessionSpec{Name: "own1", Cwd: fleet.AbsolutePath(t.TempDir())}); err != nil {
		t.Fatal(err)
	}
	if !cmdWaitFor(15*time.Second, func() bool {
		ids, src, err := listOnce(ctx, d)
		return err == nil && slices.Equal(ids, []string{"own1"}) && src.Status == fleet.SourceOK && d.def.drained.Load()
	}) {
		ids, src, err := listOnce(ctx, d)
		t.Fatalf("after a killed server: ids=%v src=%+v drained=%v err=%v", ids, src, d.def.drained.Load(), err)
	}
}

// muster #868: when the service exits, a read of the default server still
// waiting on a stopped server is ended and its client killed, not orphaned; a
// read afterwards answers unread at once and starts nothing.
func TestStopDefaultReadsEndsWaitingClients(t *testing.T) {
	r := newServerRig(t)
	if o, err := r.mux("new-session", "-d", "-x", "80", "-y", "24", "-s", "legacy", "exec cat"); err != nil {
		t.Fatalf("default server: %v %s", err, o)
	}
	pid, _ := defaultServerPidAndSocket(t, r)
	resume := func() { _ = syscall.Kill(pid, syscall.SIGCONT) }
	t.Cleanup(resume)
	watchdog := time.AfterFunc(120*time.Second, resume)
	defer watchdog.Stop()

	d := New("testbox", WithBinary(r.wrapper), WithServer(r.name), WithDeadline(20*time.Second))
	if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}

	// One read of the default server, waiting on the stopped server. Its slot
	// is held for the life of the client it started, so a slot that comes back
	// is the client being gone.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := d.readDefault(ctx, d.bin, "list-panes", "-a")
		done <- err
	}()
	if !cmdWaitFor(5*time.Second, func() bool { return d.defaultReads.inflightCount() == 1 }) {
		t.Fatal("the read never reached the stopped server")
	}

	// The service leaves.
	stopBegun := time.Now()
	d.StopDefaultReads()
	if took := time.Since(stopBegun); took > 2*time.Second {
		t.Errorf("StopDefaultReads took %s with a stopped server", took.Round(100*time.Millisecond))
	}
	if !cmdWaitFor(2*time.Second, func() bool { return d.defaultReads.inflightCount() == 0 }) {
		t.Errorf("a waiting client outlived the stop: %d read(s) in flight", d.defaultReads.inflightCount())
	}
	if err := <-done; !isDefaultUnanswered(err) {
		t.Errorf("the waiting caller got %v, want unread", err)
	}
	// A read afterwards answers unread at once, without starting a client.
	begun := time.Now()
	if _, err := d.readDefault(context.Background(), d.bin, "list-panes", "-a"); !isDefaultUnanswered(err) {
		t.Errorf("a read after the stop got %v, want unread", err)
	}
	if took := time.Since(begun); took > 100*time.Millisecond {
		t.Errorf("a read after the stop took %s", took.Round(time.Millisecond))
	}
}

// muster #828: a change sent to a stopped server answers by its deadline, as
// unanswered, with the server still stopped. One that the server answers is done.
func TestChangesToAStoppedServerAnswerByTheirDeadline(t *testing.T) {
	r := newServerRig(t)
	if o, err := r.mux("-L", r.name, "new-session", "-d", "-s", "own1", "exec cat"); err != nil {
		t.Fatalf("server: %v %s", err, o)
	}
	o, err := r.mux("-L", r.name, "display-message", "-p", "#{pid} #{socket_path}")
	f := strings.Fields(o)
	if err != nil || len(f) < 2 || !strings.Contains(f[1], "fl-srv-") {
		t.Fatalf("not the private server: %v %q", err, o)
	}
	pid, _ := strconv.Atoi(f[0])
	if pid < 2 {
		t.Fatalf("not the private server: %q", o)
	}
	resume := func() { _ = syscall.Kill(pid, syscall.SIGCONT) }
	// Registered after the rig's cleanup, so it runs before it: ending a
	// stopped server would hang.
	t.Cleanup(resume)

	d := New("testbox", WithBinary(r.wrapper), WithServer(r.name))
	payload := filepath.Join(t.TempDir(), "payload")
	if err := os.WriteFile(payload, []byte("text"), 0o600); err != nil {
		t.Fatal(err)
	}
	changes := [][]string{
		{"send-keys", "-t", "=own1:", "x"},
		{"load-buffer", "-b", "b", payload, ";", "paste-buffer", "-d", "-b", "b", "-t", "=own1:"},
		{"set-option", "-t", "own1", "@probe", "1"},
		{"new-session", "-d", "-s", "own2", "exec cat"},
		{"rename-session", "-t", "=own1", "own3"},
		{"kill-session", "-t", "=own3"},
	}
	const limit = time.Second
	run := func(args []string) (time.Duration, error) {
		ctx, cancel := context.WithTimeout(context.Background(), limit)
		defer cancel()
		begun := time.Now()
		_, err := d.run(ctx, d.bin, args...)
		return time.Since(begun), err
	}

	// Running, each one that names a session that is there is done.
	healthy := [][]string{
		changes[0], changes[1], changes[2],
		{"new-session", "-d", "-s", "ok1", "exec cat"},
		{"rename-session", "-t", "=ok1", "ok2"},
		{"kill-session", "-t", "=ok2"},
	}
	for _, args := range healthy {
		if _, err := run(args); err != nil {
			t.Fatalf("%s on a running server: %v", args[0], err)
		}
	}

	if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	watchdog := time.AfterFunc(60*time.Second, resume) // so this test always ends
	defer watchdog.Stop()

	for _, args := range changes {
		took, err := run(args)
		t.Logf("%s: %s: %v", args[0], took.Round(100*time.Millisecond), err)
		if took > limit+2*time.Second {
			t.Errorf("%s took %s with a deadline of %s", args[0], took, limit)
		}
		var fe *fleet.Error
		if !isUnanswered(err) || !errors.As(err, &fe) || fe.Reason != fleet.ReasonOutcomeUnknown {
			t.Errorf("%s: err = %v, want outcome unknown", args[0], err)
		}
	}
	if !watchdog.Stop() {
		t.Fatal("the server was resumed before every command had answered")
	}

	// What the killed clients had sent runs once the server does: the answer
	// was right to say it may still take effect.
	resume()
	if !cmdWaitFor(10*time.Second, func() bool {
		o, _ := r.mux("-L", r.name, "list-sessions", "-F", "#{session_name}")
		return strings.Contains(o, "own2")
	}) {
		o, err := r.mux("-L", r.name, "list-sessions", "-F", "#{session_name}")
		t.Logf("after the resume: %q %v", o, err)
	}
}

// ownServerPidAndSocket reads the pid and socket path of the rig's own server,
// and insists both are the rig's: a SIGSTOP on any other pid would stop the
// machine's real multiplexer (muster #545).
func ownServerPidAndSocket(t *testing.T, r *serverRig) (int, string) {
	t.Helper()
	o, err := r.mux("-L", r.name, "display-message", "-p", "#{pid} #{socket_path}")
	f := strings.Fields(o)
	if err != nil || len(f) < 2 || !strings.Contains(f[1], "fl-srv-") {
		t.Fatalf("not the private server: %v %q", err, o)
	}
	pid, _ := strconv.Atoi(f[0])
	if pid < 2 {
		t.Fatalf("not the private server: %q", o)
	}
	return pid, f[1]
}

// ownServerDriver is a driver over the rig with two sessions on its own server.
func ownServerDriver(t *testing.T, r *serverRig, opts ...Option) (*Driver, func() *Driver) {
	t.Helper()
	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	start := func() *Driver {
		all := append([]Option{WithBinary(r.wrapper), WithServer(r.name), WithState(st), WithDeadline(4 * time.Second),
			WithCommandBuilder(func(fleet.SessionSpec, string) []string { return []string{"sh", "-c", "exec cat"} })}, opts...)
		d := New("testbox", all...)
		t.Cleanup(d.StopDefaultReads)
		t.Cleanup(d.CloseCommandChannel)
		return d
	}
	d := start()
	for _, n := range []string{"own1", "own2"} {
		if _, err := d.Create(context.Background(), testCaller, "k-"+n,
			fleet.SessionSpec{Name: n, Cwd: fleet.AbsolutePath(t.TempDir())}); err != nil {
			t.Fatalf("create %s: %v", n, err)
		}
	}
	return d, start
}

// listedUnreadWithin reads the service's own server under a bound, and fails the test
// unless it came back on time and said it could not read it: never empty-and-ok.
func listedUnreadWithin(t *testing.T, d *Driver, limit time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	begun := time.Now()
	ids, src, err := listOnce(ctx, d)
	if took := time.Since(begun); took > limit+3*time.Second {
		t.Fatalf("a listing took %s with a deadline of %s", took.Round(100*time.Millisecond), limit)
	}
	if err == nil && (src.Status == fleet.SourceOK || len(ids) != 0) {
		t.Fatalf("the stopped server read as %v %+v", ids, src)
	}
}

// muster #960: a read of the service's own server, sent to a stopped server,
// returns by its caller's deadline, and however many are made the server is
// never read as empty. The verbs that read before they change answer on time
// too, and none says the session is not there.
func TestStoppedOwnServerStaysUnread(t *testing.T) {
	for name, opts := range map[string][]Option{
		"each read its own process": nil,
		"with the command channel":  {WithCommandChannel()},
	} {
		t.Run(name, func(t *testing.T) {
			r := newServerRig(t)
			d, _ := ownServerDriver(t, r, opts...)
			ctx := context.Background()
			col, err := d.List(ctx, testCaller, driver.ListFilter{})
			if err != nil || len(col.Items()) != 2 {
				t.Fatalf("before: %+v %v", col, err)
			}
			started := map[string]fleet.Timestamp{}
			for _, s := range col.Items() {
				if s.StartedAt == nil {
					t.Fatalf("%s has no start time", s.ID)
				}
				started[s.ID] = *s.StartedAt
			}

			pid, _ := ownServerPidAndSocket(t, r)
			resume := func() { _ = syscall.Kill(pid, syscall.SIGCONT) }
			// Registered after the rig's cleanup, so it runs before it: ending
			// a stopped server would hang.
			t.Cleanup(resume)
			watchdog := time.AfterFunc(150*time.Second, resume) // so this test always ends
			defer watchdog.Stop()
			if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
				t.Fatal(err)
			}

			// Past the 128 places of the server's accept queue, in turn and at once.
			const limit = 150 * time.Millisecond
			for i := 0; i < 140; i++ {
				listedUnreadWithin(t, d, limit)
			}
			var wg sync.WaitGroup
			var mu sync.Mutex
			var wrong []string
			for i := 0; i < 140; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					rctx, cancel := context.WithTimeout(ctx, limit)
					defer cancel()
					ids, src, err := listOnce(rctx, d)
					if err == nil && (src.Status == fleet.SourceOK || len(ids) != 0) {
						mu.Lock()
						wrong = append(wrong, fmt.Sprintf("the stopped server read as %v %+v", ids, src))
						mu.Unlock()
					}
				}()
			}
			wg.Wait()
			for _, msg := range wrong {
				t.Error(msg)
			}
			if n := d.ownReads.inflightCount(); n > defaultReadCap {
				t.Errorf("%d reads are in flight, the cap is %d", n, defaultReadCap)
			}

			onTime := func(verb string, run func(context.Context) error) {
				t.Helper()
				vctx, cancel := context.WithTimeout(ctx, time.Second)
				defer cancel()
				begun := time.Now()
				err := run(vctx)
				took := time.Since(begun)
				t.Logf("%s: %s: %v", verb, took.Round(100*time.Millisecond), err)
				if took > 4*time.Second {
					t.Errorf("%s took %s with a deadline of 1s", verb, took)
				}
				if err == nil || errors.Is(err, fleet.ErrNoSuchSession) || namesNoSuchSession(err) {
					t.Errorf("%s of a session on a stopped server: %v", verb, err)
				}
			}
			ref := fleet.SessionRef{Machine: "testbox", ID: "own1"}
			at := started["own1"]
			req := testCaller
			req.Expect.StartedAt = &at
			onTime("send", func(c context.Context) error {
				got, err := d.Send(c, testCaller, ref, "hello", driver.SendOptions{Submit: true, Route: fleet.RouteTerminal})
				if err == nil && got.Outcome != fleet.OutcomeDelivered && got.Outcome != fleet.OutcomeQueued {
					return errors.New(string(got.Outcome) + ": " + got.Reason)
				}
				return err
			})
			onTime("close", func(c context.Context) error { _, err := d.Close(c, req, ref); return err })
			onTime("rename", func(c context.Context) error { _, err := d.Rename(c, req, ref, "own3"); return err })

			if !watchdog.Stop() {
				t.Fatal("the server was resumed before every call had answered")
			}
			resume()
			back := func() bool {
				ids, src, err := listOnce(ctx, d)
				return err == nil && slices.Equal(ids, []string{"own1", "own2"}) && src.Status == fleet.SourceOK
			}
			if !cmdWaitFor(30*time.Second, back) {
				ids, src, err := listOnce(ctx, d)
				// Which it is: a server that lost its sessions or died, or a
				// listing that reads wrong. The multiplexer itself says.
				alive := syscall.Kill(pid, 0)
				o, oerr := r.mux("-L", r.name, "list-sessions", "-F", "#{session_name}")
				t.Fatalf("after resume: ids=%v src=%+v err=%v; server process: %v; its own list-sessions: %q %v",
					ids, src, err, alive, o, oerr)
			}
		})
	}
}

// muster #982: a service that stops while its server is stopped leaves no
// control client behind, neither one that had attached nor one still waiting,
// and the server holds its sessions once it runs again.
func TestStoppedOwnServerStaysUnreadAcrossAServiceStop(t *testing.T) {
	r := newServerRig(t)
	d, start := ownServerDriver(t, r, WithCommandChannel())
	up := func() int {
		d.cmdPool.ensure()
		d.cmdPool.mu.Lock()
		defer d.cmdPool.mu.Unlock()
		n := 0
		for _, s := range d.cmdPool.slots {
			if s.client != nil {
				n++
			}
		}
		return n
	}
	if !cmdWaitFor(10*time.Second, func() bool { return up() == commandChannelPool }) {
		t.Fatalf("%d control clients attached before the stop", up())
	}
	// The control clients this rig's server has, as processes on this machine.
	clients := func() int {
		out, err := exec.Command("ps", "-A", "-ww", "-o", "args=").Output()
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, line := range strings.Split(string(out), "\n") {
			if strings.Contains(line, "-L "+r.name+" ") && strings.Contains(line, " -C attach-session") {
				n++
			}
		}
		return n
	}

	pid, _ := ownServerPidAndSocket(t, r)
	resume := func() { _ = syscall.Kill(pid, syscall.SIGCONT) }
	t.Cleanup(resume)
	watchdog := time.AfterFunc(60*time.Second, resume)
	defer watchdog.Stop()
	if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	d2 := start() // its clients are dialled at a stopped server
	d2.cmdPool.ensure()
	if !cmdWaitFor(10*time.Second, func() bool { return clients() == 2*commandChannelPool }) {
		t.Fatalf("%d control clients on a stopped server, want %d", clients(), 2*commandChannelPool)
	}
	d2.CloseCommandChannel()
	d.CloseCommandChannel()
	if n := clients(); n != 0 {
		t.Errorf("%d control clients left behind", n)
	}

	if !watchdog.Stop() {
		t.Fatal("the server was resumed before the clients were closed")
	}
	resume()
	if !cmdWaitFor(10*time.Second, func() bool {
		o, err := r.mux("-L", r.name, "list-sessions", "-F", "#{session_name}")
		return err == nil && o == "own1\nown2\n"
	}) {
		o, err := r.mux("-L", r.name, "list-sessions", "-F", "#{session_name}")
		t.Fatalf("after the resume: %q %v", o, err)
	}
}

// muster #960: with the own server's accept queue full -- where macOS answers
// `no server running` -- a listing still reads it as unread, never empty, and a
// restart does not change that.
func TestFullQueueOwnServerReadsUnread(t *testing.T) {
	r := newServerRig(t)
	_, start := ownServerDriver(t, r)
	pid, sock := ownServerPidAndSocket(t, r)
	resume := func() { _ = syscall.Kill(pid, syscall.SIGCONT) }
	t.Cleanup(resume)
	watchdog := time.AfterFunc(120*time.Second, resume)
	defer watchdog.Stop()
	if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	fillAcceptQueue(t, sock)

	d := start() // a fresh gate
	for i := 0; i < 20; i++ {
		listedUnreadWithin(t, d, 400*time.Millisecond)
	}
}

// muster #960: a change the default server refuses because its accept queue is
// full is not "no such session": it is unanswered.
func TestFullQueueChangeIsNotNoSuchSession(t *testing.T) {
	r := newServerRig(t)
	if o, err := r.mux("new-session", "-d", "-x", "80", "-y", "24", "-s", "legacy", "exec cat"); err != nil {
		t.Fatalf("default server: %v %s", err, o)
	}
	pid, sock := defaultServerPidAndSocket(t, r)
	resume := func() { _ = syscall.Kill(pid, syscall.SIGCONT) }
	t.Cleanup(resume)
	watchdog := time.AfterFunc(60*time.Second, resume)
	defer watchdog.Stop()
	if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	fillAcceptQueue(t, sock)

	d := New("testbox", WithBinary(r.wrapper), WithServer(r.name))
	t.Cleanup(d.StopDefaultReads)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	begun := time.Now()
	_, err := d.run(pinnedToServer(ctx, tagDefault), d.bin, "kill-session", "-t", "=legacy")
	t.Logf("kill-session: %s: %v", time.Since(begun).Round(100*time.Millisecond), err)
	if took := time.Since(begun); took > 5*time.Second {
		t.Errorf("kill-session took %s with a deadline of 2s", took)
	}
	var fe *fleet.Error
	if !isUnanswered(err) || !errors.As(err, &fe) || fe.Reason != fleet.ReasonOutcomeUnknown {
		t.Errorf("err = %v, want outcome unknown", err)
	}
	if noSessionsListed(err) {
		t.Errorf("a full queue reads as no server: %v", err)
	}
}

// muster #990, #1001: an event stream closed while its server is stopped leaves
// the server holding its sessions once it runs again. It ends no control client
// that has not attached (#990). It has at most one such client, and ends none
// while it has one (#1001): a client the server reads as gone on resume, beside
// one it has not finished identifying, made 3.6a write to that one and die.
// Three orders reach the close with the server stopped, and each is run ten
// times, on a server of its own.
func TestStoppedServerSurvivesAStreamClose(t *testing.T) {
	const runs = 10
	sessions := 5 // one content client each, and the lifecycle client
	if n, err := strconv.Atoi(os.Getenv("CAPTURE_SESSIONS")); err == nil && n > 0 {
		sessions = n // TEMPORARY capture switch (muster #1001)
	}
	for _, order := range []struct {
		name string
		// stopAt stops the server as that client is about to be started,
		// counted from 1. 0 stops it once every client has attached.
		stopAt int
	}{
		{"stopped between the listing and the attach", 1},
		{"stopped part way through the attaches", 3},
		{"stopped while the stream is open", 0},
	} {
		for i := range runs {
			// Every rig is made before any run starts: each writes a script that
			// it later executes, and the runs are side by side.
			r := newServerRig(t)
			t.Run(fmt.Sprintf("%s/%d", order.name, i), func(t *testing.T) {
				t.Parallel()
				closeStreamBesideAStoppedServer(t, r, sessions, order.stopAt)
			})
		}
	}
}

func closeStreamBesideAStoppedServer(t *testing.T, r *serverRig, sessions, stopAt int) {
	t.Helper()
	var names []string
	for i := range sessions {
		name := fmt.Sprintf("own%d", i+1)
		if o, err := r.mux("-L", r.name, "new-session", "-d", "-s", name, "exec cat"); err != nil {
			t.Fatalf("server: %v %s", err, o)
		}
		names = append(names, name)
	}
	slices.Sort(names) // the order the multiplexer lists them in
	want := strings.Join(names, "\n") + "\n"
	pid, _ := ownServerPidAndSocket(t, r)
	t.Logf("capture: server pid %d", pid) // TEMPORARY (muster #1001)
	if os.Getenv("CAPTURE_SERVER_LOG") == "1" {
		logFile := fmt.Sprintf("tmux-server-%d.log", pid)
		if err := syscall.Kill(pid, syscall.SIGUSR2); err != nil {
			t.Fatal(err)
		}
		if !waitForFile(logFile, 5*time.Second) {
			t.Fatalf("no server log %s", logFile)
		}
		t.Cleanup(func() {
			if !t.Failed() {
				_ = os.Remove(logFile)
			}
		})
	}
	resume := func() { _ = syscall.Kill(pid, syscall.SIGCONT) }
	// Registered after the rig's cleanup, so it runs before it: ending a stopped
	// server would hang.
	t.Cleanup(resume)
	watchdog := time.AfterFunc(90*time.Second, resume) // so this test always ends
	defer watchdog.Stop()
	var stopped sync.Once
	stop := func() {
		stopped.Do(func() {
			if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
				t.Error(err)
			}
		})
	}

	// The real transport, noting each client's process, and stopping the server
	// as the client the order names is about to be started.
	var mu sync.Mutex
	var clients []int
	dials := 0
	dial := func(ctx context.Context, bin, session string) (ctlConn, error) {
		mu.Lock()
		dials++
		n := dials
		mu.Unlock()
		if n == stopAt {
			stop()
		}
		conn, err := dialReal(ctx, bin, session)
		if err == nil {
			mu.Lock()
			clients = append(clients, conn.(*realCtlConn).cmd.Process.Pid)
			mu.Unlock()
		}
		return conn, err
	}
	d := New("testbox", WithBinary(r.wrapper), WithServer(r.name), WithDeadline(2*time.Second), withCtlDialer(dial))
	t.Cleanup(d.StopDefaultReads)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stream, err := d.Subscribe(ctx, testCaller, driver.SubscribeFilter{})
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	t.Cleanup(func() { _ = stream.Close() })

	mu.Lock()
	started := slices.Clone(clients)
	mu.Unlock()
	t.Logf("capture: client pids %v", started) // TEMPORARY (muster #1001)
	// On a stopped server the client the stop met is the last one started.
	wantStarted := sessions + 1
	if stopAt > 0 {
		wantStarted = stopAt
	}
	if len(started) != wantStarted {
		t.Fatalf("%d control clients started, want %d", len(started), wantStarted)
	}
	alive := func() (n int) {
		for _, p := range started {
			if syscall.Kill(p, 0) == nil {
				n++
			}
		}
		return n
	}
	if stopAt == 0 {
		attached := func() bool {
			o, err := r.mux("-L", r.name, "list-clients", "-F", "#{client_pid}")
			if err != nil {
				return false
			}
			got := strings.Fields(o)
			return !slices.ContainsFunc(started, func(p int) bool { return !slices.Contains(got, strconv.Itoa(p)) })
		}
		// The server lists a client before the driver has read its reply, and
		// while one is unread no other is closed: wait for both ends.
		if !cmdWaitFor(10*time.Second, func() bool { return attached() && len(d.ctlDialing) == 0 }) {
			t.Fatal("the control clients did not attach")
		}
		stop()
	}
	atStop := alive()
	if atStop != wantStarted {
		t.Fatalf("%d control clients at the stop, want %d", atStop, wantStarted)
	}

	if err := stream.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	time.Sleep(500 * time.Millisecond) // a killed client is reaped at once
	ended := atStop - alive()
	waiting := 0
	if stopAt > 0 {
		waiting = 1
	}
	t.Logf("%d control clients at the stop, %d of them waiting, %d ended before the resume", atStop, waiting, ended)
	wantEnded := atStop // every attached client
	if waiting > 0 {
		wantEnded = 0 // and none while one is waiting
	}
	if ended != wantEnded {
		t.Errorf("%d clients were ended before the resume, want %d", ended, wantEnded)
	}

	if !watchdog.Stop() {
		t.Fatal("the server was resumed before the stream was closed")
	}
	resume()
	if !cmdWaitFor(10*time.Second, func() bool {
		o, err := r.mux("-L", r.name, "list-sessions", "-F", "#{session_name}")
		return err == nil && o == want
	}) {
		o, err := r.mux("-L", r.name, "list-sessions", "-F", "#{session_name}")
		t.Fatalf("after the resume: server process: %v; its own list-sessions: %q %v", syscall.Kill(pid, 0), o, err)
	}
	// A client left waiting leaves by itself once the server answers.
	if !cmdWaitFor(10*time.Second, func() bool { return alive() == 0 }) {
		t.Errorf("%d control clients left behind after the resume", alive())
	}
}

// muster #990: Close kills a client that does not leave only if the server has
// answered it. The client programs are stand-ins that never leave; one of them
// prints the line an attach is answered with.
func TestCloseKillsOnlyAnAttachedControlClient(t *testing.T) {
	for _, tc := range []struct {
		name, script string
		killed       bool
	}{
		{"waiting to attach", "exec sleep 60", false},
		{"attached", "echo '%begin 1 1 0'; exec sleep 60", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := filepath.Join(t.TempDir(), "mux")
			if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+tc.script+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			conn, err := dialReal(context.Background(), bin, "any")
			if err != nil {
				t.Fatal(err)
			}
			pid := conn.(*realCtlConn).cmd.Process.Pid
			alive := func() bool { return syscall.Kill(pid, 0) == nil }
			t.Cleanup(func() {
				if alive() {
					_ = syscall.Kill(pid, syscall.SIGKILL)
				}
			})
			if tc.killed {
				select {
				case <-conn.Notes():
				case <-time.After(10 * time.Second):
					t.Fatal("the attach line was not read")
				}
			}
			// muster #1001: the next client waits on this one until the server
			// has answered it.
			select {
			case <-conn.Answered():
				if !tc.killed {
					t.Error("a client that was never answered reads as answered")
				}
			default:
				if tc.killed {
					t.Error("an answered client does not read as answered")
				}
			}
			_ = conn.Close()
			if tc.killed {
				if !cmdWaitFor(5*time.Second, func() bool { return !alive() }) {
					t.Error("an attached client that did not leave was not killed")
				}
				return
			}
			time.Sleep(500 * time.Millisecond)
			if !alive() {
				t.Error("a client that had not attached was ended")
			}
		})
	}
}
