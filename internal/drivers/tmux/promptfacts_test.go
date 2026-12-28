package tmux

// muster #663: the hooks a session is started with to keep the prompts its agent
// raises, and what a read makes of the events they leave.

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/promptevent"
)

// promptDirOf is the events directory a start call's settings keep prompts in,
// or "" when they keep none.
func promptDirOf(t *testing.T, args []string) string {
	t.Helper()
	got := settingsArgs(agentArgv(args))
	if len(got) != 1 {
		t.Fatalf("--settings given %d times: %v", len(got), got)
	}
	for _, cmd := range hookCommands(t, got[0], promptevent.EventPermissionRequest) {
		if _, rest, ok := strings.Cut(cmd, " prompt-hook --dir '"); ok {
			dir, _, _ := strings.Cut(rest, "'")
			return dir
		}
	}
	return ""
}

func TestPromptFacts_ASessionIsStartedWithTheHooksThatKeepItsPrompts(t *testing.T) {
	for _, mode := range []string{"", "default", fleet.PermissionModeBypass} {
		eachRelay(t, func(t *testing.T, r *retryEnv) {
			spec := plainSpec(r, "gamma")
			spec.PermissionMode = mode
			if _, err := r.create("k", spec); err != nil {
				t.Fatalf("mode %q: %v", mode, err)
			}
			args := r.startArgs(0)
			dir := promptDirOf(t, args)
			if dir != filepath.Join(hookDirOf(t, args), promptevent.DirName) {
				t.Fatalf("mode %q: events go to %q", mode, dir)
			}
			if st, err := os.Stat(dir); err != nil || !st.IsDir() {
				t.Fatalf("mode %q: the events directory was not made: %v", mode, err)
			}
			path := settingsArgs(agentArgv(args))[0]
			for _, event := range promptClearEvents {
				var n int
				for _, cmd := range hookCommands(t, path, event) {
					if strings.Contains(cmd, " prompt-hook --dir ") {
						n++
					}
				}
				if n != 1 {
					t.Errorf("mode %q: %d prompt hooks on %s", mode, n, event)
				}
			}
		})
	}
}

// Done when: the sandboxed case is decided and tested. A tool call inside the
// box has the hook's own write grants, so such a session is given none.
func TestPromptFacts_ASandboxedSessionIsGivenNoPromptHooks(t *testing.T) {
	r := newRetryEnv(t, WithNextTurnHook(testHookExe))
	spec := plainSpec(r, "gamma")
	spec.Sandbox = &fleet.SandboxSpec{}
	if _, err := r.create("k", spec); err != nil {
		t.Fatal(err)
	}
	args := r.startArgs(0)
	if dir := promptDirOf(t, args); dir != "" {
		t.Fatalf("a sandboxed session keeps its prompts in %q", dir)
	}
	// The delivery hooks are there: it is the prompt ones alone that are left out.
	if _, err := os.Stat(filepath.Join(hookDirOf(t, args), promptevent.DirName)); !os.IsNotExist(err) {
		t.Errorf("an events directory was made for it: %v", err)
	}
	for _, s := range args {
		if strings.Contains(s, "prompt-hook") {
			t.Errorf("the start command names the prompt hook: %q", s)
		}
	}
}

// Every way the hook can go wrong ends the same: nothing on either stream, exit 0.
// Exit 2 or a line on stdout could answer the permission request.
func TestPromptFacts_TheHookSaysNothingWhateverTheBinaryDoes(t *testing.T) {
	tmp := t.TempDir()
	exe := filepath.Join(tmp, "it's the hook")
	dir := filepath.Join(tmp, "events")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "one.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, script := range []string{"echo out; echo err >&2; exit 2", "kill -9 $$"} {
		if err := os.WriteFile(exe, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		for _, h := range promptHooks(exe, dir) {
			out, err := runShell(h.command)
			if err != nil || out != "" {
				t.Errorf("%s with %q: %q %v", h.event, script, out, err)
			}
		}
	}
	// With nothing open the clearing hooks do not start the binary at all.
	ran := filepath.Join(tmp, "ran")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\necho x >>'"+ran+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "one.json")); err != nil {
		t.Fatal(err)
	}
	for _, h := range promptHooks(exe, dir) {
		if _, err := runShell(h.command); err != nil {
			t.Fatal(err)
		}
	}
	if raw, _ := os.ReadFile(ran); strings.Count(string(raw), "x") != 1 {
		t.Errorf("the binary ran %q times with nothing open, want once (the request itself)", raw)
	}
}

