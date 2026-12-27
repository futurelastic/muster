package acp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// Permission requests (ADR 805 § 4). The agent asks and its turn waits for the
// answer. Each request is shown as the session's prompt, one at a time and the
// oldest first, and is answered with Respond. The service answers none on its
// own but `cancelled`, for an interrupt or a close. The guard judges the call
// apart from all of this, so an answer never undoes a refusal of it.

// The bounds of what is shown of an agent's text, in characters, and how much of
// it is kept: the calls a request can be about, and the options of one request.
const (
	titleMax   = 2000
	inputMax   = 32000
	nameMax    = 200
	optionsMax = 20
	callsMax   = 64
	// fieldsMax is the largest input, in bytes, whose fields are kept to be joined
	// with what is said of it later.
	fieldsMax = 64 << 10
)

// callText is what the agent has said of one tool call. A part it has not said is
// empty; the rows are bounded already.
type callText struct {
	kind         string
	title, input []string
	// titleCut and inputCut: not all of it is in the rows.
	titleCut, inputCut bool
	// fields are the input's, where it is an object no longer than fieldsMax.
	fields map[string]json.RawMessage
}

// with is s with what newer says over it. Inputs are joined field by field: an
// agent repeats only some of them in a request, and whether it says the rest
// before or after the request is not fixed, so the question is the same either
// way.
func (s callText) with(newer callText) callText {
	if newer.kind != "" {
		s.kind = newer.kind
	}
	if newer.title != nil {
		s.title, s.titleCut = newer.title, newer.titleCut
	}
	if newer.input == nil {
		return s
	}
	if s.fields != nil && newer.fields != nil {
		joined := maps.Clone(s.fields)
		maps.Copy(joined, newer.fields)
		if raw := encode(joined); len(raw) <= fieldsMax {
			s.fields = joined
			s.input, s.inputCut = shown(raw)
			return s
		}
	}
	s.input, s.inputCut, s.fields = newer.input, newer.inputCut, newer.fields
	return s
}

// encode writes the fields of an input as one object, in the order of their names.
func encode(fields map[string]json.RawMessage) []byte {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false) // a person reads it
	if enc.Encode(fields) != nil {
		return nil // each was read as JSON
	}
	return bytes.TrimSpace(b.Bytes())
}

// shown is an input as rows, and reports whether some of it is left out.
func shown(input []byte) (rows []string, cut bool) {
	var b bytes.Buffer
	if json.Indent(&b, input, "", "  ") != nil {
		b.Reset()
		b.Write(input)
	}
	rows, whole := driver.Quoted(b.String(), inputMax)
	return rows, !whole
}

// toolCall is a tool call as the protocol writes it, in a notice of it or in a
// request for permission. A part that is not there is one that does not change.
type toolCall struct {
	ID     string          `json:"toolCallId"`
	Title  string          `json:"title"`
	Kind   string          `json:"kind"`
	Status string          `json:"status"`
	Input  json.RawMessage `json:"rawInput"`
}

func (c toolCall) text() callText {
	var s callText
	if c.Kind != "" {
		s.kind = driver.Visible(clip(c.Kind, nameMax))
	}
	if c.Title != "" {
		rows, whole := driver.Quoted(c.Title, titleMax)
		s.title, s.titleCut = rows, !whole
	}
	// An input of nothing says nothing: an agent can name a call before it has its
	// arguments.
	input := bytes.TrimSpace(c.Input)
	switch string(input) {
	case "", "null", "{}":
		return s
	}
	if len(input) <= fieldsMax && json.Unmarshal(input, &s.fields) == nil && s.fields != nil {
		input = encode(s.fields)
	}
	s.input, s.inputCut = shown(input)
	return s
}

// clip is the first max characters of s.
func clip(s string, max int) string {
	n := 0
	for i := range s {
		if n == max {
			return s[:i] + "…"
		}
		n++
	}
	return s
}

// call is one tool call the agent has told of, of any of its sessions.
type call struct {
	session, id string
	text        callText
}

// told takes a notice of a tool call: it is kept for a request that names only
// the call, and it changes a request about it that is open.
func (v *view) told(session string, c toolCall) {
	if c.ID == "" {
		return
	}
	news := c.text()
	for i := range v.Asks {
		if a := &v.Asks[i]; a.Method == requestPermission && a.session == session && a.call == c.ID {
			a.text = a.text.with(news)
		}
	}
	at := slices.IndexFunc(v.described, func(k call) bool { return k.session == session && k.id == c.ID })
	switch {
	case c.Status == "completed" || c.Status == "failed": // it is not asked about any more
		if at >= 0 {
			v.described = slices.Delete(v.described, at, at+1)
		}
	case at >= 0:
		v.described[at].text = v.described[at].text.with(news)
	default:
		if len(v.described) >= callsMax {
			v.described = slices.Delete(v.described, 0, len(v.described)-callsMax+1)
		}
		v.described = append(v.described, call{session: session, id: c.ID, text: news})
	}
}

