package codex

import (
	"bytes"
	"encoding/json"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/keeper"
	"github.com/futurelastic/muster/internal/logtext"
)

// The record of a session (ADR 901 § 7) is its journal, read through the allow-list
// below. The view marks each frame that belongs in it, and a mark holds no text: a page
// reads its bodies from the journal's files (turns.go). The marks are a fold of the
// frames like the rest of the view, so a restart of the service cannot change them.

// ---- the allow-list ---------------------------------------------------------------

// entry is one item of the record, as one frame holds it. Nothing of it is cut yet.
type entry struct {
	thread, turn string
	kind         markKind
	// call is the item's id, for a tool. outlives: it can go on after its turn.
	call     string
	outlives bool
	// id is the message's own id, for one of a caller. parts counts all it is made of.
	id    string
	parts int
	msg   fleet.RecordMessage
}

const compactedText = "The conversation was compacted: a summary took the place of its earlier part."

// entryOf is the allow-list, and the only place that reads content: ok is false for
// whatever is not in it, also for an item of a shape this build does not know.
func entryOf(method string, params json.RawMessage) (e entry, ok bool) {
	if method == "hook/completed" {
		return blockedCall(params)
	}
	done := method == "item/completed"
	if !done && method != "item/started" {
		return e, false
	}
	var p struct {
		ThreadID string          `json:"threadId"`
		TurnID   string          `json:"turnId"`
		Item     json.RawMessage `json:"item"`
	}
	var it struct {
		Type     string `json:"type"`
		ID       string `json:"id"`
		ClientID string `json:"clientId"`
		Text     string `json:"text"`
		Status   string `json:"status"`
	}
	if json.Unmarshal(params, &p) != nil || json.Unmarshal(p.Item, &it) != nil || it.ID == "" {
		return e, false
	}
	e = entry{thread: p.ThreadID, turn: p.TurnID}
	say := func(kind fleet.RecordKind, role fleet.RecordRole, text string) (entry, bool) {
		e.msg = fleet.RecordMessage{Kind: kind, Role: role, Text: text}
		return e, done && text != ""
	}
	// A call is running until its item is completed, whatever that says of it.
	call := func(name string, input any, result string) (entry, bool) {
		raw, err := json.Marshal(input)
		if err != nil {
			return e, false
		}
		e.call = it.ID
		tool := &fleet.RecordTool{ID: it.ID, Name: name, Input: raw, Status: fleet.RecordToolRunning}
		e.msg = fleet.RecordMessage{Kind: fleet.RecordKindTool, Role: fleet.RecordRoleAssistant, Tool: tool}
		if e.kind = markCall; done {
			e.kind, tool.Result, tool.Status = markResult, result, fleet.RecordToolError
			if it.Status == "completed" {
				tool.Status = fleet.RecordToolCompleted
			}
		}
		return e, true
	}

	switch it.Type {
	case "userMessage":
		var m struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		}
		if json.Unmarshal(p.Item, &m) != nil {
			return e, false
		}
		var texts []string
		for _, c := range m.Content {
			if c.Type == "text" && c.Text != "" {
				texts = append(texts, c.Text)
			}
		}
		text := strings.Join(texts, "\n\n")
		if opensLikeTheProbe(text) { // the frame that names the probe's turn can be gone
			return e, false
		}
		e.id, e.parts = it.ClientID, len(m.Content)
		return say(fleet.RecordKindText, fleet.RecordRoleUser, text)
	case "agentMessage":
		e.kind = markAnswer
		return say(fleet.RecordKindText, fleet.RecordRoleAssistant, it.Text)
	case "plan":
		return say(fleet.RecordKindText, fleet.RecordRoleAssistant, it.Text)
	case "reasoning":
		var r struct {
			Summary []string `json:"summary"` // `content` is the raw reasoning, and stays out
		}
		if json.Unmarshal(p.Item, &r) != nil {
			return e, false
		}
		return say(fleet.RecordKindReasoning, fleet.RecordRoleAssistant, strings.Join(r.Summary, "\n\n"))
	case "contextCompaction":
		return say(fleet.RecordKindSummary, fleet.RecordRoleAssistant, compactedText)

	case "commandExecution":
		var c struct {
			Command string `json:"command"`
			Cwd     string `json:"cwd"`
			Output  string `json:"aggregatedOutput"`
		}
		if json.Unmarshal(p.Item, &c) != nil {
			return e, false
		}
		e.outlives = true
		return call("Bash", map[string]string{"command": c.Command, "cwd": c.Cwd}, declined(it.Status, c.Output))
	case "fileChange":
		var c struct {
			Changes json.RawMessage `json:"changes"`
		}
		if json.Unmarshal(p.Item, &c) != nil {
			return e, false
		}
		return call("apply_patch", map[string]json.RawMessage{"changes": c.Changes}, declined(it.Status, ""))
	case "mcpToolCall":
		var c struct {
			Server    string          `json:"server"`
			Tool      string          `json:"tool"`
			Arguments json.RawMessage `json:"arguments"`
			Result    *struct {
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(p.Item, &c) != nil {
			return e, false
		}
		var said []string
		if c.Result != nil {
			for _, part := range c.Result.Content {
				if part.Type == "text" {
					said = append(said, part.Text)
				}
			}
		}
		if c.Error != nil {
			said = append(said, c.Error.Message)
		}
		return call("mcp__"+c.Server+"__"+c.Tool, c.Arguments, strings.Join(said, "\n"))
	case "collabAgentToolCall":
		// What was asked of which sub-agent. What one answered is its own thread's.
		var c struct {
			Tool   string   `json:"tool"`
			Agents []string `json:"receiverThreadIds"`
			Prompt string   `json:"prompt"`
			Model  string   `json:"model"`
		}
		if json.Unmarshal(p.Item, &c) != nil || c.Tool == "" {
			return e, false
		}
		return call(c.Tool, struct {
			Agents []string `json:"agents,omitempty"`
			Prompt string   `json:"prompt,omitempty"`
			Model  string   `json:"model,omitempty"`
		}{c.Agents, c.Prompt, c.Model}, "")
	case "subAgentActivity":
		var c struct {
			Kind  string `json:"kind"`
			Agent string `json:"agentThreadId"`
			Path  string `json:"agentPath"`
			Model string `json:"model"`
		}
		if json.Unmarshal(p.Item, &c) != nil {
			return e, false
		}
		it.Status = "completed" // it has none: it says what has happened
		return call("subAgentActivity", struct {
			Activity string `json:"activity"`
			Agent    string `json:"agent"`
			Path     string `json:"path,omitempty"`
			Model    string `json:"model,omitempty"`
		}{c.Kind, c.Agent, c.Path, c.Model}, "")
	}
	return e, false
}

func declined(status, result string) string {
	if status == "declined" && result == "" {
		return "The call was not approved, and it was not made."
	}
	return result
}

// blockedCall is a tool call that a hook refused before it began. The server makes no
// item of it, so what is known is its id, at the end of the run's, and the reason. The
// notice does not name the tool.
func blockedCall(params json.RawMessage) (e entry, ok bool) {
	var p struct {
		ThreadID string `json:"threadId"`
		TurnID   string `json:"turnId"`
		Run      struct {
			ID      string `json:"id"`
			Event   string `json:"eventName"`
			Status  string `json:"status"`
			Entries []struct {
				Text string `json:"text"`
			} `json:"entries"`
		} `json:"run"`
	}
	if json.Unmarshal(params, &p) != nil || p.Run.Event != "preToolUse" || p.Run.Status != "blocked" {
		return e, false
	}
	var why []string
	for _, said := range p.Run.Entries {
		why = append(why, said.Text)
	}
	id := p.Run.ID[strings.LastIndex(p.Run.ID, ":")+1:]
	return entry{thread: p.ThreadID, turn: p.TurnID, kind: markEntry, call: id,
		msg: fleet.RecordMessage{Kind: fleet.RecordKindTool, Role: fleet.RecordRoleAssistant,
			Tool: &fleet.RecordTool{ID: id, Name: "unknown", Result: strings.Join(why, "\n"), Status: fleet.RecordToolError}}}, id != ""
}

// shorten bounds one field of an entry, between two characters.
func shorten(text string) (string, bool) {
	if len(text) <= fleet.MaxRecordFieldBytes {
		return text, false
	}
	end := fleet.MaxRecordFieldBytes
	for end > 0 && !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end], true
}

