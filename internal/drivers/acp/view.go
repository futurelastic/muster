package acp

import (
	"bytes"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/keeper"
)

// view is what a session's journal says of it (ADR 805 §§ 2, 3): a fold of the
// keeper's frames, with no I/O. The state, a delivery, an interrupt and a restart
// of the service all read it, so they cannot disagree, and it is the same whether
// the frames came one by one or all at once after a restart.
//
// One keeper directory holds the journal of every run of a session's agent, so
// the fold goes over several runs: a `start` record closes whatever the run
// before it left open.
type view struct {
	// Run and Seq are the keeper run and the newest frame of the journal that was
	// taken. A frame that is not newer is passed over.
	Run string `json:"run,omitempty"`
	Seq uint64 `json:"seq,omitempty"`

	// Session is the agent's session id, and Tool the name the messaging tool was
	// given, "" for none. The driver sets both: the journal of a resume does not
	// say which of its lines are about this session.
	Session string `json:"-"`
	Tool    string `json:"-"`

	// Prompt is the id of the unanswered session/prompt, 0 for none, and Since
	// when that began to be so.
	Prompt int64     `json:"prompt,omitempty"`
	Since  time.Time `json:"since,omitzero"`
	// Cancelled: a session/cancel was written while that prompt was unanswered.
	Cancelled bool `json:"cancelled,omitempty"`
	// Spoke: the agent said something to the user in the running turn. A turn
	// that ends with no assistant message of its own was refused by the guard
	// (muster #819): the agent ended it without a reply.
	Spoke bool `json:"spoke,omitempty"`
	// Loading is the id of an unanswered session/load: its updates are a replay of
	// the conversation and say nothing of what happens now.
	Loading int64 `json:"loading,omitempty"`
	// Asks are the agent's requests that have no answer yet.
	Asks []ask `json:"asks,omitempty"`

	// Last is how the newest turn ended, nil when it completed or none has.
	Last *turnEnd `json:"last,omitempty"`
	// Turns counts the turns that ended, Answered those the agent answered.
	Turns    uint64 `json:"turns,omitempty"`
	Answered uint64 `json:"answered,omitempty"`
	// Prompted: some prompt was ever written.
	Prompted bool `json:"prompted,omitempty"`
	// MaxID is the highest request id this service wrote: an id is never used twice.
	MaxID int64 `json:"maxId,omitempty"`
	// Context is the size of the newest request, nil while none was said.
	Context *fleet.ContextSize `json:"context,omitempty"`
	// ToolSeen: the agent has called the messaging tool, the one proof the protocol
	// gives that it is connected.
	ToolSeen bool `json:"toolSeen,omitempty"`

	// Blind: records were discarded before they were read, so what the agent does
	// cannot be told. Broken: a line to it was not wholly written, and half of one
	// may be in its input. Either way the agent is replaced.
	Blind  bool `json:"blind,omitempty"`
	Broken bool `json:"broken,omitempty"`
	// Exited is set when the agent of this run has ended.
	Exited bool `json:"exited,omitempty"`

	// Pending, Open and OpenCalls are what the record still waits for (record.go):
	// of this session alone, and saved with the view.
	Pending   *promptLine   `json:"pending,omitempty"`
	Open      []openMessage `json:"open,omitempty"`
	OpenCalls []openCall    `json:"openCalls,omitempty"`
	// marks are what the newest frame added to the record, and at its time.
	marks []mark
	at    time.Time

	// write is what became of the newest prompt that was written. It is kept past
	// the turn's end, for whoever waits for that write, and is not saved: after a
	// restart nobody does.
	write written
	// replied is the same of the newest answer to a request for permission; its id
	// is the record of the request.
	replied written
	// described is what the agent has said of the tool calls of the running turn
	// that have not ended, of any of its sessions, for a request for permission
	// that names only its call (approval.go). It is not saved: the view is saved
	// between turns.
	described []call
}

