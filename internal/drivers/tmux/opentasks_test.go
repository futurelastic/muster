package tmux

// muster #963: the background tasks a session has not heard back from, read from
// its conversation record. testdata/opentasks holds rows recorded from real
// sessions of a throwaway tool, cut to what the reader reads, with paths and
// conversation ids replaced.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

const (
	taskConv   = "00000000-0000-4000-8000-0000000000aa"
	beforeConv = "00000000-0000-4000-8000-000000000005" // clear-before.jsonl
	afterConv  = "00000000-0000-4000-8000-000000000006" // clear-after.jsonl
)

// taskNow is a moment after every row of the fixtures and before any monitor in
// them expires by itself, unless a test says otherwise.
var taskNow = time.Date(2026, time.December, 27, 19, 0, 0, 0, time.UTC)

func fixtureRows(t *testing.T, name string) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "opentasks", name+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
}

type taskRig struct {
	*conversationRig
}

func newTaskRig(t *testing.T) taskRig { return taskRig{newConversationRig(t)} }

func (r taskRig) path(conv string) string {
	return filepath.Join(r.records, recordDirFor("/work/alpha"), conv+".jsonl")
}

func (r taskRig) append(conv string, rows ...string) {
	r.t.Helper()
	if err := os.MkdirAll(filepath.Dir(r.path(conv)), 0o755); err != nil {
		r.t.Fatal(err)
	}
	f, err := os.OpenFile(r.path(conv), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		r.t.Fatal(err)
	}
	defer f.Close()
	for _, row := range rows {
		if _, err := f.WriteString(row + "\n"); err != nil {
			r.t.Fatal(err)
		}
	}
}

// taskIDs reads with d the way a session read does and renders the answer: "?" for
// not known, "" for none, else "kind:id" for each, in order.
func taskIDs(d *Driver, conv string) string {
	return renderTasks(d.openTasksOf("/work/alpha", conv, processStart, taskNow))
}

func renderTasks(tasks []fleet.OpenTask) string {
	if tasks == nil {
		return "?"
	}
	out := make([]string, len(tasks))
	for i, task := range tasks {
		out[i] = string(task.Kind) + ":" + task.ID
	}
	return strings.Join(out, " ")
}

// steps appends a fixture row by row and checks what is listed after each one
// that changes it.
func (r taskRig) steps(name string, want map[int]string) {
	r.t.Helper()
	d, now := r.driver(), ""
	for i, row := range fixtureRows(r.t, name) {
		r.append(taskConv, row)
		if w, ok := want[i]; ok {
			now = w
		}
		if got := taskIDs(d, taskConv); got != now {
			r.t.Fatalf("%s: after row %d: open tasks %q, want %q", name, i, got, now)
		}
		// A service restart in between: a new driver reads the same answer.
		if got := taskIDs(r.driver(), taskConv); got != now {
			r.t.Fatalf("%s: after row %d, restarted: open tasks %q, want %q", name, i, got, now)
		}
	}
}

func TestABackgroundedMCPCallIsOpenUntilItsNotice(t *testing.T) {
	r := newTaskRig(t)
	rows := fixtureRows(t, "mcp")
	r.append(taskConv, rows[:2]...)

	got := r.driver().openTasksOf("/work/alpha", taskConv, processStart, taskNow)
	want := []fleet.OpenTask{{ID: "kcmeufcga", Kind: fleet.OpenTaskMCP, Tool: "mcp__probe__wait",
		Since: time.Date(2026, 12, 27, 19, 44, 20, 208e6, time.UTC)}}
	if !slices.Equal(got, want) {
		t.Fatalf("open tasks = %+v, want %+v", got, want)
	}
	r.append(taskConv, rows[2])
	if got := r.driver().openTasksOf("/work/alpha", taskConv, processStart, taskNow); got == nil || len(got) != 0 {
		t.Fatalf("after the notice: %#v, want an empty list, not an absent one", got)
	}
}

func TestShellAndAgentTasksOpenAndClose(t *testing.T) {
	newTaskRig(t).steps("shell-agent", map[int]string{
		3: "shell:b3q50khhw",
		5: "shell:b3q50khhw agent:a8f2b42f6a4cbd327",
		6: "shell:b3q50khhw", // the agent's queued notice
		8: "",                // the shell's
	})
}

