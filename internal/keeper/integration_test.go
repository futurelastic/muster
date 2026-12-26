//go:build unix

package keeper

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// socketsAllowed is decided once, in TestMain: a unix listener is made in the
// temporary directory and closed. Inside a session sandbox (the policy this
// repository implements) a unix socket cannot be created at all, so every test
// that needs a real keeper process skips rather than fails; the branch's CI is
// the verdict.
var socketsAllowed = true

// requireIntegration, set by the CI job that must run the real-process tests,
// turns a refused socket into a failure. Without it (a developer's sandbox) the
// tests skip so the gate stays green; with it a host that cannot serve a socket
// cannot report a green run that did nothing — a skip is not a pass.
var requireIntegration = os.Getenv("MUSTER_KEEPER_INTEGRATION") == "1"

// TestMain lets the test binary serve the keeper's two modes and a scripted
// agent, so services, keepers and agents in these tests are real processes
// (acceptance oracle).
func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case KeeperArg:
			os.Exit(KeeperMain(os.Stdin, os.Stdout))
		case KeeperExecArg:
			os.Exit(ExecMain())
		case "__agent":
			os.Exit(agentMain())
		}
	}
	socketsAllowed = probeSockets()
	os.Exit(m.Run())
}

// probeSockets reports whether a unix-domain socket can be made here at all.
// A refusal is EPERM/EACCES from the sandbox; anything else is a real failure
// the tests should still see, so it is only treated as "not allowed" on a
// permission error.
func probeSockets() bool {
	dir, err := os.MkdirTemp("", "mkprobe")
	if err != nil {
		return true
	}
	defer os.RemoveAll(dir)
	ln, err := net.Listen("unix", filepath.Join(dir, "s.sock"))
	if err == nil {
		_ = ln.Close()
		return true
	}
	return !errors.Is(err, fs.ErrPermission)
}

// requireSockets skips a test that needs a real listener when the environment
// forbids unix sockets, unless the build demands them (requireIntegration), in
// which case a refusal is a failure.
func requireSockets(t *testing.T) {
	t.Helper()
	if socketsAllowed {
		return
	}
	if requireIntegration {
		t.Fatalf("MUSTER_KEEPER_INTEGRATION=1 but this host refuses unix sockets")
	}
	t.Skip("unix sockets are not permitted in this environment; set MUSTER_KEEPER_INTEGRATION=1 to require them")
}

// agentMain is the scripted agent: it echoes each line it reads, prefixed, and
// flushes at once. It is the test binary re-run, so its "ledger" is what it
// wrote. KEEPER_AGENT_MODE selects another scripted behaviour (see the modes in
// integration_more_test.go) for the tests that need one.
func agentMain() int {
	switch os.Getenv("KEEPER_AGENT_MODE") {
	case "echo":
		return agentEcho()
	case "gated":
		return agentGated()
	case "stubborn":
		return agentStubborn()
	case "touch":
		return agentTouch()
	}
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 0, 1<<16), 1<<24)
	w := bufio.NewWriter(os.Stdout)
	for sc.Scan() {
		fmt.Fprintf(w, "echo:%s\n", sc.Text())
		w.Flush()
	}
	return 0
}

func testExe(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return exe
}

// shortDir makes a keeper directory. The directory name is unconstrained; only
// the socket path is short, and it is made separately (testSocket).
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "mk")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// testSocket makes a socket path short enough for the platform's unix-socket
// limit and unique to one keeper. It is a folder of its own, made fresh under
// the temporary directory, so no two keepers in a run — and no keeper left by an
// earlier run that reused this process's id — ever share a path. A path built
// from the process id alone (`ks<pid>.s`) is shared by every keeper in the test
// binary: a keeper shutting down unlinks the path a later test's keeper is
// serving on, which reads as "socket file does not exist" or a timeout (#890).
// A per-keeper k/<hash>.s nested under a long TMPDIR would be too long.
func testSocket(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "ks")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	p := filepath.Join(dir, "s.sock")
	if max := socketPathMax(); max > 0 && len(p) > max {
		t.Skipf("temporary directory is too long for a unix socket (%d > %d)", len(p), max)
	}
	return p
}

// stopTestKeeper ends the keeper and waits until it no longer answers, so a
// keeper never outlives its test. Without the wait, a keeper from one test (or a
// later run that reused this process's id) can still serve the path a later
// keeper binds, which is the other half of #890.
func stopTestKeeper(t *testing.T, dir string) {
	t.Helper()
	_ = Stop(dir)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		c, err := Attach(dir, 0)
		if err != nil {
			return
		}
		_ = c.Close()
		time.Sleep(20 * time.Millisecond)
	}
}

