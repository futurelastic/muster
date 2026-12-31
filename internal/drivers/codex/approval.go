package codex

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// Approvals (ADR 901 § 6). In permission mode default the server asks before a command, a
// file change and the call of a tool server, and the turn waits for the answer. Each is
// shown as the session's prompt, one at a time and the oldest first, and is answered with
// Respond. The guard has judged the call before the server asks, so an answer never undoes
// a refusal of it.
//
// What else the server asks is refused at once (conn.refuse): a question to the user, for
// which there is no kind of prompt, and all that would allow more than the one call shown.

const (
	askCommand = "item/commandExecution/requestApproval"
	askChange  = "item/fileChange/requestApproval"
	askTool    = "mcpServer/elicitation/request" // also how the call of a tool server is asked about
)

const (
	verdictAllow  = "accept"
	verdictRefuse = "decline"
	verdictCancel = "cancel"
)

// The answers a person is offered.
const (
	optionAllow  = "Allow"
	optionRefuse = "Refuse"
)

var verdicts = map[string]string{optionAllow: verdictAllow, optionRefuse: verdictRefuse}

// given is one answer that was written. A line's number is only of its link, so it does not
// tell two answers apart.
type given struct {
	line   int64
	unsent bool // the keeper did not pass it on
}

// ask is a request of the server that is still open.
type ask struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Thread string          `json:"thread,omitempty"`
	Turn   string          `json:"turn,omitempty"`
	At     time.Time       `json:"at,omitzero"`
	// Seq is the request's record in the journal.
	Seq uint64 `json:"seq,omitempty"`
	// Shown: a person is asked. Any other is refused at once.
	Shown bool `json:"shown,omitempty"`
	// Item is the file change it is about. The request does not say more of it, so its
	// text is made from the item (describe).
	Item   string   `json:"item,omitempty"`
	Reason string   `json:"reason,omitempty"`
	Rows   []string `json:"rows,omitempty"`
	// Partial is what the rows do not show of what an allow would allow, "" when they show
	// all of it. Such a request can only be refused.
	Partial string `json:"partial,omitempty"`
	// Answered: the journal has an answer to it, and the server has not said yet that it
	// took one.
	Answered bool `json:"answered,omitempty"`

	// Not of the journal: the answer that was written to the link there is now, nil for
	// none, and how the request ended.
	given *given
	ended askEnd
}

type askEnd int

const (
	askOpen     askEnd = iota
	askResolved        // the server said so: it was answered, or fell away
	askTurnOver        // its turn, or its server, has ended
	askLost            // the records that would say it are gone
)

// mcpCall is a running mcpToolCall item of a thread. It is the authority for what a
// tool-call approval asks: the request's message and _meta are never shown.
type mcpCall struct {
	thread, turn, id, server, tool string
	arguments                      json.RawMessage
	claimed                        bool
}

func (v *view) runningToolCall(thread, turn, item, server, tool string, arguments json.RawMessage) {
	arguments = normalizeToolArgs(arguments)
	v.mcpCalls = append(v.mcpCalls, mcpCall{thread: thread, turn: turn, id: item,
		server: server, tool: tool, arguments: arguments})
}

func (v *view) endToolCall(thread, turn, item string) {
	v.mcpCalls = slices.DeleteFunc(v.mcpCalls, func(c mcpCall) bool {
		return c.thread == thread && c.turn == turn && c.id == item
	})
}

func (v *view) endToolCalls(which func(mcpCall) bool) {
	v.mcpCalls = slices.DeleteFunc(v.mcpCalls, which)
}

// normalizeToolArgs treats absent, null and {} as the same empty object.
func normalizeToolArgs(raw json.RawMessage) json.RawMessage {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var val any
	if len(bytes.TrimSpace(raw)) == 0 || dec.Decode(&val) != nil || val == nil {
		return json.RawMessage(`{}`)
	}
	if m, ok := val.(map[string]any); ok && len(m) == 0 {
		return json.RawMessage(`{}`)
	}
	b, err := json.Marshal(val)
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return b
}