// bounded is the entry as a page has it.
func (e entry) bounded() fleet.RecordMessage {
	m := e.msg
	m.Text, m.Truncated = shorten(m.Text)
	if m.Tool == nil {
		return m
	}
	tool := *m.Tool
	var short bool
	tool.Result, short = shorten(tool.Result)
	m.Truncated = m.Truncated || short
	// An input that is too long is no JSON any more once it is cut, so it is a string.
	if text, short := shorten(string(tool.Input)); short {
		tool.Input, _ = json.Marshal(text)
		m.Truncated = true
	}
	if bytes.Equal(tool.Input, []byte("null")) {
		tool.Input = nil
	}
	m.Tool = &tool
	return m
}

// ---- the marks --------------------------------------------------------------------

type markKind uint8

const (
	// markEntry is an entry that its frame holds whole, and markAnswer one that is the
	// agent's own words: the turns are exactly these.
	markEntry markKind = iota
	markAnswer
	// markCall is a tool call that began, markResult one that ended.
	markCall
	markResult
	// A call that never ended is over with its turn, or with its server. Its frame is not
	// about the call.
	markTurnOver
	markServerOver
)

// place is where an entry is: its frame, and which one of that frame.
type place struct {
	seq uint64
	n   int
}

func (p place) before(o place) bool { return p.seq < o.seq || p.seq == o.seq && p.n < o.n }

