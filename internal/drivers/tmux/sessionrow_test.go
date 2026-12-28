package tmux

// The one-session read of a content read (muster #688): what an empty poll
// costs, and that the cheap way answers what the full one did.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

const (
	pollFirstConv   = "11111111-1111-4111-8111-111111111111"
	pollClearedConv = "22222222-2222-4222-8222-222222222222"
)

// polledSession is one session whose conversation the name and the runtime's
// per-process record both give, with the process-table queries counted.
type polledSession struct {
	d            *Driver
	f            *fakeMux
	ref          fleet.SessionRef
	fps          *fakePS
	ps           atomic.Int64
	records      string
	processes    string
	startedAt    time.Time
	conversation string
}

func newPolledSession(t *testing.T) *polledSession {
	t.Helper()
	p := &polledSession{
		f: twoSessions(), fps: &fakePS{},
		ref:       fleet.SessionRef{Machine: "testbox", ID: "alpha💬"},
		records:   t.TempDir(),
		processes: t.TempDir(),
		startedAt: time.Date(2026, time.January, 2, 15, 4, 5, 0, time.Local),
	}
	p.fps.set(100, p.startedAt)
	p.conversation = p.writeConversation(t, pollFirstConv, "alpha💬", "hello alpha")
	p.d = New("testbox",
		withExec(p.f.exec),
		withPSExec(func(ctx context.Context, name string, args ...string) ([]byte, error) {
			p.ps.Add(1)
			return p.fps.exec(ctx, name, args...)
		}),
		withNonce(func() string { return testNonce }),
		withClock(time.Now),
		WithRecordRoot(p.records),
		WithProcessSessionsRoot(p.processes),
	)
	return p
}

