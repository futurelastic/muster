//go:build unix

package opencode

import (
	"context"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// muster #699: the READERS that consume the message seam — the record, the turns
// and the usage — driven against a REAL 2.x server. wire2_message_integration_test.go
// proves the seam itself; these prove the reads on top of it, which is where the
// work of the issue actually lands: a subagent's call is shown running until its
// child's result arrives, a refused or interrupted turn still reads as failed, every
// step's tokens are summed, a cursor minted by one read still means the same place on
// the next, and a history longer than the protocol's widest fixed page is read whole.
//
// A full `Create` is deliberately NOT exercised: a 2.x create also reads the model
// catalog (`GET /config/providers`), which the plan on #575 places in a separate
// part. So the session is created and prompted over the runtime's raw 2.x routes
// (v2Create2x / v2Prompt2x) and only the READ goes through the driver's own seam.
// For the same reason the readers are called directly with the server the test
// started (d.recordPage, d.readTurnRecords, d.usageOf) rather than through Record /
// Turns / Usage: those open the session first, and a session the driver did not
// create is not one it has seen. The reader methods are the whole of what this file
// exercises; the open-the-session step above them is unchanged by #699 and is
// covered by the tests that do call Create.
//
// Opt-in and skips cleanly, exactly as the probe does:
//
//	FLEET_OPENCODE_INTEGRATION=1     the family gate
//	FLEET_OPENCODE_V2_BIN=<path>     a 2.x binary (the recorded run used 2.6.6)

// v2SessionCreated reads a session's own start time off its 1.x session read
// (GET /session/<id> through the seam). It is the `created` every record and turns
// cursor is bound to, so a test keeps it and passes the same value to every read.
func v2SessionCreated(t *testing.T, ctx context.Context, d *Driver, srv *server, id string) time.Time {
	t.Helper()
	var sess wireSession
	if err := d.do(ctx, srv, "GET", "/session/"+id, nil, &sess); err != nil {
		t.Fatalf("GET /session/%s: %v", id, err)
	}
	if sess.Time.Created == 0 {
		t.Fatalf("the session read carried no start time: %+v", sess)
	}
	return time.UnixMilli(sess.Time.Created)
}

// v2RecordPage is one read of the record, the reader the record route calls once
// the session has been opened.
func v2RecordPage(t *testing.T, ctx context.Context, d *Driver, srv *server, id string, created time.Time, q fleet.RecordQuery, limit int) fleet.RecordPage {
	t.Helper()
	page, err := d.recordPage(ctx, srv, fleet.SessionRef{ID: id}, created, q, limit)
	if err != nil {
		t.Fatalf("recordPage(%+v, limit=%d): %v", q, limit, err)
	}
	return page
}

// v2ReadTurns classifies the turns out of the smallest tail that holds at least
// want of them, the read the turns route makes.
func v2ReadTurns(t *testing.T, ctx context.Context, d *Driver, srv *server, id string, want int) []fleet.Turn {
	t.Helper()
	recs, err := d.readTurnRecords(ctx, srv, id, false, "", want)
	if err != nil {
		t.Fatalf("readTurnRecords(%s, want=%d): %v", id, want, err)
	}
	turns, _ := scanTurns(recs, 0, 0, "")
	return turns
}

// v2Usage is the usage block the usage route returns.
func v2Usage(t *testing.T, ctx context.Context, d *Driver, srv *server, id string, idle bool) *fleet.Usage {
	t.Helper()
	u := d.usageOf(ctx, srv, id, idle)
	if u == nil {
		t.Fatalf("usageOf(%s, idle=%v) returned nil: the runtime reported no figures", id, idle)
	}
	return u
}

// v2ToolCall is the first tool entry named name in a page, or a failure naming
// what the page held instead.
func v2ToolCall(t *testing.T, page fleet.RecordPage, name string) *fleet.RecordMessage {
	t.Helper()
	for i := range page.Messages {
		if m := &page.Messages[i]; m.Tool != nil && m.Tool.Name == name {
			return m
		}
	}
	t.Fatalf("no tool entry named %q in the record: %s", name, recordSummary(page))
	return nil
}

// recordHasText reports whether any entry of the page carries text containing want.
func recordHasText(page fleet.RecordPage, want string) bool {
	for _, m := range page.Messages {
		if strings.Contains(m.Text, want) {
			return true
		}
	}
	return false
}

// recordSummary is a one-line-per-entry description of a page, only ever used to
// explain a failure.
func recordSummary(page fleet.RecordPage) string {
	var b strings.Builder
	for _, m := range page.Messages {
		fmt.Fprintf(&b, "\n  [%s/%s text=%q tool=%v]", m.Kind, m.Role, m.Text, m.Tool)
	}
	if b.Len() == 0 {
		return "(empty)"
	}
	return b.String()
}

// v2NewestAssistant is the seam's newest message, which the read must be an
// assistant (an idle marker was dropped, the order is right).
func v2NewestAssistant(t *testing.T, ctx context.Context, d *Driver, srv *server, id string) seamMessage {
	t.Helper()
	newest := seamRead(t, ctx, d, srv, id, "?limit=1")
	if len(newest) != 1 {
		t.Fatalf("the newest read returned %d messages, want exactly 1", len(newest))
	}
	if newest[0].Info.Role != "assistant" {
		t.Fatalf("the newest message's role = %q, want assistant", newest[0].Info.Role)
	}
	return newest[0]
}

// v2WaitAssistant waits until the session holds any assistant message, the sign a
// turn has started writing (used to interrupt a turn mid-flight).
func v2WaitAssistant(t *testing.T, srv *server, id string, limit time.Duration) {
	t.Helper()
	v2Poll(t, srv, "/api/session/"+id+"/message", limit, func(raw []byte) bool {
		d, _ := jsonGet(raw, "data").([]any)
		for _, e := range d {
			m, _ := e.(map[string]any)
			if m["type"] == "assistant" {
				return true
			}
		}
		return false
	})
}

// v2SubagentResult waits for the sub-task result message the runtime injects into
// its parent (type synthetic, metadata.source subagent) and returns it.
func v2SubagentResult(t *testing.T, srv *server, id string, limit time.Duration) map[string]any {
	t.Helper()
	var found map[string]any
	v2Poll(t, srv, "/api/session/"+id+"/message", limit, func(raw []byte) bool {
		d, _ := jsonGet(raw, "data").([]any)
		for _, e := range d {
			m, _ := e.(map[string]any)
			md, _ := m["metadata"].(map[string]any)
			if m["type"] == "synthetic" && md["source"] == "subagent" {
				found = m
				return true
			}
		}
		return false
	})
	return found
}

// A tool turn reads through the record as a call named by its 1.x spelling,
// completed with the tool's own output, and the assistant's prose as a turn.
func TestV2Wire_RecordOfAToolTurn(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	stub := newV2Stub(t)
	cwd := t.TempDir()
	d := v2MessageDriver(t, bin)
	srv, err := d.startSessionServer(ctx, fleet.SessionSpec{
		Cwd:  fleet.AbsolutePath(cwd),
		Name: "wire2 record tool turn",
		Env:  v2StubEnv(t, stub, true),
	})
	if err != nil {
		t.Fatalf("startSessionServer: %v", err)
	}
	id := v2Create2x(t, srv, cwd)
	v2Prompt2x(t, srv, id, "TOOL:shell echo hi")
	v2WaitIdle2x(t, srv, id, 60*time.Second)
	created := v2SessionCreated(t, ctx, d, srv, id)

	page := v2RecordPage(t, ctx, d, srv, id, created, fleet.RecordQuery{}, fleet.MaxRecordLimit)
	if !recordHasText(page, "TOOL:shell echo hi") {
		t.Errorf("the prompt is not in the record as a user entry: %s", recordSummary(page))
	}
	// The call is the 1.x spelling of the 2.x tool, completed, carrying the
	// command's output — not a `running` remnant of a call that had long finished.
	call := v2ToolCall(t, page, "bash")
	if call.Tool.Status != fleet.RecordToolCompleted {
		t.Errorf("the tool entry's status = %q, want %q (an unfinished call reads as the turn not being over)", call.Tool.Status, fleet.RecordToolCompleted)
	}
	if !strings.Contains(call.Tool.Result, "hi") {
		t.Errorf("the tool entry's result = %q, want the shell command's output", call.Tool.Result)
	}

	// The turns reader reads the assistant's own words off the same record, on a
	// record whose tool entry it must skip.
	turns := v2ReadTurns(t, ctx, d, srv, id, 10)
	if len(turns) == 0 {
		t.Fatal("the turns read returned nothing")
	}
	if got := turns[len(turns)-1].Text; !strings.Contains(got, "done ok") {
		t.Errorf("the newest turn = %q, want the assistant's %q", got, "done ok")
	}
}

// A sub-task call is shown running, naming its child, until the child's result
// message arrives; then it reads completed with the child's own words as its
// output, and the child's entries appear under the call in the record.
func TestV2Wire_RecordOfASubagent(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Second)
	defer cancel()

	stub := newV2Stub(t)
	cwd := t.TempDir()
	d := v2MessageDriver(t, bin)
	srv, err := d.startSessionServer(ctx, fleet.SessionSpec{
		Cwd:  fleet.AbsolutePath(cwd),
		Name: "wire2 record subagent",
		Env:  v2StubEnv(t, stub, true),
	})
	if err != nil {
		t.Fatalf("startSessionServer: %v", err)
	}
	id := v2Create2x(t, srv, cwd)
	// The prompt the stub never sees as its own: `subagent` is the tool, and its
	// JSON argument is passed through verbatim (no spaces, or the stub's split
	// eats the rest). The child runs the slow turn, so the parent goes idle while
	// the sub-task still works — the window this test reads in. The sub-task's own
	// agent is `general`: the runtime refuses to run `build` as a sub-task.
	v2Prompt2x(t, srv, id, `TOOL:subagent {"agent":"general","description":"sub","prompt":"SLOW"}`)
	v2WaitIdle2x(t, srv, id, 120*time.Second)
	created := v2SessionCreated(t, ctx, d, srv, id)

	// The parent is idle while the child runs: the call is a top-level task entry,
	// still running, with no result yet. This is the whole point of the issue —
	// the call must read running rather than looking already completed.
	page := v2RecordPage(t, ctx, d, srv, id, created, fleet.RecordQuery{}, fleet.MaxRecordLimit)
	call := v2ToolCall(t, page, "task")
	if call.Parent != "" {
		t.Errorf("the task call's parent = %q, want empty (it is a top-level entry)", call.Parent)
	}
	if call.Tool.Status != fleet.RecordToolRunning {
		t.Errorf("the task call's status = %q, want %q while the child has not answered", call.Tool.Status, fleet.RecordToolRunning)
	}
	if call.Tool.Result != "" {
		t.Errorf("the task call already carries a result while running: %q", call.Tool.Result)
	}
	// The cursor taken while the child runs must later resolve the SAME call to
	// completed: the running call is carried past the finished parent message, so
	// a `since` read from here is not left showing it running for ever (#699).
	calling := page.Next
	if calling == "" {
		t.Fatal("the read while the child ran minted no cursor")
	}
	callID := call.Tool.ID

	// The child's result arrives.
	if res := v2SubagentResult(t, srv, id, 240*time.Second); res == nil {
		t.Fatal("the sub-task result message never arrived in the parent")
	}

	// A `since` read from the cursor taken while the child ran resolves the call to
	// completed, with the child's own words, and the child's entries follow it under
	// the same call id (#699, conds 3 and 4).
	resumed := v2RecordPage(t, ctx, d, srv, id, created, fleet.RecordQuery{Since: calling}, fleet.MaxRecordLimit)
	call = v2ToolCall(t, resumed, "task")
	if call.Tool.ID != callID {
		t.Errorf("the resumed read's task call id = %q, want the running call's %q", call.Tool.ID, callID)
	}
	if call.Tool.Status != fleet.RecordToolCompleted {
		t.Fatalf("the resume read's task call is %q, want %q: %s", call.Tool.Status, fleet.RecordToolCompleted, recordSummary(resumed))
	}
	if !strings.Contains(call.Tool.Result, "w0") {
		t.Errorf("the task call's result = %q, want the child's own words (its `w0` stream)", call.Tool.Result)
	}
	// The child's entries are nested under the call, not shown as the parent's own.
	var underCall int
	for _, m := range resumed.Messages {
		if m.Parent == call.Tool.ID {
			underCall++
		}
	}
	if underCall == 0 {
		t.Errorf("no entry carries the task call's id as its parent, so the sub-task's words are lost: %s", recordSummary(resumed))
	}
}