// promptedSession is a session this driver started, showing a permission dialog
// for command, with the events directory its hooks write to.
func promptedSession(t *testing.T, command string) (*retryEnv, fleet.SessionRef, string, string) {
	t.Helper()
	r := newRetryEnv(t, WithNextTurnHook(testHookExe))
	sess, err := r.create("k", plainSpec(r, "gamma"))
	if err != nil {
		t.Fatal(err)
	}
	args := r.startArgs(0)
	pane := "%gamma"
	r.f.setCapture(pane, permissionDialog(command, "1"))
	return r, fleet.SessionRef{ID: sess.ID}, pane, promptDirOf(t, args)
}

func requestEvent(t *testing.T, dir, command string) {
	t.Helper()
	input, err := json.Marshal(map[string]string{"command": command, "description": "Create a file and report back"})
	if err != nil {
		t.Fatal(err)
	}
	spool := promptevent.Spool{Dir: dir}
	if err := spool.Hook(promptevent.HookInput{Event: promptevent.EventPermissionRequest, Tool: "Bash", Input: input}, time.Unix(1785760000, 0)); err != nil {
		t.Fatal(err)
	}
}

func openEvents(t *testing.T, dir string) int {
	t.Helper()
	open, err := (promptevent.Spool{Dir: dir}).Open()
	if err != nil {
		t.Fatal(err)
	}
	return len(open)
}

// readPrompts is the prompt of the session as State and as List report it.
func readPrompts(t *testing.T, r *retryEnv, ref fleet.SessionRef) (state, list *fleet.SessionPrompt) {
	t.Helper()
	ctx := context.Background()
	st, err := r.d.State(ctx, testCaller, ref)
	if err != nil {
		t.Fatal(err)
	}
	col, err := r.d.List(ctx, testCaller, driver.ListFilter{})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range col.Items() {
		if s.ID == ref.ID {
			list = s.State.Prompt
		}
	}
	return st.Prompt, list
}

func TestPromptFacts_AReadTakesAMatchingEventAndNeverAnAnsweredOne(t *testing.T) {
	const command = "touch probe-file"
	r, ref, pane, dir := promptedSession(t, command)

	// No event: the screen alone, and what every later read is compared with.
	screenState, screenList := readPrompts(t, r, ref)
	if screenState == nil || screenList == nil || screenState.ContentSource != "" || screenState.Kind != fleet.PromptToolPermission {
		t.Fatalf("setup: state %+v list %+v", screenState, screenList)
	}

	// An event for another command changes nothing.
	requestEvent(t, dir, "rm something-else")
	other, otherList := readPrompts(t, r, ref)
	if !reflect.DeepEqual(other, screenState) || !reflect.DeepEqual(otherList, screenList) {
		t.Fatalf("an event that does not match changed the read: %+v", other)
	}

	requestEvent(t, dir, command)
	got, gotList := readPrompts(t, r, ref)
	for where, p := range map[string]*fleet.SessionPrompt{"State": got, "List": gotList} {
		if p == nil || p.ContentSource != fleet.PromptContentHook || p.ContentAt == nil {
			t.Fatalf("%s: not from the hook: %+v", where, p)
		}
		// What decides a respond stays the screen's.
		if p.Nonce != screenState.Nonce || p.Selected != screenState.Selected || !reflect.DeepEqual(p.Options, screenState.Options) {
			t.Errorf("%s: nonce, highlight or options moved: %+v", where, p)
		}
	}

	// The composer is back: the dialog is over, though no hook said so.
	r.f.setCapture(pane, idleFixtureFor("gamma"))
	if p, _ := readPrompts(t, r, ref); p != nil {
		t.Fatalf("setup: still a prompt: %+v", p)
	}
	if n := openEvents(t, dir); n != 1 {
		t.Fatalf("%d events open, want the unmatched one alone", n)
	}

	// The same dialog again, with no event of its own: the screen's read.
	r.f.setCapture(pane, permissionDialog(command, "1"))
	again, _ := readPrompts(t, r, ref)
	if !reflect.DeepEqual(again, screenState) {
		t.Errorf("an answered dialog's event was used again: %+v", again)
	}
}