// decodeJSONNumber decodes one JSON value with UseNumber, preserving large numbers.
func decodeJSONNumber(raw json.RawMessage) (any, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var val any
	if err := dec.Decode(&val); err != nil {
		return nil, false
	}
	if dec.More() {
		return nil, false
	}
	return val, true
}

// matchToolCall finds an unclaimed open item matching every identifying field and
// the decoded arguments. If claim is true that item is marked used.
func (v *view) matchToolCall(thread, turn, server, tool string, arguments json.RawMessage, claim bool) *mcpCall {
	if !v.asksTools {
		return nil
	}
	want, ok := decodeJSONNumber(normalizeToolArgs(arguments))
	if !ok {
		return nil
	}
	for i := range v.mcpCalls {
		c := &v.mcpCalls[i]
		if c.claimed || c.thread != thread || c.turn != turn || c.server != server || c.tool != tool {
			continue
		}
		got, ok := decodeJSONNumber(c.arguments)
		if !ok || !reflect.DeepEqual(got, want) {
			continue
		}
		if claim {
			c.claimed = true
		}
		return c
	}
	return nil
}

func (v *view) claimToolCall(thread, turn, server, tool string, arguments json.RawMessage) *mcpCall {
	return v.matchToolCall(thread, turn, server, tool, arguments, true)
}

// wouldShowToolApproval is the link's early check: the view has already folded the
// request, and only a matching open item lets it reach the session.
func (v *view) wouldShowToolApproval(m taken) bool {
	var p struct {
		ThreadID string `json:"threadId"`
		TurnID   string `json:"turnId"`
		Server   string `json:"serverName"`
		Mode     string `json:"mode"`
		Schema   struct {
			Properties map[string]json.RawMessage `json:"properties"`
		} `json:"requestedSchema"`
		Meta struct {
			Kind   string           `json:"codex_approval_kind"`
			Grant  bool             `json:"codex_conversation_grant"`
			Tool   string           `json:"tool_name"`
			Params *json.RawMessage `json:"tool_params"`
		} `json:"_meta"`
	}
	if json.Unmarshal(m.Params, &p) != nil || p.Mode != "form" || p.Meta.Kind != "mcp_tool_call" ||
		p.Meta.Grant || p.Meta.Tool == "" || len(p.Schema.Properties) != 0 || p.Meta.Params == nil {
		return false
	}
	return v.matchToolCall(p.ThreadID, p.TurnID, p.Server, p.Meta.Tool, *p.Meta.Params, false) != nil
}

// patch is a file change that was announced and has not ended.
type patch struct {
	thread, turn, item string
	files              []changedFile
}

type changedFile struct {
	Path string `json:"path"`
	Kind struct {
		Type string `json:"type"`
		Move string `json:"move_path"`
	} `json:"kind"`
	// Diff is nil when the server left it out, which is not an empty one.
	Diff *string `json:"diff"`
}

