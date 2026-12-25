package tmux

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/state"
)

// muster #594: a resumed session keeps the status line opt-in its conversation
// was created with.

// optInDriver is a driver on stateDir, so a second one on the same directory is
// the service after a restart.
func optInDriver(t *testing.T, stateDir string, f *fakeMux, defaultOn bool, now time.Time) *Driver {
	t.Helper()
	st, err := state.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	return New("testbox", withExec(f.exec), withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return now }), WithState(st), WithStatusLineRelay(testRelayExe, defaultOn))
}

func relayed(f *fakeMux) bool { return len(settingsArgs(agentArgv(newSessionArgv(f)))) == 1 }

func TestStatusLine_AResumeKeepsTheOptInItsConversationWasCreatedWith(t *testing.T) {
	dir := t.TempDir()
	d := optInDriver(t, dir, twoSessions(), false, statusLineNow)
	if _, err := d.Create(context.Background(), testCaller, "k", fleet.SessionSpec{
		Name: "first", Cwd: "/work/x", StatusLinePlanLimits: boolPtr(true),
	}); err != nil {
		t.Fatal(err)
	}
	// A listing resolves the session's conversation; that is what writes it down.
	d.noteStatusLineOptIn([]string{nameDirID("first")}, &fleet.ConversationRef{Known: true, ID: "conv-1"})

	n := 0
	resume := func(spec fleet.SessionSpec) (*fakeMux, error) {
		n++
		f := twoSessions()
		// A new driver on the same directory: the memory survives a restart.
		d2 := optInDriver(t, dir, f, false, statusLineNow.Add(time.Hour))
		spec.Name, spec.Cwd = "second", "/work/x"
		_, err := d2.Create(context.Background(), testCaller, fmt.Sprintf("resume-%d", n), spec)
		return f, err
	}

	f, err := resume(fleet.SessionSpec{Resume: "conv-1"})
	if err != nil || !relayed(f) {
		t.Errorf("a resume that said nothing: relayed=%v err=%v, want relayed", relayed(f), err)
	}
	// The resumed session's own directory is what List reads next time.
	if f, err = resume(fleet.SessionSpec{Resume: "conv-1", StatusLinePlanLimits: boolPtr(false)}); err != nil || relayed(f) {
		t.Errorf("an explicit false on the resume: relayed=%v err=%v, want not relayed", relayed(f), err)
	}
	if f, err = resume(fleet.SessionSpec{Resume: "conv-2"}); err != nil || relayed(f) {
		t.Errorf("a resume of another conversation: relayed=%v err=%v, want not relayed", relayed(f), err)
	}
	if f, err = resume(fleet.SessionSpec{}); err != nil || relayed(f) {
		t.Errorf("a fresh create: relayed=%v err=%v, want not relayed", relayed(f), err)
	}
	// The resume's own statusLine setting is the caller's say: no relay, no refusal.
	f, err = resume(fleet.SessionSpec{
		Resume: "conv-1", PermissionMode: fleet.PermissionModeBypass,
		Settings: json.RawMessage(`{"statusLine":{"type":"command","command":"echo hi"}}`),
	})
	got := settingsArgs(agentArgv(newSessionArgv(f)))
	if err != nil || len(got) != 1 || got[0] != `{"skipDangerousModePermissionPrompt":true,"statusLine":{"type":"command","command":"echo hi"}}` {
		t.Errorf("a resume with its own statusLine: --settings %v err=%v, want its own plus the bypass consent key, not refused", got, err)
	}
}

func TestStatusLine_OnlyASessionStartedWithTheRelayIsRemembered(t *testing.T) {
	dir := t.TempDir()
	d := optInDriver(t, dir, twoSessions(), false, statusLineNow)
	if _, err := d.Create(context.Background(), testCaller, "k", fleet.SessionSpec{Name: "plain", Cwd: "/work/x"}); err != nil {
		t.Fatal(err)
	}
	d.noteStatusLineOptIn([]string{nameDirID("plain")}, &fleet.ConversationRef{Known: true, ID: "conv-plain"})
	d.noteStatusLineOptIn([]string{nameDirID("nobody")}, &fleet.ConversationRef{Known: true, ID: "conv-nobody"})
	d.noteStatusLineOptIn([]string{nameDirID("plain")}, &fleet.ConversationRef{Known: false})
	for _, id := range []string{"conv-plain", "conv-nobody", ""} {
		if d.statusLineOptInFor(id) {
			t.Errorf("conversation %q was remembered as opted in", id)
		}
	}
}

