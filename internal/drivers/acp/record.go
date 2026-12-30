package acp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/keeper"
	"github.com/futurelastic/muster/internal/logtext"
)

// The record of a session is its journal (ADR 805 § 3). The view marks where each
// entry is, and a mark holds none of its text: a page reads that from the
// journal's files (turns.go). The marks are a fold of the frames like the rest of
// the view, so a restart of the service cannot change them.
//
// Two things the protocol does not say are decided here. It marks no end of a
// message, so one is whole when something else begins: a new tool call, a plan,
// the end of the turn or of the agent. And a session/load sends the whole
// conversation again, which the journal holds as it holds everything else: what
// lies between that request and its answer is not the record's (muster #895).

// ---- the marks --------------------------------------------------------------------

type markKind uint8

const (
	// markPrompt is a message the service wrote: the user's turn.
	markPrompt markKind = iota
	// markText is a message of the agent's own: the turns are exactly these.
	markText
	markThought
	markPlan
	// markEnded is a turn that did not end as it should.
	markEnded
	// markCall is a tool call under way, markResult one that is over.
	markCall
	markResult
)

// overKind says why a call with no result is over.
type overKind uint8

const (
	overTurn overKind = iota + 1
	overServer
)

// place is where an entry is: its frame, and which one of that frame.
type place struct {
	seq uint64
	n   int
}

func (p place) before(o place) bool { return p.seq < o.seq || p.seq == o.seq && p.n < o.n }

// mark says that there is an entry.
type mark struct {
	place
	// stamp is the time of the frame of its place, which a cursor keeps: a frame's
	// number can be given again after a power cut. at is the entry's own time.
	stamp, at time.Time
	kind      markKind
	// from and to are the first and the last frame that hold it.
	from, to uint64
	// key is the message's or the call's id, as the agent gave it.
	key string
	// begin is, for a call's result and for a call's entry made again, the frame
	// of the mark the call was first made an entry with, 0 when there was none.
	// over is set when it never had a result.
	begin uint64
	over  overKind
	// why and cause are, for a turn that ended badly, the service's own words.
	why, cause string
}

// The bounds of what an agent can make the view hold.
const (
	maxOpenMessages = 8
	maxOpenCalls    = 256
	// maxIDBytes bounds an id and a tool's name.
	maxIDBytes = 256
)

// promptLine is a message that was given to the keeper and is not yet known to
// have been written.
type promptLine struct {
	From uint64    `json:"from"`
	At   time.Time `json:"at"`
}

// openMessage is a message of the agent's that may still get more.
type openMessage struct {
	Kind markKind  `json:"kind,omitempty"`
	ID   string    `json:"id,omitempty"`
	From uint64    `json:"from"`
	Last uint64    `json:"last"`
	At   time.Time `json:"at"`
}

// openCall is a tool call that has no result yet. Shown is the frame of its mark,
// 0 while it has none.
type openCall struct {
	ID    string    `json:"id"`
	From  uint64    `json:"from"`
	Last  uint64    `json:"last"`
	Shown uint64    `json:"shown,omitempty"`
	At    time.Time `json:"at"`
}

// entryID bounds an id from the agent. A long one is its digest, so that two
// stay two.
func entryID(id string) string {
	if len(id) <= maxIDBytes {
		return id
	}
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:])
}

func (v *view) mark(m mark) {
	m.place, m.stamp = place{v.Seq, len(v.marks)}, v.at
	v.marks = append(v.marks, m)
}

// written marks the message that waited to be known as written.
func (v *view) written() {
	p := v.Pending
	if p == nil {
		return
	}
	v.Pending = nil
	v.mark(mark{kind: markPrompt, at: p.At, from: p.From, to: p.From})
}

// settle closes the agent's open messages: something else has begun.
func (v *view) settle() {
	for _, m := range v.Open {
		v.message(m)
	}
	v.Open = nil
}

func (v *view) message(m openMessage) {
	v.mark(mark{kind: m.Kind, at: m.At, from: m.From, to: m.Last, key: m.ID})
}

// chunk takes one piece of a message. Pieces are joined by the message's id, and
// by their kind where the agent gives none.
func (v *view) chunk(kind markKind, id string) {
	id = entryID(id)
	for i := range v.Open {
		if m := &v.Open[i]; m.Kind == kind && m.ID == id {
			m.Last = v.Seq
			return
		}
	}
	if len(v.Open) == maxOpenMessages {
		v.message(v.Open[0])
		v.Open = slices.Delete(v.Open, 0, 1)
	}
	v.Open = append(v.Open, openMessage{Kind: kind, ID: id, From: v.Seq, Last: v.Seq, At: v.at})
}

