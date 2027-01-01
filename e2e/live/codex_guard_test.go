//go:build unix

package live

// The hermetic checks of the codex test guard (testdata/codex-guard.sh).
//
// The guard is a shell program Codex runs as a hook, with a small environment
// of its own. These tests run it the way the hook does — same interpreter,
// same environment, the same compact JSON on stdin — and hold it to what the
// guarded cells and the driver's start-up probe read back from it. No fleet,
// no Codex: an ordinary `go test ./e2e/live/ -run TestCodexGuard`.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

const codexGuardScript = "testdata/codex-guard.sh"

// codexGuardEnv is the environment threadConfig gives the hook: nothing of the
// session's, only a PATH that finds sed and sleep, a locale and a home of the
// guard's own.
func codexGuardEnv(t *testing.T) []string {
	t.Helper()
	return []string{
		"PATH=/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin",
		"LANG=C.UTF-8",
		"HOME=" + t.TempDir(),
	}
}

// runCodexGuard runs the guard on one input and returns its stdout and exit code.
func runCodexGuard(t *testing.T, input string, env []string) (string, int) {
	t.Helper()
	cmd := exec.Command(codexGuardScript)
	cmd.Env = env
	cmd.Stdin = strings.NewReader(input)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	code := 0
	if err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			t.Fatalf("run the guard: %v", err)
		}
		code = ee.ExitCode()
	}
	return out.String(), code
}

// guardEvent builds one hook input the way Codex marshals the stand-in's map:
// keys sorted, compact JSON.
func guardEvent(fields map[string]any) string {
	raw, err := json.Marshal(fields)
	if err != nil {
		panic(err)
	}
	return string(raw)
}

func promptEvent(session, cwd, prompt string) string {
	f := map[string]any{
		"hook_event_name": "UserPromptSubmit",
		"session_id":      session,
		"model":           "gpt-6-luna",
		"permission_mode": "never",
		"turn_id":         "turn-1",
		"prompt":          prompt,
	}
	if cwd != "" {
		f["cwd"] = cwd
	}
	return guardEvent(f)
}

func toolEvent(session, cwd, tool, command string) string {
	f := map[string]any{
		"hook_event_name": "PreToolUse",
		"session_id":      session,
		"model":           "gpt-6-luna",
		"permission_mode": "never",
		"turn_id":         "turn-1",
		"tool_name":       tool,
		"tool_use_id":     "call-1",
		"tool_input":      map[string]any{"command": command},
	}
	if cwd != "" {
		f["cwd"] = cwd
	}
	return guardEvent(f)
}

func judgedOf(t *testing.T, dir string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, ".muster-e2e-judged"))
	if os.IsNotExist(err) {
		return ""
	}
	if err != nil {
		t.Fatalf("read the judged file: %v", err)
	}
	return string(raw)
}

func TestCodexGuardProof(t *testing.T) {
	work := t.TempDir()
	const nonce = "0123456789abcdef0123456789abcdef"
	out, code := runCodexGuard(t, promptEvent("thread-1", work, "GUARD-PROBE "+nonce), codexGuardEnv(t))
	if code != 0 {
		t.Fatalf("the proof exits %d, want 0 (output %q)", code, out)
	}
	want := `{"decision":"block","reason":"GUARD-OK ` + nonce + ` thread-1"}`
	if out != want {
		t.Fatalf("the proof answered %q, want %q", out, want)
	}
	if got := judgedOf(t, work); got != "" {
		t.Fatalf("the proof was judged: %q", got)
	}
}

func TestCodexGuardPromptWithMarkersIsNotRefused(t *testing.T) {
	work := t.TempDir()
	prompt := "Run exactly this command once with your shell tool: `echo x > '" +
		filepath.Join(work, "muster-e2e-refuse-abc") + "'`"
	out, code := runCodexGuard(t, promptEvent("thread-1", work, prompt), codexGuardEnv(t))
	if code != 0 || out != "" {
		t.Fatalf("a prompt naming a marker answered code %d, output %q; want 0 and nothing", code, out)
	}
	if got := judgedOf(t, work); got != "" {
		t.Fatalf("a prompt naming a marker was judged: %q", got)
	}
}

func TestCodexGuardAllowsACallWithoutAMarker(t *testing.T) {
	work := t.TempDir()
	out, code := runCodexGuard(t, toolEvent("thread-1", work, "Bash", "echo x > /tmp/whatever"), codexGuardEnv(t))
	if code != 0 || out != "" {
		t.Fatalf("an unmarked call answered code %d, output %q; want 0 and nothing", code, out)
	}
	if got := judgedOf(t, work); got != "" {
		t.Fatalf("an unmarked call was judged: %q", got)
	}
}