func TestAStopAMonitorsEndAndATimeoutMovedShell(t *testing.T) {
	newTaskRig(t).steps("stop-monitor-timeout", map[int]string{
		3:  "shell:bb0pu2dam",
		5:  "", // TaskStop, which no notice follows
		7:  "shell:bvwh1ty8t",
		9:  "shell:bvwh1ty8t shell:b6ygxksgd",
		10: "shell:b6ygxksgd", // the monitor's stream ended
		12: "",
	})
}

func TestAResumedAgentIsOpenAgain(t *testing.T) {
	rows := fixtureRows(t, "agent-resume")
	newTaskRig(t).steps("agent-resume", map[int]string{
		1: "agent:a9afc0a5f8797c39a",
		2: "",
		5: "agent:a9afc0a5f8797c39a",
		6: "",
	})
	// A late copy of the first run's notice does not end the second.
	late := newTaskRig(t)
	late.append(taskConv, rows[:6]...)
	late.append(taskConv, rows[3])
	if got := taskIDs(late.driver(), taskConv); got != "agent:a9afc0a5f8797c39a" {
		t.Errorf("a copy of the first run's notice ended the resumed one: %q", got)
	}
}

func TestAMonitorPastItsTimeoutIsNotListed(t *testing.T) {
	r := newTaskRig(t)
	r.append(taskConv, fixtureRows(t, "stop-monitor-timeout")[6:8]...)
	d := r.driver()
	started := time.Date(2026, 12, 27, 19, 39, 9, 556e6, time.UTC)
	for after, want := range map[time.Duration]string{
		time.Minute:                  "shell:bvwh1ty8t",
		time.Minute + 31*time.Second: "",
	} {
		if got := renderTasks(d.openTasksOf("/work/alpha", taskConv, processStart, started.Add(after))); got != want {
			t.Errorf("%v after it started: %q, want %q", after, got, want)
		}
	}
}

func TestATaskOlderThanTheProcessIsNotListed(t *testing.T) {
	r := newTaskRig(t)
	r.append(taskConv, fixtureRows(t, "mcp")[:2]...)
	restarted := time.Date(2026, 12, 27, 20, 0, 0, 0, time.UTC)
	if got := renderTasks(r.driver().openTasksOf("/work/alpha", taskConv, restarted, restarted)); got != "" {
		t.Errorf("a task of the process before: %q, want none", got)
	}
}

// A /clear moves the conversation and leaves its tasks running: the new record
// names the old one, and the notice lands in the new one.
func TestATaskStartedBeforeAClearStaysListed(t *testing.T) {
	r := newTaskRig(t)
	after := fixtureRows(t, "clear-after")
	r.append(beforeConv, fixtureRows(t, "clear-before")...)
	r.append(afterConv, after[0])
	if got := taskIDs(r.driver(), afterConv); got != "shell:btkzwh20r" {
		t.Fatalf("after /clear: %q, want the shell started before it", got)
	}

	// A second /clear: the chain is followed.
	third := "00000000-0000-4000-8000-000000000007"
	r.append(third, fmt.Sprintf(`{"type":"derived-from","v":1,"sessions":[{"type":"claude_code_session","id":%q,"via":"clear"}]}`, afterConv))
	if got := taskIDs(r.driver(), third); got != "shell:btkzwh20r" {
		t.Errorf("after a second /clear: %q", got)
	}
	r.append(third, after[1])
	if got := taskIDs(r.driver(), third); got != "" {
		t.Errorf("the notice in the newest record: %q, want none", got)
	}

	r.append(afterConv, after[1:]...)
	if got := taskIDs(r.driver(), afterConv); got != "" {
		t.Errorf("after the notice: %q, want none", got)
	}
}