// call takes a notice of a tool call: the one that announces it, or one of what
// became of it. A call that says it waits to run is an entry at its next notice,
// which is where an agent says what it was given (measured).
func (v *view) call(announces bool, id, status string) {
	if id == "" {
		return
	}
	id = entryID(id)
	i := slices.IndexFunc(v.OpenCalls, func(c openCall) bool { return c.ID == id })
	over := status == "completed" || status == "failed"
	if i < 0 {
		if !announces {
			return // of a call that is over, or that was never announced
		}
		v.settle()
		if len(v.OpenCalls) == maxOpenCalls {
			v.closeCall(v.OpenCalls[0], overTurn)
			v.OpenCalls = slices.Delete(v.OpenCalls, 0, 1)
		}
		v.OpenCalls = append(v.OpenCalls, openCall{ID: id, From: v.Seq, At: v.at})
		i = len(v.OpenCalls) - 1
	}
	c := &v.OpenCalls[i]
	c.Last = v.Seq
	switch {
	case over:
		v.mark(mark{kind: markResult, at: c.At, from: c.From, to: v.Seq, key: c.ID, begin: c.Shown})
		v.OpenCalls = slices.Delete(v.OpenCalls, i, i+1)
	case c.Shown == 0 && status != "pending":
		v.show(c)
	}
}

// show marks a call that is under way.
func (v *view) show(c *openCall) {
	c.Shown = v.Seq
	v.mark(mark{kind: markCall, at: c.At, from: c.From, to: v.Seq, key: c.ID})
}

// asked takes a request for permission into the call it is about, which says of
// the call what no notice may have said yet: a call that was waiting is shown,
// and one that is an entry already is made one again, up to the request.
func (v *view) asked(params json.RawMessage) {
	var p struct {
		SessionID string `json:"sessionId"`
		ToolCall  struct {
			ID string `json:"toolCallId"`
		} `json:"toolCall"`
	}
	if json.Unmarshal(params, &p) != nil || p.SessionID != v.Session {
		return
	}
	id := entryID(p.ToolCall.ID)
	for i := range v.OpenCalls {
		c := &v.OpenCalls[i]
		if c.ID != id {
			continue
		}
		c.Last = v.Seq // and so a result that is made with no further notice holds it
		if c.Shown == 0 {
			v.written()
			v.show(c)
		} else {
			v.mark(mark{kind: markCall, at: c.At, from: c.From, to: v.Seq, key: c.ID, begin: c.Shown})
		}
	}
}

func (v *view) closeCall(c openCall, how overKind) {
	v.mark(mark{kind: markResult, at: c.At, from: c.From, to: c.Last, key: c.ID, begin: c.Shown, over: how})
}

// closeCalls closes what a turn, or a server, leaves open.
func (v *view) closeCalls(how overKind) {
	for _, c := range v.OpenCalls {
		v.closeCall(c, how)
	}
	v.OpenCalls = nil
}

// markEnded says in the record that a turn did not end as it should.
func (v *view) markEnded(how *turnEnd) {
	if how != nil {
		v.mark(mark{kind: markEnded, at: v.at, from: v.Seq, to: v.Seq, why: how.Reason, cause: how.cause})
	}
}

// ---- the index ------------------------------------------------------------------

// index is every mark of a session's journal, in order. It is made when somebody
// reads for the first time, and goes on with the view from there.
type index struct {
	marks []mark // only added to at the end and taken from at the front
	// through is the newest frame it knows of, and floor the newest that is gone.
	through, floor uint64
	// filled is set once the older marks are in. Until then nothing reads the
	// index, and what it holds is only the end of a turn, which is not cut off.
	filled bool
}

// take adds the marks of a newer frame. A new keeper run gives the older ones
// again.
func (x *index) take(marks []mark) {
	if len(marks) > 0 && marks[0].seq > x.through {
		x.marks, x.through = append(x.marks, marks...), marks[0].seq
		x.wholeTurns()
	}
}

// fill puts the marks of the frames up to through before those that came
// meanwhile.
func (x *index) fill(older []mark, through uint64) {
	for _, m := range x.marks {
		if m.seq > through {
			older = append(older, m)
		}
	}
	x.filled = true
	if x.marks, x.through = older, through; len(older) > 0 {
		x.through = max(through, older[len(older)-1].seq)
	}
	x.wholeTurns()
}