// mark says that there is an entry, and nothing of what it holds.
type mark struct {
	place
	at   time.Time
	kind markKind
	// begin is the frame a call began in, for its end: 0 when that was not seen.
	begin uint64
}

// openCall is a call that has begun and not ended.
type openCall struct {
	Turn     string `json:"turn"`
	ID       string `json:"id"`
	Seq      uint64 `json:"seq"`
	Outlives bool   `json:"outlives,omitempty"`
}

func (v *view) mark(kind markKind, begin uint64) {
	v.learnt.marks = append(v.learnt.marks, mark{place: place{v.Seq, len(v.learnt.marks)}, at: v.learnt.at, kind: kind, begin: begin})
}

// recorded marks a notice that belongs in the record: of the session's own thread, and
// not of the probe.
func (v *view) recorded(method string, params json.RawMessage) {
	e, ok := entryOf(method, params)
	if !ok || e.thread == "" || e.thread != v.Thread || (e.turn != "" && e.turn == v.Probe) {
		return
	}
	var begin uint64
	open := slices.IndexFunc(v.Calls, func(c openCall) bool { return c.ID == e.call && c.Turn == e.turn })
	switch {
	case e.kind == markCall && open >= 0:
		return // said twice
	case e.kind == markCall:
		v.Calls = append(v.Calls, openCall{Turn: e.turn, ID: e.call, Seq: v.Seq, Outlives: e.outlives})
	case e.kind == markResult && open >= 0:
		begin = v.Calls[open].Seq
		v.keepCalls(func(c openCall) bool { return c.Seq != begin })
	}
	v.mark(e.kind, begin)
}

// keepCalls drops the open calls that are not to be kept.
func (v *view) keepCalls(keep func(openCall) bool) {
	var left []openCall // nil when there is none, as in a view that was saved
	for _, c := range v.Calls {
		if keep(c) {
			left = append(left, c)
		}
	}
	v.Calls = left
}

// callsOver closes what a turn leaves open. A command can outlive its turn.
func (v *view) callsOver(turn string) {
	v.keepCalls(func(c openCall) bool {
		if c.Turn == turn && !c.Outlives {
			v.mark(markTurnOver, c.Seq)
			return false
		}
		return true
	})
}

// allCallsOver closes what the server leaves open when it ends.
func (v *view) allCallsOver() {
	for _, c := range v.Calls {
		v.mark(markServerOver, c.Seq)
	}
	v.Calls = nil
}

// ---- the index ------------------------------------------------------------------

// index is every mark of a session's journal, in order. It is made when somebody reads
// for the first time, and goes on with the view from there.
type index struct {
	marks []mark // only added to at the end and taken from at the front
	// through is the newest frame it knows of, and floor the newest that is gone.
	through, floor uint64
}

// take adds the marks of a newer frame. A new keeper run gives the older ones again.
func (x *index) take(marks []mark) {
	if len(marks) > 0 && marks[0].seq > x.through {
		x.marks, x.through = append(x.marks, marks...), marks[0].seq
	}
}

// fill puts the marks of the frames up to through before those that came meanwhile.
func (x *index) fill(older []mark, through uint64) {
	for _, m := range x.marks {
		if m.seq > through {
			older = append(older, m)
		}
	}
	if x.marks, x.through = older, through; len(older) > 0 {
		x.through = max(through, older[len(older)-1].seq)
	}
}

// drop forgets the frames up to floor.
func (x *index) drop(floor uint64) {
	x.floor = max(x.floor, floor)
	for len(x.marks) > 0 && x.marks[0].seq <= x.floor {
		x.marks = x.marks[1:]
	}
}

// olderMarks folds the journal from its beginning, for its marks alone.
func olderMarks(thread string, read func(each func(keeper.Record) error) (floor uint64, err error)) (marks []mark, through, floor uint64, err error) {
	v := &view{Thread: thread}
	floor, err = read(func(r keeper.Record) error {
		marks = append(marks, v.apply(r.Head, r.Body).marks...)
		v.sent, v.patches = nil, nil // what became of a message is not asked here
		return nil
	})
	return marks, v.Seq, floor, err
}

