package codex

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/keeper"
)

// view is what a session's journal says of it (ADR 901 §§ 4, 5, 7): a fold of the
// keeper's frames, with no I/O. The state, a delivery, an interrupt and a restart of
// the service all read it, so they cannot disagree, and it is the same whether the
// frames came one by one or all at once after a restart.
//
// It is about the session's own thread. A sub-agent has a thread of its own, whose
// turns are not this session's: of those it keeps what runs and which commands it
// started (subThread), since the session works while one of them does.
type view struct {
	// Run and Seq are the keeper run and the newest frame of it that was taken. A frame
	// that is not newer is passed over, so one that comes twice counts once.
	Run string `json:"run,omitempty"`
	Seq uint64 `json:"seq,omitempty"`

	Thread string `json:"thread,omitempty"`
	// Turn is the running turn, "" for none, and Since when that began to be so.
	Turn  string    `json:"turn,omitempty"`
	Since time.Time `json:"since,omitzero"`
	// Commands are the command items of the turn CommandsOf, the newest that had any.
	CommandsOf string   `json:"commandsOf,omitempty"`
	Commands   []string `json:"commands,omitempty"`
	// Calls are the tool calls of the thread that have begun and not ended (record.go).
	Calls []openCall `json:"calls,omitempty"`
	// Last is how the last real turn ended, nil when none has.
	Last *turnEnd `json:"last,omitempty"`

	// Probe is the turn that asked the guard to prove itself. It is no turn of the
	// session: never working, never the last one. ProbeCall is its request while the
	// server has not named the turn.
	Probe     string `json:"probe,omitempty"`
	ProbeCall int64  `json:"probeCall,omitempty"`

	// Blind is set when records were discarded before they were read: what the session
	// does is not known until the server says.
	Blind bool `json:"blind,omitempty"`
	// Exited is set when the server has ended.
	Exited bool `json:"exited,omitempty"`

	// Tracked: the view was saved by a build that follows the sub-agents' turns. One
	// without it says nothing of them.
	Tracked bool `json:"tracked,omitempty"`

	// subs are the threads of sub-agents that were heard of. They are not saved: the view is
	// saved only when none of them works.
	subs []*subThread
	// unlisted: which sub-agents work is not known, until the server has said it (listed).
	// gaps counts the gaps, so that an answer older than one is not taken.
	unlisted bool
	gaps     int

	// Torn: a request that waits for an answer may have been lost in a gap, the session's own
	// or a sub-agent's. It is said until a turn starts or an interrupt is answered.
	Torn bool `json:"torn,omitempty"`

	// Asks are the server's requests that have no answer yet, by their raw id.
	Asks []*ask `json:"asks,omitempty"`
	// mcpCalls are running mcpToolCall items, not saved: an approval request is live.
	mcpCalls []mcpCall `json:"-"`
	// asksTools: this session's records are from permission mode default, the only
	// mode in which a tool-call approval may ask a person. Not saved; set from rec.Mode.
	asksTools bool

	// Tool is what the server last said of the messaging tool.
	Tool string `json:"tool,omitempty"`
	// Model and Effort are what the server last said the thread runs with.
	Model  string `json:"model,omitempty"`
	Effort string `json:"effort,omitempty"`

	// Spent is what the session spent, Refused the refusal by a usage limit that no answer
	// has followed, and Said the last notice of each limit (usage.go). They are of the
	// session and not of a keeper run.
	Spent   *ledger                `json:"spent,omitempty"`
	Refused *limitRefusal          `json:"refused,omitempty"`
	Said    map[string]limitNotice `json:"said,omitempty"`

	// fresh: Spent has not looked at this frame before. learnt is what it said of the account.
	fresh  bool
	learnt learned
	// Of the turn that runs: the newest limits notice, whether it can be a refusal's own,
	// whether one named the plan's limit; and what the newest count was.
	notice    *limitNotice
	noticeOwn bool
	planSaid  bool
	pair      pairing

	// sent are the messages this driver wrote whose fate is still of interest. The view
	// is saved only when none is, so they are never on disk but in the journal.
	sent []*sent
	// patches are the file changes under way, of any thread. Like the messages, they are
	// never saved: the view is saved only when there are none.
	patches []*patch
}