// drop forgets the frames up to floor.
func (x *index) drop(floor uint64) {
	x.floor = max(x.floor, floor)
	x.wholeTurns()
}

// wholeTurns leaves out, once records are gone, all before the first turn that is
// there whole: the journal's bound cuts in the middle of one (ADR 890 § 6).
func (x *index) wholeTurns() {
	if x.floor == 0 || !x.filled {
		return
	}
	for len(x.marks) > 0 && (x.marks[0].kind != markPrompt || x.marks[0].from <= x.floor) {
		x.marks = x.marks[1:]
	}
}

// olderMarks folds the journal from its beginning, for its marks alone.
func olderMarks(sessionID string, read func(each func(keeper.Record) error) (floor uint64, err error)) (marks []mark, through, floor uint64, err error) {
	v := &view{Session: sessionID}
	floor, err = read(func(r keeper.Record) error {
		v.apply(r.Head, r.Body)
		marks = append(marks, v.marks...)
		return nil
	})
	return marks, v.Seq, floor, err
}

func (d *Driver) journalOf(s *session) string { return filepath.Join(d.sessionDir(s.key), keeperName) }

// indexed gives the session's index, and makes it if there is none. The frames
// come in meanwhile, and their marks are added to it.
func (d *Driver) indexed(ctx context.Context, s *session) (*index, error) {
	s.indexing.Lock()
	defer s.indexing.Unlock()
	s.mu.Lock()
	x, there, id := s.index, s.index != nil, s.rec.ID
	if !there {
		x = &index{}
		s.index = x
	}
	s.mu.Unlock()
	if there {
		return x, nil
	}
	marks, through, floor, err := olderMarks(id, func(each func(keeper.Record) error) (uint64, error) {
		return keeper.ReadJournal(d.journalOf(s), 1, math.MaxUint64, func(r keeper.Record) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			return each(r)
		})
	})
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		if s.index == x {
			s.index = nil
		}
		return nil, err
	}
	x.fill(marks, through)
	x.drop(floor)
	return x, nil
}

// reread forgets the index: the journal may hold what the view was not given, as
// when a link ends or the agent is stopped. The next read makes it anew.
func (s *session) reread() {
	s.mu.Lock()
	s.index = nil
	s.mu.Unlock()
}

// ---- what a frame holds -----------------------------------------------------------

// entry is one item of the record. Nothing of it is cut yet.
type entry struct {
	// id is the message's own id, for one of a caller, and parts what it is made
	// of.
	id    string
	parts int
	msg   fleet.RecordMessage
}

// building is an entry as the frames of its mark are read.
type building struct {
	mark
	found bool
	text  strings.Builder
	parts int
	id    string
	// name, kind, input, result and status are of a tool call. input is what the
	// newest notice that says one said, and every that of all notices and
	// requests joined, which is what a question about the call shows.
	name, kindOfTool, result, status string
	input, every                     json.RawMessage
	// asked: a permission was asked for the call, in the entry's frames.
	asked bool
	// extra is how much more than a page a continuation read needs to keep
	// collecting (muster #1019); zero is today's bound.
	extra int
}

// add appends a piece to the text, and stops once there is more than a page
// shows, or more than a continuation read needs past the page (muster #1019).
func (b *building) add(piece string) {
	limit := fleet.MaxRecordFieldBytes + b.extra
	if b.text.Len() <= limit {
		b.text.WriteString(piece)
	}
}

// line is what a page needs of a line of the journal.
type line struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params struct {
		SessionID string `json:"sessionId"`
		// Prompt is read for the service's own line only: an agent's notice has to
		// parse here as it did in the view, whatever else it holds.
		Prompt json.RawMessage `json:"prompt"`
		Update updateOf        `json:"update"`
		// ToolCall is read of a request for permission only.
		ToolCall json.RawMessage `json:"toolCall"`
	} `json:"params"`
}

type block struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// updateOf is a notice of a session, as far as the record reads it.
type updateOf struct {
	Kind      string          `json:"sessionUpdate"`
	MessageID string          `json:"messageId"`
	CallID    string          `json:"toolCallId"`
	Title     string          `json:"title"`
	ToolKind  string          `json:"kind"`
	Status    string          `json:"status"`
	RawInput  json.RawMessage `json:"rawInput"`
	// Content is one block for a message and a list for a tool call.
	Content json.RawMessage `json:"content"`
	Entries []struct {
		Content string `json:"content"`
		Status  string `json:"status"`
	} `json:"entries"`
	Used int64 `json:"used"`
	Size int64 `json:"size"`
}