func TestStatusLine_AResumeIsNotRefusedWhereTheDriverCannotRelay(t *testing.T) {
	dir := t.TempDir()
	d := optInDriver(t, dir, twoSessions(), true, statusLineNow)
	if _, err := d.Create(context.Background(), testCaller, "k", fleet.SessionSpec{Name: "first", Cwd: "/work/x"}); err != nil {
		t.Fatal(err)
	}
	d.noteStatusLineOptIn([]string{nameDirID("first")}, &fleet.ConversationRef{Known: true, ID: "conv-1"})

	// The same state, a build that cannot relay: the remembered opt-in is "when you can".
	f := twoSessions()
	st, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	d2 := New("testbox", withExec(f.exec), withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return statusLineNow }), WithState(st), WithStatusLineRelay("", false))
	if _, err := d2.Create(context.Background(), testCaller, "k2", fleet.SessionSpec{Name: "second", Cwd: "/work/x", Resume: "conv-1"}); err != nil {
		t.Fatalf("a resume was refused on a driver that cannot relay: %v", err)
	}
	if relayed(f) {
		t.Error("a driver with no binary path relayed")
	}
}

func TestStatusLine_ARememberedOptInExpires(t *testing.T) {
	dir := t.TempDir()
	d := optInDriver(t, dir, twoSessions(), false, statusLineNow)
	if _, err := d.Create(context.Background(), testCaller, "k", fleet.SessionSpec{Name: "first", Cwd: "/work/x", StatusLinePlanLimits: boolPtr(true)}); err != nil {
		t.Fatal(err)
	}
	d.noteStatusLineOptIn([]string{nameDirID("first")}, &fleet.ConversationRef{Known: true, ID: "conv-1"})
	late := optInDriver(t, dir, twoSessions(), false, statusLineNow.Add(statusLineOptInRetention+time.Hour))
	if late.statusLineOptInFor("conv-1") {
		t.Error("an opt-in past its retention was still remembered")
	}
}

// The write is made by a listing, from what it resolves, and is what the next
// service on the same directory reads.
func TestStatusLine_AListingRemembersTheConversationOfARelayedSession(t *testing.T) {
	f := twoSessions()
	root := t.TempDir()
	dir := t.TempDir()
	created := sessionStart.Add(10 * time.Second)
	st, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	d := New("testbox", withExec(f.exec), withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return created.Add(time.Second) }), WithRecordRoot(root), WithState(st),
		WithStatusLineRelay(testRelayExe, false))
	if _, err := d.Create(context.Background(), testCaller, "key-r",
		fleet.SessionSpec{Name: "r", Cwd: "/work/r", StatusLinePlanLimits: boolPtr(true)}); err != nil {
		t.Fatalf("create: %v", err)
	}
	f.addSession(fakeSession{name: "r", paneID: "%r", cwd: "/work/r", pid: 900, created: created.Unix(),
		title: "2_1_220", startCmd: strings.Join(agentArgv(newSessionArgv(f)), " ")}, idleFixtureFor("r"))
	writeRecord(t, root, "/work/r", "conv-listed", "r", created.Add(time.Second))

	if d.statusLineOptInFor("conv-listed") {
		t.Fatal("remembered before any listing resolved the conversation")
	}
	if _, err := d.List(context.Background(), testCaller, driver.ListFilter{}); err != nil {
		t.Fatal(err)
	}
	if !d.statusLineOptInFor("conv-listed") {
		t.Error("a listing did not remember the conversation of a session started with the relay")
	}

	// A second service on the same directory knows it.
	st2, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	d2 := New("testbox", withExec(twoSessions().exec), withClock(func() time.Time { return created.Add(time.Hour) }), WithState(st2), WithStatusLineRelay(testRelayExe, false))
	if !d2.statusLineOptInFor("conv-listed") {
		t.Error("the opt-in did not survive a restart")
	}
}
