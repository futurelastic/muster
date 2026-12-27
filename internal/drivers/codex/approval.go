package codex

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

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

// askOptions are the answers of every approval, in the order a choice counts them.
var askOptions = []string{"Allow", "Refuse"}

const (
	verdictAllow  = "accept"
	verdictRefuse = "decline"
	verdictCancel = "cancel"
)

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
	// Answered: the journal has an answer to it, and the server has not said yet that it
	// took one.
	Answered bool `json:"answered,omitempty"`

	// Not of the journal: an answer was written to the link there is now, and how the
	// request ended.
	given bool
	ended askEnd
}

type askEnd int

const (
	askOpen     askEnd = iota
	askResolved        // the server said so: it was answered, or fell away
	askTurnOver        // its turn, or its server, has ended
	askLost            // the records that would say it are gone
)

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
	Diff string `json:"diff"`
}

// newAsk reads a request of the server. It is shown only when all it asks for can be said
// and an answer allows no more than that.
func newAsk(m taken, at time.Time) *ask {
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
		Schema struct {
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
			where := "and Codex did not say in which folder"
			if p.Cwd != "" {
				where = "in " + visible(p.Cwd)
			}
			a.Rows = append([]string{"run a command, " + where + ":"}, block(p.Command, askTextMax)...)
			a.Rows = append(a.Rows, reasonRows(p.Reason)...)
		}
	case askChange:
		if a.Shown = p.GrantRoot == nil; a.Shown {
			a.Item, a.Reason = p.ItemID, p.Reason
		}
	case askTool:
		// A tool server's own request for data is not this, whatever it is marked as.
		if a.Shown = p.Mode == "form" && p.Meta.Kind == "mcp_tool_call" && !p.Meta.Grant && p.Meta.Tool != "" && len(p.Schema.Properties) == 0; a.Shown {
			a.Rows = []string{"call the tool " + visible(p.Meta.Tool) + " of the tool server " + visible(p.Server) + ", and Codex did not say with what"}
			if p.Meta.Params != nil {
				a.Rows[0] = "call the tool " + visible(p.Meta.Tool) + " of the tool server " + visible(p.Server) + " with:"
				var b bytes.Buffer
				_ = json.Indent(&b, *p.Meta.Params, "", "  ") // it was read as JSON just now
				a.Rows = append(a.Rows, block(b.String(), askTextMax)...)
			}
		}
	}
	return a
}

// describe says of a request for a file change which files it is about.
func (a *ask) describe(p *patch) {
	if a.Method != askChange || !a.Shown {
		return
	}
	switch {
	case p == nil || len(p.files) == 0:
		a.Rows = []string{"change files, and Codex did not say which (its call " + visible(a.Item) + ")"}
	default:
		a.Rows = []string{fmt.Sprintf("change %d file(s):", len(p.files))}
		files := p.files[:min(len(p.files), askFilesMax)]
		for _, f := range files {
			a.Rows = append(a.Rows, indent+f.says())
		}
		if more := len(p.files) - len(files); more > 0 {
			a.Rows = append(a.Rows, fmt.Sprintf("(%d more files are not shown)", more))
		}
		for _, f := range files {
			if f.Diff != "" {
				a.Rows = append(a.Rows, f.says()+":")
				a.Rows = append(a.Rows, block(f.Diff, askTextMax/len(files))...)
			}
		}
	}
	a.Rows = append(a.Rows, reasonRows(a.Reason)...)
}

func (f changedFile) says() string {
	path := visible(f.Path)
	switch {
	case f.Kind.Type == "add":
		return "add " + path
	case f.Kind.Type == "delete":
		return "delete " + path
	case f.Kind.Move != "":
		return "change " + path + " and move it to " + visible(f.Kind.Move)
	}
	return "change " + path
}

const (
	// askTextMax bounds what is shown of a command, of a call's arguments, and of all the
	// files of a change together, in characters.
	askTextMax  = 8000
	askFilesMax = 40
	// indent sets the agent's text apart from this service's own.
	indent = "    "
)

// block is a text of the agent as rows. Of one that is too long the middle is left out, and
// that is said: its end can matter as much as its start.
func block(text string, limit int) (rows []string) {
	add := func(part string) {
		for _, line := range strings.Split(part, "\n") {
			rows = append(rows, indent+visible(line))
		}
	}
	all := []rune(text)
	if len(all) <= limit {
		add(text)
		return rows
	}
	add(string(all[:limit/2]))
	rows = append(rows, fmt.Sprintf("(%d characters are not shown here)", len(all)-limit/2*2))
	add(string(all[len(all)-limit/2:]))
	return rows
}

func reasonRows(reason string) []string {
	if reason == "" {
		return nil
	}
	return append([]string{"The reason it gives:"}, block(reason, askTextMax/8)...)
}