// said is the text of a message's piece, "" for one that is no text.
func (u updateOf) said() string {
	var b block
	if json.Unmarshal(u.Content, &b) != nil || b.Type != "text" {
		return ""
	}
	return b.Text
}

// output is the text a tool call's notice gives as its result, and whether it
// gives one. A later one takes the place of an earlier one.
func (u updateOf) output() (string, bool) {
	var parts []struct {
		Type    string `json:"type"`
		Content block  `json:"content"`
	}
	if json.Unmarshal(u.Content, &parts) != nil {
		return "", false
	}
	var texts []string
	for _, p := range parts {
		if p.Type == "content" && p.Content.Type == "text" && p.Content.Text != "" {
			texts = append(texts, p.Content.Text)
		}
	}
	return strings.Join(texts, "\n"), len(texts) > 0
}

func (u updateOf) plan() string {
	var out []string
	for _, e := range u.Entries {
		if e.Content != "" {
			status := e.Status
			if status == "" {
				status = "pending"
			}
			out = append(out, fmt.Sprintf("- [%s] %s", status, e.Content))
		}
	}
	return strings.Join(out, "\n")
}

// messageKinds are the notices that are a piece of a message of the agent's. A
// piece of the user's is not one: the service's own line says what was sent.
var messageKinds = map[string]markKind{"agent_message_chunk": markText, "agent_thought_chunk": markThought}

// heard takes what one frame of the entry's range holds.
func (b *building) heard(seq uint64, kind, sessionID string, l *line) {
	if b.kind == markPrompt {
		if kind != frameIn || seq != b.from || l.Method != "session/prompt" {
			return
		}
		var parts []block
		if json.Unmarshal(l.Params.Prompt, &parts) != nil {
			return
		}
		var texts []string
		for _, part := range parts {
			if part.Type == "text" {
				texts = append(texts, part.Text)
			}
		}
		b.found, b.parts, b.id = true, len(parts), string(l.ID)
		b.text.WriteString(strings.Join(texts, "\n\n"))
		return
	}
	if kind != frameOut || l.Params.SessionID != sessionID {
		return
	}
	if l.Method == requestPermission && (b.kind == markCall || b.kind == markResult) {
		var c toolCall
		_ = json.Unmarshal(l.Params.ToolCall, &c) // as the question reads it (requested)
		if entryID(c.ID) == b.key {
			b.asked = true
			b.given(c.Input)
		}
		return
	}
	u := l.Params.Update
	if l.Method != "session/update" {
		return
	}
	switch b.kind {
	case markText, markThought:
		if k, ok := messageKinds[u.Kind]; ok && k == b.kind && entryID(u.MessageID) == b.key {
			b.found = true
			b.add(u.said())
		}
	case markPlan:
		if u.Kind == "plan" && seq == b.from {
			b.found = true
			b.add(u.plan())
		}
	case markCall, markResult:
		if (u.Kind != "tool_call" && u.Kind != "tool_call_update") || entryID(u.CallID) != b.key {
			return
		}
		b.found = true
		if b.name == "" {
			b.name = u.Title
		}
		if b.kindOfTool == "" {
			b.kindOfTool = u.ToolKind
		}
		if said := b.given(u.RawInput); said != nil {
			b.input = said
		}
		if out, ok := u.output(); ok {
			b.result = out
		}
		if u.Status != "" {
			b.status = u.Status
		}
	}
}

// given takes what a notice, or a request for permission, says of a call's
// input, and returns it. An input of nothing says nothing, and is nil.
func (b *building) given(input json.RawMessage) json.RawMessage {
	switch string(bytes.TrimSpace(input)) {
	case "", "null", "{}":
		return nil
	}
	b.every = joinedInput(b.every, input)
	return slices.Clone(input)
}

// joinedInput is old with what newer says over it. An agent repeats only some of
// an input's fields, so they are joined as the question's are (callText.with).
// Where newer says every field again it is kept as the agent wrote it, and it
// takes old's place where the two cannot be joined: one is no object, or both
// together are too long.
func joinedInput(old, newer json.RawMessage) json.RawMessage {
	var was, is map[string]json.RawMessage
	if len(old) > 0 && json.Unmarshal(old, &was) == nil && json.Unmarshal(newer, &is) == nil && was != nil && is != nil {
		said := len(is)
		for name, value := range was {
			if _, again := is[name]; !again {
				is[name] = value
			}
		}
		if len(is) > said {
			if raw := encode(is); len(raw) > 0 && len(raw) <= fieldsMax {
				return raw
			}
		}
	}
	return slices.Clone(newer)
}