// A refused turn and an interrupted turn both read as failed — the runtime's own
// refusal through the seam, and the turn the test stops mid-flight — so neither can
// be mistaken for an unremarkable idle.
func TestV2Wire_FailedAndAbortedTurns(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 240*time.Second)
	defer cancel()

	stub := newV2Stub(t)
	cwd := t.TempDir()
	d := v2MessageDriver(t, bin)
	srv, err := d.startSessionServer(ctx, fleet.SessionSpec{
		Cwd:  fleet.AbsolutePath(cwd),
		Name: "wire2 failed and aborted",
		Env:  v2StubEnv(t, stub, false),
	})
	if err != nil {
		t.Fatalf("startSessionServer: %v", err)
	}

	// A turn the provider refused: the error rides on the assistant message through
	// the seam, and the reader that decides how a session ended reports it failed.
	failed := v2Create2x(t, srv, cwd)
	v2Prompt2x(t, srv, failed, "FAILTURN")
	v2WaitIdle2x(t, srv, failed, 60*time.Second)
	m := v2NewestAssistant(t, ctx, d, srv, failed)
	if m.Info.Error == nil || m.Info.Error.Name != "provider.invalid-request" {
		t.Fatalf("a refused turn reads as %+v, want the runtime's own invalid-request error", m.Info.Error)
	}
	if v := d.turnVerdict(ctx, srv, failed); v.err != nil || v.turn == nil || v.turn.Outcome != "failed" {
		t.Errorf("turnVerdict on a refused turn = %+v, want a failed turn", v)
	}

	// A turn interrupted mid-flight: the session is live, so it gets its own.
	aborted := v2Create2x(t, srv, cwd)
	v2Prompt2x(t, srv, aborted, "SLOW go")
	v2WaitAssistant(t, srv, aborted, 60*time.Second)
	v2OK(t, srv, "POST", "/api/session/"+aborted+"/interrupt", map[string]any{})
	v2WaitIdle2x(t, srv, aborted, 120*time.Second)
	m = v2NewestAssistant(t, ctx, d, srv, aborted)
	if m.Info.Error == nil || m.Info.Error.Name != "aborted" {
		t.Fatalf("an interrupted turn reads as %+v, want the runtime's own aborted error", m.Info.Error)
	}
	if v := d.turnVerdict(ctx, srv, aborted); v.err != nil || v.turn == nil || v.turn.Outcome != "failed" {
		t.Errorf("turnVerdict on an interrupted turn = %+v, want a failed turn", v)
	}
}