// newAsk reads a request of the server. It is shown only when all it asks for can be said
// and an answer allows no more than that.
func newAsk(m taken, at time.Time, v *view) *ask {
	a := &ask{ID: slices.Clone(m.ID), Method: m.Method, At: at}
	var p struct {
		ThreadID string `json:"threadId"`
		TurnID   string `json:"turnId"`
		ItemID   string `json:"itemId"`
		Reason   string `json:"reason"`

		Kind    string           `json:"kind"`
		Command string           `json:"command"`
		Cwd     string           `json:"cwd"`
		Network *json.RawMessage `json:"networkApprovalContext"`
		More    *json.RawMessage `json:"additionalPermissions"`

		GrantRoot *json.RawMessage `json:"grantRoot"`

		Server string `json:"serverName"`
		Mode   string `json:"mode"`
		// Message is Codex's own, or a tool server's if it can mark its request as a call.
		Message string `json:"message"`
		Schema  struct {
			Properties map[string]json.RawMessage `json:"properties"`
		} `json:"requestedSchema"`
		Meta struct {
			Kind   string           `json:"codex_approval_kind"`
			Grant  bool             `json:"codex_conversation_grant"`
			Tool   string           `json:"tool_name"`
			Params *json.RawMessage `json:"tool_params"`
		} `json:"_meta"`
	}
	bad := json.Unmarshal(m.Params, &p) != nil
	a.Thread, a.Turn = p.ThreadID, p.TurnID
	if bad {
		return a
	}
	switch m.Method {
	case askCommand:
		if a.Shown = (p.Kind == "" || p.Kind == "command") && p.Command != "" && p.Network == nil && p.More == nil; a.Shown {
			where := "in " + driver.Visible(p.Cwd)
			if p.Cwd == "" {
				where, a.Partial = "and Codex did not say in which folder", "Codex did not say in which folder it would run"
			}
			a.Rows = []string{"run a command, " + where + ":"}
			if !a.show(p.Command, askTextMax) {
				a.Partial = "the command is not shown in full"
			}
			a.reason(p.Reason)
		}
	case askChange:
		if a.Shown = p.GrantRoot == nil; a.Shown {
			a.Item, a.Reason = p.ItemID, p.Reason
		}
	case askTool:
		// A tool server's own request for data is not this, whatever it is marked as.
		// The _meta fields only identify an open mcpToolCall item; what a person sees
		// comes from that item, never from the request's untrusted fields.
		if p.Mode != "form" || p.Meta.Kind != "mcp_tool_call" || p.Meta.Grant || p.Meta.Tool == "" ||
			len(p.Schema.Properties) != 0 || p.Meta.Params == nil || v == nil {
			break
		}
		call := v.claimToolCall(p.ThreadID, p.TurnID, p.Server, p.Meta.Tool, *p.Meta.Params)
		if call == nil {
			break
		}
		a.Shown = true
		server := "the tool server " + driver.Visible(call.server)
		if call.server == "" {
			server, a.Partial = "a tool server that Codex did not name", "Codex did not say of which tool server the tool is"
		}
		a.Rows = []string{"call the tool " + driver.Visible(call.tool) + " of " + server + " with:"}
		var raw bytes.Buffer
		if json.Indent(&raw, call.arguments, "", "  ") != nil {
			a.Partial = "what it would be called with is not shown in full"
		} else if !a.show(raw.String(), askTextMax) {
			a.Partial = "what it would be called with is not shown in full"
		}
	}
	return a
}

// describe says of a request for a file change which files it is about.
func (a *ask) describe(p *patch) {
	if a.Method != askChange || !a.Shown {
		return
	}
	a.Partial = ""
	if p == nil || len(p.files) == 0 {
		a.Rows = []string{"change files, and Codex did not say which (its call " + driver.Visible(a.Item) + ")"}
		a.Partial = "Codex did not say which files it would change"
		a.reason(a.Reason)
		return
	}
	a.Rows = []string{fmt.Sprintf("change %d file(s):", len(p.files))}
	files, all := p.files[:min(len(p.files), askFilesMax)], 0
	for _, f := range files {
		a.Rows = append(a.Rows, indent+f.says())
		all += utf8.RuneCountInString(f.text())
	}
	if more := len(p.files) - len(files); more > 0 {
		a.Rows = append(a.Rows, fmt.Sprintf("(%d more files are not shown)", more))
		a.Partial = "not all of its files are shown"
	}
	each := askTextMax
	if all > askTextMax {
		each /= len(files)
	}
	for _, f := range files {
		if text := f.text(); text != "" {
			a.Rows = append(a.Rows, f.says()+":")
			if !a.show(text, each) {
				a.Partial = "the change is not shown in full"
			}
		}
		if !f.saysAll() {
			a.Rows = append(a.Rows, "Codex did not say all that it would change in "+strconv.Quote(driver.Visible(f.Path)))
			a.Partial = "Codex did not say what it would change in every file"
		}
	}
	a.reason(a.Reason)
}

func (f changedFile) text() string {
	if f.Diff == nil {
		return ""
	}
	return *f.Diff
}

