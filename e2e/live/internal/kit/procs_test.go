//go:build unix

package kit

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// serveChild starts a stand-in engine working in dir whose command line carries
// `serve`, leading its own group when leader is set.
func serveChild(t *testing.T, dir string, leader bool) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("sh", "-c", "sleep 60; :", "serve")
	cmd.Dir = dir
	if leader {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	t.Cleanup(func() {
		if leader {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		} else {
			_ = cmd.Process.Kill()
		}
		<-done
	})
	return cmd
}

// awaitProc waits for a child to show up as working under dir: it may not have
// reached its own directory the instant Start returns.
func awaitProc(t *testing.T, h *Host, dir string, pid int) RuntimeProc {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		procs, err := h.RuntimeProcs(dir)
		if err != nil {
			t.Fatalf("RuntimeProcs: %v", err)
		}
		for _, p := range procs {
			if p.PID == pid {
				return p
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("pid %d not found under %s: %+v", pid, dir, procs)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func alive(pid int) bool { return syscall.Kill(pid, 0) == nil }

func TestRuntimeProcsFindsAChildByDirectory(t *testing.T) {
	dir := t.TempDir()
	h := NewHost("alpha", "")
	cmd := serveChild(t, dir, true)
	p := awaitProc(t, h, dir, cmd.Process.Pid)
	if p.PPID != os.Getpid() || p.PGID != p.PID {
		t.Errorf("proc = %+v, want child of %d leading its group", p, os.Getpid())
	}
	if !IsServer(p.Command, "") {
		t.Errorf("command = %q", p.Command)
	}
	if d := time.Since(p.Start); d < -48*time.Hour || d > 48*time.Hour {
		t.Errorf("start = %s", p.Start)
	}
	all, err := h.RuntimeProcs(dir)
	if err != nil {
		t.Fatalf("RuntimeProcs: %v", err)
	}
	// The shell and its sleep: only the shell is a root.
	if roots := Roots(all); len(roots) != 1 || roots[0].PID != cmd.Process.Pid {
		t.Errorf("roots = %+v of %+v", roots, all)
	}
	if empty, err := h.RuntimeProcs(t.TempDir()); err != nil || len(empty) != 0 {
		t.Errorf("an empty directory: %v, %v", empty, err)
	}
	if _, err := h.RuntimeProcs(filepath.Join(dir, "absent")); err == nil {
		t.Errorf("a directory that is not there read as empty")
	}

	// A host that lacks the tool cannot look, which is not "nothing there".
	bin := t.TempDir()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Fatalf("sh: %v", err)
	}
	if err := os.Symlink(sh, filepath.Join(bin, "sh")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	t.Setenv("PATH", bin)
	if got, err := h.RuntimeProcs(dir); err == nil || !strings.Contains(err.Error(), "no ps") {
		t.Errorf("without ps: %v, %v", got, err)
	}
}

func TestSameRootsDetectsAReplacedProcess(t *testing.T) {
	at := time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC)
	before := []RuntimeProc{{PID: 10, Start: at}, {PID: 11, Start: at}}
	if err := SameRoots(before, []RuntimeProc{{PID: 10, Start: at.Add(time.Second)}, {PID: 11, Start: at}, {PID: 12, Start: at}}); err != nil {
		t.Errorf("rounding and a new child: %v", err)
	}
	err := SameRoots(before, []RuntimeProc{{PID: 10, Start: at.Add(time.Minute)}})
	if err == nil || !strings.Contains(err.Error(), "another process") || !strings.Contains(err.Error(), "11 is gone") {
		t.Errorf("err = %v", err)
	}
}

func TestStopOwnEngineRefusesWhatIsNotOurs(t *testing.T) {
	const runID = "20261222T000000Z-abcdef"
	base := t.TempDir()
	dir := filepath.Join(base, runID, "1")
	elsewhere := filepath.Join(base, runID, "2")
	for _, d := range []string{dir, elsewhere} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	h := NewHost("alpha", "")
	cmd := serveChild(t, dir, true)
	engine := awaitProc(t, h, dir, cmd.Process.Pid)
	member := serveChild(t, dir, false)
	notLeader := awaitProc(t, h, dir, member.Process.Pid)

	refused := func(name, dir, run string, target RuntimeProc) {
		t.Helper()
		if err := h.StopOwnEngine(dir, run, "", target); err == nil {
			t.Errorf("%s: not refused", name)
		}
		if !alive(engine.PID) || !alive(notLeader.PID) {
			t.Fatalf("%s: a process was signalled", name)
		}
	}
	refused("wrong run id", dir, "another-run", engine)
	refused("wrong directory", elsewhere, runID, engine)
	stale := engine
	stale.Start = engine.Start.Add(-time.Hour)
	refused("start time", dir, runID, stale)
	refused("not a group leader", dir, runID, notLeader)
	refused("pid 1", dir, runID, RuntimeProc{PID: 1, Start: engine.Start})
	// A group leader that is not a server.
	other := exec.Command("sleep", "60")
	other.Dir = dir
	other.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Process.Kill(); _ = other.Wait() }()
	refused("not a server", dir, runID, awaitProc(t, h, dir, other.Process.Pid))
	if err := h.StopOwnEngine(dir, runID, "codex-app-server", engine); err == nil || !alive(engine.PID) {
		t.Fatalf("a server of another program: %v", err)
	}

	if err := h.StopOwnEngine(dir, runID, "", engine); err != nil {
		t.Fatalf("our own engine: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for alive(engine.PID) && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if alive(engine.PID) {
		t.Errorf("the engine is still running")
	}
	if !alive(notLeader.PID) {
		t.Errorf("a process outside the engine's group was ended")
	}
}

// TestHelperEngine is not a test: it is what EnvHolds' subject runs.
func TestHelperEngine(*testing.T) {
	if os.Getenv("E2E_HELPER_ENGINE") == "1" {
		time.Sleep(time.Minute)
	}
}

func TestEnvHoldsMatchesTheExactValue(t *testing.T) {
	dir := t.TempDir()
	h := NewHost("alpha", "")
	// This test binary again, not a shell: macOS may withhold the environment
	// of a system binary, and a runtime engine is not one.
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperEngine$")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "E2E_HELPER_ENGINE=1", "E2E_REVIVE_PROBE=abc123")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	awaitProc(t, h, dir, cmd.Process.Pid)
	for value, want := range map[string]bool{"abc123": true, "abc12": false, "abc1234": false} {
		got, err := h.EnvHolds(cmd.Process.Pid, "E2E_REVIVE_PROBE", value)
		if err != nil || got != want {
			t.Errorf("EnvHolds(%q) = %v, %v, want %v", value, got, err, want)
		}
	}
	if _, err := h.EnvHolds(1<<30, "E2E_REVIVE_PROBE", "abc123"); err == nil {
		t.Errorf("a process that is not there read as not holding the value")
	}
}

func TestRunRestartIgnoresTheInterrupt(t *testing.T) {
	h := NewHost("alpha", "")
	// The command interrupts its own process, as a terminal would.
	out, err := h.RunRestart(context.Background(), `kill -s INT $$; echo finished`)
	if err != nil || strings.TrimSpace(string(out)) != "finished" {
		t.Errorf("out = %q, err = %v", out, err)
	}
	if _, err := h.RunRestart(context.Background(), "exit 3"); err == nil {
		t.Errorf("a failing command passed")
	}
}

func TestIsServer(t *testing.T) {
	for _, c := range []struct {
		command, program string
		want             bool
	}{
		{"agent serve --port 1", "", true},
		{"agent server", "", false},
		{"/opt/pkg/bin/codex-app-server --listen stdio://", "codex-app-server", true},
		{"/opt/pkg/bin/codex-app-server --listen stdio://", "", false},
		{"agent serve", "codex-app-server", false},
		{"grep codex-app-server-notes", "codex-app-server", false},
	} {
		if got := IsServer(c.command, c.program); got != c.want {
			t.Errorf("IsServer(%q, %q) = %v", c.command, c.program, got)
		}
	}
}

func TestReplaceWithLinkAndRestore(t *testing.T) {
	const runID = "20261222T000000Z-abcdef"
	dir := filepath.Join(t.TempDir(), runID, "1", "granted")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "kept"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	h := NewHost("alpha", "")
	if err := h.ReplaceWithLink(dir, "another-run"); err == nil {
		t.Fatal("a folder of another run was moved")
	}
	if err := h.RestoreDir(dir, runID); err == nil {
		t.Fatal("a folder that is no link was restored")
	}
	if err := h.ReplaceWithLink(dir, runID); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(dir); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("not a link: %v %v", fi, err)
	}
	if err := h.RestoreDir(dir, runID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "kept")); err != nil {
		t.Fatalf("the folder's content did not come back: %v", err)
	}
}
