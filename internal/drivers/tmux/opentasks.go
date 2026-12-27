package tmux

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
)

// The background tasks a session has started and not heard back from, read from
// the runtime's own record (muster #963).
//
// # What the record says, measured on Claude Code 2.1.358
//
// A task starts with a tool result. The record carries the fact beside the text
// the model reads, in the row's `toolUseResult`:
//
//   - a shell command left in the background (asked for, moved by its timeout, or
//     by a person) names `backgroundTaskId`;
//   - a background agent or workflow names `status: async_launched` (or
//     `remote_launched`) with `agentId` or `taskId`;
//   - a finished agent sent another message names `resumedAgentId`;
//   - a monitor names `taskId` with its `timeoutMs`;
//   - an MCP call moved to the background has no field of its own. Its result is
//     the sentence `MCP tool "server/tool" is still running after …. It was moved
//     to the background as task <id>`, read only from the result of an `mcp__`
//     call and only at its start.
//
// It ends with a `<task-notification>` naming the id and a `<status>`. The row
// appears as a queue entry, then as a `user` row when the idle session is given
// it (or as an attachment when a busy one is). A successful `TaskStop` ends it
// with no notice at all. A monitor's progress is a notice with no status.
//
// Four things decide how it is read:
//
//   - A notice can be written before the row that starts its task, so what ended
//     is remembered, not only removed.
//   - An agent's `completed` notice can be interim: it says work of the agent's
//     own is still running, and the same id notifies again.
//   - A `/clear` moves the conversation to a new record, but its tasks run on and
//     their notices land in the new one. The new record names the old one in a
//     `derived-from` row, so the old one is read too.
//   - A task does not outlive its process: anything started before the running
//     process is gone.
//
// Absent beats a wrong "none": whatever cannot be read, or has not been read
// yet, is reported as not known.
const (
	// openTasksSyncMaxBytes is the most one read takes in line; a bigger first
	// read, or tail, runs in the background and the answer is "not known" until
	// it lands.
	openTasksSyncMaxBytes = 8 << 20
	// openTasksMax is the most tasks one record may hold open before the list is
	// not trusted.
	openTasksMax = 256
	// openTasksChainMax is the most records a run of /clear is followed back.
	openTasksChainMax = 16
	// openTasksCallsMax bounds the tool calls remembered while they await their
	// result.
	openTasksCallsMax = 4096
	// monitorExpirySlack is how long past its own timeout a monitor is still
	// listed, for its notice to arrive.
	monitorExpirySlack = 30 * time.Second
)

var (
	openTaskIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	// mcpMovedPattern matches the whole first line of a moved MCP call's result.
	mcpMovedPattern = regexp.MustCompile(`^MCP tool "[^"\n]+"[^\n]{0,1000}? to the background as task ([A-Za-z0-9_-]{1,64})\b`)
	// noticePattern takes a notice's leading tags, which the runtime writes: the
	// summary and result after them hold command text and output, and are never
	// searched.
	noticePattern = regexp.MustCompile(`^<task-notification>\s*<task-id>([A-Za-z0-9_-]{1,64})</task-id>\s*` +
		`(?:<tool-use-id>([^<]{0,128})</tool-use-id>\s*)?` +
		`(?:<(?:output-file|task-type)>[^<]*</(?:output-file|task-type)>\s*)*` +
		`<status>([a-z_]{1,32})</status>`)
)

// openTaskEndStatuses are the statuses of a notice that end a task. An unknown
// one leaves it listed.
var openTaskEndStatuses = []string{"completed", "failed", "killed", "stopped", "cancelled", "error"}

// noticeInterim marks a notice that says the agent will notify again.
const noticeInterim = "stopped with background work of its own still running"

