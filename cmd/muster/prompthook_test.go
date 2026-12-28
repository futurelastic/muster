package main

import (
	"strings"
	"testing"

	"github.com/futurelastic/muster/internal/promptevent"
)

// muster #663: the hook keeps a request and drops an answered one, and whatever
// it is given it exits 0. It has no stream to write to.
func TestPromptHook(t *testing.T) {
	spool := promptevent.Spool{Dir: t.TempDir()}
	run := func(dir, in string) {
		t.Helper()
		args := []string{}
		if dir != "" {
			args = []string{"--dir", dir}
		}
		if code := runPromptHook(args, strings.NewReader(in)); code != 0 {
			t.Errorf("exit %d for %q", code, in)
		}
	}
	open := func() int {
		events, err := spool.Open()
		if err != nil {
			t.Fatal(err)
		}
		return len(events)
	}
	const request = `{"hook_event_name":"PermissionRequest","tool_name":"Bash","tool_input":{"command":"ls"}}`
	run(spool.Dir, request)
	if open() != 1 {
		t.Fatalf("open = %d", open())
	}
	run("", request)
	run(spool.Dir, "")
	run(spool.Dir, "not json")
	run(spool.Dir+"/not-there", request)
	if code := runPromptHook([]string{"--no-such-flag"}, strings.NewReader(request)); code != 0 {
		t.Errorf("exit %d for an unknown flag", code)
	}
	if open() != 1 {
		t.Fatalf("open = %d after calls it could not read", open())
	}
	run(spool.Dir, `{"hook_event_name":"PostToolUse","tool_name":"Bash","tool_input":{"command":"ls"},"tool_response":{"stdout":"x"}}`)
	if open() != 0 {
		t.Fatalf("open = %d after the call finished", open())
	}
}
