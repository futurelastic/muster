package tmux

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/nextturn"
)

// #1020 rework: end-to-end oracle through Create, the fake multiplexer and the
// real hook spool, not a hand-built store.

const (
	oracleConvA = "7f3a1c22-0b9e-4d51-9f2a-8e6b1d4c5a70"
	oracleConvB = "7f3a1c22-0b9e-4d51-9f2a-8e6b1d4c5a71"
)

func (r *retryEnv) clockNow() time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.now
}

func oracleSpec(r *retryEnv, name string) fleet.SessionSpec {
	spec := r.spec(name)
	spec.RemoteControl = boolPtr(false)
	return spec
}

func writeUntitledTranscript(t *testing.T, root, cwd, id, text string) {
	t.Helper()
	dir := filepath.Join(root, recordDirFor(cwd))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := assistant(t, 1, textBlock(text)) + "\n"
	if err := os.WriteFile(filepath.Join(dir, id+".jsonl"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func oracleHook(t *testing.T, r *retryEnv, dir, event, id string) {
	t.Helper()
	(nextturn.Spool{Dir: dir}).Hook(nextturn.HookInput{Event: event, SessionID: id}, r.clockNow())
}

func oracleSession(t *testing.T, r *retryEnv, name string) fleet.Session {
	t.Helper()
	col, err := r.d.List(context.Background(), testCaller, driver.ListFilter{})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range col.Items() {
		if s.ID == name {
			return s
		}
	}
	t.Fatalf("session %q not in listing", name)
	return fleet.Session{}
}

func oracleKnown(t *testing.T, r *retryEnv, name string) string {
	t.Helper()
	s := oracleSession(t, r, name)
	if s.Conversation == nil || !s.Conversation.Known {
		return ""
	}
	return s.Conversation.ID
}

func oracleTurnsText(t *testing.T, r *retryEnv, name string) string {
	t.Helper()
	page, err := r.d.Turns(context.Background(), testCaller,
		fleet.SessionRef{Machine: "testbox", ID: name}, fleet.TurnsQuery{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	for _, tr := range page.Turns {
		if tr.Text != "" {
			return tr.Text
		}
	}
	t.Fatalf("no turn text in %+v", page)
	return ""
}

func oracleNoTurns(t *testing.T, r *retryEnv, name string) {
	t.Helper()
	_, err := r.d.Turns(context.Background(), testCaller,
		fleet.SessionRef{Machine: "testbox", ID: name}, fleet.TurnsQuery{Limit: 10})
	if !errors.Is(err, fleet.ErrNoTurnRecord) {
		t.Fatalf("Turns error = %v, want ErrNoTurnRecord", err)
	}
}

func oracleAddress(t *testing.T, r *retryEnv, id string, holder string) {
	t.Helper()
	_, err := r.d.State(context.Background(), testCaller, fleet.SessionRef{Machine: "testbox", ID: id})
	if holder == "" {
		if !errors.Is(err, fleet.ErrNoSuchSession) {
			t.Fatalf("address %q = %v, want ErrNoSuchSession", id, err)
		}
		var cid *fleet.ConversationIdError
		if errors.As(err, &cid) {
			t.Fatalf("address %q named a holder after it moved on: %+v", id, cid)
		}
		return
	}
	var cid *fleet.ConversationIdError
	if !errors.As(err, &cid) {
		t.Fatalf("address %q = %v, want ConversationIdError naming %q", id, err, holder)
	}
	if !slices.Contains(cid.SessionIds, holder) {
		t.Fatalf("address %q holders = %v, want %q", id, cid.SessionIds, holder)
	}
}

// Oracle 1: a sandboxed create with conversationId, remote control off and an
// untitled transcript whose report says that id stays known past 30 minutes,
// and Turns returns the turn.
func TestConversationReportOracle1PastThirtyMinutes(t *testing.T) {
	r := newRetryEnv(t, WithNextTurnHook(testHookExe))
	spec := oracleSpec(r, "oracle-past30")
	spec.ConversationId = oracleConvA
	got, err := r.create("oracle-past30", spec)
	if err != nil {
		t.Fatal(err)
	}
	session := got.ID
	dir := hookDirOf(t, r.startArgs(0))
	recordRoot := filepath.Join(r.cfg, agentProjectsDir)
	writeUntitledTranscript(t, recordRoot, r.cwd, oracleConvA, "past thirty turn")

	oracleHook(t, r, dir, "SessionStart", oracleConvA)
	r.advance(31 * time.Minute)
	if id := oracleKnown(t, r, session); id != oracleConvA {
		t.Fatalf("past 30 minutes with a report: known conversation = %q, want %q", id, oracleConvA)
	}
	if text := oracleTurnsText(t, r, session); text != "past thirty turn" {
		t.Fatalf("past 30 minutes: turn = %q", text)
	}
}

// Oracle 2: a report captured inside the listener and a report superseded by
// /clear, inside and past the intent's 30-minute window.
func TestConversationReportOracleClearAndIntentExpiry(t *testing.T) {
	r := newRetryEnv(t, WithNextTurnHook(testHookExe))
	spec := oracleSpec(r, "oracle-clear")
	spec.ConversationId = oracleConvA
	got, err := r.create("oracle-clear", spec)
	if err != nil {
		t.Fatal(err)
	}
	session := got.ID
	dir := hookDirOf(t, r.startArgs(0))
	recordRoot := filepath.Join(r.cfg, agentProjectsDir)
	writeUntitledTranscript(t, recordRoot, r.cwd, oracleConvA, "old conversation turn")

	oracleHook(t, r, dir, "SessionStart", oracleConvA)
	if id := oracleKnown(t, r, session); id != oracleConvA {
		t.Fatalf("before clear: known conversation = %q, want %q", id, oracleConvA)
	}
	if text := oracleTurnsText(t, r, session); text != "old conversation turn" {
		t.Fatalf("before clear: turn = %q", text)
	}

	// Within the intent's 30-minute window, /clear moves the session on.
	r.advance(5 * time.Minute)
	writeUntitledTranscript(t, recordRoot, r.cwd, oracleConvB, "new conversation turn")
	oracleHook(t, r, dir, "SessionStart", oracleConvB)

	if id := oracleKnown(t, r, session); id != oracleConvB {
		t.Fatalf("after clear: known conversation = %q, want %q", id, oracleConvB)
	}
	if text := oracleTurnsText(t, r, session); text != "new conversation turn" {
		t.Fatalf("after clear: turn = %q", text)
	}
	oracleAddress(t, r, oracleConvA, "")
	oracleAddress(t, r, oracleConvB, session)

	// Past the window the report still holds the new conversation and the old
	// one is still not a way to address this session.
	r.advance(31 * time.Minute)
	if id := oracleKnown(t, r, session); id != oracleConvB {
		t.Fatalf("past 30 minutes: known conversation = %q, want %q", id, oracleConvB)
	}
	if text := oracleTurnsText(t, r, session); text != "new conversation turn" {
		t.Fatalf("past 30 minutes: turn = %q", text)
	}
	oracleAddress(t, r, oracleConvA, "")
	oracleAddress(t, r, oracleConvB, session)

	// A new Driver over the same state directory and spool answers the same.
	r.restart()
	if id := oracleKnown(t, r, session); id != oracleConvB {
		t.Fatalf("after restart: known conversation = %q, want %q", id, oracleConvB)
	}
	if text := oracleTurnsText(t, r, session); text != "new conversation turn" {
		t.Fatalf("after restart: turn = %q", text)
	}
}

// No report means unknown past the 30-minute window; the create-named id is not
// used as a guess, because without a report a /clear cannot be seen.
func TestConversationReportOracleNoReportStaysUnknown(t *testing.T) {
	r := newRetryEnv(t, WithNextTurnHook(testHookExe))
	spec := oracleSpec(r, "oracle-none")
	spec.ConversationId = oracleConvA
	got, err := r.create("oracle-none", spec)
	if err != nil {
		t.Fatal(err)
	}
	session := got.ID
	if id := oracleKnown(t, r, session); id != oracleConvA {
		t.Fatalf("inside window: known conversation = %q, want %q", id, oracleConvA)
	}

	r.advance(31 * time.Minute)
	if id := oracleKnown(t, r, session); id != "" {
		t.Fatalf("past 30 minutes with no report: known conversation = %q, want unknown", id)
	}
	oracleNoTurns(t, r, session)
	oracleAddress(t, r, oracleConvA, "")
}

// A resume outcome stays honoured after /clear with the stated evidence.
func TestConversationReportOracleResumeSurvivesClear(t *testing.T) {
	r := newRetryEnv(t, WithNextTurnHook(testHookExe))
	spec := oracleSpec(r, "oracle-resume")
	spec.Resume = oracleConvA
	got, err := r.create("oracle-resume", spec)
	if err != nil {
		t.Fatal(err)
	}
	session := got.ID
	dir := hookDirOf(t, r.startArgs(0))
	recordRoot := filepath.Join(r.cfg, agentProjectsDir)
	writeUntitledTranscript(t, recordRoot, r.cwd, oracleConvA, "resumed turn")

	oracleHook(t, r, dir, "SessionStart", oracleConvA)
	if s := oracleSession(t, r, session); s.ResumeOutcome == nil || s.ResumeOutcome.Honoured == nil ||
		!*s.ResumeOutcome.Honoured || s.ResumeOutcome.Requested != oracleConvA {
		t.Fatalf("resume outcome = %+v", s.ResumeOutcome)
	}

	r.advance(5 * time.Minute)
	writeUntitledTranscript(t, recordRoot, r.cwd, oracleConvB, "turned onward")
	oracleHook(t, r, dir, "SessionStart", oracleConvB)

	s := oracleSession(t, r, session)
	if s.Conversation == nil || !s.Conversation.Known || s.Conversation.ID != oracleConvB {
		t.Fatalf("after clear conversation = %+v, want %s", s.Conversation, oracleConvB)
	}
	if s.ResumeOutcome == nil || s.ResumeOutcome.Honoured == nil || !*s.ResumeOutcome.Honoured {
		t.Fatalf("after clear resume outcome = %+v", s.ResumeOutcome)
	}
	if want := "honoured; the session has since started another conversation"; s.ResumeOutcome.Evidence != want {
		t.Fatalf("after clear resume evidence = %q, want %q", s.ResumeOutcome.Evidence, want)
	}
	if text := oracleTurnsText(t, r, session); text != "turned onward" {
		t.Fatalf("after clear turn = %q", text)
	}
	oracleAddress(t, r, oracleConvA, "")
	oracleAddress(t, r, oracleConvB, session)

	r.advance(31 * time.Minute)
	if id := oracleKnown(t, r, session); id != oracleConvB {
		t.Fatalf("resume past 30 minutes: known conversation = %q, want %q", id, oracleConvB)
	}
	if text := oracleTurnsText(t, r, session); text != "turned onward" {
		t.Fatalf("resume past 30 minutes: turn = %q", text)
	}
	oracleAddress(t, r, oracleConvA, "")
	oracleAddress(t, r, oracleConvB, session)
}