func (d *Driver) journalOf(s *session) string { return filepath.Join(d.sessionDir(s.key), keeperName) }

// indexed sees to it that the session has its index. The frames come in meanwhile, and
// their marks are added to it.
func (d *Driver) indexed(s *session) error {
	s.indexing.Lock()
	defer s.indexing.Unlock()
	s.mu.Lock()
	thread, there := s.rec.ID, s.index != nil
	if !there {
		s.index = &index{}
	}
	s.mu.Unlock()
	if there {
		return nil
	}
	marks, through, floor, err := olderMarks(thread, func(each func(keeper.Record) error) (uint64, error) {
		return keeper.ReadJournal(d.journalOf(s), 1, math.MaxUint64, each)
	})
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		s.index = nil
		return err
	}
	s.index.fill(marks, through)
	s.index.drop(floor)
	return nil
}

// ---- session.record --------------------------------------------------------------

// recordWindow is how long the growth of a record waits to be said, so that a burst is
// one event (muster #444).
const recordWindow = 250 * time.Millisecond

// grew takes the marks of a frame. The event needs no more than the newest one, so it
// reads nothing. The caller has the session's lock.
func (d *Driver) grew(s *session, marks []mark) {
	if len(marks) > 0 {
		if s.index != nil {
			s.index.take(marks)
		}
		if last := marks[len(marks)-1]; last.seq > s.newest.seq {
			s.newest, s.unsaid = last, true
		}
	}
	// What the journal held before the link was made is said once, when all of it is read.
	if s.unsaid && !s.saying && (s.live || s.view.Exited) {
		s.saying = true
		time.AfterFunc(recordWindow, func() { d.sayRecord(s) })
	}
}

func (d *Driver) sayRecord(s *session) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.saying = false
	if s.gone || d.ctx.Err() != nil {
		return
	}
	s.unsaid = false
	started := s.rec.StartedAt
	d.announce(s.rec, fleet.EventSessionRecord, fleet.SessionRecordPayload{Ref: d.refTo(s.rec), StartedAt: &started,
		Cursor: cursorAt(tagRecord, s.rec, s.newest, 0)})
}

// ---- who sent a message ------------------------------------------------------------

// SetDeliveryLinks implements driver.DeliveryLinker. It is called before the driver
// takes a call; without it nothing is linked.
func (d *Driver) SetDeliveryLinks(l driver.DeliveryLinks) { d.links = l }

// link keeps which entry a call's message becomes, before it is written: the message's
// own id is the entry's. It returns what takes that back.
func (d *Driver) link(s *session, id string, m outgoing) (unlink func()) {
	if d.links == nil || m.delivery == "" {
		return func() {}
	}
	thread := s.record().ID
	kept := d.links.PutLink(driver.DeliveryLink{Delivery: m.delivery, Runtime: DefaultRuntime, Session: thread, Conversation: thread,
		TextSHA256: driver.LinkTextSHA256(m.text), Labelled: m.labelled, Written: d.now(), Message: id})
	return func() { d.links.RemoveLink(kept) }
}

// nameSenders marks the messages of callers in a page. One names its sender only while it
// holds exactly the text that was delivered: a mask can have changed what the journal has.
func (d *Driver) nameSenders(thread string, entries []entry) {
	if d.links == nil || !slices.ContainsFunc(entries, func(e entry) bool { return e.id != "" }) {
		return
	}
	links := map[string]driver.DeliveryLink{}
	for _, l := range d.links.Links(thread, "") {
		if l.Runtime == DefaultRuntime && l.Message != "" {
			links[l.Message] = l
		}
	}
	for i := range entries {
		e := &entries[i]
		l, linked := links[e.id]
		switch {
		case !linked:
		case e.parts != 1 || driver.LinkTextSHA256(e.msg.Text) != l.TextSHA256:
			e.msg.Sender = &fleet.RecordSender{Kind: fleet.SenderUnknown}
		default:
			e.msg.Delivery = l.Delivery
			if l.Labelled {
				e.msg.LabelLine, _, _ = strings.Cut(e.msg.Text, "\n")
			}
		}
	}
}

// journalFailed says that the journal could not be read, or that there is no session any
// more to read it of.
func (d *Driver) journalFailed(s *session, ref fleet.SessionRef, err error) error {
	if d.find(ref.ID) != s {
		return d.noSession(ref)
	}
	d.logf("codex: a session's journal could not be read: %s", logtext.Text(bareCause(err), logMax))
	return d.fail(fleet.ErrorUnreachable, true, "the session's journal could not be read")
}