// saysAll reports whether a change says all it does. One with an empty text does for an
// empty file, or one that is only moved; one whose text was left out never does.
func (f changedFile) saysAll() bool {
	if f.Path == "" || f.Diff == nil {
		return false
	}
	switch f.Kind.Type {
	case "add", "delete":
		return true
	case "update":
		return *f.Diff != "" || f.Kind.Move != ""
	}
	return false
}

// options are the answers to a request, in the order a choice counts them. The number of
// an option does not depend on the text: 1 never allows.
func (a *ask) options() []string {
	if a.Partial != "" {
		return []string{optionRefuse}
	}
	return []string{optionRefuse, optionAllow}
}

func (f changedFile) says() string {
	path := driver.Visible(f.Path)
	switch {
	case f.Kind.Type == "add":
		return "add " + path
	case f.Kind.Type == "delete":
		return "delete " + path
	case f.Kind.Move != "":
		return "change " + path + " and move it to " + driver.Visible(f.Kind.Move)
	}
	return "change " + path
}

const (
	// askTextMax bounds what is shown of a command, of a call's arguments, and of all the
	// files of a change together, in characters. What is longer can only be refused.
	askTextMax  = 32000
	askFilesMax = 200
	indent      = driver.QuoteIndent
)

// show adds a text of the agent, and reports whether it is all there (driver.Quoted).
func (a *ask) show(text string, limit int) (whole bool) {
	rows, whole := driver.Quoted(text, limit)
	a.Rows = append(a.Rows, rows...)
	return whole
}

// reason adds why the agent asks. It is not what is allowed, so it can be cut.
func (a *ask) reason(text string) {
	if text != "" {
		a.Rows = append(a.Rows, "The reason it gives:")
		a.show(text, askTextMax/32)
	}
}

// verdict is the server's word for an answer, in the form of the request.
func (a *ask) verdict(word string) json.RawMessage {
	if a.Method == askTool {
		return json.RawMessage(`{"action":"` + word + `","content":null,"_meta":null}`)
	}
	return json.RawMessage(`{"decision":"` + word + `"}`)
}

// ---- in the view ----------------------------------------------------------------

func (v *view) opened(m taken, at time.Time) {
	a := newAsk(m, at, v)
	a.Seq = v.Seq
	a.describe(v.patchOf(a.Thread, a.Item))
	v.Asks = append(v.Asks, a)
}

func (v *view) patchOf(thread, item string) *patch {
	for _, p := range v.patches {
		if p.thread == thread && p.item == item {
			return p
		}
	}
	return nil
}

// announced takes a file change of any thread, which a request can be about.
func (v *view) announced(p *patch, over bool) {
	v.patches = slices.DeleteFunc(v.patches, func(o *patch) bool { return o.thread == p.thread && o.item == p.item })
	if over {
		return
	}
	v.patches = append(v.patches, p)
	for _, a := range v.Asks {
		if a.Thread == p.thread && a.Item == p.item {
			a.describe(p)
		}
	}
}

// readPatchUpdate reads item/fileChange/patchUpdated. What of it cannot be read is left out,
// and so is every file when one is not read.
func readPatchUpdate(params json.RawMessage) *patch {
	var p struct {
		ThreadID string          `json:"threadId"`
		TurnID   string          `json:"turnId"`
		ItemID   string          `json:"itemId"`
		Changes  json.RawMessage `json:"changes"`
	}
	_ = json.Unmarshal(params, &p)
	return newPatch(p.ThreadID, p.TurnID, p.ItemID, p.Changes)
}

func newPatch(thread, turn, item string, changes json.RawMessage) *patch {
	p := &patch{thread: thread, turn: turn, item: item}
	if json.Unmarshal(changes, &p.files) != nil {
		p.files = nil // what was read of it is not all of it
	}
	return p
}

