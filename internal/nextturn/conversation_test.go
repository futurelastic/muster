package nextturn

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// #1020: the hook report records the conversation the runtime itself says the
// session is in, across a `/clear` and a resume.

func TestConversationHookReportFollowsClearAndResume(t *testing.T) {
	r := newRig(t)
	const (
		a = "0a0b0c0d-0000-4000-8000-00000000abc1"
		b = "1b1c1d1e-1111-4111-8111-11111111def2"
	)
	r.hook(HookInput{Event: "SessionStart", SessionID: a, Source: "startup"})
	rep, ok := r.s.Conversation()
	if !ok || rep.First != a || rep.Current != a || len(rep.Ended) != 0 || !rep.At.Equal(now.UTC()) {
		t.Fatalf("startup report = %+v, ok=%v", rep, ok)
	}

	later := now.Add(time.Minute)
	r.s.Hook(HookInput{Event: "Stop", SessionID: a}, later)
	rep, _ = r.s.Conversation()
	if !rep.At.Equal(later.UTC()) || rep.Current != a {
		t.Fatalf("Stop report = %+v, want a at %s", rep, later.UTC())
	}

	// SessionEnd is not a report; neither is a sub-agent's context.
	r.s.Hook(HookInput{Event: "SessionEnd", SessionID: a}, later.Add(time.Second))
	r.s.Hook(HookInput{Event: "SessionStart", SessionID: b, AgentID: "sub"}, later.Add(2*time.Second))
	rep, _ = r.s.Conversation()
	if rep.Current != a || len(rep.Ended) != 0 {
		t.Fatalf("ignored events changed the report: %+v", rep)
	}

	cleared := later.Add(3 * time.Second)
	r.s.Hook(HookInput{Event: "SessionStart", SessionID: b, Source: "clear"}, cleared)
	rep, _ = r.s.Conversation()
	if rep.First != a || rep.Current != b || len(rep.Ended) != 1 || rep.Ended[0] != a || !rep.At.Equal(cleared.UTC()) {
		t.Fatalf("clear report = %+v", rep)
	}

	// A Stop with an agent id is still not this session's report.
	r.s.Hook(HookInput{Event: "Stop", SessionID: a, AgentID: "sub"}, cleared.Add(time.Second))
	rep, _ = r.s.Conversation()
	if rep.Current != b {
		t.Fatalf("an agent Stop changed the session report: %+v", rep)
	}

	// Resuming a moves it out of ended and back to current, keeping first.
	resumed := cleared.Add(2 * time.Second)
	r.s.Hook(HookInput{Event: "SessionStart", SessionID: a, Source: "resume"}, resumed)
	rep, _ = r.s.Conversation()
	if rep.First != a || rep.Current != a || len(rep.Ended) != 1 || rep.Ended[0] != b {
		t.Fatalf("resume report = %+v", rep)
	}
}

func TestConversationHookReportNeedsASessionIDAndReplacesMalformed(t *testing.T) {
	r := newRig(t)
	r.hook(HookInput{Event: "SessionStart"})
	if _, ok := r.s.Conversation(); ok {
		t.Fatalf("no session id must write no report")
	}
	if err := r.s.Stage(Message{ID: "x", Seq: 1, Text: "hi", ExpiresAt: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := writeMalformedReport(r, "{not json"); err != nil {
		t.Fatal(err)
	}
	const a = "0a0b0c0d-0000-4000-8000-00000000abc1"
	r.hook(HookInput{Event: "SessionStart", SessionID: a})
	rep, ok := r.s.Conversation()
	if !ok || rep.Current != a || rep.First != a {
		t.Fatalf("a malformed earlier report must be replaced, got %+v ok=%v", rep, ok)
	}
}

// writeMalformedReport writes an unreadable earlier report into the box.
func writeMalformedReport(r *rig, raw string) error {
	if err := os.MkdirAll(r.s.Box(), 0o700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(r.s.Box(), "conversation"), []byte(raw), 0o600)
}

func TestConversationReaderIgnoresALinkAndAnOversizedReport(t *testing.T) {
	r := newRig(t)
	if err := os.MkdirAll(r.s.Box(), 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "target")
	const a = "0a0b0c0d-0000-4000-8000-00000000abc1"
	raw := `{"first":"` + a + `","current":"` + a + `","at":"2026-01-02T03:04:05Z"}`
	if err := os.WriteFile(target, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(r.s.Box(), "conversation")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.s.Conversation(); ok {
		t.Fatalf("a linked report must be ignored")
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(link, []byte(strings.Repeat(" ", maxConversationBytes+1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.s.Conversation(); ok {
		t.Fatalf("an oversized report must be ignored")
	}
}