// option is one answer the agent offers to a request.
type option struct {
	// id is what is written back, name what a person reads.
	id, name string
}

// requested reads a request for permission into a.
func (v *view) requested(a *ask, params json.RawMessage) {
	var p struct {
		SessionID string   `json:"sessionId"`
		Call      toolCall `json:"toolCall"`
		Options   []struct {
			ID   string `json:"optionId"`
			Name string `json:"name"`
			Kind string `json:"kind"`
		} `json:"options"`
	}
	// A part of another type than the protocol's is left out; the rest is read.
	_ = json.Unmarshal(params, &p)
	a.session, a.call = p.SessionID, p.Call.ID
	for _, k := range v.described {
		if k.session == a.session && k.id == a.call {
			a.text = k.text
		}
	}
	a.text = a.text.with(p.Call.text())
	for _, o := range p.Options {
		if o.ID == "" {
			continue // it cannot be chosen
		}
		if len(a.options) == optionsMax {
			a.left++
			continue
		}
		name := o.Name
		if name == "" {
			name = o.Kind
		}
		if name == "" {
			name = o.ID
		}
		a.options = append(a.options, option{id: o.ID, name: driver.Visible(clip(name, nameMax))})
	}
}

// names are the options of a request, in the agent's order.
func (a *ask) names() []string {
	out := make([]string, len(a.options))
	for i, o := range a.options {
		out[i] = o.name
	}
	return out
}

// rows are the question.
func (a *ask) rows() []string {
	kind := ""
	if a.text.kind != "" {
		kind = " (kind " + a.text.kind + ")"
	}
	var rows []string
	switch {
	case a.text.title != nil:
		rows = append([]string{"The agent asks for permission for a call" + kind + ":"}, a.text.title...)
	case a.text.input != nil || a.text.kind != "":
		rows = []string{"The agent asks for permission for a call it gave no title" + kind + "."}
	case a.call != "":
		rows = []string{"The agent asks for permission and described nothing about call " +
			driver.Visible(clip(a.call, nameMax)) + "."}
	default:
		rows = []string{"The agent asks for permission and described nothing about the call."}
	}
	if a.text.input != nil {
		rows = append(rows, "Its input:")
		rows = append(rows, a.text.input...)
	}
	if a.text.titleCut || a.text.inputCut {
		rows = append(rows, "Not all of the call is shown here.")
	}
	if a.left > 0 {
		rows = append(rows, fmt.Sprintf("(%d more options of the agent's are not offered here)", a.left))
	}
	if len(a.options) == 0 {
		rows = append(rows, "The agent offers no answer that can be chosen; cancel refuses it.")
	}
	return rows
}

// nonce names one request and all that is said of it, so an answer is to the text
// that was read. An agent counts its requests anew at each start, so the keeper
// run and the request's record in the journal are part of it. The journal is the
// same after a restart of the service, and so is the nonce.
func (v *view) nonce(a *ask) string {
	ids := make([]string, len(a.options))
	for i, o := range a.options {
		ids[i] = o.id
	}
	raw, _ := json.Marshal([]any{v.Run, a.seq, string(a.ID), a.call, ids, a.names(), a.rows()})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:16])
}

// asking is the request a person is asked now, the oldest unanswered one; nil for
// none.
func (v *view) asking() *ask {
	for i := range v.Asks {
		if v.Asks[i].Method == requestPermission {
			return &v.Asks[i]
		}
	}
	return nil
}

// waitingFor is the state of a session whose request a waits for a person.
func (v *view) waitingFor(a *ask) fleet.SessionState {
	at := a.at.UTC()
	st := fleet.ObservedState(fleet.StatusWaitingInput, "the agent holds the call until its request for permission is answered", &at)
	if a.at.IsZero() {
		st.Since = nil
	}
	st.WaitingOn = fleet.WaitingPrompt
	rows := a.rows()
	// No Selected: the protocol has no highlight, so there is no answer to fall
	// back on.
	st.Prompt = &fleet.SessionPrompt{Question: strings.Join(rows, " "), QuestionLines: rows,
		Options: a.names(), Kind: fleet.PromptToolPermission, Nonce: v.nonce(a)}
	return st
}