// rewritten takes a notice that a file change is another one now. The pinned server sends it
// only while the model still writes the patch, so before the item: it can then be a part of
// the patch, and the item brings all of it. It counts for a change whose item came, or that
// a person is asked about.
func (v *view) rewritten(p *patch) {
	if p.thread == "" || p.turn == "" || p.item == "" {
		// It can be about any of them, so none is known any more.
		v.patches = nil
		for _, a := range v.Asks {
			a.describe(nil)
		}
		return
	}
	asked := func(a *ask) bool { return a.Shown && a.Thread == p.thread && a.Item == p.item }
	if v.patchOf(p.thread, p.item) != nil || slices.ContainsFunc(v.Asks, asked) {
		v.announced(p, false)
	}
}

// turnOver: what a turn of any thread asked for falls away with it.
func (v *view) turnOver(thread, turn string) {
	v.patches = slices.DeleteFunc(v.patches, func(p *patch) bool { return p.thread == thread && p.turn == turn })
	v.endToolCalls(func(c mcpCall) bool { return turn != "" && c.thread == thread && c.turn == turn })
	v.endAsks(askTurnOver, func(a *ask) bool { return turn != "" && a.Thread == thread && a.Turn == turn })
}

func (v *view) endAsks(how askEnd, which func(*ask) bool) {
	v.Asks = slices.DeleteFunc(v.Asks, func(a *ask) bool {
		if !which(a) {
			return false
		}
		a.ended = how
		return true
	})
}

func (v *view) endAllAsks(how askEnd) {
	v.patches = nil
	v.mcpCalls = nil
	v.endAsks(how, func(*ask) bool { return true })
}

// answeredAsk: this service answered. One that a person was asked stays until the server
// has said that it is resolved.
func (v *view) answeredAsk(id json.RawMessage) {
	for _, a := range v.Asks {
		a.Answered = a.Answered || bytes.Equal(a.ID, id)
	}
	v.endAsks(askResolved, func(a *ask) bool { return a.Answered && !a.Shown })
}

func (v *view) resolvedAsk(id json.RawMessage) {
	v.endAsks(askResolved, func(a *ask) bool { return bytes.Equal(a.ID, id) })
}

// asking is the request a person is asked now, nil for none.
func (v *view) asking() *ask {
	for _, a := range v.Asks {
		if a.Shown && !a.Answered {
			return a
		}
	}
	return nil
}

// nonce names the request and all that is said of it, so an answer is to the text that was
// read. The server counts its requests from 0 at each start, so the run and the record are
// part of it.
func (v *view) nonce(a *ask) string {
	raw, _ := json.Marshal([]any{v.Run, a.Seq, a.ID, a.options(), v.rows(a)})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:16])
}

// rows are the question.
func (v *view) rows(a *ask) []string {
	who := "Codex asks to "
	if a.Thread != v.Thread {
		who = "A sub-agent of the session asks to "
	}
	rows := slices.Clone(a.Rows)
	rows[0] = who + rows[0]
	if a.Partial != "" {
		rows = append(rows, "It can only be refused here: "+a.Partial+".")
	}
	return rows
}

// waitingFor is the state of a session whose request a waits for a person.
func (v *view) waitingFor(a *ask) fleet.SessionState {
	rows, at := v.rows(a), a.At.UTC()
	st := fleet.ObservedState(fleet.StatusWaitingInput, "Codex holds the call until its approval request is answered", &at)
	if a.At.IsZero() {
		st.Since = nil
	}
	st.WaitingOn = fleet.WaitingPrompt
	// No Selected: nothing is highlighted, so there is no answer to fall back on.
	st.Prompt = &fleet.SessionPrompt{Question: strings.Join(rows, " "), QuestionLines: rows,
		Options: a.options(), Kind: fleet.PromptToolPermission, Nonce: v.nonce(a)}
	return st
}

// notPassedOn: the keeper wrote the line nowhere, so the request can be answered again,
// whether or not somebody still waits for the first answer.
func (v *view) notPassedOn(line int64) {
	for _, a := range v.Asks {
		if line != 0 && a.given != nil && a.given.line == line {
			a.given.unsent, a.given = true, nil
		}
	}
}

// ---- the answer -----------------------------------------------------------------