// Usage sums every step of the session, exactly the figures the seam carries, so a
// multi-step turn (a tool call and its follow-up) is counted in full.
func TestV2Wire_UsageSumsEveryStep(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	stub := newV2Stub(t)
	cwd := t.TempDir()
	d := v2MessageDriver(t, bin)
	srv, err := d.startSessionServer(ctx, fleet.SessionSpec{
		Cwd:  fleet.AbsolutePath(cwd),
		Name: "wire2 usage",
		Env:  v2StubEnv(t, stub, true),
	})
	if err != nil {
		t.Fatalf("startSessionServer: %v", err)
	}
	id := v2Create2x(t, srv, cwd)
	// A tool turn is two model steps (the call, then the answer), each of which the
	// stub reports usage for — the point of summing every step.
	v2Prompt2x(t, srv, id, "TOOL:shell echo hi")
	v2WaitIdle2x(t, srv, id, 60*time.Second)

	var wantIn, wantOut int64
	var assistants int
	for _, m := range seamRead(t, ctx, d, srv, id, "") {
		if m.Info.Role != "assistant" {
			continue
		}
		assistants++
		wantIn += m.Info.Tokens.Input
		wantOut += m.Info.Tokens.Output
	}
	if assistants < 2 {
		t.Fatalf("the turn produced %d assistant steps, want the tool turn's two", assistants)
	}
	if wantIn == 0 || wantOut == 0 {
		t.Fatalf("the stub reported no usage: input=%d output=%d", wantIn, wantOut)
	}

	u := v2Usage(t, ctx, d, srv, id, true)
	if *u.Input != wantIn || *u.Output != wantOut {
		t.Errorf("usage = %d in / %d out, want the seam's sum %d in / %d out", u.Input, u.Output, wantIn, wantOut)
	}
}

