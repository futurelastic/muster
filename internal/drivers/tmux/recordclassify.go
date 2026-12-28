package tmux

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode"

	fleet "github.com/futurelastic/muster"
)

// The allow-list of the record route for this runtime (muster #442).
//
// # The boundary, and where it is enforced
//
// docs/adr/441-a-sessions-full-record-is-read-under-its-own-grant.md puts the
// boundary on what a record read may carry at the reader, and
// docs/adr/442-… lists what this reader now admits. This file is where the line is
// drawn, and nowhere downstream: the service, the relay and the wire type carry
// whatever classifyRecordLine returns without looking at it.
//
// One line of the runtime's file in, an ordered list of entries out:
//
//   - the agent's own prose, as `text`, by the SAME rules turns uses (assistantEntry,
//     turns.go): a line's text blocks are joined and sit where the first one was;
//   - the agent's reasoning, as `reasoning`, when it is written out (a redacted or
//     empty one is left out);
//   - a tool call (`tool_use`), as a call, and a tool result (`tool_result`), as a
//     result the scanner pairs with the call by exact id — any tool, never filtered
//     by name;
//   - what a person typed, under the allow-list humanTextEntry always had, now also
//     when the message carries images;
//   - a slash command a person sent, as a person's `text` reading `/name args`:
//     the runtime's markup around it is removed, not the message (muster #881);
//   - what a person typed while the agent was mid-turn and the runtime absorbed
//     into that turn, which it records as a `queued_command` attachment and never
//     as a user entry (muster #538), as a person's `text`;
//   - a compaction summary, as `summary`;
//   - an image, as an `image` carrying a reference, never its bytes;
//   - the runtime's own refusal — a usage limit or an API error — as a `system`
//     entry, role assistant, with the runtime's own category in Error and its
//     words in Text (muster #624). A synthetic entry that is NOT a refusal ("no
//     response requested") is not an error and stays out.
//
// Everything else — meta and hook output, every other attachment, queued
// placeholders, the runtime's other markup, a message from another session, an
// entry of a shape this code has not seen — is out. A field that does not have the shape this reader
// expects fails the whole line; a field it has never seen is not consulted, which
// is why each category it excludes is named. A line from the sub-task directory is
// classified by the same rules and carries its own scope (recScope).

// recordEntryLineLimit bounds one line of the record for this route. It is larger
// than the 1 MiB the other readers use because an image is stored inline, as
// base64, on the line that carries it, and a line the reader skips is a line whose
// tool result and images are lost with it. The page scan and the media read share
// it so a page never hands out a reference the media read cannot serve.
const recordEntryLineLimit = 16 << 20

// recEntryKind is what classifyRecordLine found at one place on a line.
type recEntryKind int

const (
	// recMessage is a finished message: text, reasoning, summary or image.
	recMessage recEntryKind = iota
	// recCall is a tool call, as the call alone: Tool.Status is running.
	recCall
	// recResult is a tool result, not yet attached to any call.
	recResult
)

// recResultData is what a tool result carried.
type recResultData struct {
	id        string
	text      string
	truncated bool
	isError   bool
}

// recEntry is one classified place on a line. A line yields them in the order of
// its blocks, and that order never depends on what other lines hold (the
// cursor's position inside a line counts entries, so it must not). An entry's
// TIME may: see sentAt.
type recEntry struct {
	kind recEntryKind
	msg  fleet.RecordMessage // recMessage, recCall
	res  recResultData       // recResult

	// mediaPath names the image block a recMessage of kind image was made from
	// ("c3" or "c3.r1"): where the media read finds it again.
	mediaPath string

	// sentAt is true for an entry whose line's own time is the moment the message
	// was SENT, not the moment it sits at in the record (an absorbed message, see
	// classifyQueued). classifyRecordLine cannot know the moment it was read, since
	// no field of that line holds it, so the scan replaces the entry's time with
	// the one the line's place in the file gives it (scanRecordSource, timeBefore).
	sentAt bool

	// id is the line's own uuid, or "" when the line carries none (muster #851):
	// one uuid is one message, however many rows repeat it.
	id string
}