// subThread is the thread of a sub-agent of the session, at any depth (ADR 901 § 5). It is
// kept after its turn has ended: an interrupt ends that turn's commands then.
type subThread struct {
	thread string
	// turn is the running one, "" for none, and since when it runs; over is the newest that
	// is known to have ended.
	turn  string
	since time.Time
	over  string
	// commands are the command items of the turn commandsOf, the newest that had any.
	commandsOf string
	commands   []string
	// unnamed: the turn's start was not read, so records that named commands of it may be
	// gone, and every command of the thread is taken for one of them.
	unnamed bool
}

// turnRef names a turn: a thread's id and the turn's.
type turnRef struct{ thread, turn string }

type turnEnd struct {
	ID string `json:"id"`
	// Outcome is the server's status of the turn: completed, interrupted or failed.
	Outcome string `json:"outcome"`
	// Cause is why it failed, one of the server's own words for it (turnFailures).
	Cause string `json:"cause,omitempty"`
}

// sent is one message of a caller: a turn/start or turn/steer with an id of its own.
type sent struct {
	id   string
	text string // as the journal has it
	req  int64  // of the newest write
	turn string // the turn it went to, "" while a start is not answered
	// joined says it went to a turn that was already running.
	joined bool
	// writes counts the writes the server may have taken, in the journal.
	writes int

	answered bool // the server took the call
	over     bool // its turn has ended
	seen     bool // its id came back on a user message: it is delivered
	refused  bool // the server refused every write of it
	// unsure is final: whether it was delivered cannot be told, and it is not written again.
	unsure bool
	// touched says the id was seen somewhere that is not a user message of the thread.
	touched bool

	// Not of the journal: since when an answer is waited for, and since when it is
	// although the turn is over; and the last ended turn when the running one would not
	// take the message.
	askedAt, overAt time.Time
	waitFor         string
}

// messagePrefix opens the id of every message of a caller.
const messagePrefix = "m-"

// textDigest is the part of a message's id that is made from its text. After a restart
// it says whether the text in the journal is still the one that was sent: a mask can
// have changed it.
func textDigest(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:8])
}

// blocked: it started a turn of its own, and that turn ended without taking it. The
// guard refused it, or the turn was stopped first.
func (m *sent) blocked() bool { return m.answered && m.over && !m.joined && !m.seen && !m.unsure }

// lost: the server took a steer, the turn ended, and the message never came back. The
// journal has all three, so it was not delivered (ADR 901 § 5).
func (m *sent) lost() bool {
	return m.answered && m.over && m.joined && !m.seen && !m.unsure && !m.refused
}

func (m *sent) settled() bool { return m.seen || m.unsure || m.refused || m.blocked() }

// again reports whether a lost message may be written a second time.
func (m *sent) again() bool {
	return m.lost() && !m.touched && m.writes < 2 && strings.HasSuffix(m.id, "-"+textDigest(m.text))
}

// taken is what the view needs of any message on the wire.
type taken struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  *rpcError       `json:"error"`
}

// startRun begins a keeper run. Another run than the one the view is of starts it
// again from nothing: its numbers name other records. How the last turn ended is kept,
// for a journal whose oldest part is gone, and so is what the session spent.
func (v *view) startRun(run string) {
	if v.Run != run {
		*v = view{Run: run, Thread: v.Thread, Last: v.Last, Spent: v.Spent, Refused: v.Refused, Said: v.Said, asksTools: v.asksTools}
	}
}

// apply takes one frame, and returns what it says of the session's account.
func (v *view) apply(f keeper.Frame, body []byte) learned {
	if f.K == frameDrop {
		if f.Through > v.Seq {
			v.Seq = f.Through
			v.gap()
		}
		return learned{}
	}
	if f.S == 0 || f.S <= v.Seq {
		return learned{}
	}
	v.Seq = f.S
	at, _ := time.Parse(time.RFC3339Nano, f.T)
	if v.Spent == nil {
		v.Spent = &ledger{}
	}
	v.fresh, v.learnt = v.Spent.counts(f.S, at), learned{at: at}
	switch f.K {
	case frameIn:
		v.wrote(body)
	case frameOut:
		v.heard(body, at)
	case frameExit:
		v.serverGone(at)
	case frameStart:
		// The next server of the same journal. What the one before left is over, also when
		// its keeper was killed and wrote no exit.
		v.serverGone(at)
		v.Exited, v.Probe, v.Tool, v.Model, v.Effort = false, "", "", "", ""
	}
	return v.learnt
}

