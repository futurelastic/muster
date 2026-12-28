package tmux

// muster #663: what F-PROMPTHOOK says of hook payloads. No multiplexer and no
// model: the dialogs are the ones the synthetic runtime draws.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/futurelastic/muster/internal/promptevent"
)

const hookYesNo = "\n ❯ 1. Yes\n   2. Yes, and allow it here\n   3. No\n\n esc to cancel · tab to amend"

var hookDialogs = map[string]string{
	"ask": strings.Repeat("─", 60) + "\n  Ask · Way\n  Which way should the check go?\n  ❯ 1. The first way\n       Takes the first way\n" +
		"    2. The second way\n       Takes the second way\n    3. Type something else\n  ↑/↓ to navigate · enter to select · esc to cancel",
	"write": strings.Repeat("─", 60) + "\n Create file\n " + compatHookFile + "\n" + strings.Repeat("╌", 60) + "\n 1 written by the check\n" +
		strings.Repeat("╌", 60) + "\n Do you want to create " + compatHookFile + "?" + hookYesNo,
	"sub": strings.Repeat("─", 60) + "\n Bash command · from the general-purpose agent\n\n   " + compatHookCommand + "\n   " +
		compatHookCommandWhy + "\n\n Do you want to proceed?" + hookYesNo,
}

// hookPayloads are what a healthy runtime hands the hooks for those dialogs.
func hookPayloads() []map[string]any {
	ask := map[string]any{"questions": []any{map[string]any{"question": compatHookQuestion, "header": "Way", "multiSelect": false,
		"options": []any{map[string]any{"label": compatHookLabelOne, "description": compatHookDescription},
			map[string]any{"label": compatHookLabelTwo, "description": "Takes the second way"}}}}}
	call := func(event, tool, agent string, input map[string]any) map[string]any {
		out := map[string]any{"hook_event_name": event, "tool_name": tool, "tool_input": input}
		if agent != "" {
			out["agent_id"] = agent
		}
		return out
	}
	answered := map[string]any{"questions": ask["questions"], "answers": map[string]any{compatHookQuestion: compatHookLabelOne}}
	return []map[string]any{
		call(promptevent.EventPermissionRequest, "AskUserQuestion", "", ask),
		call(promptevent.EventPostToolUse, "AskUserQuestion", "", answered),
		call(promptevent.EventPermissionRequest, "Write", "", map[string]any{"file_path": "/work/" + compatHookFile, "content": compatHookContent}),
		call(promptevent.EventPermissionRequest, "Bash", "sub-1", map[string]any{"command": compatHookCommand, "description": compatHookCommandWhy}),
		{"hook_event_name": promptevent.EventUserPromptSubmit},
	}
}

func renameField(v any, field string) any {
	switch x := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, w := range x {
			if k == field {
				k += "_renamed"
			}
			out[k] = renameField(w, field)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, w := range x {
			out[i] = renameField(w, field)
		}
		return out
	}
	return v
}

// promptHookEvidence is what the probe records of a runtime that spells field
// differently, read back the way the probe reads it.
func promptHookEvidence(t *testing.T, field string) *compatHarness {
	t.Helper()
	dir := t.TempDir()
	for i, p := range hookPayloads() {
		raw, err := json.Marshal(renameField(p, field))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "call."+strconv.Itoa(i)), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // every call there will ever be is there: look once
	turn := func(name, tool string) compatHookTurn {
		return compatHookTurn{raised: true, shot: compatShot{ok: true, sc: splitScreen(hookDialogs[name])},
			request: awaitHookCall(ctx, dir, promptevent.EventPermissionRequest, tool)}
	}
	h := &compatHarness{}
	r := &h.ev.promptHook
	r.ran = true
	r.ask, r.write, r.sub = turn("ask", "AskUserQuestion"), turn("write", "Write"), turn("sub", "Bash")
	r.answered = awaitHookCall(ctx, dir, promptevent.EventPostToolUse, "AskUserQuestion")
	spool := promptevent.Spool{Dir: t.TempDir()}
	for _, in := range []*promptevent.HookInput{r.ask.request, r.answered} {
		if in != nil {
			if err := spool.Hook(*in, promptNow()); err != nil {
				t.Fatal(err)
			}
		}
	}
	open, err := spool.Open()
	if err != nil {
		t.Fatal(err)
	}
	r.leftOpen = len(open) > 0
	for _, in := range hookCalls(dir) {
		r.submitted = r.submitted || in.Event == promptevent.EventUserPromptSubmit
	}
	return h
}

// Done when: a compat probe fails when the runtime renames or drops a hook field
// this reads.
func TestCompatPromptHook_ARenamedFieldFailsTheCheck(t *testing.T) {
	if v := promptHookEvidence(t, "").evalPromptHook(); !v.Pass || v.Err {
		t.Fatalf("a healthy runtime: %+v", v)
	}
	for _, field := range []string{"hook_event_name", "tool_name", "tool_input", "agent_id",
		"questions", "question", "options", "label", "description", "multiSelect", "file_path", "content", "command"} {
		if v := promptHookEvidence(t, field).evalPromptHook(); v.Pass || v.Err {
			t.Errorf("%s renamed: %+v, want a failure", field, v)
		}
	}
}