const (
	droppedText = "Earlier entries of this session are gone: its journal reached its size limit."
	turnOver    = "The turn ended before the call did."
	serverOver  = "The agent stopped before the call ended."
)

// done is the entry, once every frame of it was read.
func (b *building) done() entry {
	m := fleet.RecordMessage{At: b.at, Kind: fleet.RecordKindText, Role: fleet.RecordRoleAssistant, Text: b.text.String()}
	switch b.kind {
	case markPrompt:
		m.Role = fleet.RecordRoleUser
	case markThought:
		m.Kind = fleet.RecordKindReasoning
	case markEnded:
		m.Kind, m.Text, m.Error = fleet.RecordKindSystem, b.why, b.cause
	case markCall, markResult:
		name := b.name
		if name == "" {
			name = b.kindOfTool
		}
		if name == "" {
			name = "unknown"
		}
		if len(name) > maxIDBytes {
			end := maxIDBytes
			for end > 0 && !utf8.RuneStart(name[end]) {
				end--
			}
			name = name[:end]
		}
		input := b.input
		if b.asked {
			input = b.every
		}
		tool := &fleet.RecordTool{ID: b.key, Name: name, Input: input, Status: fleet.RecordToolRunning}
		if b.kind == markResult {
			tool.Result, tool.Status = b.result, fleet.RecordToolError
			switch {
			case b.over == overTurn:
				tool.Result = turnOver
			case b.over == overServer:
				tool.Result = serverOver
			case b.status == "completed":
				tool.Status = fleet.RecordToolCompleted
			}
		}
		m.Kind, m.Text, m.Tool = fleet.RecordKindTool, "", tool
	}
	return entry{id: b.id, parts: b.parts, msg: m}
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
	m.Tool = &tool
	return m
}

// ---- session.record --------------------------------------------------------------

// recordWindow is how long the growth of a record waits to be said, so that a
// burst is one event (muster #444).
const recordWindow = 250 * time.Millisecond

// grew takes the marks of a frame. The event needs no more than the newest one,
// so it reads nothing. What the journal held before the session was reached is
// said once, when it is. The caller has the session's lock.
func (d *Driver) grew(s *session, marks []mark) {
	if len(marks) > 0 {
		if s.index != nil {
			s.index.take(marks)
		}
		if last := marks[len(marks)-1]; last.seq > s.newest.seq {
			s.newest, s.unsaid = last, true
		}
	}
	if s.unsaid && !s.saying && !s.gone && s.rec.ID != "" && (s.up || s.view.Exited) {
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

// SetDeliveryLinks implements driver.DeliveryLinker. It is called before the
// driver takes a call; without it nothing is linked.
func (d *Driver) SetDeliveryLinks(l driver.DeliveryLinks) { d.links = l }

// link keeps which entry a call's message becomes, before it is written: the id
// of the request that carries it is the entry's, and no id is used twice in one
// journal. It returns what takes that back.
func (d *Driver) link(sessionID string, request int64, text, delivery string, labelled bool) (unlink func()) {
	if d.links == nil || delivery == "" {
		return func() {}
	}
	kept := d.links.PutLink(driver.DeliveryLink{Delivery: delivery, Runtime: d.runtime, Session: sessionID, Conversation: sessionID,
		TextSHA256: driver.LinkTextSHA256(text), Labelled: labelled, Written: d.now(), Message: strconv.FormatInt(request, 10)})
	return func() { d.links.RemoveLink(kept) }
}

// nameSenders marks the messages of callers in a page. One names its sender only
// while it holds exactly the text that was delivered: a mask can have changed
// what the journal has.
func (d *Driver) nameSenders(sessionID string, entries []entry) {
	if d.links == nil || !slices.ContainsFunc(entries, func(e entry) bool { return e.id != "" }) {
		return
	}
	links := map[string]driver.DeliveryLink{}
	for _, l := range d.links.Links(sessionID, "") {
		if l.Runtime == d.runtime && l.Message != "" {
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

// journalFailed says that the journal could not be read, or that there is no
// session any more to read it of.
func (d *Driver) journalFailed(s *session, ref fleet.SessionRef, err error) error {
	if d.find(ref.ID) != s {
		return d.noSession(ref)
	}
	d.logf("%s: a session's journal could not be read: %s", d.runtime, logtext.Text(bareCause(err), logMax))
	return d.fail(fleet.ErrorUnreachable, true, "the session's journal could not be read")
}