// serverGone: the server has ended, and with it the turn that ran.
func (v *view) serverGone(at time.Time) {
	v.allCallsOver()
	v.unsureAll() // first: a turn that ends with its server says nothing of its messages
	if v.Turn != "" {
		v.end(turnEnd{ID: v.Turn, Outcome: "interrupted"}, at)
		v.spentTurn(true, "", at)
	}
	v.beginTurn()
	v.learnt.ask = false // nobody is there to be asked
	v.endAllAsks(askTurnOver)
	v.ProbeCall, v.Exited, v.Blind, v.Torn = 0, true, false, false
	v.subs, v.unlisted = nil, false // the sub-agents were the server's
}

// gap: records are gone. What they said of a message or a turn cannot be told.
func (v *view) gap() {
	v.unsureAll()
	v.endAllAsks(askLost)
	v.Calls = nil // each began before the gap, so its entry is gone too
	v.Turn, v.ProbeCall, v.Blind, v.Torn = "", 0, true, true
	v.subs, v.unlisted = nil, true
	v.gaps++
}

func (v *view) unsureAll() {
	for _, m := range v.sent {
		if !m.settled() {
			m.unsure = true
		}
	}
}

// wrote takes a line this service wrote.
func (v *view) wrote(body []byte) {
	var m taken
	if json.Unmarshal(body, &m) != nil {
		return
	}
	if m.Method == "" {
		v.answeredAsk(m.ID)
		return
	}
	if m.Method != "turn/start" && m.Method != "turn/steer" {
		return
	}
	var p struct {
		ClientID string `json:"clientUserMessageId"`
		Expected string `json:"expectedTurnId"`
		Input    []struct {
			Text string `json:"text"`
		} `json:"input"`
	}
	var req int64
	if json.Unmarshal(m.Params, &p) != nil || json.Unmarshal(m.ID, &req) != nil || len(p.Input) == 0 {
		return
	}
	if !strings.HasPrefix(p.ClientID, messagePrefix) {
		// Every message of a caller has an id. The probe has none, and its text cannot be
		// looked at instead: a mask can have changed it.
		v.ProbeCall, v.Probe = req, ""
		return
	}
	s := v.message(p.ClientID)
	if s == nil {
		s = &sent{id: p.ClientID, text: p.Input[0].Text}
		v.sent = append(v.sent, s)
	}
	s.req, s.answered, s.over, s.refused = req, false, false, false
	s.askedAt, s.overAt = time.Time{}, time.Time{}
	s.writes++
	if m.Method == "turn/steer" {
		s.turn, s.joined, s.over = p.Expected, true, p.Expected != v.Turn
	} else {
		// If a turn runs already, the server joins the message to it.
		s.turn, s.joined = v.Turn, v.Turn != ""
	}
}

func (v *view) message(id string) *sent {
	for _, m := range v.sent {
		if m.id == id {
			return m
		}
	}
	return nil
}

// heard takes a line of the server.
func (v *view) heard(body []byte, at time.Time) {
	var m taken
	if json.Unmarshal(body, &m) != nil {
		return
	}
	switch {
	case m.Method != "" && m.ID != nil:
		v.opened(m, at)
	case m.Method != "":
		v.told(m.Method, m.Params, at)
		for _, s := range v.sent {
			s.touched = s.touched || (!s.seen && bytes.Contains(body, []byte(s.id)))
		}
	default:
		var id int64
		if json.Unmarshal(m.ID, &id) == nil {
			v.answer(id, m, at)
		}
	}
}