// writeConversation writes a record carrying title (none when empty) and one
// thing a person said, and returns its path.
func (p *polledSession) writeConversation(t *testing.T, id, title, said string) string {
	t.Helper()
	dir := filepath.Join(p.records, recordDirFor("/work/alpha"))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	var lines strings.Builder
	if title != "" {
		lines.WriteString(mustJSONLine(t, map[string]any{"type": "custom-title", "customTitle": title, "sessionId": id}) + "\n")
	}
	lines.WriteString(mustJSONLine(t, map[string]any{
		"type": "user", "sessionId": id, "uuid": "u-" + id, "timestamp": time.Now().Format(time.RFC3339Nano),
		"message": map[string]any{"role": "user", "content": said},
	}) + "\n")
	path := filepath.Join(dir, id+".jsonl")
	if err := os.WriteFile(path, []byte(lines.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// runtimeSays writes the runtime's per-process record for pid.
func (p *polledSession) runtimeSays(t *testing.T, pid int, conv string, startedAt time.Time) {
	t.Helper()
	body := mustJSONLine(t, map[string]any{
		"pid": pid, "sessionId": conv, "cwd": "/work/alpha", "procStart": startedAt.UTC().Format(psStartTimeLayout),
	})
	if err := os.WriteFile(filepath.Join(p.processes, itoa(pid)+".json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (p *polledSession) read(t *testing.T, q fleet.RecordQuery) fleet.RecordPage {
	t.Helper()
	page, err := p.d.Record(context.Background(), testCaller, p.ref, q)
	if err != nil {
		t.Fatalf("Record: %v", err)
	}
	return page
}

// counted runs fn and returns the multiplexer calls and process-table queries
// it made.
func (p *polledSession) counted(fn func()) (calls [][]string, ps int64) {
	before, psBefore := len(p.f.callsSnapshot()), p.ps.Load()
	fn()
	return p.f.callsSnapshot()[before:], p.ps.Load() - psBefore
}

func screenCaptures(calls [][]string) int {
	n := 0
	for _, args := range calls {
		if slices.Contains(args, "capture-pane") {
			n++
		}
	}
	return n
}

// #688's done-when: an empty since read through Record runs no pane capture.
// Nor does it list more than the one session, or ask the OS anything.
func TestAnEmptySinceReadListsOneSessionAndRunsNoCapture(t *testing.T) {
	p := newPolledSession(t)
	p.runtimeSays(t, 100, pollFirstConv, p.startedAt)
	first := p.read(t, fleet.RecordQuery{})
	if got := strings.Join(recordTexts(first), "|"); got != "user:hello alpha" {
		t.Fatalf("record = %q", got)
	}

	var page fleet.RecordPage
	calls, ps := p.counted(func() { page = p.read(t, fleet.RecordQuery{Since: first.Next}) })
	if len(page.Messages) != 0 || page.Next == "" {
		t.Fatalf("page = %+v, want an empty one with a cursor", page)
	}
	if n := screenCaptures(calls); n != 0 {
		t.Errorf("%d pane capture(s), want none: %v", n, calls)
	}
	if len(calls) != 1 || calls[0][0] != "list-panes" || !slices.Contains(calls[0], "=alpha💬:") || slices.Contains(calls[0], "-a") {
		t.Errorf("want one listing of the one session, got %v", calls)
	}
	if ps != 0 {
		t.Errorf("%d process-table queries, want none", ps)
	}
}

// Turns and the media route find the session the same way.
func TestTurnsFindsTheSessionWithoutAFullListing(t *testing.T) {
	p := newPolledSession(t)
	calls, _ := p.counted(func() {
		if _, err := p.d.Turns(context.Background(), testCaller, p.ref, fleet.TurnsQuery{}); err != nil {
			t.Fatalf("Turns: %v", err)
		}
	})
	if slices.ContainsFunc(calls, func(a []string) bool { return a[0] == "list-panes" && slices.Contains(a, "-a") }) {
		t.Errorf("a full listing: %v", calls)
	}
}

// A `/clear` is a new conversation in the same process: the next read is of the
// new one, the old cursor is refused as stale, and the store moves on so the
// poll after it is cheap again.
func TestAChangedConversationIsNotAnsweredFromTheRememberedPath(t *testing.T) {
	p := newPolledSession(t)
	p.runtimeSays(t, 100, pollFirstConv, p.startedAt)
	first := p.read(t, fleet.RecordQuery{})

	p.writeConversation(t, pollClearedConv, "", "after the clear")
	p.runtimeSays(t, 100, pollClearedConv, p.startedAt)

	_, err := p.d.Record(context.Background(), testCaller, p.ref, fleet.RecordQuery{Since: first.Next})
	if !errors.Is(err, fleet.ErrAmbiguousTarget) {
		t.Errorf("the old conversation's cursor: err = %v, want ErrAmbiguousTarget", err)
	}
	page := p.read(t, fleet.RecordQuery{})
	if got := strings.Join(recordTexts(page), "|"); got != "user:after the clear" {
		t.Fatalf("record = %q", got)
	}
	_, ps := p.counted(func() { p.read(t, fleet.RecordQuery{Since: page.Next}) })
	if ps != 0 {
		t.Errorf("%d process-table queries after the change was taken in, want none", ps)
	}
}

// A process restarted in the pane is not the one the answer was established
// against, whatever the record left for the old one says.
func TestARestartedProcessIsAskedAboutAgain(t *testing.T) {
	p := newPolledSession(t)
	p.runtimeSays(t, 100, pollFirstConv, p.startedAt)
	p.read(t, fleet.RecordQuery{})

	later := p.startedAt.Add(time.Hour)
	p.f.mu.Lock()
	p.f.sessions[0].pid = 101
	p.f.mu.Unlock()
	p.fps.set(101, later)
	p.writeConversation(t, pollClearedConv, "", "a new process")
	p.runtimeSays(t, 101, pollClearedConv, later)

	var page fleet.RecordPage
	_, ps := p.counted(func() { page = p.read(t, fleet.RecordQuery{}) })
	if got := strings.Join(recordTexts(page), "|"); got != "user:a new process" {
		t.Fatalf("record = %q", got)
	}
	if ps == 0 {
		t.Error("the new process's start time was never read")
	}
}

// An answer taken before the runtime wrote its per-process record holds no start
// time. The first read that corroborates one records it, so only that read pays.
func TestAStartTimeLearnedLaterIsKept(t *testing.T) {
	p := newPolledSession(t)
	p.read(t, fleet.RecordQuery{}) // by name alone
	p.runtimeSays(t, 100, pollFirstConv, p.startedAt)

	_, ps := p.counted(func() { p.read(t, fleet.RecordQuery{}) })
	if ps != 1 {
		t.Errorf("%d process-table queries on the first read with a record, want 1", ps)
	}
	_, ps = p.counted(func() { p.read(t, fleet.RecordQuery{}) })
	if ps != 0 {
		t.Errorf("%d on the next, want none", ps)
	}
}

// A runtime that writes no per-process record is read by name, and the OS is
// asked nothing about it.
func TestWithoutAPerProcessRecordNothingIsAskedOfTheOS(t *testing.T) {
	p := newPolledSession(t)
	_, ps := p.counted(func() { p.read(t, fleet.RecordQuery{}); p.read(t, fleet.RecordQuery{}) })
	if ps != 0 {
		t.Errorf("%d process-table queries, want none", ps)
	}
}

// The unknown id and the recycled one answer as before: the first from a full
// listing, the second from the one row.
func TestTheCheapReadKeepsTheRefusals(t *testing.T) {
	p := newPolledSession(t)
	var err error
	calls, _ := p.counted(func() {
		_, err = p.d.Record(context.Background(), testCaller, fleet.SessionRef{Machine: "testbox", ID: "nobody"}, fleet.RecordQuery{})
	})
	if !errors.Is(err, fleet.ErrNoSuchSession) {
		t.Errorf("unknown session: err = %v, want ErrNoSuchSession", err)
	}
	if !slices.ContainsFunc(calls, func(a []string) bool { return a[0] == "list-panes" && slices.Contains(a, "-a") }) {
		t.Errorf("said from less than a full listing: %v", calls)
	}
	_, err = p.d.Record(context.Background(), withStartedAt(testCaller, time.Unix(1, 0)), p.ref, fleet.RecordQuery{})
	if !errors.Is(err, fleet.ErrAmbiguousTarget) {
		t.Errorf("recycled id: err = %v, want ErrAmbiguousTarget", err)
	}
}

// A session on the default server is found there, under a pane id that says so.
// Both servers number their panes from the same start, so an unqualified one
// names another session's screen on the service's own server.
func TestSessionRowOfADefaultServerSessionNamesThatServer(t *testing.T) {
	d := newTwoServerMux(t).driver()
	row, ok, _ := d.sessionRow(context.Background(), driver.PassRecord, "legacy")
	if !ok {
		t.Fatal("the default server's session was not found")
	}
	if row.paneID != qualifyDefaultPane("%1") {
		t.Errorf("pane %q, want %q", row.paneID, qualifyDefaultPane("%1"))
	}
}

// A name held by both servers means the service's own, as in a full listing.
func TestSessionRowPrefersTheServicesOwnServer(t *testing.T) {
	m := newTwoServerMux(t)
	d := m.driver()
	m.def.sessions = append(m.def.sessions, fakeSession{name: "beta", paneID: "%9", cwd: "/work/other", pid: 900, created: 1785600009})
	// The route's name set says the default server has it, as after a listing.
	d.def.setNames(map[string]bool{"beta": true, "legacy": true})
	row, ok, _ := d.sessionRow(context.Background(), driver.PassRecord, "beta")
	if !ok {
		t.Fatal("not found")
	}
	own := m.own.sessions[slices.IndexFunc(m.own.sessions, func(s fakeSession) bool { return s.name == "beta" })]
	if row.paneID != own.paneID || row.cwd != own.cwd {
		t.Errorf("row %+v, want the service's own %q in %q", row, own.paneID, own.cwd)
	}
}

// A read that did not find the session says nothing: the caller lists.
func TestSessionRowOfAnUnknownIDIsNoAnswer(t *testing.T) {
	d := newTwoServerMux(t).driver()
	if row, ok, _ := d.sessionRow(context.Background(), driver.PassRecord, "nobody"); ok {
		t.Errorf("found %+v", row)
	}
}

// A default server that does not answer is waited on once: the listing that
// follows is told not to ask it again, and still says unread, not gone.
func TestAnUnansweringDefaultServerIsAskedOnce(t *testing.T) {
	m := newTwoServerMux(t)
	d := m.driver()
	m.say(brokenServerAnswer)
	_, err := d.Record(context.Background(), testCaller, fleet.SessionRef{Machine: "testbox", ID: "legacy"}, fleet.RecordQuery{})
	if err == nil || errors.Is(err, fleet.ErrNoSuchSession) {
		t.Errorf("err = %v, want unread rather than no such session", err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.defListings != 1 {
		t.Errorf("the default server was asked %d times, want 1", m.defListings)
	}
}