// openTaskRow is the subset of a record line this reader decodes.
type openTaskRow struct {
	Type        string `json:"type"`
	Operation   string `json:"operation"`
	Timestamp   string `json:"timestamp"`
	IsSidechain bool   `json:"isSidechain"`
	// Content is a queue entry's text.
	Content json.RawMessage `json:"content"`
	Origin  struct {
		Kind string `json:"kind"`
	} `json:"origin"`
	Attachment struct {
		Type        string          `json:"type"`
		CommandMode string          `json:"commandMode"`
		Prompt      json.RawMessage `json:"prompt"`
	} `json:"attachment"`
	Message struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`
	ToolUseResult json.RawMessage `json:"toolUseResult"`
	// Sessions is a derived-from row's: where this conversation came from.
	Sessions []struct {
		ID  string `json:"id"`
		Via string `json:"via"`
	} `json:"sessions"`
}

type openTaskBlock struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Text      string          `json:"text"`
	ToolUseID string          `json:"tool_use_id"`
	IsError   bool            `json:"is_error"`
	Content   json.RawMessage `json:"content"`
}

// openTaskResult is the fields of a `toolUseResult` object that start or end a
// task.
type openTaskResult struct {
	BackgroundTaskID string `json:"backgroundTaskId"`
	Status           string `json:"status"`
	AgentID          string `json:"agentId"`
	ResumedAgentID   string `json:"resumedAgentId"`
	TaskID           string `json:"taskId"`
	StoppedTaskID    string `json:"task_id"`
	StoppedShellID   string `json:"shell_id"`
	TimeoutMs        int64  `json:"timeoutMs"`
	Persistent       bool   `json:"persistent"`
}

type openTaskEntry struct {
	kind    fleet.OpenTaskKind
	tool    string
	call    string // the tool_use id that started this run of it
	since   time.Time
	expires time.Time // zero: it does not expire by itself
}

// openTaskEnd is what is remembered of a notice or a stop.
type openTaskEnd struct {
	at   time.Time
	call string // the tool_use id the notice names; "" when it names none
}

// ends reports whether this ending is of the run entry started. Shell and MCP ids
// are never used twice; an agent id runs again, and then only a notice of that
// run, or one naming no call and not older than it, ends it.
func (e openTaskEnd) ends(entry openTaskEntry) bool {
	switch {
	case entry.kind != fleet.OpenTaskAgent:
		return true
	case e.call != "":
		return e.call == entry.call
	}
	return !e.at.Before(entry.since)
}

// openTaskMemo is what one record has said so far.
type openTaskMemo struct {
	offset int64 // bytes consumed, always on a line boundary
	// broken is that a line could not be taken in: the list cannot be trusted.
	broken bool
	calls  map[string]string // tool_use id -> tool name, awaiting its result
	moved  map[string]string // tool_use id of a moved MCP call -> its task id
	open   map[string]openTaskEntry
	ended  map[string][]openTaskEnd
	// parent is the conversation a /clear left for this one.
	parent string
}

func newOpenTaskMemo() *openTaskMemo {
	return &openTaskMemo{
		calls: map[string]string{},
		moved: map[string]string{},
		open:  map[string]openTaskEntry{},
		ended: map[string][]openTaskEnd{},
	}
}

func (m *openTaskMemo) clone() *openTaskMemo {
	c := *m
	c.calls, c.moved, c.open = maps.Clone(m.calls), maps.Clone(m.moved), maps.Clone(m.open)
	c.ended = make(map[string][]openTaskEnd, len(m.ended))
	for id, e := range m.ended {
		c.ended[id] = slices.Clone(e)
	}
	return &c
}

func (m *openTaskMemo) start(id string, e openTaskEntry) {
	if !openTaskIDPattern.MatchString(id) {
		return
	}
	for _, end := range m.ended[id] {
		// A notice written ahead of its start row names the same call, or the
		// id is one that never runs twice.
		if e.kind != fleet.OpenTaskAgent || end.call != "" && end.call == e.call {
			return
		}
	}
	m.open[id] = e
}

func (m *openTaskMemo) end(id string, end openTaskEnd) {
	if !openTaskIDPattern.MatchString(id) {
		return
	}
	m.ended[id] = append(m.ended[id], end)
	if e, ok := m.open[id]; ok && end.ends(e) {
		delete(m.open, id)
	}
}

// notice takes the text of a task notification.
func (m *openTaskMemo) notice(text string, at time.Time) {
	got := noticePattern.FindStringSubmatch(text)
	if got == nil || !slices.Contains(openTaskEndStatuses, got[3]) {
		return
	}
	if head, _, _ := strings.Cut(text, "<result>"); strings.Contains(head, noticeInterim) {
		return
	}
	m.end(got[1], openTaskEnd{at: at, call: got[2]})
}

// openTaskMarks is what a line must contain to be worth decoding.
var openTaskMarks = [][]byte{
	[]byte(`"tool_use"`), []byte(`"tool_result"`), []byte(`task-notification`), []byte(`"derived-from"`),
}

// feed consumes one record line.
func (m *openTaskMemo) feed(line []byte) {
	if !slices.ContainsFunc(openTaskMarks, func(mark []byte) bool { return bytes.Contains(line, mark) }) {
		return
	}
	var row openTaskRow
	// A field of an unexpected shape costs that field, not the row.
	var badType *json.UnmarshalTypeError
	if err := json.Unmarshal(line, &row); err != nil && !errors.As(err, &badType) {
		return
	}
	at, _ := time.Parse(time.RFC3339Nano, row.Timestamp)
	switch row.Type {
	case "derived-from":
		for _, s := range row.Sessions {
			// Only a /clear carries running tasks over: a compaction keeps the
			// file, and a subprocess is another process.
			if s.Via == "clear" {
				m.parent = s.ID
			}
		}
	case "queue-operation":
		var text string
		if row.Operation == "enqueue" && json.Unmarshal(row.Content, &text) == nil {
			m.notice(text, at)
		}
	case "attachment":
		var text string
		a := row.Attachment
		if a.Type == "queued_command" && a.CommandMode == "task-notification" && json.Unmarshal(a.Prompt, &text) == nil {
			m.notice(text, at)
		}
	case "assistant":
		if row.IsSidechain {
			return
		}
		var blocks []openTaskBlock
		if json.Unmarshal(row.Message.Content, &blocks) != nil {
			return
		}
		for _, b := range blocks {
			if b.Type != "tool_use" || b.ID == "" || len(b.Name) > 256 {
				continue
			}
			if len(m.calls) >= openTasksCallsMax {
				m.broken = true // a call not remembered could start work unseen
				continue
			}
			m.calls[b.ID] = b.Name
		}
	case "user":
		if row.IsSidechain {
			return
		}
		m.user(&row, at)
	}
}

func (m *openTaskMemo) user(row *openTaskRow, at time.Time) {
	var text string
	if json.Unmarshal(row.Message.Content, &text) == nil {
		if row.Origin.Kind == "task-notification" {
			m.notice(text, at)
		}
		return
	}
	var blocks []openTaskBlock
	if json.Unmarshal(row.Message.Content, &blocks) != nil {
		return
	}
	results := 0
	for _, b := range blocks {
		switch b.Type {
		case "text":
			if row.Origin.Kind == "task-notification" {
				m.notice(b.Text, at)
			}
		case "tool_result":
			results++
		}
	}
	for _, b := range blocks {
		if b.Type != "tool_result" {
			continue
		}
		name, known := m.calls[b.ToolUseID]
		delete(m.calls, b.ToolUseID)
		if id, ok := m.moved[b.ToolUseID]; ok && !mcpMovedPattern.MatchString(blockText(b.Content)) {
			// The call's own result arrived after all: no notice follows.
			delete(m.moved, b.ToolUseID)
			m.end(id, openTaskEnd{at: at})
			continue
		}
		if !known {
			continue
		}
		if strings.HasPrefix(name, "mcp__") {
			if got := mcpMovedPattern.FindStringSubmatch(blockText(b.Content)); got != nil && !b.IsError {
				m.moved[b.ToolUseID] = got[1]
				m.start(got[1], openTaskEntry{kind: fleet.OpenTaskMCP, tool: name, call: b.ToolUseID, since: at})
			}
			continue
		}
		// toolUseResult belongs to the row: with more than one result on it,
		// which it describes is not told.
		if b.IsError || results != 1 {
			continue
		}
		var res openTaskResult
		if json.Unmarshal(row.ToolUseResult, &res) != nil {
			continue
		}
		m.result(name, b.ToolUseID, res, at)
	}
}

// result reads what a built-in tool's structured result starts or stops.
func (m *openTaskMemo) result(name, call string, res openTaskResult, at time.Time) {
	entry := openTaskEntry{tool: name, call: call, since: at}
	switch {
	case name == "TaskStop" || name == "KillShell":
		for _, id := range []string{res.StoppedTaskID, res.StoppedShellID} {
			m.end(id, openTaskEnd{at: at, call: m.open[id].call}) // no id: a no-op
		}
	case res.BackgroundTaskID != "" && (name == "Bash" || name == "PowerShell"):
		entry.kind = fleet.OpenTaskShell
		m.start(res.BackgroundTaskID, entry)
	case name == "Monitor" && res.TaskID != "":
		entry.kind = fleet.OpenTaskShell
		if !res.Persistent && res.TimeoutMs > 0 {
			entry.expires = at.Add(time.Duration(res.TimeoutMs)*time.Millisecond + monitorExpirySlack)
		}
		m.start(res.TaskID, entry)
	case res.ResumedAgentID != "":
		entry.kind, entry.tool = fleet.OpenTaskAgent, "Agent"
		m.start(res.ResumedAgentID, entry)
	case res.Status == "async_launched" || res.Status == "remote_launched":
		entry.kind = fleet.OpenTaskAgent
		id := res.AgentID
		if id == "" {
			id = res.TaskID
		}
		m.start(id, entry)
	}
}

// blockText is a tool result's first text.
func blockText(content json.RawMessage) string {
	var s string
	if json.Unmarshal(content, &s) == nil {
		return s
	}
	var blocks []openTaskBlock
	if json.Unmarshal(content, &blocks) == nil {
		for _, b := range blocks {
			if b.Type == "text" {
				return b.Text
			}
		}
	}
	return ""
}

// advance reads the record from m.offset to its last complete line. ok is false
// when it cannot be read or is shorter than what was already consumed.
func (m *openTaskMemo) advance(path string) (ok bool) {
	f, err := openRecord(path)
	if err != nil {
		return false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() < m.offset {
		return false
	}
	r := bufio.NewReaderSize(io.NewSectionReader(f, m.offset, info.Size()-m.offset), 64<<10)
	for {
		line, n, complete, rerr := readBoundedLine(r, recordEntryLineLimit)
		if !complete {
			// A last line with no newline is the runtime mid-append.
			return rerr == nil || errors.Is(rerr, io.EOF)
		}
		m.offset += int64(n)
		if line == nil {
			m.broken = true
		} else {
			m.feed(line)
		}
	}
}

// openTaskReader holds the memo of every record tasks have been read from.
type openTaskReader struct {
	mu       sync.Mutex
	memos    map[string]*openTaskMemo
	scanning map[string]bool
}

// read answers a copy of what the record at path says, and false when that is not
// known: not yet read to its end, unreadable, or not to be trusted.
func (o *openTaskReader) read(path string) (*openTaskMemo, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.memos == nil {
		o.memos, o.scanning = map[string]*openTaskMemo{}, map[string]bool{}
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, false
	}
	m := o.memos[path]
	if m == nil || info.Size() < m.offset {
		// New to this process, or written anew.
		m = newOpenTaskMemo()
		delete(o.memos, path)
	}
	switch behind := info.Size() - m.offset; {
	case behind == 0:
	case behind > openTasksSyncMaxBytes:
		o.scanAsyncLocked(path, m.clone())
		return nil, false
	default:
		if !m.advance(path) {
			delete(o.memos, path)
			return nil, false
		}
	}
	o.memos[path] = m
	if m.broken || len(m.open) > openTasksMax {
		return nil, false
	}
	return m.clone(), true
}

func (o *openTaskReader) scanAsyncLocked(path string, m *openTaskMemo) {
	if o.scanning[path] {
		return
	}
	o.scanning[path] = true
	go func() {
		ok := m.advance(path)
		o.mu.Lock()
		defer o.mu.Unlock()
		delete(o.scanning, path)
		if ok {
			o.memos[path] = m
		}
	}()
}

// openTasksOf is the open tasks of the conversation, run by a process that
// started at runStart. nil is "not known"; an empty list is "none".
func (d *Driver) openTasksOf(cwd, conversation string, runStart, now time.Time) []fleet.OpenTask {
	var chain []*openTaskMemo // newest first
	seen := map[string]bool{}
	for id := conversation; id != ""; {
		path, ok := d.conversations.recordPathWithin(cwd, id)
		if !ok || seen[id] || len(chain) >= openTasksChainMax {
			return nil
		}
		seen[id] = true
		if len(chain) > 0 {
			// A predecessor. One never written held nothing: a /clear of a
			// conversation with no message names a file that does not exist. One
			// untouched since before the process started holds nothing running.
			info, err := os.Stat(path)
			if errors.Is(err, fs.ErrNotExist) || err == nil && info.ModTime().Before(runStart) {
				break
			}
		}
		m, ok := d.openTaskRecords.read(path)
		if !ok {
			return nil
		}
		chain = append(chain, m)
		id = m.parent
	}
	open := map[string]openTaskEntry{}
	for _, m := range slices.Backward(chain) {
		for id, e := range open {
			if slices.ContainsFunc(m.ended[id], func(end openTaskEnd) bool { return end.ends(e) }) {
				delete(open, id)
			}
		}
		maps.Copy(open, m.open)
	}
	out := []fleet.OpenTask{}
	for id, e := range open {
		if e.since.Before(runStart) || !e.expires.IsZero() && now.After(e.expires) {
			continue
		}
		out = append(out, fleet.OpenTask{ID: id, Kind: e.kind, Tool: e.tool, Since: e.since.UTC()})
	}
	slices.SortFunc(out, func(a, b fleet.OpenTask) int {
		if c := a.Since.Compare(b.Since); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out
}

// reportsOpenTasks is whether this driver can tell them at all: it needs the
// records, and the per-process record that says when the running process started.
func (d *Driver) reportsOpenTasks() bool {
	return d.conversations != nil && d.processSessionsRoot != ""
}

// fillOpenTasks sets state.openTasks on a single-session read (muster #963). It
// leaves it absent whenever the answer is not known.
func (d *Driver) fillOpenTasks(ctx context.Context, s *fleet.Session, rows []paneRow) {
	conv := s.Conversation
	if !d.reportsOpenTasks() || conv == nil || !conv.Known {
		return
	}
	row := rowOfSession(rows, s.ID)
	if row == nil || row.dead || row.pid <= 0 {
		return
	}
	runStart, ok := d.runStartOf(ctx, row, conv.ID)
	if !ok {
		return
	}
	s.State.OpenTasks = d.openTasksOf(row.cwd, conv.ID, runStart, d.now())
}

// runStartOf is when the process running the conversation started. It asks the
// operating system once per process: the answer is kept with the conversation.
func (d *Driver) runStartOf(ctx context.Context, row *paneRow, conversation string) (time.Time, bool) {
	key := conversationKey{pane: row.paneID, created: row.created}
	ref, startedAt, ok := d.conversations.remembered(key, row.pid)
	if ok && ref.ID == conversation {
		return startedAt, true
	}
	live, ok := d.liveProcessSessionOfRow(ctx, row)
	if !ok || live.sessionID != conversation || live.process.startedAt.IsZero() {
		return time.Time{}, false
	}
	// The listing that built this session left its answer in the memo.
	if held := d.conversations.held(key); held != nil && held.ID == conversation {
		d.conversations.noteStart(key, held, live.process)
	}
	return live.process.startedAt, true
}
