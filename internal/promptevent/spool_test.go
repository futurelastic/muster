package promptevent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func hook(t *testing.T, s Spool, event, tool, input, agent string, at time.Time) {
	t.Helper()
	in := HookInput{Event: event, Tool: tool, Agent: agent}
	if input != "" {
		in.Input = json.RawMessage(input)
	}
	if err := s.Hook(in, at); err != nil {
		t.Fatal(err)
	}
}

// open is the open events as "tool:command:agent", newest first.
func open(t *testing.T, s Spool) []string {
	t.Helper()
	events, err := s.Open()
	if err != nil {
		t.Fatal(err)
	}
	out := []string{}
	for _, e := range events {
		var in struct {
			Command string `json:"command"`
		}
		if err := json.Unmarshal(e.Input, &in); err != nil {
			t.Fatal(err)
		}
		out = append(out, e.Tool+":"+in.Command+":"+e.Agent)
	}
	return out
}

func want(t *testing.T, s Spool, events ...string) {
	t.Helper()
	if got := open(t, s); strings.Join(got, " ") != strings.Join(events, " ") {
		t.Fatalf("open = %q, want %q", got, events)
	}
}

// Done when: an answered dialog's event is never used again.
func TestAFinishedCallDropsItsOwnRequestAndNoOther(t *testing.T) {
	s := Spool{Dir: t.TempDir()}
	at := time.Unix(100, 0)
	next := func() time.Time { at = at.Add(time.Second); return at }
	hook(t, s, EventPermissionRequest, "Bash", `{"command":"a"}`, "", next())
	hook(t, s, EventPermissionRequest, "Bash", `{"command":"b"}`, "", next())
	hook(t, s, EventPermissionRequest, "Bash", `{"command":"b"}`, "sub", next())
	want(t, s, "Bash:b:sub", "Bash:b:", "Bash:a:")

	// Another tool, another input and a call nobody asked about drop nothing.
	hook(t, s, EventPostToolUse, "Read", `{"command":"b"}`, "", next())
	hook(t, s, EventPostToolUse, "Bash", `{"command":"c"}`, "", next())
	hook(t, s, "PreToolUse", "Bash", `{"command":"b"}`, "", next())
	want(t, s, "Bash:b:sub", "Bash:b:", "Bash:a:")

	// A question's result carries its answers beside what was asked.
	hook(t, s, EventPostToolUse, "Bash", `{"command":"b","answers":{"q":"x"}}`, "", next())
	want(t, s, "Bash:b:sub", "Bash:a:")
	hook(t, s, EventPostToolFailure, "Bash", `{"command":"a"}`, "", next())
	want(t, s, "Bash:b:sub")
}

func TestATurnsEndDropsItsOwnRequestsAndKeepsASubAgents(t *testing.T) {
	for _, end := range []string{EventUserPromptSubmit, EventStop} {
		s := Spool{Dir: t.TempDir()}
		hook(t, s, EventPermissionRequest, "Bash", `{"command":"main"}`, "", time.Unix(1, 0))
		hook(t, s, EventPermissionRequest, "Bash", `{"command":"x"}`, "one", time.Unix(2, 0))
		hook(t, s, EventPermissionRequest, "Bash", `{"command":"y"}`, "two", time.Unix(3, 0))
		hook(t, s, end, "", "", "", time.Unix(4, 0))
		want(t, s, "Bash:y:two", "Bash:x:one")
		hook(t, s, EventSubagentStop, "", "", "", time.Unix(5, 0)) // names nobody
		want(t, s, "Bash:y:two", "Bash:x:one")
		hook(t, s, EventSubagentStop, "", "", "one", time.Unix(6, 0))
		want(t, s, "Bash:y:two")
	}
}

func TestTheSpoolIsBounded(t *testing.T) {
	s := Spool{Dir: t.TempDir()}
	for i := 0; i < maxEvents+5; i++ {
		hook(t, s, EventPermissionRequest, "Bash", `{"command":"`+strconv.Itoa(i)+`"}`, "", time.Unix(int64(i), 0))
	}
	got := open(t, s)
	if len(got) != maxEvents || got[0] != "Bash:"+strconv.Itoa(maxEvents+4)+":" {
		t.Fatalf("%d events, newest %q", len(got), got[0])
	}
	if entries, err := os.ReadDir(s.Dir); err != nil || len(entries) != maxEvents {
		t.Fatalf("%d files left, %v", len(entries), err)
	}
	// Too large an input, or none, or no tool: not kept.
	s = Spool{Dir: t.TempDir()}
	hook(t, s, EventPermissionRequest, "Bash", `{"command":"`+strings.Repeat("x", maxInput)+`"}`, "", time.Unix(1, 0))
	hook(t, s, EventPermissionRequest, "Bash", "", "", time.Unix(2, 0))
	hook(t, s, EventPermissionRequest, "", `{}`, "", time.Unix(3, 0))
	want(t, s)
}

func TestOnlyEventFilesAreRead(t *testing.T) {
	s := Spool{Dir: t.TempDir()}
	hook(t, s, EventPermissionRequest, "Bash", `{"command":"a"}`, "", time.Unix(1, 0))
	outside := filepath.Join(t.TempDir(), "outside.json")
	if err := os.WriteFile(outside, []byte(`{"tool":"Bash","input":{"command":"planted"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(s.Dir, "9-link.json")); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"9-bad.json": "not json", "9-half.json.tmp": `{"tool":"Bash","input":{}}`,
		"9-huge.json": `{"tool":"Bash","input":"` + strings.Repeat("x", maxInput+8<<10) + `"}`} {
		if err := os.WriteFile(filepath.Join(s.Dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want(t, s, "Bash:a:")
	s.Drop("../" + filepath.Base(filepath.Dir(outside)) + "/outside.json")
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("Drop left the directory: %v", err)
	}
	// A session with no directory has nothing open, and nothing fails.
	none := Spool{Dir: filepath.Join(s.Dir, "not-there")}
	want(t, none)
	hook(t, none, EventStop, "", "", "", time.Unix(2, 0))
}