// Respond implements driver.Driver: it answers the approval request the session waits on.
func (d *Driver) Respond(ctx context.Context, _ fleet.Request, ref fleet.SessionRef, resp fleet.Response) (fleet.DeliveryReceipt, error) {
	s := d.find(ref.ID)
	if s == nil {
		return fleet.DeliveryReceipt{}, d.noSession(ref)
	}
	if err := resp.Validate(); err != nil {
		return refusal("%s", err.Error()), nil
	}
	switch {
	case resp.Text != nil || len(resp.Choices) > 0:
		return refusal("an approval request takes one choice and no text: answer with one of its options and its nonce, or cancel. Nothing was sent"), nil
	case resp.Cancel:
	case resp.Choice == 0:
		return refusal("an approval request highlights nothing, so there is no answer to accept: answer with one of its options and its nonce, or cancel. Nothing was sent"), nil
	case resp.Nonce == "":
		return refusal("the options are the same on every approval request, so a choice needs the nonce of the one it is for. Nothing was sent"), nil
	}

	release, err := s.hold(ctx)
	if err != nil {
		return fleet.DeliveryReceipt{}, &driver.StepTimeout{Step: "waiting for a message or interrupt of this session; nothing was sent", Err: err}
	}
	defer func() { release() }()
	l, err := d.ready(s)
	if err != nil {
		return fleet.DeliveryReceipt{}, err
	}
	mine := &given{line: l.number()}
	word, said, why := verdictCancel, "cancelled the request", ""
	s.mu.Lock()
	a := s.view.asking()
	switch {
	case a == nil:
		why = "the session waits for no approval. Nothing was sent"
	case resp.Nonce != "" && resp.Nonce != s.view.nonce(a):
		why = "the request changed since it was read, and this answer was meant for another one. Nothing was sent"
	case a.given != nil:
		why = "another answer to this request is on its way. Nothing was sent"
	case !resp.Cancel:
		options := a.options()
		if resp.Choice < 1 || resp.Choice > len(options) {
			why = fmt.Sprintf("the request has %d option(s): %s. Nothing was sent", len(options), strings.Join(options, ", "))
			break
		}
		word, said = verdicts[options[resp.Choice-1]], fmt.Sprintf("chose option %d (%s)", resp.Choice, options[resp.Choice-1])
	}
	if why == "" {
		a.given = mine
	}
	s.mu.Unlock()
	if why != "" {
		return refusal("%s", why), nil
	}
	err = l.write(mine.line, message{ID: a.ID, Result: a.verdict(word)})
	release()
	release = func() {}
	if err != nil {
		// It is asked again once the server is reached and its journal has no answer.
		return unknown(said + "; the connection to the session's server broke, and it cannot be told whether the answer reached it"), nil
	}
	return d.settledAs(ctx, s, a, mine, said), nil
}

// settledAs waits a moment for the server to say that it took the answer.
func (d *Driver) settledAs(ctx context.Context, s *session, a *ask, mine *given, said string) fleet.DeliveryReceipt {
	bound := time.NewTimer(d.limits.confirm)
	defer bound.Stop()
	for late := false; ; {
		s.mu.Lock()
		more, answered, ended := s.changed, a.Answered, a.ended
		unsent, another := mine.unsent, a.given != nil && a.given != mine
		s.mu.Unlock()
		switch {
		case unsent:
			return refusal("the session's server takes no more input now, and nothing was sent; answer again")
		case another:
			return unknown(said + "; the request was answered again since, and it cannot be told whether this answer reached the session's server")
		case answered && ended == askResolved:
			return fleet.DeliveryReceipt{Outcome: fleet.OutcomeSubmitted, Reason: said}
		case !answered && (ended == askResolved || ended == askTurnOver):
			return refusal("the request fell away before the answer reached the session's server, and nothing was applied")
		case ended != askOpen, late:
			return unknown(said + "; the session's server has not said that it took the answer")
		}
		select {
		case <-more:
		case <-bound.C:
			late = true
		case <-ctx.Done():
			late = true
		case <-d.ctx.Done():
			late = true
		}
	}
}