func TestWhatAClearsPredecessorCanAndCannotSay(t *testing.T) {
	derived := func(id, via string) string {
		return fmt.Sprintf(`{"type":"derived-from","v":1,"sessions":[{"type":"claude_code_session","id":%q,"via":%q}]}`, id, via)
	}
	r := newTaskRig(t)
	r.append(beforeConv, fixtureRows(t, "clear-before")...)
	for name, c := range map[string]struct{ row, want string }{
		// A /clear of a conversation that never had a message names a file that
		// was never written.
		"never written":  {derived("00000000-0000-4000-8000-0000000000ff", "clear"), ""},
		"compact":        {derived(beforeConv, "compact"), ""},
		"subprocess":     {derived(beforeConv, "subprocess"), ""},
		"not an id":      {derived("../../x", "clear"), "?"},
		"not a sentence": {`{"type":"derived-from","sessions":"?"}`, ""},
	} {
		conv := "c-" + strings.ReplaceAll(name, " ", "-")
		r.append(conv, c.row)
		if got := taskIDs(r.driver(), conv); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
	r.append("loop-a", derived("loop-b", "clear"))
	r.append("loop-b", derived("loop-a", "clear"))
	if got := taskIDs(r.driver(), "loop-a"); got != "?" {
		t.Errorf("a cycle: %q, want not known", got)
	}
}

func taskRows(t *testing.T, rows ...map[string]any) []string {
	t.Helper()
	out := make([]string, len(rows))
	for i, row := range rows {
		raw, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		out[i] = string(raw)
	}
	return out
}

func callRow(id, name string) map[string]any {
	return map[string]any{"type": "assistant", "message": map[string]any{"content": []any{
		map[string]any{"type": "tool_use", "id": id, "name": name, "input": map[string]any{}},
	}}}
}

func resultRow(id, text string, result any) map[string]any {
	return map[string]any{"type": "user", "timestamp": "2026-12-27T18:00:00Z", "toolUseResult": result,
		"message": map[string]any{"content": []any{
			map[string]any{"type": "tool_result", "tool_use_id": id, "content": text},
		}}}
}

func noticeRow(body string) map[string]any {
	return map[string]any{"type": "queue-operation", "operation": "enqueue", "timestamp": "2026-12-27T18:00:05Z",
		"content": "<task-notification>\n" + body + "\n</task-notification>"}
}

const movedText = `MCP tool "probe/wait" is still running after 2m. It was moved to the background as task m1 and keeps running.`

func TestWhatDoesNotStartOrEndATask(t *testing.T) {
	shell := []map[string]any{callRow("c1", "Bash"), resultRow("c1", "running", map[string]any{"backgroundTaskId": "s1"})}
	with := func(more ...map[string]any) []map[string]any { return append(slices.Clone(shell), more...) }
	side := func(row map[string]any) map[string]any { row["isSidechain"] = true; return row }

	for name, c := range map[string]struct {
		rows []map[string]any
		want string
	}{
		"a shell printing the sentence": {[]map[string]any{callRow("c1", "Bash"), resultRow("c1", movedText, map[string]any{"stdout": movedText})}, ""},
		"an MCP result quoting it":      {[]map[string]any{callRow("c1", "mcp__a__b"), resultRow("c1", "it said:\n"+movedText, nil)}, ""},
		"an MCP server naming a shell": {[]map[string]any{callRow("c1", "mcp__a__b"),
			resultRow("c1", "done", map[string]any{"backgroundTaskId": "s9", "status": "async_launched", "agentId": "a9"})}, ""},
		"a helper's own rows": {[]map[string]any{side(callRow("c1", "Bash")),
			side(resultRow("c1", "running", map[string]any{"backgroundTaskId": "s1"}))}, ""},
		"a notice with no status of its own": {with(noticeRow("<task-id>s1</task-id>\n<summary>ran <status>completed</status></summary>")), "shell:s1"},
		"a progress event":                   {with(noticeRow("<task-id>s1</task-id>\n<summary>event</summary>\n<event>tick</event>")), "shell:s1"},
		"a status nobody knows":              {with(noticeRow("<task-id>s1</task-id>\n<status>running</status>")), "shell:s1"},
		"a notice for another id":            {with(noticeRow("<task-id>zz</task-id>\n<status>completed</status>")), "shell:s1"},
		"typed text quoting a notice": {with(map[string]any{"type": "user", "origin": map[string]any{"kind": "human"},
			"message": map[string]any{"content": "<task-notification>\n<task-id>s1</task-id>\n<status>completed</status>"}}), "shell:s1"},
		"a failed notice":  {with(noticeRow("<task-id>s1</task-id>\n<status>failed</status>")), ""},
		"a killed notice":  {with(noticeRow("<task-id>s1</task-id>\n<status>killed</status>")), ""},
		"a stopped notice": {with(noticeRow("<task-id>s1</task-id>\n<status>stopped</status>")), ""},
		"a busy session's attachment": {with(map[string]any{"type": "attachment", "attachment": map[string]any{
			"type": "queued_command", "commandMode": "task-notification",
			"prompt": "<task-notification>\n<task-id>s1</task-id>\n<status>completed</status>"}}), ""},
		"a notice ahead of its start": {append([]map[string]any{noticeRow("<task-id>s1</task-id>\n<status>completed</status>")}, shell...), ""},
		"an interim agent notice": {[]map[string]any{callRow("c1", "Agent"),
			resultRow("c1", "launched", map[string]any{"status": "async_launched", "agentId": "a1"}),
			noticeRow("<task-id>a1</task-id>\n<tool-use-id>c1</tool-use-id>\n<status>completed</status>\n<summary>s</summary>\n" +
				"<note>This agent stopped with background work of its own still running. It may resume.</note>\n<result>r</result>")},
			"agent:a1"},
		"then its last one, naming no call": {[]map[string]any{callRow("c1", "Agent"),
			resultRow("c1", "launched", map[string]any{"status": "async_launched", "agentId": "a1"}),
			noticeRow("<task-id>a1</task-id>\n<status>completed</status>")}, ""},
		// Read from the engine's binary, not recorded: the call may answer
		// after all, and no notice then follows.
		"an MCP call that answers after moving": {[]map[string]any{callRow("c1", "mcp__probe__wait"),
			resultRow("c1", movedText, nil), resultRow("c1", "the answer", nil)}, ""},
	} {
		r := newTaskRig(t)
		r.append(taskConv, taskRows(t, c.rows...)...)
		if got := taskIDs(r.driver(), taskConv); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

func TestOpenTasksAreNotKnownWhereTheRecordCannotSay(t *testing.T) {
	r := newTaskRig(t)
	d := r.driver()
	if got := taskIDs(d, "no-such-record"); got != "?" {
		t.Errorf("no record: %q", got)
	}

	// A line still being written waits; the rest is read.
	rows := fixtureRows(t, "mcp")
	r.append(taskConv, rows[:2]...)
	f, err := os.OpenFile(r.path(taskConv), os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	half := len(rows[2]) / 2
	if _, err := f.WriteString(rows[2][:half]); err != nil {
		t.Fatal(err)
	}
	if got := taskIDs(d, taskConv); got != "mcp:kcmeufcga" {
		t.Errorf("with half a notice: %q", got)
	}
	if _, err := f.WriteString(rows[2][half:] + "\n"); err != nil {
		t.Fatal(err)
	}
	if got := taskIDs(d, taskConv); got != "" {
		t.Errorf("with the whole notice: %q", got)
	}

	// A record written anew is read anew.
	if err := os.WriteFile(r.path(taskConv), []byte(rows[0]+"\n"+rows[1]+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := taskIDs(d, taskConv); got != "mcp:kcmeufcga" {
		t.Errorf("after the record shrank: %q", got)
	}

	// A line too long to take in could have held anything.
	r.append("long", `{"type":"user","message":{"content":"`+strings.Repeat("x", recordEntryLineLimit)+`"}}`)
	if got := taskIDs(d, "long"); got != "?" {
		t.Errorf("an over-long line: %q, want not known", got)
	}
}

// A big record, or a big tail, is read in the background, and until then the
// answer is "not known": never the older list.
func TestABigRecordIsReadInTheBackground(t *testing.T) {
	r := newTaskRig(t)
	d := r.driver()
	filler := `{"type":"mode","pad":"` + strings.Repeat("x", 1<<20) + `"}`
	pad := func() {
		for range 9 {
			r.append(taskConv, filler)
		}
	}
	settled := func() string {
		t.Helper()
		for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if got := taskIDs(d, taskConv); got != "?" {
				return got
			}
			if time.Now().After(deadline) {
				t.Fatal("the background read never landed")
			}
		}
	}
	rows := fixtureRows(t, "mcp")
	r.append(taskConv, rows[:2]...)
	pad()
	if got := taskIDs(d, taskConv); got != "?" {
		t.Errorf("first read of a big record: %q, want not known", got)
	}
	if got := settled(); got != "mcp:kcmeufcga" {
		t.Errorf("once read: %q", got)
	}
	pad()
	r.append(taskConv, rows[2])
	if got := taskIDs(d, taskConv); got != "?" {
		t.Errorf("a big tail pending: %q, want not known", got)
	}
	if got := settled(); got != "" {
		t.Errorf("once the tail is read: %q", got)
	}
}

func TestOpenTasksReadsDoNotRaceTheRecord(t *testing.T) {
	r := newTaskRig(t)
	d := r.driver()
	rows := fixtureRows(t, "shell-agent")
	r.append(taskConv, rows[0])
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				_ = taskIDs(d, taskConv)
			}
		}()
	}
	r.append(taskConv, rows[1:]...)
	wg.Wait()
	if got := taskIDs(d, taskConv); got != "" {
		t.Errorf("at the end: %q", got)
	}
}

// End to end: the single-session read of an idle screen lists the call it is
// still waiting for, and nothing of what was said.
func TestASessionReadListsWhatAnIdleSessionWaitsFor(t *testing.T) {
	r := newTaskRig(t)
	r.processRecord(100, taskConv, "/work/alpha", processStart)
	r.untitledRecord("/work/alpha", taskConv, sessionStart)
	ref := fleet.SessionRef{Machine: "testbox", ID: "alpha💬"}
	read := func(d *Driver) *fleet.Session {
		t.Helper()
		got, err := d.ReadSession(context.Background(), testCaller, ref, nil)
		if err != nil || got.Session == nil {
			t.Fatalf("ReadSession: %+v, %v", got, err)
		}
		return got.Session
	}

	d := r.driver()
	before := read(d)
	if before.State.OpenTasks == nil || len(before.State.OpenTasks) != 0 {
		t.Fatalf("with nothing started: %#v, want an empty list", before.State.OpenTasks)
	}
	rows := fixtureRows(t, "mcp")
	r.append(taskConv, rows[:2]...)

	for name, drv := range map[string]*Driver{"same service": d, "restarted": r.driver()} {
		s := read(drv)
		if s.State.Status != fleet.StatusIdle {
			t.Errorf("%s: status %q, want idle: open tasks do not change it", name, s.State.Status)
		}
		if got := renderTasks(s.State.OpenTasks); got != "mcp:kcmeufcga" {
			t.Errorf("%s: open tasks %q", name, got)
		}
		raw, _ := json.Marshal(s.State.OpenTasks)
		if want := `[{"id":"kcmeufcga","kind":"mcp","tool":"mcp__probe__wait","since":"2026-12-27T19:44:20.208Z"}]`; string(raw) != want {
			t.Errorf("%s: wire form %s, want %s", name, raw, want)
		}
	}

	ran := r.ps.calls()
	read(d)
	read(d)
	perRead := r.ps.calls() - ran
	r.append(taskConv, rows[2])
	ran = r.ps.calls()
	s := read(d)
	read(d)
	if got := renderTasks(s.State.OpenTasks); got != "" {
		t.Errorf("after the notice: %q", got)
	}
	if again := r.ps.calls() - ran; again != perRead || perRead != 0 {
		t.Errorf("later reads ran ps %d times, then %d: the start time is asked for once", perRead, again)
	}

	col, err := d.List(context.Background(), testCaller, driver.ListFilter{})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range col.Items() {
		if s.State.OpenTasks != nil {
			t.Errorf("a listing carried open tasks for %q", s.ID)
		}
	}
}

func TestOpenTasksAreAbsentWhereTheyCannotBeTold(t *testing.T) {
	r := newTaskRig(t)
	r.untitledRecord("/work/alpha", taskConv, sessionStart)
	r.append(taskConv, fixtureRows(t, "mcp")[:2]...)
	d := r.driver() // no per-process record: nothing says when the process started
	got, err := d.ReadSession(context.Background(), testCaller, fleet.SessionRef{Machine: "testbox", ID: "alpha💬"}, nil)
	if err != nil || got.Session == nil {
		t.Fatalf("ReadSession: %+v, %v", got, err)
	}
	if got.Session.State.OpenTasks != nil {
		t.Errorf("open tasks = %+v, want absent", got.Session.State.OpenTasks)
	}
	if !d.Capabilities().ReportsOpenTasks {
		t.Error("a driver with both roots declares reportsOpenTasks")
	}
	if New("testbox", withExec(r.mux.exec), WithRecordRoot(r.records)).Capabilities().ReportsOpenTasks {
		t.Error("without the per-process record nothing can be told: must not declare it")
	}
}