// answer takes the server's answer to a request of this service.
func (v *view) answer(req int64, m taken, at time.Time) {
	var a struct {
		Turn struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	_ = json.Unmarshal(m.Result, &a)
	if req != 0 && req == v.ProbeCall {
		v.ProbeCall, v.Probe = 0, a.Turn.ID
		if v.Turn == v.Probe {
			v.Turn = ""
		}
		return
	}
	i := slices.IndexFunc(v.sent, func(s *sent) bool { return s.req == req && !s.answered })
	if i < 0 {
		v.limitsRead(m.Result)
		return
	}
	s := v.sent[i]
	if m.Error != nil {
		if whyNotTaken(m.Error) == "" {
			s.unsure = true // it was refused in words this build does not know
			return
		}
		s.writes--
		s.refused = s.writes == 0
		// What was lost before is still lost.
		s.answered, s.joined, s.over = !s.refused, !s.refused, !s.refused
		return
	}
	s.answered = true
	if s.turn == "" || !s.joined {
		s.turn, s.joined = a.Turn.ID, false
	} else if a.Turn.ID != "" && a.Turn.ID != s.turn {
		// The turn it would have joined had ended, and it got one of its own.
		s.turn, s.joined, s.over = a.Turn.ID, false, false
	}
	switch {
	case v.Last != nil && s.turn == v.Last.ID:
		s.over = true
	case v.Turn == "" && s.turn != "" && !s.over:
		v.Torn = v.Torn && v.Blind // where none ran, this is a new one
		v.begin(s.turn, at)        // the notice of it follows
	}
}

// told takes a notice of the server.
func (v *view) told(method string, params json.RawMessage, at time.Time) {
	var p struct {
		ThreadID string `json:"threadId"`
		TurnID   string `json:"turnId"`
		Turn     struct {
			ID     string `json:"id"`
			Status string `json:"status"`
			Error  *struct {
				Info json.RawMessage `json:"codexErrorInfo"`
			} `json:"error"`
		} `json:"turn"`
		Item struct {
			ID       string `json:"id"`
			Type     string `json:"type"`
			ClientID string `json:"clientId"`
			// Changes are read of a file change only: another item can have a field of this name.
			Changes json.RawMessage `json:"changes"`
		} `json:"item"`
		RequestID json.RawMessage `json:"requestId"`
		Name      string          `json:"name"`
		Status    json.RawMessage `json:"status"`
		Settings  struct {
			Model  string `json:"model"`
			Effort string `json:"effort"`
		} `json:"threadSettings"`
	}
	v.money(method, params, at)
	v.recorded(method, params)
	switch method {
	case "turn/started", "turn/completed", "item/started", "item/completed", "serverRequest/resolved",
		"mcpServer/startupStatus/updated", "thread/settings/updated":
	case "item/fileChange/patchUpdated":
		v.rewritten(readPatchUpdate(params))
		return
	default:
		return
	}
	if json.Unmarshal(params, &p) != nil {
		return
	}
	if method == "serverRequest/resolved" { // of any thread: the requests of all are kept
		v.resolvedAsk(p.RequestID)
		return
	}
	if method == "mcpServer/startupStatus/updated" {
		if strings.HasPrefix(p.Name, messagingName) && (p.ThreadID == "" || v.Thread == "" || p.ThreadID == v.Thread) {
			_ = json.Unmarshal(p.Status, &v.Tool)
		}
		return
	}
	if p.Item.Type == "mcpToolCall" && (method == "item/started" || method == "item/completed") {
		var call struct {
			ID        string          `json:"id"`
			Server    string          `json:"server"`
			Tool      string          `json:"tool"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if json.Unmarshal(readItem(params), &call) == nil && call.ID != "" {
			if method == "item/started" {
				v.runningToolCall(p.ThreadID, p.TurnID, call.ID, call.Server, call.Tool, call.Arguments)
			} else {
				v.endToolCall(p.ThreadID, p.TurnID, call.ID)
			}
		}
	}
	switch {
	case method == "turn/completed":
		v.turnOver(p.ThreadID, p.Turn.ID)
	case p.Item.Type == "fileChange":
		v.announced(newPatch(p.ThreadID, p.TurnID, p.Item.ID, p.Item.Changes), method == "item/completed")
	}
	if p.ThreadID != v.Thread {
		// While the session's own thread is not named yet, any turn can be its own.
		if v.Thread != "" && p.ThreadID != "" {
			switch {
			case method == "turn/started":
				v.subBegan(p.ThreadID, p.Turn.ID, at)
			case method == "turn/completed":
				v.subOver(turnRef{p.ThreadID, p.Turn.ID}, at)
			case method == "item/started" && p.Item.Type == "commandExecution":
				v.subRan(p.ThreadID, p.TurnID, p.Item.ID, at)
			}
		}
		if method == "turn/completed" && p.Turn.Error != nil {
			v.spentTurn(false, failureCause(p.Turn.Error.Info), at)
		}
		return
	}
	switch method {
	case "turn/started":
		if v.ProbeCall != 0 && v.Probe == "" {
			v.Probe = p.Turn.ID
		}
		if p.Turn.ID != v.Probe && p.Turn.ID != "" {
			v.Torn = v.Torn && v.Turn == p.Turn.ID
			v.begin(p.Turn.ID, at)
		}
	case "turn/completed":
		if p.Turn.ID == v.Probe || p.Turn.ID == "" {
			return
		}
		e := turnEnd{ID: p.Turn.ID, Outcome: p.Turn.Status}
		if p.Turn.Error != nil {
			e.Cause = failureCause(p.Turn.Error.Info)
		}
		v.callsOver(e.ID)
		v.end(e, at)
		v.spentTurn(true, e.Cause, at)
	case "item/started", "item/completed":
		switch {
		case p.Item.Type == "userMessage" && p.Item.ClientID != "":
			if s := v.message(p.Item.ClientID); s != nil {
				s.seen = true
			}
		case p.Item.Type == "commandExecution" && p.TurnID != "":
			if v.CommandsOf != p.TurnID {
				v.CommandsOf, v.Commands = p.TurnID, nil
			}
			if !slices.Contains(v.Commands, p.Item.ID) {
				v.Commands = append(v.Commands, p.Item.ID)
			}
		}
	case "thread/settings/updated":
		v.Model, v.Effort = p.Settings.Model, p.Settings.Effort
	}
}

// readItem returns the item object of an item/started or item/completed frame.
func readItem(params json.RawMessage) json.RawMessage {
	var p struct {
		Item json.RawMessage `json:"item"`
	}
	if json.Unmarshal(params, &p) != nil {
		return nil
	}
	return p.Item
}

func (v *view) begin(turn string, at time.Time) {
	v.Blind = false
	if v.Turn != turn {
		v.beginTurn()
		v.overBut(turn)
		v.Turn, v.Since = turn, at
	}
}

func (v *view) end(e turnEnd, at time.Time) {
	v.Blind = false // but not Torn: a sub-agent's request does not end with this turn
	v.Last = &e
	if v.Turn == e.ID || v.Turn == "" {
		v.Turn, v.Since = "", at
	}
	for _, s := range v.sent {
		s.over = s.over || s.turn == e.ID
	}
}

// overBut ends, for the messages, every turn but this one: a thread runs one at a time.
func (v *view) overBut(turn string) {
	for _, s := range v.sent {
		s.over = s.over || (s.turn != "" && s.turn != turn)
	}
}

// sub is what is kept of a sub-agent's thread, made when there is none yet.
func (v *view) sub(thread string) *subThread {
	if t := v.subOf(thread); t != nil {
		return t
	}
	t := &subThread{thread: thread}
	v.subs = append(v.subs, t)
	return t
}

func (v *view) subOf(thread string) *subThread {
	for _, t := range v.subs {
		if t.thread == thread {
			return t
		}
	}
	return nil
}

func (v *view) subBegan(thread, turn string, at time.Time) {
	if turn == "" {
		return
	}
	if t := v.sub(thread); t.turn != turn {
		t.turn, t.since = turn, at
		t.commandsOf, t.commands, t.unnamed = turn, nil, false // each is named from here on
	}
}

// subOver: a sub-agent's turn has ended.
func (v *view) subOver(of turnRef, at time.Time) {
	if of.turn == "" {
		return
	}
	t := v.sub(of.thread)
	t.over = of.turn
	if t.turn != of.turn {
		return
	}
	t.turn = ""
	if _, n := v.subsAtWork(); n == 0 && v.Turn == "" {
		v.Since = at // the session is at rest from here on
	}
}

// subRan: a turn of a sub-agent has started a command, which says that it runs.
func (v *view) subRan(thread, turn, item string, at time.Time) {
	if turn == "" || item == "" {
		return
	}
	t := v.sub(thread)
	if t.turn == "" && t.over != turn {
		t.turn, t.since = turn, at
	}
	if t.commandsOf != turn { // its start was not read
		t.commandsOf, t.commands, t.unnamed = turn, nil, v.gaps > 0 || v.unlisted
	}
	if !slices.Contains(t.commands, item) {
		t.commands = append(t.commands, item)
	}
}

// subsAtWork says how many sub-agents have a turn running, and since when the first of
// them does.
func (v *view) subsAtWork() (since time.Time, n int) {
	for _, t := range v.subs {
		if t.turn == "" {
			continue
		}
		if n == 0 || t.since.Before(since) {
			since = t.since
		}
		n++
	}
	return since, n
}

// running are the turns that run: the session's own first, then its sub-agents'.
func (v *view) running() (out []turnRef) {
	if v.Turn != "" {
		out = append(out, turnRef{v.Thread, v.Turn})
	}
	for _, t := range v.subs {
		if t.turn != "" {
			out = append(out, turnRef{t.thread, t.turn})
		}
	}
	return out
}

// commandsOf are the command items a turn is known to have started. unnamed says that
// there may be others, which cannot be named.
func (v *view) commandsOf(of turnRef) (items []string, unnamed bool) {
	if of.thread == v.Thread {
		if v.CommandsOf != of.turn {
			return nil, false
		}
		return slices.Clone(v.Commands), false
	}
	switch t := v.subOf(of.thread); {
	case t == nil: // a gap took what was known of the thread
		return nil, v.gaps > 0
	case t.commandsOf == of.turn:
		return slices.Clone(t.commands), t.unnamed
	}
	return nil, false // another turn of the thread has begun since
}

// listed is what the server said of the sub-agents' turns that run, asked when the view had
// counted this many gaps. The journal is newer where it has spoken of a thread's turn.
// complete says that the answer covers every sub-agent.
func (v *view) listed(running []turnRef, complete bool, gaps int, at time.Time) {
	if v.gaps != gaps || v.Exited {
		return
	}
	for _, r := range running {
		t := v.sub(r.thread)
		if t.turn != "" || t.over == r.turn {
			continue
		}
		t.turn, t.since = r.turn, at
		if t.commandsOf != r.turn { // the journal has not said that it started
			t.commandsOf, t.commands, t.unnamed = r.turn, nil, v.gaps > 0 || v.unlisted
		}
	}
	if complete {
		v.unlisted = false
	}
}

// found is what the server said the thread does, after a gap. It counts only while no
// newer record has said it.
func (v *view) found(turn string, at time.Time) {
	if v.Blind {
		v.Turn, v.Since, v.Blind = turn, at, false
	}
}

// quiet: no turn runs and nothing is outstanding, so the frames up to here need not be
// read again.
func (v *view) quiet() bool {
	_, subs := v.subsAtWork()
	return v.Turn == "" && subs == 0 && !v.unlisted && !v.Blind && !v.Exited && v.ProbeCall == 0 && len(v.Asks) == 0 && len(v.mcpCalls) == 0 && len(v.patches) == 0 &&
		!slices.ContainsFunc(v.sent, func(m *sent) bool { return !m.settled() })
}

// atRest is a copy for the record.
func (v *view) atRest() *view {
	c := *v
	c.sent, c.patches, c.Commands, c.Calls, c.Asks = nil, nil, slices.Clone(v.Commands), slices.Clone(v.Calls), nil
	c.mcpCalls, c.subs, c.Tracked = nil, nil, true
	c.asksTools = false
	for _, a := range v.Asks {
		kept := *a
		c.Asks = append(c.Asks, &kept)
	}
	c.Spent, c.Said = v.Spent.clone(), maps.Clone(v.Said)
	c.fresh, c.learnt = false, learned{}
	return &c
}

// unauthorized: the last real turn was refused for its sign-in.
func (v *view) unauthorized() bool { return v.Last != nil && v.Last.Cause == causeUnauthorized }

// state is the session's, from the journal alone.
func (v *view) state() fleet.SessionState {
	stamp := func(t time.Time) *fleet.Timestamp {
		if t.IsZero() {
			return nil
		}
		at := t.UTC()
		return &at
	}
	since := func() *fleet.Timestamp { return stamp(v.Since) }
	subSince, subs := v.subsAtWork()
	switch {
	case v.Blind:
		return fleet.UnknownState(fleet.ConfidenceObserved, "a part of the session's journal is gone, and its server has not said yet what it does")
	case v.asking() != nil:
		return v.waitingFor(v.asking())
	case v.Turn != "" && v.Torn:
		return fleet.ObservedState(fleet.StatusWorking, "a turn runs, and a part of the session's journal is gone: a request that waits for an answer may have been lost with it. "+
			"If the turn does not go on, an interrupt ends it", since())
	case v.Turn != "":
		return fleet.ObservedState(fleet.StatusWorking, "a turn has started and has not ended", since())
	case subs > 0:
		return fleet.ObservedState(fleet.StatusWorking, "no turn of the session itself runs, and a sub-agent of it works"+v.mayHaveLost(), stamp(subSince))
	case v.unlisted:
		return fleet.UnknownState(fleet.ConfidenceObserved, "a part of the session's journal is gone, and its server has not said yet which of its sub-agents work")
	}
	st := fleet.ObservedState(fleet.StatusIdle, "the thread is loaded, its guard is proved, and no turn runs"+v.mayHaveLost(), since())
	st.LastTurn = v.Last.report()
	return st
}

// mayHaveLost ends the evidence of every state with no turn after a gap, "" where there was none.
func (v *view) mayHaveLost() string {
	if !v.Torn {
		return ""
	}
	return ". A part of the session's journal is gone: a sub-agent's request that waits for an answer may have been lost with it. " +
		"This is said until a turn starts or an interrupt is answered"
}

// report is how the turn ended, for a client: nil when it completed.
func (e *turnEnd) report() *fleet.TurnEnd {
	switch {
	case e == nil || e.Outcome == "completed":
		return nil
	case e.Outcome == "interrupted":
		return &fleet.TurnEnd{Outcome: "interrupted", Reason: "the turn was stopped before it ended"}
	}
	f, known := turnFailures[e.Cause]
	if !known {
		f.reason = "the turn failed, and Codex gave no reason this service knows"
	}
	return &fleet.TurnEnd{Outcome: "failed", Reason: f.reason, Retryable: f.again}
}

const causeUnauthorized = "unauthorized"

// turnFailures are the server's words for why a turn failed, and what is said of each.
// Its own text is never repeated: it can hold an address or a path.
var turnFailures = map[string]struct {
	reason string
	again  bool
}{
	causeUnauthorized:                {reason: "the provider refused the session's sign-in"},
	causeUsageLimit:                  {reason: "the account's usage limit is reached"},
	"sessionBudgetExceeded":          {reason: "the session's budget is used up"},
	"rateLimitExceeded":              {reason: "the provider limited the rate of requests", again: true},
	"contextWindowExceeded":          {reason: "the conversation no longer fits the model"},
	"serverOverloaded":               {reason: "the provider is overloaded", again: true},
	"internalServerError":            {reason: "the provider had an error of its own", again: true},
	"httpConnectionFailed":           {reason: "the provider could not be reached", again: true},
	"responseStreamConnectionFailed": {reason: "the provider could not be reached", again: true},
	"responseStreamDisconnected":     {reason: "the connection to the provider broke", again: true},
	"responseTooManyFailedAttempts":  {reason: "the provider did not answer, also after several tries", again: true},
	"modelNotFound":                  {reason: "the provider does not have the model"},
	"badRequest":                     {reason: "the provider refused the request"},
	"cyberPolicy":                    {reason: "the provider refused the request under its policy"},
	"bioPolicy":                      {reason: "the provider refused the request under its policy"},
}

// failureCause is the server's word for a failure, "" for one that is not in
// turnFailures. It is a string, or an object with one key.
func failureCause(raw json.RawMessage) string {
	var word string
	if json.Unmarshal(raw, &word) != nil {
		var with map[string]json.RawMessage
		_ = json.Unmarshal(raw, &with)
		for k := range with {
			word = k
		}
	}
	if _, known := turnFailures[word]; !known {
		return ""
	}
	return word
}