// TestTestSocketIsUnique pins #890's fix and needs no listener, so it runs in a
// sandbox. Two keepers in one test process shared `ks<pid>.s` and a keeper
// shutting down unlinked the path a later one was serving; every keeper's path
// must be its own.
func TestTestSocketIsUnique(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 3; i++ {
		p := testSocket(t)
		if seen[p] {
			t.Fatalf("testSocket returned %q twice", p)
		}
		seen[p] = true
	}
}

func startTestKeeper(t *testing.T, dir string) *Handle {
	t.Helper()
	requireSockets(t)
	h, err := Start(StartOptions{
		Dir:    dir,
		Socket: testSocket(t),
		Argv:   []string{testExe(t), "__agent"},
		Config: Config{MaxLine: 1 << 20},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { stopTestKeeper(t, dir) })
	return h
}

// collectOut reads frames until pred is satisfied or the deadline passes,
// gathering out bodies.
func collectOut(cl *Client, pred func(Frame) bool, want int) ([][]byte, []Frame) {
	var out [][]byte
	var seen []Frame
	done := make(chan struct{})
	go func() {
		defer close(done)
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			_ = cl.c.SetReadDeadline(deadline)
			f, body, err := cl.Next()
			if err != nil {
				return
			}
			seen = append(seen, f)
			switch f.K {
			case kOut:
				out = append(out, append([]byte(nil), body...))
			case kLive:
				if len(out) >= want {
					return
				}
			case kBye:
				return
			}
			if pred != nil && pred(f) {
				return
			}
		}
	}()
	<-done
	return out, seen
}

// TestIntegrationRestart is oracle 1 in miniature: a keeper survives the
// service connection going away, and a new connection replays from a cursor
// without a gap or a repeat.
func TestIntegrationRestart(t *testing.T) {
	dir := shortDir(t)
	startTestKeeper(t, dir)

	cl, err := Attach(dir, 0)
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	if cl.Hello.K != kHello || cl.Attached.K != kAttached {
		t.Fatalf("handshake = %+v / %+v", cl.Hello, cl.Attached)
	}
	if err := cl.Send("id-1", []byte("first"), nil, nil); err != nil {
		t.Fatal(err)
	}
	out, _ := collectOut(cl, nil, 1)
	_ = cl.Close()
	if len(out) != 1 || string(out[0]) != "echo:first" {
		t.Fatalf("out = %q", out)
	}

	// A new service attaches from the last sequence and gets the rest.
	last := cl.Attached.Last
	cl2, err := Attach(dir, last+1)
	if err != nil {
		t.Fatalf("re-Attach: %v", err)
	}
	defer cl2.Close()
	if err := cl2.Send("id-2", []byte("second"), nil, nil); err != nil {
		t.Fatal(err)
	}
	out2, _ := collectOut(cl2, func(f Frame) bool { return f.K == kOut }, 1)
	if len(out2) != 1 || string(out2[0]) != "echo:second" {
		t.Fatalf("second out = %q", out2)
	}
}

// TestIntegrationHeld checks a second start on the same directory is refused.
func TestIntegrationHeld(t *testing.T) {
	dir := shortDir(t)
	startTestKeeper(t, dir)
	_, err := Start(StartOptions{
		Dir:    dir,
		Socket: testSocket(t),
		Argv:   []string{testExe(t), "__agent"},
	})
	if !errors.Is(err, ErrHeld) {
		t.Fatalf("second Start err = %v, want ErrHeld", err)
	}
}

// TestIntegrationSecrets checks a masked value never reaches disk while the
// agent still receives it (acceptance oracle 3, in miniature).
func TestIntegrationSecrets(t *testing.T) {
	dir := shortDir(t)
	startTestKeeper(t, dir)

	const secret = "s3cr3t-value-1234"
	cl, err := Attach(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	// The agent echoes the value back, so it appears in an out record too.
	if err := cl.Send("id-1", []byte("token "+secret), nil, []Mask{{Name: "TOKEN", Value: secret}}); err != nil {
		t.Fatal(err)
	}
	out, _ := collectOut(cl, func(f Frame) bool { return f.K == kOut }, 1)
	if len(out) != 1 || !strings.Contains(string(out[0]), secret) {
		// The agent got the real value.
		t.Fatalf("agent output = %q, want the value", out)
	}
	// But no file under the directory holds it.
	_ = Stop(dir)
	time.Sleep(200 * time.Millisecond)
	err = filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		b, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		if strings.Contains(string(b), secret) {
			return fmt.Errorf("secret %q found in %s", secret, path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestIntegrationStop checks Stop ends the keeper and its lock is freed.
func TestIntegrationStop(t *testing.T) {
	dir := shortDir(t)
	startTestKeeper(t, dir)
	if err := Stop(dir); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := Attach(dir, 0); err != nil {
			return // no keeper: good
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("keeper still answering after Stop")
}