// recScope says which file a line is read from, and so which lines belong to it.
type recScope struct {
	// conv is the conversation the file belongs to.
	conv string
	// parent is the id of the tool call that started the sub-task whose file this
	// is; empty for the conversation file. Every message from the file carries it.
	parent string
	// agent is the sub-task's id for a line from the sub-task directory, empty
	// for the conversation file itself.
	agent string
	// ref makes the media reference for an image block of a line; nil when the
	// caller only wants to classify.
	ref func(path string) string
	// links names the user messages this service delivered (muster #738); nil
	// when there are none, and for a sub-task's file.
	links *recLinks
}

// recEnvelope is the part of a line every kind shares. Fields whose content this
// reader never reads are decoded into types that do not keep it.
type recEnvelope struct {
	Type                      string `json:"type"`
	Timestamp                 string `json:"timestamp"`
	IsSidechain               bool   `json:"isSidechain"`
	IsMeta                    bool   `json:"isMeta"`
	IsCompactSummary          bool   `json:"isCompactSummary"`
	IsVisibleInTranscriptOnly bool   `json:"isVisibleInTranscriptOnly"`
	IsAPIErrorMessage         bool   `json:"isApiErrorMessage"`
	// Subtype and Content are what a `system` line carries at its top level: a
	// command the runtime ran itself (muster #881). Kept raw, so a line that
	// writes them in another shape is still read.
	Subtype       json.RawMessage `json:"subtype"`
	Content       json.RawMessage `json:"content"`
	Error         string          `json:"error"`
	AgentID       string          `json:"agentId"`
	SessionID     string          `json:"sessionId"`
	ToolUseResult recPresent      `json:"toolUseResult"`
	// UUID and SentAtMs are a line's own id and the time its message was sent,
	// what a delivery link names it by (muster #738). Kept raw: a line that
	// writes them in another shape is still read.
	UUID         json.RawMessage `json:"uuid"`
	SentAtMs     json.RawMessage `json:"sentAtMs"`
	Attachment   recAttachment   `json:"attachment"`
	Origin       json.RawMessage `json:"origin"`
	PromptSource string          `json:"promptSource"`
	Message      struct {
		Role    string     `json:"role"`
		Model   string     `json:"model"`
		Content recContent `json:"content"`
	} `json:"message"`
}