// A cursor a read mints still names the same place on the next read: a forward
// read of a fresh cursor answers empty, and after one more turn the same cursor
// shows that turn alone.
func TestV2Wire_CursorSurvivesTheMoveFrom1x(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	stub := newV2Stub(t)
	cwd := t.TempDir()
	d := v2MessageDriver(t, bin)
	srv, err := d.startSessionServer(ctx, fleet.SessionSpec{
		Cwd:  fleet.AbsolutePath(cwd),
		Name: "wire2 cursor",
		Env:  v2StubEnv(t, stub, false),
	})
	if err != nil {
		t.Fatalf("startSessionServer: %v", err)
	}
	id := v2Create2x(t, srv, cwd)
	v2Prompt2x(t, srv, id, "first turn")
	v2WaitIdle2x(t, srv, id, 60*time.Second)
	created := v2SessionCreated(t, ctx, d, srv, id)

	page := v2RecordPage(t, ctx, d, srv, id, created, fleet.RecordQuery{}, fleet.MaxRecordLimit)
	if !recordHasText(page, "first turn") {
		t.Fatalf("the first turn is not in the record: %s", recordSummary(page))
	}
	if page.Next == "" {
		t.Fatal("the read minted no cursor, so nothing can resume from it")
	}

	// Nothing has happened since: the same cursor answers empty, not the record
	// again.
	again := v2RecordPage(t, ctx, d, srv, id, created, fleet.RecordQuery{Since: page.Next}, fleet.MaxRecordLimit)
	if len(again.Messages) != 0 {
		t.Errorf("a forward read of a fresh cursor returned %d entries, want none: %s", len(again.Messages), recordSummary(again))
	}

	// One more turn, and the same cursor shows it alone.
	v2Prompt2x(t, srv, id, "second turn")
	v2WaitIdle2x(t, srv, id, 60*time.Second)
	next := v2RecordPage(t, ctx, d, srv, id, created, fleet.RecordQuery{Since: page.Next}, fleet.MaxRecordLimit)
	if !recordHasText(next, "second turn") {
		t.Errorf("the resumed read does not hold the new turn: %s", recordSummary(next))
	}
	if recordHasText(next, "first turn") {
		t.Errorf("the resumed read repeats the first turn, so the cursor did not hold its place: %s", recordSummary(next))
	}
}