// cutPermissionDialog is a permission dialog taller than the screen: its title
// and the start of its command are above the capture, rows are the command's
// end.
func cutPermissionDialog(rows ...string) string {
	out := make([]string, 60)
	for _, row := range rows {
		out = append(out, "   "+row)
	}
	return strings.Join(append(out,
		"",
		strings.Repeat("╌", 60),
		" This command requires approval",
		"",
		" Do you want to proceed?",
		" ❯ 1. Yes",
		"   2. No",
		"",
		" Esc to cancel · Tab to amend",
	), "\n")
}

// Two requests waiting whose commands end alike: the dialog on screen shows
// neither's start, so neither is reported, and both are over once it is.
func TestPromptFacts_ACutDialogTwoRequestsFitIsReadFromTheScreen(t *testing.T) {
	const one, two = "echo the first line both of them end with", "echo and the second"
	r, ref, pane, dir := promptedSession(t, "unused")
	r.f.setCapture(pane, cutPermissionDialog(one, two))
	screenState, screenList := readPrompts(t, r, ref)
	if screenState == nil || screenList == nil || !screenState.QuestionPartial {
		t.Fatalf("setup: state %+v list %+v", screenState, screenList)
	}

	requestEvent(t, dir, "cp safe /a\n"+one+"\n"+two)
	if p, _ := readPrompts(t, r, ref); p == nil || p.ContentSource != fleet.PromptContentHook || p.QuestionPartial {
		t.Fatalf("setup: one request fits and is not reported: %+v", p)
	}

	requestEvent(t, dir, "rm -rf /b\n"+one+"\n"+two)
	state, list := readPrompts(t, r, ref)
	if !reflect.DeepEqual(state, screenState) || !reflect.DeepEqual(list, screenList) {
		t.Fatalf("two requests fit and the read is not the screen's: %+v", state)
	}

	r.f.setCapture(pane, idleFixtureFor("gamma"))
	readPrompts(t, r, ref)
	if n := openEvents(t, dir); n != 0 {
		t.Errorf("%d events open after the composer came back, want none", n)
	}
}

// A screen that was not understood is not an answered dialog.
func TestPromptFacts_AnUnreadScreenRetiresNothing(t *testing.T) {
	const command = "touch probe-file"
	r, ref, pane, dir := promptedSession(t, command)
	requestEvent(t, dir, command)
	if p, _ := readPrompts(t, r, ref); p == nil || p.ContentSource != fleet.PromptContentHook {
		t.Fatalf("setup: %+v", p)
	}
	r.f.setCapture(pane, "")
	readPrompts(t, r, ref)
	if n := openEvents(t, dir); n != 1 {
		t.Fatalf("%d events open after a blank capture, want 1", n)
	}
}

// runShell runs command the way the engine runs a hook, and returns everything
// it wrote.
func runShell(command string) (string, error) {
	out, err := exec.Command("/bin/sh", "-c", command).CombinedOutput()
	return string(out), err
}