// recBlock is one content block. Everything a block might hold that is large and
// not wanted (an input is kept, a result's content is walked, an image's data is
// only measured) is typed so decoding it does not copy it.
type recBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Thinking  string          `json:"thinking"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	IsError   json.RawMessage `json:"is_error"`
	Content   recContent      `json:"content"`
	Source    recImage        `json:"source"`
}

// recPresent records that a field was there and not null, and nothing else: a
// tool's structured result can be megabytes and is never read.
type recPresent bool

func (p *recPresent) UnmarshalJSON(b []byte) error {
	t := bytes.TrimSpace(b)
	*p = recPresent(len(t) > 0 && !bytes.Equal(t, []byte("null")))
	return nil
}

// recContent is a message's content: a string, or a list of blocks. A value of any
// other shape, or a list whose blocks do not decode, leaves valid false and the
// line is dropped. It never fails the decode of the line it sits in, so a shape
// this reader cannot read costs one line's entries and not an error.
type recContent struct {
	valid  bool
	isStr  bool
	str    string
	blocks []recBlock
}

func (c *recContent) UnmarshalJSON(b []byte) error {
	t := bytes.TrimSpace(b)
	if len(t) == 0 {
		return nil
	}
	switch t[0] {
	case '"':
		if json.Unmarshal(t, &c.str) == nil {
			c.isStr, c.valid = true, true
		}
	case '[':
		if json.Unmarshal(t, &c.blocks) == nil {
			c.valid = true
		}
	}
	return nil
}

// recAttachment is an attachment line's `attachment`: only what the one kind this
// reader admits needs. It never fails a decode, so an attachment of any other
// shape costs that line and not an error.
type recAttachment struct {
	typ    string
	prompt string
	// promptOK is true when `prompt` was a string.
	promptOK bool
	// origin is the attachment's own origin kind ("human", "task-notification",
	// "peer"); originOK is false when the field was absent or had no kind.
	origin      string
	commandMode string
	// timestamp is the attachment's own time: when its message was sent.
	timestamp json.RawMessage
}

func (a *recAttachment) UnmarshalJSON(b []byte) error {
	var v struct {
		Type        json.RawMessage `json:"type"`
		Prompt      json.RawMessage `json:"prompt"`
		Origin      json.RawMessage `json:"origin"`
		CommandMode json.RawMessage `json:"commandMode"`
		Timestamp   json.RawMessage `json:"timestamp"`
	}
	if json.Unmarshal(b, &v) != nil {
		return nil
	}
	a.typ, a.commandMode, a.timestamp = rawString(v.Type), rawString(v.CommandMode), v.Timestamp
	a.promptOK = json.Unmarshal(v.Prompt, &a.prompt) == nil
	var origin struct {
		Kind string `json:"kind"`
	}
	if json.Unmarshal(v.Origin, &origin) == nil {
		a.origin = origin.Kind
	}
	return nil
}

// b64Head is the length of a base64 string and its first characters, which is all
// the page scan needs of an image: enough to check the type, not a copy of it.
type b64Head struct {
	ok   bool
	n    int
	head string
}

// b64HeadChars is how much of the data is kept: 24 characters decode to 18
// bytes, which is more than any signature http.DetectContentType reads for the
// types in fleet.RecordMediaTypes.
const b64HeadChars = 24

func (d *b64Head) UnmarshalJSON(b []byte) error {
	if len(b) < 2 || b[0] != '"' || b[len(b)-1] != '"' {
		return nil
	}
	body := b[1 : len(b)-1]
	if len(body) < b64HeadChars || bytes.IndexByte(body[:b64HeadChars], '\\') >= 0 {
		return nil
	}
	d.ok, d.n, d.head = true, len(body), string(body[:b64HeadChars])
	return nil
}

// recImage is an image block's `source`. It never fails a decode; a source of a
// shape that is not understood is simply not an admissible image.
type recImage struct {
	present bool
	typ     string
	media   string
	data    b64Head
}

func (im *recImage) UnmarshalJSON(b []byte) error {
	var v struct {
		Type      json.RawMessage `json:"type"`
		MediaType json.RawMessage `json:"media_type"`
		Data      b64Head         `json:"data"`
	}
	if json.Unmarshal(b, &v) != nil {
		return nil
	}
	im.present = true
	im.typ, im.media, im.data = rawString(v.Type), rawString(v.MediaType), v.Data
	return nil
}

func rawString(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return s
}

// admitImage reports whether an image block names an image this route can serve:
// inline base64, one of the media types, within the size cap, and starting with
// that type's signature. The media read checks the whole of it again.
func admitImage(im recImage) (string, bool) {
	if !im.present || im.typ != "base64" || !im.data.ok {
		return "", false
	}
	allowed := false
	for _, t := range fleet.RecordMediaTypes {
		if t == im.media {
			allowed = true
		}
	}
	if !allowed {
		return "", false
	}
	if size := im.data.n / 4 * 3; size <= 0 || size > fleet.MaxRecordMediaBytes {
		return "", false
	}
	head, err := base64.StdEncoding.DecodeString(im.data.head)
	if err != nil || http.DetectContentType(head) != im.media {
		return "", false
	}
	return im.media, true
}

// runtimeMarkupPrefixes open a user-typed entry that is not a person's message:
// the runtime recording a command's output, a bash-mode line, an injected
// reminder or hook output, or the note that a turn was interrupted. That is the
// runtime speaking in the user's voice, and not in this issue's shape. The
// `system` kind carries the runtime's own refusal (muster #624); it does not
// carry this markup. A slash command's own markup is not listed: the person sent
// what is inside it (see typedCommand).
var runtimeMarkupPrefixes = []string{
	"<local-command-",
	"<bash-",
	"<system-reminder>",
	"<user-prompt-submit-hook>",
	"[Request interrupted by user",
}

// typedCommand rebuilds "/name args" from an entry that is the runtime's markup
// for a slash command and nothing else (muster #881). ok is false for anything
// else: an entry that is not command markup, one with text outside its elements
// or an element this reader does not know, and a name without its leading slash,
// which is the model invoking a skill and not a person.
//
// The elements come in either order (#262). The arguments are the person's own
// words and may themselves hold a closing tag, so their element ends at the last
// one.
func typedCommand(entry string) (line string, ok bool) {
	rest := strings.TrimSpace(entry)
	if !isCommandMarkup(rest) {
		return "", false
	}
	var name, args string
next:
	for rest != "" {
		for _, element := range []string{"command-name", "command-message", "command-args"} {
			body, opened := strings.CutPrefix(rest, "<"+element+">")
			if !opened {
				continue
			}
			shut := "</" + element + ">"
			end := strings.Index(body, shut)
			if element == "command-args" {
				end = strings.LastIndex(body, shut)
			}
			if end < 0 {
				return "", false
			}
			switch element {
			case "command-name":
				name = strings.TrimSpace(body[:end])
			case "command-args":
				args = strings.TrimSpace(body[:end])
			}
			rest = strings.TrimSpace(body[end+len(shut):])
			continue next
		}
		return "", false
	}
	if len(name) < 2 || name[0] != '/' || strings.ContainsFunc(name, unicode.IsSpace) {
		return "", false
	}
	if args != "" {
		name += " " + args
	}
	return name, true
}

// classifyRecordLine classifies one line of one file. entries is empty for a line
// that is not part of the conversation, or whose shape cannot be classified with
// certainty; at is the line's own timestamp.
func classifyRecordLine(line []byte, sc recScope) (entries []recEntry, at time.Time) {
	entries, at, _ = classifyRecordLineQ(line, sc)
	return entries, at
}

// classifyRecordLineQ is classifyRecordLine and one more answer: queued is true
// when the line is a `queued_command` attachment of any origin, admitted or not.
// Such a line's own time is when its message was queued, not when it was written
// (see classifyQueued), so a reader that takes a line's time as the time of the
// file at that place must not take this one's.
func classifyRecordLineQ(line []byte, sc recScope) (entries []recEntry, at time.Time, queued bool) {
	var e recEnvelope
	if err := json.Unmarshal(line, &e); err != nil {
		return nil, time.Time{}, false
	}
	// Which lines a file may hold. The conversation file holds the conversation: a
	// sidechain line in it (an older runtime wrote sub-agents there) cannot be tied
	// to the call that started it, so it stays out. A sub-task file holds only its
	// own sub-task's lines.
	if sc.agent == "" {
		if e.IsSidechain {
			return nil, time.Time{}, false
		}
	} else if !e.IsSidechain || e.AgentID != sc.agent || (e.SessionID != "" && e.SessionID != sc.conv) {
		return nil, time.Time{}, false
	}
	if e.IsMeta {
		return nil, time.Time{}, false
	}
	ts, err := time.Parse(time.RFC3339Nano, e.Timestamp)
	if err != nil {
		return nil, time.Time{}, false
	}
	ts = ts.UTC()
	queued = e.Type == "attachment" && e.Attachment.typ == "queued_command"
	switch e.Type {
	case "assistant":
		entries = classifyAssistant(&e, ts)
	case "user":
		entries = classifyUser(&e, ts, sc)
	case "system":
		entries = classifyLocalCommand(&e, ts)
	case "attachment":
		entries = classifyQueued(&e, ts)
	}
	if id := rawString(e.UUID); id != "" {
		for i := range entries {
			entries[i].id = id
		}
	}
	if sc.links != nil && sc.agent == "" {
		sc.links.judge(&e, ts, entries)
	}
	return entries, ts, queued
}

// classifyAssistant: the agent speaking. The envelope rules are assistantEntry's.
func classifyAssistant(e *recEnvelope, ts time.Time) []recEntry {
	if e.Message.Role != "assistant" {
		return nil
	}
	// A refusal is the runtime speaking, not the agent (#624): the runtime
	// flags the line isApiErrorMessage, sets its own category in `error`, and
	// writes its own words as the content. It becomes a system entry rather
	// than being dropped.
	if e.IsAPIErrorMessage {
		return classifyRefusal(e, ts)
	}
	if e.Message.Model == "" || e.Message.Model == "<synthetic>" || !e.Message.Content.valid || e.Message.Content.isStr {
		return nil
	}
	model := e.Message.Model
	var (
		out     []recEntry
		textIdx = -1
		parts   []string
	)
	for _, b := range e.Message.Content.blocks {
		switch b.Type {
		case "text":
			if strings.TrimSpace(b.Text) == "" {
				continue
			}
			if textIdx < 0 {
				textIdx = len(out)
				out = append(out, recEntry{kind: recMessage, msg: fleet.RecordMessage{
					At: ts, Kind: fleet.RecordKindText, Role: fleet.RecordRoleAssistant, Model: model}})
			}
			parts = append(parts, b.Text)
		case "thinking":
			if strings.TrimSpace(b.Thinking) == "" {
				continue
			}
			text, truncated := capText(b.Thinking, fleet.MaxRecordFieldBytes)
			out = append(out, recEntry{kind: recMessage, msg: fleet.RecordMessage{
				At: ts, Kind: fleet.RecordKindReasoning, Role: fleet.RecordRoleAssistant,
				Text: text, Model: model, Truncated: truncated}})
		case "tool_use":
			if b.ID == "" || b.Name == "" || len(b.ID) > 256 {
				continue
			}
			input, truncated := recordToolInput(b.Input)
			out = append(out, recEntry{kind: recCall, msg: fleet.RecordMessage{
				At: ts, Kind: fleet.RecordKindTool, Role: fleet.RecordRoleAssistant, Model: model, Truncated: truncated,
				Tool: &fleet.RecordTool{ID: b.ID, Name: b.Name, Input: input, Status: fleet.RecordToolRunning}}})
		}
	}
	if textIdx >= 0 {
		text, truncated := capText(strings.Join(parts, "\n\n"), fleet.MaxRecordFieldBytes)
		out[textIdx].msg.Text, out[textIdx].msg.Truncated = text, truncated
	}
	return out
}

// classifyRefusal: the runtime's own report that it refused to serve a turn —
// a usage limit or an API error (muster #624). It is not the agent's prose, but
// the runtime does speak, so the entry is a `system` one with the runtime's own
// category in Error and its words in Text. The agent's `model` is not carried:
// the entry was composed by the runtime (`<synthetic>`), not by a model.
//
// This is reached only for a line the runtime flagged isApiErrorMessage, so a
// synthetic placeholder that is not an error ("no response requested") never
// gets here and stays dropped.
func classifyRefusal(e *recEnvelope, ts time.Time) []recEntry {
	words := refusalText(e.Message.Content)
	var resetsAt *time.Time
	if e.Error == "rate_limit" {
		// Read from the whole text, before it is capped (muster #623).
		if at, ok := resetTimeIn(words, ts, time.Local); ok {
			resetsAt = &at
		}
	}
	text, truncated := capText(words, fleet.MaxRecordFieldBytes)
	return []recEntry{{kind: recMessage, msg: fleet.RecordMessage{
		At: ts, Kind: fleet.RecordKindSystem, Role: fleet.RecordRoleAssistant,
		Text: text, Error: e.Error, ResetsAt: resetsAt, Truncated: truncated}}}
}

// refusalText is the runtime's own words in a refusal line. The runtime writes
// them as text blocks; a plain-string content, which the runtime has not been
// seen to use here, is read the same way rather than dropping the refusal.
func refusalText(c recContent) string {
	if !c.valid {
		return ""
	}
	if c.isStr {
		return c.str
	}
	var parts []string
	for _, b := range c.blocks {
		if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n\n")
}

// recordToolInput returns a call's input as the runtime recorded it, compacted.
// An input over the cap cannot be cut as JSON, so it becomes a JSON string of the
// leading part of its text, and the message says it was cut.
func recordToolInput(raw json.RawMessage) (json.RawMessage, bool) {
	if jsonAbsent(raw) {
		return nil, false
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		return nil, false
	}
	if buf.Len() <= fleet.MaxRecordFieldBytes {
		return json.RawMessage(buf.Bytes()), false
	}
	cut, _ := capText(buf.String(), fleet.MaxRecordFieldBytes)
	b, err := json.Marshal(cut)
	if err != nil {
		return nil, false
	}
	return b, true
}

// jsonAbsent reports whether a raw JSON field was missing or null.
func jsonAbsent(raw json.RawMessage) bool {
	s := strings.TrimSpace(string(raw))
	return s == "" || s == "null"
}

// classifyUser: a user-role line is a person's message, a tool's result, or a
// compaction summary, and nothing else.
func classifyUser(e *recEnvelope, ts time.Time, sc recScope) []recEntry {
	if e.Message.Role != "user" || !e.Message.Content.valid {
		return nil
	}
	c := e.Message.Content
	if e.IsCompactSummary {
		return classifySummary(e, ts)
	}
	if !c.isStr {
		results := 0
		for _, b := range c.blocks {
			if b.Type == "tool_result" {
				results++
			}
		}
		if results > 0 {
			// A tool's result is a user-role line. A line that mixes results with
			// anything else is not one this reader has seen.
			if results != len(c.blocks) {
				return nil
			}
			return classifyResults(c.blocks, ts, sc)
		}
	}
	return classifyHuman(e, ts, sc)
}

// classifySummary: the runtime's compaction summary. It is the model's text, so
// its role is assistant, though the runtime stores it as a user line.
func classifySummary(e *recEnvelope, ts time.Time) []recEntry {
	if bool(e.ToolUseResult) {
		return nil
	}
	c := e.Message.Content
	text := c.str
	if !c.isStr {
		parts := make([]string, 0, len(c.blocks))
		for _, b := range c.blocks {
			if b.Type != "text" {
				return nil
			}
			if strings.TrimSpace(b.Text) != "" {
				parts = append(parts, b.Text)
			}
		}
		text = strings.Join(parts, "\n\n")
	}
	if strings.TrimSpace(text) == "" {
		return nil
	}
	text, truncated := capText(text, fleet.MaxRecordFieldBytes)
	return []recEntry{{kind: recMessage, msg: fleet.RecordMessage{
		At: ts, Kind: fleet.RecordKindSummary, Role: fleet.RecordRoleAssistant, Text: text, Truncated: truncated}}}
}

// classifyResults: a line of tool results, in block order: the result, then any
// image the tool returned, whose role is the assistant's (the call was the
// assistant's).
func classifyResults(blocks []recBlock, ts time.Time, sc recScope) []recEntry {
	var out []recEntry
	for bi, b := range blocks {
		if b.ToolUseID == "" || len(b.ToolUseID) > 256 {
			return nil
		}
		res := recResultData{id: b.ToolUseID, isError: strings.TrimSpace(string(b.IsError)) == "true"}
		var images []recEntry
		if b.Content.valid {
			if b.Content.isStr {
				res.text = b.Content.str
			} else {
				var parts []string
				for ri, rb := range b.Content.blocks {
					switch rb.Type {
					case "text":
						if strings.TrimSpace(rb.Text) != "" {
							parts = append(parts, rb.Text)
						}
					case "image":
						path := fmt.Sprintf("c%d.r%d", bi, ri)
						if ent, ok := imageEntry(rb, path, fleet.RecordRoleAssistant, ts, sc); ok {
							images = append(images, ent)
						}
					}
				}
				res.text = strings.Join(parts, "\n\n")
			}
		}
		res.text, res.truncated = capText(res.text, fleet.MaxRecordFieldBytes)
		out = append(out, recEntry{kind: recResult, res: res})
		out = append(out, images...)
	}
	return out
}

// imageEntry makes the entry for an image block, or reports that it is not one
// this route can serve (the rest of its line is unaffected).
func imageEntry(b recBlock, path string, role fleet.RecordRole, ts time.Time, sc recScope) (recEntry, bool) {
	if _, ok := admitImage(b.Source); !ok {
		return recEntry{}, false
	}
	m := fleet.RecordMessage{At: ts, Kind: fleet.RecordKindImage, Role: role}
	if sc.ref != nil {
		m.Media = sc.ref(path)
	}
	return recEntry{kind: recMessage, msg: m, mediaPath: path}, true
}

// classifyQueued: a message a person sent while the agent was mid-turn (muster
// #538). The runtime queues it, and when the turn takes it in it writes one
// `attachment` line of type `queued_command` where the agent read it; no `user`
// line is written for it, so without this the person's own message is missing from
// their session's record while the agent's next reply answers it.
//
// What is admitted is exactly what a person typed: the attachment's origin is
// `human` and its mode is a plain prompt. Every other `queued_command` (the
// runtime's own task notifications, another session or a sub-agent's hand-back)
// and every other attachment kind stays out, as before. The prompt goes through
// the allow-list a user line's text does (humanText), so it carries the same
// relay prefix and the runtime-markup rule is the same.
//
// ONE ENTRY PER MESSAGE comes from the runtime, not from this reader: of the 431
// absorbed messages in the transcripts measured for #538 not one also has a user
// line (no shared uuid, delivery id or send time), and a message delivered while
// the agent was idle has only the user line. The two are disjoint, so there is no
// state to carry between lines. The one thing that looks like a repeat is a
// person or a peer sending the SAME TEXT twice; those are two messages, and
// de-duplicating on text would drop the second.
//
// ITS TIME is where the agent read it, not when it was sent. The line's own
// timestamp is the moment the message was queued, which can be minutes before the
// lines written just ahead of it, and the record is ordered by time (read
// backward by a key that starts with it). The line carries no other time, so the
// entry is flagged and the scan gives it the time of the line before it (see
// scanRecordSource, timeBefore); the message then sits between the entries
// around it, where the agent took it in.
func classifyQueued(e *recEnvelope, ts time.Time) []recEntry {
	a := e.Attachment
	if a.typ != "queued_command" || !a.promptOK || a.origin != "human" ||
		(a.commandMode != "" && a.commandMode != "prompt") {
		return nil
	}
	out := humanText(a.prompt, ts)
	if out == nil {
		return nil
	}
	out[0].sentAt = true
	return out
}

// classifyLocalCommand: a command the runtime runs itself (/rename, /context)
// writes no user line. It writes a `system`/`local_command` pair, an echo holding
// the command's markup and then its result (#187, localCommandLine). The command
// is served once, from the echo: the result's content is the command's output,
// which is not command markup and is never served. No other `system` line is
// admitted here.
func classifyLocalCommand(e *recEnvelope, ts time.Time) []recEntry {
	if rawString(e.Subtype) != "local_command" || !humanAuthored(e) {
		return nil
	}
	content := rawString(e.Content)
	if !isCommandMarkup(strings.TrimSpace(content)) {
		return nil
	}
	return humanText(content, ts)
}

// humanAuthored reports whether a line's own fields leave a person as its author.
func humanAuthored(e *recEnvelope) bool {
	// Anything shown only in the runtime's own viewer is not a person speaking to
	// this session, and a tool's structured result is recorded on a user line.
	if e.IsVisibleInTranscriptOnly || bool(e.ToolUseResult) {
		return false
	}
	// Another session or the runtime sending in is not a human typing; format 1
	// has no field to attribute it, so it stays out.
	if !jsonAbsent(e.Origin) {
		var origin struct {
			Kind string `json:"kind"`
		}
		if err := json.Unmarshal(e.Origin, &origin); err != nil || (origin.Kind != "" && origin.Kind != "human") {
			return false
		}
	}
	return e.PromptSource == "" || e.PromptSource == "typed" || e.PromptSource == "queued"
}

// classifyHuman is the allow-list for what a person typed. It admits only an entry
// the runtime wrote as a top-level user message, authored by a human at the
// keyboard (or queued there), whose content is text and images and nothing else.
func classifyHuman(e *recEnvelope, ts time.Time, sc recScope) []recEntry {
	if !humanAuthored(e) {
		return nil
	}
	c := e.Message.Content
	if c.isStr {
		return humanText(c.str, ts)
	}
	if len(c.blocks) == 0 {
		return nil
	}
	var (
		parts   []string
		textIdx = -1
		out     []recEntry
	)
	for bi, b := range c.blocks {
		switch b.Type {
		case "text":
			if strings.TrimSpace(b.Text) == "" {
				continue
			}
			if textIdx < 0 {
				textIdx = len(out)
				out = append(out, recEntry{kind: recMessage})
			}
			parts = append(parts, b.Text)
		case "image":
			if ent, ok := imageEntry(b, fmt.Sprintf("c%d", bi), fleet.RecordRoleUser, ts, sc); ok {
				out = append(out, ent)
			}
		default:
			// A document, an unknown block or anything else drops the whole entry:
			// a message that mixes text with another kind is neither one nor the
			// other until that kind is read.
			return nil
		}
	}
	text := strings.Join(parts, "\n\n")
	if textIdx >= 0 {
		t := humanText(text, ts)
		if t == nil {
			// The text is the runtime's own markup: the message is not a person's.
			return nil
		}
		out[textIdx] = t[0]
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// humanText is the text entry of a person's message, or nil when the text is empty
// or the runtime's own markup. A slash command's markup is read back as the
// command that was sent.
func humanText(text string, ts time.Time) []recEntry {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return nil
	}
	if isCommandMarkup(trimmed) {
		line, ok := typedCommand(trimmed)
		if !ok {
			return nil
		}
		text = line
	}
	for _, prefix := range runtimeMarkupPrefixes {
		if strings.HasPrefix(trimmed, prefix) {
			return nil
		}
	}
	text, truncated := capText(text, fleet.MaxRecordFieldBytes)
	return []recEntry{{kind: recMessage, msg: fleet.RecordMessage{
		At: ts, Kind: fleet.RecordKindText, Role: fleet.RecordRoleUser, Text: text, Truncated: truncated}}}
}