// A history longer than the protocol's widest fixed page is still read whole: the
// seam follows the runtime's cursor to the end, so the turns reader and the record
// reader see every turn, oldest included, and a bounded record read still reports
// that it left older entries behind.
func TestV2Wire_LongHistoryIsReadWhole(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Second)
	defer cancel()

	stub := newV2Stub(t)
	cwd := t.TempDir()
	d := v2MessageDriver(t, bin)
	srv, err := d.startSessionServer(ctx, fleet.SessionSpec{
		Cwd:  fleet.AbsolutePath(cwd),
		Name: "wire2 long history",
		Env:  v2StubEnv(t, stub, false),
	})
	if err != nil {
		t.Fatalf("startSessionServer: %v", err)
	}
	id := v2Create2x(t, srv, cwd)

	// The runtime keeps a user, an assistant and an idle marker per turn, so this
	// many turns outgrow the protocol's widest fixed page and force a second one.
	// Two translated messages per turn (the idle is dropped).
	prompts := 70
	if 3*prompts <= wire2MessagePageMax {
		t.Fatalf("the test's budget (%d entries) does not outgrow a page of %d; it would prove nothing", 3*prompts, wire2MessagePageMax)
	}
	first := "turn 0"
	for i := 0; i < prompts; i++ {
		text := first
		if i > 0 {
			text = "turn " + strconv.Itoa(i)
		}
		v2Prompt2x(t, srv, id, text)
		v2WaitIdle2x(t, srv, id, 60*time.Second)
	}
	created := v2SessionCreated(t, ctx, d, srv, id)

	whole := seamRead(t, ctx, d, srv, id, "")
	if len(whole) != 2*prompts {
		t.Fatalf("the seam read %d messages, want %d (two per turn, the idle dropped)", len(whole), 2*prompts)
	}
	if got := seamText(whole[0]); !strings.Contains(got, first) {
		t.Errorf("the oldest message = %q, want the first prompt %q; the cursor stopped short", got, first)
	}

	turns := v2ReadTurns(t, ctx, d, srv, id, prompts)
	if len(turns) != prompts {
		t.Fatalf("the turns read returned %d turns, want %d", len(turns), prompts)
	}
	// A turn's text is the AGENT's writing, not the prompt that caused it, so the
	// oldest turn holds the stub's reply. That the count is exactly prompts already
	// says the read reached the start; this only pins the oldest turn's content.
	if got := turns[0].Text; !strings.Contains(got, "done ok") {
		t.Errorf("the oldest turn = %q, want the assistant's reply %q", got, "done ok")
	}

	// A bounded record read of a long history is exactly the limit, and says there
	// are older entries behind it rather than pretending it is the whole record.
	page := v2RecordPage(t, ctx, d, srv, id, created, fleet.RecordQuery{}, fleet.MaxRecordLimit)
	if len(page.Messages) != fleet.MaxRecordLimit {
		t.Fatalf("a record read of limit %d returned %d entries", fleet.MaxRecordLimit, len(page.Messages))
	}
	if page.HasOlder == nil || !*page.HasOlder {
		t.Errorf("a page of a long history reports hasOlder=%v, want true", page.HasOlder)
	}
}