// written is the fate of one line this service wrote.
type written struct {
	id           int64
	line         uint64 // of its `in` record
	sent, failed bool
}

type turnEnd struct {
	// Outcome is "interrupted", "failed" or "refused".
	Outcome string `json:"outcome"`
	Reason  string `json:"reason,omitempty"`
	// cause is the failure's category, for the record.
	cause string
}

type ask struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`

	// What follows is of a request for permission, and is read from the journal
	// again after a restart: the view is not saved with a request open. seq is the
	// request's record in the journal.
	seq           uint64
	at            time.Time
	session, call string
	text          callText
	options       []option
	left          int // options that are not offered
}

const (
	reasonStopped = "the turn was stopped before it ended"
	reasonLost    = "the agent stopped, or was stopped, before the turn ended"
)

// stopReasons are the protocol's words for how a turn ended that are a failure.
var stopReasons = map[string]string{
	"max_tokens":        "the turn reached the model's limit of output",
	"max_turn_requests": "the turn reached the agent's limit of requests",
	"refusal":           "the model refused the turn",
}

// apply takes one frame.
func (v *view) apply(f keeper.Frame, body []byte) {
	v.marks = nil
	if f.K == frameDrop {
		if f.Through > v.Seq {
			v.Seq = f.Through
			v.gap()
		}
		return
	}
	if f.S == 0 || f.S <= v.Seq {
		return
	}
	v.Seq = f.S
	at, _ := time.Parse(time.RFC3339Nano, f.T)
	v.at = at
	switch f.K {
	case frameStart:
		v.cutShort(at)
		v.Loading, v.Asks, v.Blind, v.Broken, v.Exited, v.write = 0, nil, false, false, false, written{}
		v.replied, v.described, v.Spoke = written{}, nil, false
	case frameIn:
		v.wrote(f, body, at)
	case frameSent:
		if f.Of != 0 && f.Of == v.write.line {
			v.write.sent = true
		}
		if f.Of != 0 && f.Of == v.replied.line {
			v.replied.sent = true
		}
		if v.Pending != nil && f.Of == v.Pending.From {
			v.written()
		}
	case frameFail:
		if v.Pending != nil && f.Of == v.Pending.From {
			v.Pending = nil // the agent never had it
		}
		if f.Of != 0 && f.Of == v.replied.line {
			v.replied.failed = true
		}
		if f.Of != 0 && f.Of == v.write.line {
			v.write.failed = true
			if v.Prompt == v.write.id {
				v.end(&turnEnd{Outcome: "failed", Reason: "the message was not wholly written to the agent"}, at)
			}
		}
		v.Broken = true
	case frameOut:
		v.heard(body, at)
	case frameExit:
		v.cutShort(at)
		v.Asks, v.Loading, v.Exited, v.Blind, v.described = nil, 0, true, false, nil
	}
}

// gap: records are gone. What they said of a turn cannot be told.
func (v *view) gap() {
	v.Prompt, v.Asks, v.Loading, v.Blind, v.write = 0, nil, 0, true, written{}
	v.Pending, v.Open, v.OpenCalls = nil, nil, nil
	v.replied, v.described = written{}, nil
	v.Spoke = false
}

// cutShort closes what a run of the agent leaves open. A message that was not yet
// known to be written is shown: it may have been.
func (v *view) cutShort(at time.Time) {
	turn := v.Prompt != 0
	v.written()
	v.settle()
	v.closeCalls(overServer)
	how := &turnEnd{Outcome: "interrupted", Reason: reasonLost}
	v.end(how, at)
	if turn {
		v.markEnded(how)
	}
}

// end closes the open turn, if there is one.
func (v *view) end(how *turnEnd, at time.Time) {
	if v.Prompt == 0 {
		return
	}
	v.Prompt, v.Cancelled, v.Since, v.Last = 0, false, at, how
	v.described, v.Spoke = nil, false
	v.Turns++
}

// taken is what the view needs of any message on the wire.
type taken struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  *rpcError       `json:"error"`
}

// wrote takes a line this service wrote.
func (v *view) wrote(f keeper.Frame, body []byte, at time.Time) {
	var m taken
	if json.Unmarshal(body, &m) != nil {
		return
	}
	if m.Method == "" { // an answer to a request of the agent's
		v.Asks = slices.DeleteFunc(v.Asks, func(a ask) bool {
			if !bytes.Equal(a.ID, m.ID) {
				return false
			}
			if a.Method == requestPermission {
				v.replied = written{id: int64(a.seq), line: f.S}
			}
			return true
		})
		return
	}
	if m.Method == "session/cancel" {
		v.Cancelled = v.Cancelled || v.Prompt != 0
		return
	}
	id, err := strconv.ParseInt(string(m.ID), 10, 64)
	if err != nil {
		return
	}
	v.MaxID = max(v.MaxID, id)
	switch m.Method {
	case "session/prompt":
		v.written()
		v.settle() // what came with no turn running
		v.closeCalls(overTurn)
		v.Pending = &promptLine{From: f.S, At: at}
		v.Prompt, v.Since, v.Cancelled, v.Prompted = id, at, false, true
		v.described, v.Spoke = nil, false
		v.write = written{id: id, line: f.S}
	case "session/load":
		v.Loading = id
	}
}

// heard takes a line of the agent.
func (v *view) heard(body []byte, at time.Time) {
	var m taken
	if json.Unmarshal(body, &m) != nil {
		return
	}
	switch {
	case m.Method != "" && m.ID != nil:
		// Of any session of the agent's: a request blocks the turn whoever asks.
		a := ask{ID: slices.Clone(m.ID), Method: m.Method, seq: v.Seq, at: at}
		if m.Method == requestPermission {
			v.requested(&a, m.Params)
		}
		v.Asks = append(v.Asks, a)
		if m.Method == requestPermission && v.Loading == 0 {
			v.asked(m.Params) // the call it is about is in the record now
		}
	case m.Method == "session/update":
		if v.Loading == 0 {
			v.update(m.Params, at)
		}
	case m.Method != "":
	default:
		id, err := strconv.ParseInt(string(m.ID), 10, 64)
		if err != nil {
			return
		}
		if id == v.write.id && id != 0 {
			v.write.sent = true // an answered prompt was written, whatever is not yet recorded
		}
		switch {
		case id != 0 && id == v.Loading:
			v.Loading = 0
		case id != 0 && id == v.Prompt:
			v.Answered++
			v.written()
			v.settle()
			v.closeCalls(overTurn)
			how := v.howEnded(m)
			v.end(how, at)
			v.markEnded(how)
		}
	}
}

// howEnded reads the answer to a prompt. The agent's own error text is never
// repeated: it can hold an address or a path.
func (v *view) howEnded(m taken) *turnEnd {
	if m.Error != nil {
		if v.Cancelled {
			return &turnEnd{Outcome: "interrupted", Reason: reasonStopped}
		}
		return &turnEnd{Outcome: "failed", Reason: "the turn failed: the agent answered with an error (" + strconv.Itoa(m.Error.Code) + ")", cause: "error"}
	}
	var got struct {
		StopReason string `json:"stopReason"`
	}
	_ = json.Unmarshal(m.Result, &got)
	switch got.StopReason {
	case "end_turn":
		if !v.Spoke {
			return &turnEnd{Outcome: "refused", Reason: "the agent ended the turn without a reply"}
		}
		return nil
	case "cancelled":
		return &turnEnd{Outcome: "interrupted", Reason: reasonStopped}
	}
	if why, known := stopReasons[got.StopReason]; known {
		return &turnEnd{Outcome: "failed", Reason: why, cause: got.StopReason}
	}
	return &turnEnd{Outcome: "failed", Reason: "the turn ended for a reason this service does not know"}
}

// update takes a notice of the session.
func (v *view) update(params json.RawMessage, at time.Time) {
	var p struct {
		SessionID string   `json:"sessionId"`
		Update    updateOf `json:"update"`
	}
	if json.Unmarshal(params, &p) != nil {
		return
	}
	if p.Update.Kind == "tool_call" || p.Update.Kind == "tool_call_update" {
		// Of any session of the agent's, as its requests are.
		var c struct {
			Update toolCall `json:"update"`
		}
		_ = json.Unmarshal(params, &c)
		v.told(p.SessionID, c.Update)
	}
	if p.SessionID != v.Session {
		return
	}
	switch p.Update.Kind {
	case "usage_update":
		// 0 is what the agent says after a turn that failed or was stopped: it is
		// "not said", never an empty context.
		if p.Update.Used <= 0 {
			return
		}
		c := &fleet.ContextSize{Tokens: p.Update.Used, At: at.UTC()}
		if size := p.Update.Size; size > 0 {
			c.Window = &size
		}
		v.Context = c
	case "agent_message_chunk":
		if p.Update.said() != "" {
			v.Spoke = true
			v.written()
			v.chunk(messageKinds[p.Update.Kind], p.Update.MessageID)
		}
	case "agent_thought_chunk":
		if p.Update.said() != "" {
			v.written()
			v.chunk(messageKinds[p.Update.Kind], p.Update.MessageID)
		}
	case "tool_call":
		if v.Tool != "" && strings.HasPrefix(p.Update.Title, v.Tool+"_") {
			v.ToolSeen = true
		}
		v.written()
		v.call(true, p.Update.CallID, p.Update.Status)
	case "tool_call_update":
		v.written()
		v.call(false, p.Update.CallID, p.Update.Status)
	case "plan":
		if p.Update.plan() != "" {
			v.written()
			v.settle()
			v.mark(mark{kind: markPlan, at: at, from: v.Seq, to: v.Seq})
		}
	}
}

// permissions are the unanswered requests for permission.
func (v *view) permissions() []ask {
	var out []ask
	for _, a := range v.Asks {
		if a.Method == requestPermission {
			out = append(out, a)
		}
	}
	return out
}

// state is the session's, from the journal alone.
func (v *view) state() fleet.SessionState {
	var since *fleet.Timestamp
	if !v.Since.IsZero() {
		at := v.Since.UTC()
		since = &at
	}
	switch {
	case v.Blind:
		return fleet.UnknownState(fleet.ConfidenceObserved, "a part of the session's journal is gone, so what its agent does cannot be told")
	case v.asking() != nil:
		return v.waitingFor(v.asking())
	case v.Prompt != 0:
		return fleet.ObservedState(fleet.StatusWorking, "a prompt is unanswered", since)
	}
	st := fleet.ObservedState(fleet.StatusIdle, "the session is open, its guard is proved, and no prompt runs", since)
	st.LastTurn = v.Last.report()
	return st
}

func (e *turnEnd) report() *fleet.TurnEnd {
	if e == nil {
		return nil
	}
	return &fleet.TurnEnd{Outcome: e.Outcome, Reason: e.Reason}
}

// usage is the context's size and nothing else: the protocol gives no count that
// is a sum (ADR 805 § 8).
func (v *view) usage() *fleet.Usage {
	if v.Context == nil {
		return nil
	}
	c := *v.Context
	return &fleet.Usage{Context: &c, Source: fleet.ConfidenceObserved, AsOf: c.At}
}

// quiet: nothing is open, so the frames up to here need not be read again.
func (v *view) quiet() bool {
	return v.Prompt == 0 && v.Loading == 0 && len(v.Asks) == 0 && !v.Blind && !v.Broken && !v.Exited
}

// atRest is a copy for the record.
func (v *view) atRest() *view {
	c := *v
	c.write, c.marks, c.Asks = written{}, nil, slices.Clone(v.Asks)
	c.Open, c.OpenCalls = slices.Clone(v.Open), slices.Clone(v.OpenCalls)
	c.replied, c.described = written{}, nil
	return &c
}