// Respond implements driver.Driver: it answers the request for permission the
// session waits on.
func (d *Driver) Respond(ctx context.Context, _ fleet.Request, ref fleet.SessionRef, resp fleet.Response) (fleet.DeliveryReceipt, error) {
	s := d.find(ref.ID)
	if s == nil {
		return fleet.DeliveryReceipt{}, d.noSession(ref)
	}
	if err := resp.Validate(); err != nil {
		return refused("%s. Nothing was written", err.Error()), nil
	}
	switch {
	case resp.Text != nil || len(resp.Choices) > 0:
		return refused("a request for permission takes one choice and no text: answer with one of its options and its nonce, or cancel. Nothing was written"), nil
	case resp.Cancel:
	case resp.Choice == 0:
		return refused("a request for permission highlights nothing, so there is no answer to accept: answer with one of its options and its nonce, or cancel. Nothing was written"), nil
	case resp.Nonce == "":
		return refused("the options are the same from one request to the next, so a choice needs the nonce of the one it is for. Nothing was written"), nil
	}

	wait, cancel := context.WithTimeout(ctx, d.limits.confirm)
	defer cancel()
	release, err := s.hold(wait)
	if err != nil {
		if ctx.Err() != nil {
			return fleet.DeliveryReceipt{}, &driver.StepTimeout{Step: "waiting for a message or interrupt of this session; nothing was written", Err: ctx.Err()}
		}
		return fleet.DeliveryReceipt{}, notReady("an earlier message or interrupt of this session is still being written")
	}

	// The request is read and its answer made under one look at the session.
	s.mu.Lock()
	receipt, err := d.reached(s)
	var (
		l      *link
		id     json.RawMessage
		seq    int64
		result any
		did    string
	)
	if receipt == nil && err == nil {
		a := s.view.asking()
		var why string
		switch {
		case a == nil:
			why = "the session waits for no permission request. Nothing was written"
		case resp.Nonce != "" && resp.Nonce != s.view.nonce(a):
			why = "the request is not the one this answer was meant for, or has changed since it was read. Nothing was written"
		case resp.Cancel:
			result, did = cancelledOutcome, "cancelled the request"
		case len(a.options) == 0:
			why = "the request offers no option; cancel refuses it. Nothing was written"
		case resp.Choice < 1 || resp.Choice > len(a.options):
			why = fmt.Sprintf("the request has %d option(s): %s. Nothing was written", len(a.options), strings.Join(a.names(), ", "))
		default:
			o := a.options[resp.Choice-1]
			result = map[string]any{"outcome": map[string]string{"outcome": "selected", "optionId": o.id}}
			did = fmt.Sprintf("chose option %d (%s)", resp.Choice, o.name)
		}
		if why != "" {
			r := refused("%s", why)
			receipt = &r
		} else {
			l, id, seq = s.link, slices.Clone(a.ID), int64(a.seq)
		}
	}
	s.mu.Unlock()
	if receipt != nil || err != nil {
		release()
		return deref(receipt), err
	}
	return d.answer(ctx, s, l, id, seq, result, did, release)
}

// answer writes the answer to a request and waits a moment to hear that it was
// written. The caller holds the session, and release is called once the journal
// holds the answer: whoever looks then no longer sees the request. A caller that
// leaves does not stop the write.
func (d *Driver) answer(ctx context.Context, s *session, l *link, id json.RawMessage, seq int64, result any, did string,
	release func()) (fleet.DeliveryReceipt, error) {
	if !d.enter() {
		release()
		return fleet.DeliveryReceipt{}, d.fail(fleet.ErrorUnreachable, true, "the service is stopping")
	}
	type outcome struct {
		receipt fleet.DeliveryReceipt
		err     error
	}
	done := make(chan outcome, 1)
	go func() {
		defer d.wg.Done()
		defer release()
		notTaken, forget, err := l.decide(id, result)
		if err != nil {
			d.giveUp(s, l, "the connection to the session's agent broke while an answer was written, and is made again")
			done <- outcome{receipt: unknown(did + "; the connection to the session's agent broke while the answer was written")}
			return
		}
		defer forget()
		sent := fleet.DeliveryReceipt{Outcome: fleet.OutcomeQueued,
			Reason: did + "; the answer was written to the agent's input, and the protocol says nothing more of it"}
		// An answer has no delivery link to give up where it was not written.
		receipt, err := d.await(s, l, seq, func(v *view) written { return v.replied }, notTaken, func() {}, release, "answer", sent)
		done <- outcome{receipt, err}
	}()
	select {
	case o := <-done:
		return o.receipt, o.err
	case <-ctx.Done():
		return unknown(did + "; the caller left before it was known whether the answer was written to the agent"), nil
	}
}