// Writing one file twice reads as "created it", then "replaced it" (muster #530):
// 2.x keeps that fact only in the result sentence, so this is what notices a
// release that words it differently.
func TestV2Wire_RecordOfAWriteSaysWhetherTheFileExisted(t *testing.T) {
	bin := requireV2Probe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	stub := newV2Stub(t)
	cwd := t.TempDir()
	d := v2MessageDriver(t, bin)
	srv, err := d.startSessionServer(ctx, fleet.SessionSpec{
		Cwd:  fleet.AbsolutePath(cwd),
		Name: "wire2 record write",
		Env:  v2StubEnvExtra(t, stub, map[string]any{"permission": map[string]any{"edit": "allow"}}),
	})
	if err != nil {
		t.Fatalf("startSessionServer: %v", err)
	}
	id := v2Create2x(t, srv, cwd)
	created := v2SessionCreated(t, ctx, d, srv, id)

	// writes are the page's write calls, oldest first. v2ToolCall would answer
	// with the first one both times.
	writes := func() []fleet.RecordMessage {
		page := v2RecordPage(t, ctx, d, srv, id, created, fleet.RecordQuery{}, fleet.MaxRecordLimit)
		var out []fleet.RecordMessage
		for _, m := range page.Messages {
			if m.Tool != nil && m.Tool.Name == "write" {
				out = append(out, m)
			}
		}
		return out
	}
	prompt := `TOOL:write {"path":` + strconv.Quote(filepath.Join(cwd, "a.txt")) + `,"content":"a"}`
	for n := 1; n <= 2; n++ {
		v2Prompt2x(t, srv, id, prompt)
		deadline := time.Now().Add(60 * time.Second)
		for got := writes(); len(got) < n || got[n-1].Tool.Status == fleet.RecordToolRunning; got = writes() {
			if time.Now().After(deadline) {
				t.Fatalf("write %d never finished: %+v", n, got)
			}
			time.Sleep(200 * time.Millisecond)
		}
		v2WaitIdle2x(t, srv, id, 60*time.Second)
	}

	got := writes()
	if len(got) != 2 {
		t.Fatalf("the record holds %d write calls, want 2", len(got))
	}
	for i, want := range []string{"false", "true"} {
		m := got[i]
		if m.Tool.Status != fleet.RecordToolCompleted {
			t.Fatalf("write %d = %q with result %q", i+1, m.Tool.Status, m.Tool.Result)
		}
		if have := fileExisted(m); have != want {
			t.Errorf("write %d: fileExisted = %s, want %s (result %q)", i+1, have, want, m.Tool.Result)
		}
	}
}