// visible shows a character that would not be seen, or would change how the rest is read,
// as its number.
func visible(s string) string {
	var b strings.Builder
	for _, r := range s {
		if strconv.IsPrint(r) || r == '\u3000' { // the space of Japanese and Chinese text
			b.WriteRune(r)
		} else {
			fmt.Fprintf(&b, `\u{%x}`, r)
		}
	}
	return b.String()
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
	a := newAsk(m, at)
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

// turnOver: what a turn of any thread asked for falls away with it.
func (v *view) turnOver(thread, turn string) {
	v.patches = slices.DeleteFunc(v.patches, func(p *patch) bool { return p.thread == thread && p.turn == turn })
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

// nonce names the request. The server counts its requests from 0 at each start, so the run
// and the record are part of it.
func (v *view) nonce(a *ask) string {
	raw, _ := json.Marshal([]any{v.Run, a.Seq, a.ID, askOptions})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:16])
}

// waitingFor is the state of a session whose request a waits for a person.
func (v *view) waitingFor(a *ask) fleet.SessionState {
	who := "Codex asks to "
	if a.Thread != v.Thread {
		who = "A sub-agent of the session asks to "
	}
	rows := slices.Clone(a.Rows)
	rows[0] = who + rows[0]
	at := a.At.UTC()
	st := fleet.ObservedState(fleet.StatusWaitingInput, "Codex holds the call until its approval request is answered", &at)
	if a.At.IsZero() {
		st.Since = nil
	}
	st.WaitingOn = fleet.WaitingPrompt
	// No Selected: nothing is highlighted, so there is no answer to fall back on.
	st.Prompt = &fleet.SessionPrompt{Question: strings.Join(rows, " "), QuestionLines: rows,
		Options: slices.Clone(askOptions), Kind: fleet.PromptToolPermission, Nonce: v.nonce(a)}
	return st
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
	word, said := verdictCancel, "cancelled the request"
	switch {
	case resp.Text != nil || len(resp.Choices) > 0:
		return refusal("an approval request takes one choice and no text: answer with choice 1 (Allow) or 2 (Refuse), or cancel. Nothing was sent"), nil
	case resp.Cancel:
	case resp.Choice == 0:
		return refusal("an approval request highlights nothing, so there is no answer to accept: answer with choice 1 (Allow) or 2 (Refuse), or cancel. Nothing was sent"), nil
	case resp.Choice < 0 || resp.Choice > len(askOptions):
		return refusal("an approval request has the choices 1 (Allow) and 2 (Refuse). Nothing was sent"), nil
	default:
		word = []string{verdictAllow, verdictRefuse}[resp.Choice-1]
		said = fmt.Sprintf("chose option %d (%s)", resp.Choice, askOptions[resp.Choice-1])
	}
	if resp.Nonce == "" {
		said += "; answered without a nonce, so nothing verified that the request had not changed since it was read"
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
	s.mu.Lock()
	a := s.view.asking()
	why := ""
	switch {
	case a == nil:
		why = "the session waits for no approval. Nothing was sent"
	case resp.Nonce != "" && resp.Nonce != s.view.nonce(a):
		why = "the request changed since it was read, and this answer was meant for another one. Nothing was sent"
	case a.given:
		why = "another answer to this request is on its way. Nothing was sent"
	default:
		a.given = true
	}
	s.mu.Unlock()
	if why != "" {
		return refusal("%s", why), nil
	}
	unsent, forget, err := l.reply(message{ID: a.ID, Result: a.verdict(word)})
	defer forget()
	release()
	release = func() {}
	if err != nil {
		// It is asked again once the server is reached and its journal has no answer.
		return unknown(said + "; the connection to the session's server broke, and it cannot be told whether the answer reached it"), nil
	}
	return d.settledAs(ctx, s, a, unsent, said), nil
}

// settledAs waits a moment for the server to say that it took the answer.
func (d *Driver) settledAs(ctx context.Context, s *session, a *ask, unsent <-chan message, said string) fleet.DeliveryReceipt {
	bound := time.NewTimer(d.limits.confirm)
	defer bound.Stop()
	for late := false; ; {
		s.mu.Lock()
		more, answered, ended := s.changed, a.Answered, a.ended
		s.mu.Unlock()
		switch {
		case answered && ended == askResolved:
			return fleet.DeliveryReceipt{Outcome: fleet.OutcomeSubmitted, Reason: said}
		case !answered && (ended == askResolved || ended == askTurnOver):
			return refusal("the request fell away before the answer reached the session's server, and nothing was applied")
		case ended != askOpen, late:
			return unknown(said + "; the session's server has not said that it took the answer")
		}
		select {
		case <-more:
		case <-unsent:
			s.mu.Lock()
			a.given = false
			s.mu.Unlock()
			return refusal("the session's server takes no more input now, and nothing was sent; answer again")
		case <-bound.C:
			late = true
		case <-ctx.Done():
			late = true
		case <-d.ctx.Done():
			late = true
		}
	}
}
