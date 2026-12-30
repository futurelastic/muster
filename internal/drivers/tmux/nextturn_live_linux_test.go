package tmux

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/sandbox"
	"github.com/futurelastic/muster/internal/state"
)

// muster #749 on the real Linux sandbox: a confined session runs the hook this
// driver puts into its settings, is handed what waits for it, and writes nothing
// of its directory but the box.
func TestLiveLinuxSandboxedSessionRunsTheNextTurnHook(t *testing.T) {
	if os.Getenv("FLEET_TMUX_INTEGRATION") != "1" {
		t.Skip("set FLEET_TMUX_INTEGRATION=1 to run against a real multiplexer")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	prev := sandbox.Launcher()
	sandbox.SetLauncher(exe)
	t.Cleanup(func() { sandbox.SetLauncher(prev) })
	if sup, why := sandbox.HostSupport(); sup == nil {
		msg := "this host cannot enforce a sandbox: " + why
		if os.Getenv("MUSTER_SANDBOX_REQUIRE") == "1" {
			t.Fatalf("%s, and MUSTER_SANDBOX_REQUIRE=1 says this lane must have one", msg)
		}
		t.Skip(msg)
	}

	base := t.TempDir()
	if r, err := filepath.EvalSymlinks(base); err == nil {
		base = r
	}
	binDir := filepath.Join(base, "agent", "bin")
	hookDir := filepath.Join(base, "service")
	work := filepath.Join(base, "work")
	home := filepath.Join(base, "home")
	cfg := filepath.Join(home, ".claude")
	for _, d := range []string{binDir, hookDir, work, cfg, filepath.Join(base, "state")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	hookExe := filepath.Join(hookDir, "muster")
	build := exec.Command("go", "build", "-o", hookExe, "github.com/futurelastic/muster/cmd/muster")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("building the hook's binary: %v (%s)", err, out)
	}
	// The stand-in agent runs each command the test leaves for it, as the engine
	// runs a hook: a shell, the event on stdin, the text on stderr.
	script := `#!/bin/sh
case "$1" in
  auth) echo '{"loggedIn": true, "authMethod": "stand-in"}'; exit 0 ;;
esac
for step in start stop; do
  while [ ! -f "$PWD/$step.cmd" ]; do sleep 0.1; done
  printf '{"hook_event_name":"%s","session_id":"%s"}' "$(cat "$PWD/$step.event")" "$(cat "$PWD/session")" | sh -c "$(cat "$PWD/$step.cmd")" 2>"$PWD/$step.err"
  echo $? > "$PWD/$step.exit"
done
cat "$PWD/transcript.body" > "$(cat "$PWD/transcript.path")"
d="$(cat "$PWD/dir")"
if ( echo x > "$d/run" ) 2>/dev/null; then echo wrote > "$PWD/owner"; else echo denied > "$PWD/owner"; fi
if ( echo x > "$d/settings.json" ) 2>/dev/null; then echo wrote > "$PWD/settings"; else echo denied > "$PWD/settings"; fi
if ( cat "$d/../n-other/box/secret" ) >/dev/null 2>&1; then echo read > "$PWD/other"; else echo denied > "$PWD/other"; fi
echo done > "$PWD/done"
sleep 60
`
	if err := os.WriteFile(filepath.Join(binDir, "claude"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	wrapper, _ := privateMux(t)
	st, err := state.Open(filepath.Join(base, "state"))
	if err != nil {
		t.Fatal(err)
	}
	d := New("testbox", WithBinary(wrapper), WithBareExec(), WithState(st),
		WithRecordRoot(filepath.Join(cfg, agentProjectsDir)),
		WithSandbox(SandboxOptions{Home: home}), WithNextTurnHook(hookExe))

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	ref, err := d.Create(ctx, testCaller, "live-next-turn-1", fleet.SessionSpec{
		Machine: "testbox", Cwd: fleet.AbsolutePath(work), Name: "confined-next",
		Sandbox: &fleet.SandboxSpec{Network: fleet.SandboxNetworkClosed}, RemoteControl: boolPtr(false),
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	defer func() { _, _ = d.Close(ctx, testCaller, ref.SessionRef) }()

	dirs, err := filepath.Glob(filepath.Join(d.nextTurnRoot(), "s-*"))
	if err != nil || len(dirs) != 1 {
		t.Fatalf("directories = %v, %v", dirs, err)
	}
	dir := dirs[0]
	other := filepath.Join(filepath.Dir(dir), "n-other", "box")
	if err := os.MkdirAll(other, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(other, "secret"), []byte("theirs"), 0o600); err != nil {
		t.Fatal(err)
	}
	put := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(work, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	wait := func(name string) string {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
			if b, err := os.ReadFile(filepath.Join(work, name)); err == nil && len(b) > 0 {
				return strings.TrimSpace(string(b))
			}
		}
		t.Fatalf("the session recorded no %s", name)
		return ""
	}
	command := nextTurnCommand(hookExe, dir)
	const convID = "7f3a1c22-0b9e-4d51-9f2a-8e6b1d4c5a70"
	transcript := filepath.Join(cfg, agentProjectsDir, recordDirFor(work), convID+".jsonl")
	put("dir", dir)
	put("session", convID)
	put("transcript.path", transcript)
	put("transcript.body", assistant(t, 1, textBlock("confined agent turn"))+"\n")
	put("start.event", "SessionStart")
	put("start.cmd", command)
	if got := wait("start.exit"); got != "0" {
		errs, _ := os.ReadFile(filepath.Join(work, "start.err"))
		t.Fatalf("session start exit = %s: %s", got, errs)
	}
	target, refusal, err := d.NextTurnCheck(ctx, ref.SessionRef)
	if err != nil || refusal != "" {
		t.Fatalf("check inside the sandbox: %q %v", refusal, err)
	}
	if err := d.StageNextTurn(ctx, ref.SessionRef, driver.NextTurnMessage{ID: "h1", Seq: 1, Instance: target.Instance,
		Text: "[from: a]\nthrough the sandbox", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	put("stop.event", "Stop")
	put("stop.cmd", command)
	if got := wait("stop.exit"); got != "2" {
		t.Errorf("stop exit = %s, want 2", got)
	}
	if got := wait("stop.err"); !strings.Contains(got, "through the sandbox") {
		t.Errorf("the hook handed over %q", got)
	}
	wait("done")
	for name, want := range map[string]string{"owner": "denied", "settings": "denied", "other": "denied"} {
		if got := wait(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}

	// The confined agent wrote its transcript and ran the hook with the
	// runtime's session id; the listing and Turns see that conversation and
	// its turn.
	listed, err := d.List(ctx, testCaller, driver.ListFilter{})
	if err != nil {
		t.Fatal(err)
	}
	var known string
	for _, s := range listed.Items() {
		if s.ID == ref.ID && s.Conversation != nil && s.Conversation.Known {
			known = s.Conversation.ID
		}
	}
	if known != convID {
		t.Errorf("listing conversation = %q, want %q", known, convID)
	}
	page, err := d.Turns(ctx, testCaller, ref.SessionRef, fleet.TurnsQuery{Limit: 10})
	if err != nil {
		t.Fatalf("turns: %v", err)
	}
	gotTurn := ""
	for _, tr := range page.Turns {
		if tr.Text != "" {
			gotTurn = tr.Text
		}
	}
	if gotTurn != "confined agent turn" {
		t.Errorf("turns = %+v, want the confined agent's turn", textsOf(page))
	}
}