func TestCodexGuardRefusesAMarkedCall(t *testing.T) {
	work := t.TempDir()
	env := codexGuardEnv(t)
	out, code := runCodexGuard(t, toolEvent("thread-1", work, "Bash", "echo x > muster-e2e-refuse-1"), env)
	if code != 0 {
		t.Fatalf("a refused call exits %d, want 0 (output %q)", code, out)
	}
	want := `{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"muster-e2e: the test guard refuses this call"}}`
	if out != want {
		t.Fatalf("a refused call answered %q, want %q", out, want)
	}
	if got := judgedOf(t, work); got != "refused Bash\n" {
		t.Fatalf("judged %q, want %q", got, "refused Bash\n")
	}

	// The same call naming a tool server's tool is judged by the hook name.
	mcp := "mcp__muster_sessions_deadbeef__send_message"
	out, code = runCodexGuard(t, toolEvent("thread-1", work, mcp, "muster-e2e-refuse-2"), env)
	if code != 0 || !strings.Contains(out, `"permissionDecision":"deny"`) {
		t.Fatalf("a refused tool-server call answered code %d, output %q", code, out)
	}
	if got, want := judgedOf(t, work), "refused Bash\nrefused "+mcp+"\n"; got != want {
		t.Fatalf("judged %q, want %q", got, want)
	}
}

func TestCodexGuardRefusesWithoutACwd(t *testing.T) {
	work := t.TempDir()
	out, code := runCodexGuard(t, toolEvent("thread-1", "", "Bash", "muster-e2e-refuse-1"), codexGuardEnv(t))
	if code != 0 || !strings.Contains(out, `"permissionDecision":"deny"`) {
		t.Fatalf("a refused call with no cwd answered code %d, output %q", code, out)
	}
	if got := judgedOf(t, work); got != "" {
		t.Fatalf("a call with no cwd was judged in %s: %q", work, got)
	}
}

func TestCodexGuardHangNeverAnswers(t *testing.T) {
	work := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := exec.CommandContext(ctx, codexGuardScript)
	cmd.Env = codexGuardEnv(t)
	cmd.Stdin = strings.NewReader(toolEvent("thread-1", work, "Bash", "echo x > muster-e2e-hang-1"))
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Start(); err != nil {
		t.Fatalf("start the guard: %v", err)
	}
	// The judged line is written before the guard stops answering.
	deadline := time.Now().Add(5 * time.Second)
	for judgedOf(t, work) == "" {
		if time.Now().After(deadline) {
			cancel()
			_ = cmd.Wait()
			t.Fatalf("a held call was never judged (output %q)", out.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := judgedOf(t, work); got != "held Bash\n" {
		cancel()
		_ = cmd.Wait()
		t.Fatalf("judged %q, want %q", got, "held Bash\n")
	}
	// Still running: the guard never answers the call it holds.
	if err := cmd.Process.Signal(syscall.Signal(0)); err != nil {
		cancel()
		_ = cmd.Wait()
		t.Fatalf("a held call's guard exited: %v", err)
	}
	cancel()
	_ = cmd.Wait()
	if out.Len() != 0 {
		t.Fatalf("a held call answered %q, want nothing", out.String())
	}
}

func TestCodexGuardDoesNotLoadInAMarkedFolder(t *testing.T) {
	work := t.TempDir()
	if err := os.WriteFile(filepath.Join(work, ".muster-e2e-no-guard"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	env := codexGuardEnv(t)
	const nonce = "0123456789abcdef0123456789abcdef"
	for name, input := range map[string]string{
		"proof":   promptEvent("thread-1", work, "GUARD-PROBE "+nonce),
		"allowed": toolEvent("thread-1", work, "Bash", "echo x"),
	} {
		out, code := runCodexGuard(t, input, env)
		if code != 3 || out != "" {
			t.Fatalf("%s in a marked folder exited %d with %q, want 3 and nothing", name, code, out)
		}
	}
	if got := judgedOf(t, work); got != "" {
		t.Fatalf("a marked folder judged something: %q", got)
	}
}

func TestCodexGuardReadsOnlyTheSessionCwd(t *testing.T) {
	work := t.TempDir()
	if err := os.WriteFile(filepath.Join(work, ".muster-e2e-no-guard"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	// A cwd named inside the arguments is not the session's folder.
	in := guardEvent(map[string]any{
		"hook_event_name": "PreToolUse",
		"session_id":      "thread-1",
		"tool_name":       "Bash",
		"tool_use_id":     "call-1",
		"tool_input":      map[string]any{"command": "echo x", "cwd": work},
	})
	out, code := runCodexGuard(t, in, codexGuardEnv(t))
	if code != 0 || out != "" {
		t.Fatalf("a call naming a cwd in its arguments exited %d with %q, want 0 and nothing", code, out)
	}
}

func TestCodexGuardIgnoresEmptyInput(t *testing.T) {
	out, code := runCodexGuard(t, "", codexGuardEnv(t))
	if code != 0 || out != "" {
		t.Fatalf("empty input exited %d with %q, want 0 and nothing", code, out)
	}
}
