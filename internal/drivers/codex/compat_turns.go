package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/keeper"
)

// The half of `muster compat --codex` about turns: a message and where it goes, the
// refusals the driver reads, commands, approvals, the messaging tool, models, the record,
// usage, a lost sign-in and the other tools (muster #907).
//
// Every check here has a session of its own, which is closed when it is done.

// ---- what the checks have in common ---------------------------------------------

// another starts a session of its own. done closes it.
func (r *compatRun) another(ctx context.Context, mode fleet.PermissionModeState, change ...func(*fleet.SessionSpec)) (s *compatSession, done func(), err error) {
	if r.main == nil {
		return nil, nil, errNoSession
	}
	if s, err = r.create(ctx, mode, change...); err != nil {
		return nil, nil, fmt.Errorf("a session could not be started: %w", err)
	}
	r.toolReady(ctx, s)
	return s, func() {
		// Held requests would keep the server busy while it is stopped.
		if _, err := r.d.Close(context.Background(), fleet.Request{}, s.ref); err != nil {
			r.say("a session of the check could not be closed: %v", err)
		}
	}, nil
}

// reachesTools shows that a command the model calls runs at all. Without it the checks
// that read what a call leads to would fail for what was never tried.
func (r *compatRun) reachesTools(ctx context.Context) error {
	s, done, err := r.another(ctx, autoMode)
	if err != nil {
		return err
	}
	defer done()
	if _, err := r.play(ctx, s, "reach", step{Do: doCommand, Command: "touch reached"}); err != nil {
		return err
	}
	if !s.has("reached") {
		return fmt.Errorf("a command of the model did not run: the tool said %s", itsWords(r.model.said("reach", 0)))
	}
	return nil
}

const (
	autoMode = fleet.PermissionModeState(fleet.PermissionModeAuto)
	askMode  = fleet.PermissionModeState(fleet.PermissionModeDefault)
)

// settle bounds one wait for what should take no time.
const settle = 10 * time.Second

// waitFor waits for ok for at most that long.
func waitFor(ctx context.Context, limit time.Duration, ok func() bool) bool {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	return waitUntil(ctx, ok) == nil
}

func (r *compatRun) link(s *compatSession) (*link, error) {
	s.s.mu.Lock()
	defer s.s.mu.Unlock()
	if s.s.link == nil {
		return nil, errors.New("the session has no server now")
	}
	return s.s.link, nil
}

// request sends the server a request of the check's own about the session's thread. The
// refusal is nil for one that was taken, and the error for no answer at all.
func (r *compatRun) request(ctx context.Context, s *compatSession, method string, params map[string]any, out any) (*rpcError, error) {
	l, err := r.link(s)
	if err != nil {
		return nil, err
	}
	all := map[string]any{"threadId": s.ref.ID}
	for k, v := range params {
		all[k] = v
	}
	ctx, cancel := context.WithTimeout(ctx, settle)
	defer cancel()
	err = l.call(ctx, method, all, out)
	var refused *rpcError
	if errors.As(err, &refused) && !refused.unsent {
		return refused, nil
	}
	return nil, err
}

// words is the input of a turn that says text.
func words(text string) []any {
	return []any{map[string]any{"type": "text", "text": text, "text_elements": []any{}}}
}

// ownID is the id of a message a check writes itself. The prefix is what tells the
// driver that it is not the start's probe.
func ownID(name string) string { return messagePrefix + "muster-compat-" + name }

// running is the turn the session's thread runs, "" for none.
func running(s *compatSession) string {
	s.s.mu.Lock()
	defer s.s.mu.Unlock()
	return s.s.view.Turn
}

// ended is the newest turn that ended, and why it failed.
func ended(s *compatSession) turnEnd {
	s.s.mu.Lock()
	defer s.s.mu.Unlock()
	if s.s.view.Last == nil {
		return turnEnd{}
	}
	return *s.s.view.Last
}

func (r *compatRun) state(ctx context.Context, s *compatSession) fleet.SessionState {
	st, err := r.d.State(ctx, fleet.Request{}, s.ref)
	if err != nil {
		return fleet.SessionState{Evidence: err.Error()}
	}
	return st
}

// message sends text through the driver.
func (r *compatRun) message(ctx context.Context, s *compatSession, text string) (fleet.DeliveryReceipt, error) {
	ctx, cancel := context.WithTimeout(ctx, turnTime)
	defer cancel()
	receipt, err := r.d.Send(ctx, fleet.Request{}, s.ref, text, driver.SendOptions{Submit: true})
	if err != nil {
		return receipt, fmt.Errorf("a message could not be sent: %w", err)
	}
	return receipt, nil
}

// begin has the session's model do the steps, and waits until it was asked the first time.
func (r *compatRun) begin(ctx context.Context, s *compatSession, name string, steps ...step) error {
	r.model.teach(name, steps...)
	receipt, err := r.message(ctx, s, playWord+name)
	if err != nil {
		return err
	}
	if receipt.Outcome != fleet.OutcomeSubmitted {
		return fmt.Errorf("a message was not taken: %s, %s", receipt.Outcome, receipt.Reason)
	}
	if !waitFor(ctx, settle, func() bool { return r.model.last(name) != nil }) {
		return errors.New("a turn started and the model was not asked")
	}
	return nil
}

// idle waits until no turn runs.
func (r *compatRun) idle(ctx context.Context, s *compatSession) bool {
	return waitFor(ctx, turnTime, func() bool { return running(s) == "" && r.state(ctx, s).Status != fleet.StatusWorking })
}

// compatFrame is one line of a session's journal: what was written to the server, or what
// it said.
type compatFrame struct {
	in     bool
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
}

// compatParams is what the checks read of a line's parameters.
type compatParams struct {
	ThreadID string `json:"threadId"`
	TurnID   string `json:"turnId"`
	ItemID   string `json:"itemId"`
	Name     string `json:"name"`
	Status   string `json:"status"`
	// ClientUserMessageID and Input are of a message that was written.
	ClientUserMessageID string `json:"clientUserMessageId"`
	Input               []struct {
		Text string `json:"text"`
	} `json:"input"`
	Item *struct {
		Type          string `json:"type"`
		ID            string `json:"id"`
		ClientID      string `json:"clientId"`
		Command       string `json:"command"`
		Status        string `json:"status"`
		AgentThreadID string `json:"agentThreadId"`
	} `json:"item"`
	Turn *struct {
		ID     string `json:"id"`
		Status string `json:"status"`
		Error  *struct {
			CodexErrorInfo json.RawMessage `json:"codexErrorInfo"`
		} `json:"error"`
	} `json:"turn"`
	Run *struct {
		ID        string `json:"id"`
		EventName string `json:"eventName"`
		Status    string `json:"status"`
	} `json:"run"`
	TokenUsage *struct {
		Total struct {
			Total int64 `json:"totalTokens"`
		} `json:"total"`
		Last struct {
			Total int64 `json:"totalTokens"`
		} `json:"last"`
	} `json:"tokenUsage"`
	RateLimits *struct {
		Primary *struct {
			Used     float64 `json:"usedPercent"`
			ResetsAt int64   `json:"resetsAt"`
		} `json:"primary"`
	} `json:"rateLimits"`
}

func (f compatFrame) params() (p compatParams) {
	_ = json.Unmarshal(f.Params, &p)
	return p
}

// journal reads what the session's keeper has written down.
func (r *compatRun) journal(s *compatSession) ([]compatFrame, error) {
	kept, err := keeper.OpenJournal(filepath.Join(r.d.sessionDir(s.s.key), keeperName))
	if err != nil {
		return nil, fmt.Errorf("the session's journal could not be read: %w", err)
	}
	var out []compatFrame
	for _, rec := range kept.Records {
		f := compatFrame{in: rec.Head.K == frameIn}
		if json.Unmarshal(rec.Body, &f) == nil {
			out = append(out, f)
		}
	}
	return out, nil
}

// waitJournal reads the journal until ok says it holds what is looked for, or the time is
// over. It returns what it read last.
func (r *compatRun) waitJournal(ctx context.Context, s *compatSession, ok func([]compatFrame) bool) (frames []compatFrame, found bool, err error) {
	found = waitFor(ctx, settle, func() bool {
		frames, err = r.journal(s)
		return err != nil || ok(frames)
	})
	return frames, found, err
}

// ---- CX-DELIVERY ----------------------------------------------------------------

// steers is how many messages are written around the end of a turn.
const steers = 40

// clientOf is the id the message with that text was written with, "" for none.
func clientOf(frames []compatFrame, text string) string {
	for _, f := range frames {
		if p := f.params(); f.in && len(p.Input) > 0 && p.Input[0].Text == text {
			return p.ClientUserMessageID
		}
	}
	return ""
}

// itemOf is the turn of the first item that has that client id, and whether it came before
// that turn ended.
func itemOf(frames []compatFrame, client string) (turn string, found, before bool) {
	done := map[string]bool{}
	for _, f := range frames {
		if f.in {
			continue
		}
		p := f.params()
		switch {
		case f.Method == "turn/completed" && p.Turn != nil:
			done[p.Turn.ID] = true
		case (f.Method == "item/started" || f.Method == "item/completed") && p.Item != nil && p.Item.ClientID == client && client != "":
			return p.TurnID, true, !done[p.TurnID]
		}
	}
	return "", false, false
}

// delivery is CX-DELIVERY.
func (r *compatRun) delivery(ctx context.Context) error {
	const id = "CX-DELIVERY"
	s, done, err := r.another(ctx, autoMode)
	if err != nil {
		return err
	}
	defer done()

	// A message that starts a turn, and one that joins it.
	const joins = "muster compat joins the turn"
	r.model.hold("joined")
	defer r.model.release("joined")
	if err := r.begin(ctx, s, "joined"); err != nil {
		return err
	}
	if _, err := r.message(ctx, s, joins); err != nil {
		return err
	}
	r.model.release("joined")
	if !r.idle(ctx, s) {
		return errors.New("a turn with a second message did not end")
	}
	for _, m := range []struct{ what, text string }{{"a message that starts a turn", playWord + "joined"}, {"a message that joins a turn", joins}} {
		frames, err := r.journal(s)
		if err != nil {
			return err
		}
		switch turn, found, before := itemOf(frames, clientOf(frames, m.text)); {
		case !found:
			r.failed(id, "%s did not come back with the id it was given", m.what)
		case !before:
			r.failed(id, "%s came back with its id after its turn %s had ended", m.what, turn)
		default:
			r.passed(id, "%s came back with its id before its turn's end", m.what)
		}
	}
	if err := r.raceSteers(ctx, s); err != nil {
		return err
	}
	return r.cutSteer(ctx, s)
}

// raceSteers writes messages around the end of a turn, straight to the server: every one it
// takes must come back with its id before the turn's end.
func (r *compatRun) raceSteers(ctx context.Context, s *compatSession) error {
	const id = "CX-DELIVERY"
	r.model.teach("raced")
	type try struct{ turn, client string }
	var taken []try
	for i := range steers {
		var started struct {
			Turn struct {
				ID string `json:"id"`
			} `json:"turn"`
		}
		refused, err := r.request(ctx, s, "turn/start", map[string]any{"clientUserMessageId": ownID(fmt.Sprint("start-", i)),
			"input": words(playWord + "raced")}, &started)
		if err != nil {
			return err
		}
		if refused != nil {
			return fmt.Errorf("a turn was not started: %s", itsWords(refused.Message))
		}
		// A turn takes some tens of milliseconds, so the waits reach over its end.
		time.Sleep(time.Duration(i) * 2 * time.Millisecond)
		client := ownID(fmt.Sprint("steer-", i))
		refused, err = r.request(ctx, s, "turn/steer", map[string]any{"expectedTurnId": started.Turn.ID, "clientUserMessageId": client,
			"input": words("muster compat steers around the end")}, nil)
		if err != nil {
			return err
		}
		if refused == nil {
			taken = append(taken, try{started.Turn.ID, client})
		}
		if !waitFor(ctx, turnTime, func() bool { return ended(s).ID == started.Turn.ID && running(s) == "" }) {
			return errors.New("a turn did not end")
		}
	}
	if len(taken) == 0 {
		r.errored(id, "none of %d messages around a turn's end was taken, so nothing is known of the end", steers)
		return nil
	}
	frames, err := r.journal(s)
	if err != nil {
		return err
	}
	late := 0
	for _, t := range taken {
		if turn, found, before := itemOf(frames, t.client); !found || turn != t.turn || !before {
			late++
		}
	}
	if late > 0 {
		r.failed(id, "%d of %d messages the server took around a turn's end did not come back before that turn ended", late, len(taken))
		return nil
	}
	r.passed(id, "%d of %d messages around a turn's end were taken, each with its item before the end", len(taken), steers)
	return nil
}

// cutSteer has a message join a turn that is then stopped: the model must get it, once.
func (r *compatRun) cutSteer(ctx context.Context, s *compatSession) error {
	const id, lost = "CX-DELIVERY", "muster compat joins a turn that is stopped"
	r.model.hold("cut")
	defer r.model.release("cut")
	if err := r.begin(ctx, s, "cut"); err != nil {
		return err
	}
	if _, err := r.message(ctx, s, lost); err != nil {
		return err
	}
	if _, err := r.d.Interrupt(ctx, fleet.Request{}, s.ref); err != nil {
		return fmt.Errorf("the turn could not be stopped: %w", err)
	}
	r.model.release("cut")
	// times is how often the newest request of the thread has the message.
	times := func() (n int) {
		if q := r.model.newestOf(string(s.ref.ID)); q != nil {
			for _, item := range q.input {
				n += bytes.Count(item, []byte(lost))
			}
		}
		return n
	}
	waitFor(ctx, settle, func() bool { return times() > 0 && running(s) == "" })
	switch n := times(); n {
	case 1:
		r.passed(id, "a message that joined a turn that was then stopped reached the model once")
	case 0:
		r.failed(id, "a message that joined a turn that was then stopped never reached the model")
	default:
		r.failed(id, "a message that joined a turn that was then stopped reached the model %d times", n)
	}
	return nil
}

// ---- CX-WORDS -------------------------------------------------------------------

// noSuchTurn is the id of a turn nobody started.
const noSuchTurn = "01a00000-0000-7000-8000-6d7573746572"

// refusalWords is CX-WORDS: the refusals the driver reads, by the functions it reads them
// with.
func (r *compatRun) refusalWords(ctx context.Context) error {
	const id = "CX-WORDS"
	s, done, err := r.another(ctx, autoMode)
	if err != nil {
		return err
	}
	defer done()
	steer := func(turn string) (string, map[string]any) {
		return "turn/steer", map[string]any{"expectedTurnId": turn, "clientUserMessageId": ownID("words"), "input": words("muster compat words")}
	}
	interrupt := func(turn string) (string, map[string]any) { return "turn/interrupt", map[string]any{"turnId": turn} }
	start := func() (string, map[string]any) {
		return "turn/start", map[string]any{"clientUserMessageId": ownID("words-2"), "input": words("muster compat words")}
	}
	noTurnToSteer := func(e *rpcError) bool { return whyNotTaken(e) == noTurn }
	busy := func(e *rpcError) bool { return whyNotTaken(e) == notSteerable }

	// judge sends one request that must be refused in words the driver knows.
	judge := func(what string, read func(*rpcError) bool, method string, params map[string]any) error {
		refused, err := r.request(ctx, s, method, params, nil)
		switch {
		case err != nil:
			return err
		case refused == nil:
			r.failed(id, "%s was taken", what)
		case !read(refused):
			r.failed(id, "%s is refused in words the driver does not know: %s", what, itsWords(refused.Message))
		default:
			r.passed(id, "%s is refused with %s", what, itsWords(refused.Message))
		}
		return nil
	}
	m, p := steer(noSuchTurn)
	if err := judge("a message for a turn while none runs", noTurnToSteer, m, p); err != nil {
		return err
	}
	m, p = interrupt(noSuchTurn)
	if err := judge("an interrupt while no turn runs", turnIsOver, m, p); err != nil {
		return err
	}
	// The id of a sub-agent that is gone, as the driver's interrupt may still name it.
	m, p = interrupt(noSuchTurn)
	p["threadId"] = noSuchTurn
	if err := judge("an interrupt of a thread nobody has", threadIsGone, m, p); err != nil {
		return err
	}

	r.model.hold("words")
	defer r.model.release("words")
	if err := r.begin(ctx, s, "words"); err != nil {
		return err
	}
	m, p = steer(noSuchTurn)
	if err := judge("a message for another turn than the running one", noTurnToSteer, m, p); err != nil {
		return err
	}
	m, p = interrupt(noSuchTurn)
	if err := judge("an interrupt of another turn than the running one", turnIsOver, m, p); err != nil {
		return err
	}
	r.model.release("words")
	if !r.idle(ctx, s) {
		return errors.New("a turn did not end")
	}

	// A compaction takes no message.
	r.model.hold("words")
	asked := r.model.requests()
	if refused, err := r.request(ctx, s, "thread/compact/start", nil, nil); err != nil || refused != nil {
		if refused != nil {
			err = fmt.Errorf("a compaction could not be started: %s", itsWords(refused.Message))
		}
		return err
	}
	if !waitFor(ctx, settle, func() bool { return running(s) != "" && r.model.requests() > asked }) {
		r.errored(id, "no compaction asked the model, so how one refuses a message is not known")
		return nil
	}
	m, p = steer(running(s))
	if err := judge("a message for a compaction", busy, m, p); err != nil {
		return err
	}
	m, p = start()
	if err := judge("a new turn during a compaction", busy, m, p); err != nil {
		return err
	}
	receipt, err := r.message(ctx, s, "muster compat during a compaction")
	if err != nil {
		return err
	}
	if receipt.Outcome == fleet.OutcomeRefused && receipt.ClearsByItself {
		r.passed(id, "the driver refuses a message during a compaction, as one the service holds")
	} else {
		r.failed(id, "the driver says %s of a message during a compaction: %s", receipt.Outcome, receipt.Reason)
	}
	r.model.release("words")
	r.idle(ctx, s)
	return nil
}

// ---- CX-COMMANDS ----------------------------------------------------------------

type compatCommand struct {
	ItemID  string `json:"itemId"`
	Command string `json:"command"`
}

// commandsOf is the list of the commands that run for a thread of the session: its own,
// or a sub-agent's.
func (r *compatRun) commandsOf(ctx context.Context, s *compatSession, thread string) (all []compatCommand, err error) {
	params := map[string]any{"threadId": thread}
	for range 100 {
		var page struct {
			Data []compatCommand `json:"data"`
			Next *string         `json:"nextCursor"`
		}
		refused, err := r.request(ctx, s, "thread/backgroundTerminals/list", params, &page)
		if err != nil {
			return nil, err
		}
		if refused != nil {
			return nil, fmt.Errorf("the commands could not be listed: %s", itsWords(refused.Message))
		}
		all = append(all, page.Data...)
		if page.Next == nil {
			break
		}
		params["cursor"] = *page.Next
	}
	return all, nil
}

func ids(commands []compatCommand) (out []string) {
	for _, c := range commands {
		out = append(out, c.ItemID)
	}
	return out
}

// commandEnds is CX-COMMANDS.
func (r *compatRun) commandEnds(ctx context.Context) error {
	const id = "CX-COMMANDS"
	s, done, err := r.another(ctx, autoMode)
	if err != nil {
		return err
	}
	defer done()
	// Long enough to be there all through, and short enough to be no trouble if one stays.
	if _, err := r.play(ctx, s, "earlier", step{Do: doCommand, Command: "exec sleep 121", Leave: true}); err != nil {
		return err
	}
	var listed []compatCommand
	waitFor(ctx, settle, func() bool {
		listed, err = r.commandsOf(ctx, s, string(s.ref.ID))
		return err != nil || len(listed) == 1
	})
	if err != nil {
		return err
	}
	if len(listed) != 1 {
		r.failed(id, "a command that goes on after its turn is not listed: %d are; the tool said %s", len(listed), itsWords(r.model.said("earlier", 0)))
		return nil
	}
	earlier := listed[0].ItemID

	r.model.teach("stopped", step{Do: doCommand, Command: "exec sleep 122", Leave: true}, step{Do: doCommand, Command: "exec sleep 123"})
	if _, err := r.message(ctx, s, playWord+"stopped"); err != nil {
		return err
	}
	all := waitFor(ctx, settle, func() bool {
		listed, err = r.commandsOf(ctx, s, string(s.ref.ID))
		return err != nil || len(listed) == 3
	})
	if err != nil {
		return err
	}
	if !all {
		r.failed(id, "of a running turn's two commands %d are listed", max(len(listed)-1, 0))
		return nil
	}
	// The list is answered from the server's own store, and the item/started of a command
	// goes out through its event loop, so the list can be answered first (muster #968). The
	// turn is read on every look: the word that it started comes by that loop too.
	_, named, err := r.waitJournal(ctx, s, func(frames []compatFrame) bool {
		turn, items := running(s), map[string]bool{}
		for _, f := range frames {
			if p := f.params(); !f.in && f.Method == "item/started" && p.Item != nil && p.TurnID == turn && p.Item.Type == "commandExecution" {
				items[p.Item.ID] = true
			}
		}
		return !slices.ContainsFunc(listed, func(c compatCommand) bool { return c.ItemID != earlier && !items[c.ItemID] })
	})
	if err != nil {
		return err
	}
	if !named {
		r.failed(id, "a command of the running turn is not listed under its item")
		return nil
	}
	ack, err := r.d.Interrupt(ctx, fleet.Request{}, s.ref)
	if err != nil {
		return fmt.Errorf("the turn could not be stopped: %w", err)
	}
	if !r.idle(ctx, s) {
		r.failed(id, "the turn did not end at an interrupt")
		return nil
	}
	gone := waitFor(ctx, settle, func() bool {
		listed, err = r.commandsOf(ctx, s, string(s.ref.ID))
		return err != nil || slices.Equal(ids(listed), []string{earlier})
	})
	switch {
	case err != nil:
		return err
	case !slices.Contains(ids(listed), earlier):
		r.failed(id, "an interrupt ended a command of an earlier turn")
	case !gone:
		r.failed(id, "%d commands of the interrupted turn still run; the driver says %s", len(listed)-1, itsWords(ack.Note))
	default:
		r.passed(id, "an interrupted turn's commands were listed under their items and ended, and an earlier turn's goes on")
	}
	return r.subEnds(ctx, s)
}

// subEnds: an interrupt also stops a sub-agent that works, with its command.
func (r *compatRun) subEnds(ctx context.Context, s *compatSession) error {
	const id = "CX-COMMANDS"
	l, err := r.link(s)
	if err != nil {
		return err
	}
	r.model.teach("lingerer", step{Do: doCommand, Command: "exec sleep 124"})
	if err := r.begin(ctx, s, "lingering", step{Do: doSpawn, Play: "lingerer"}, step{Do: doWait}); err != nil {
		return err
	}
	var working []turnRef
	var listed []compatCommand
	there := waitFor(ctx, turnTime, func() bool {
		if working, _, err = workingSubs(ctx, l, string(s.ref.ID)); err != nil || len(working) != 1 {
			return err != nil
		}
		listed, err = r.commandsOf(ctx, s, working[0].thread)
		return err != nil || len(listed) == 1
	})
	if err != nil {
		return err
	}
	if !there {
		r.failed(id, "a sub-agent that runs a command is not named as working with it: %d work, %d commands of it are listed", len(working), len(listed))
		return nil
	}
	thread := working[0].thread
	ack, err := r.d.Interrupt(ctx, fleet.Request{}, s.ref)
	if err != nil {
		r.failed(id, "an interrupt while a sub-agent works did not stop it all: %s", itsWords(err.Error()))
		return nil
	}
	if !r.idle(ctx, s) {
		r.failed(id, "after an interrupt while a sub-agent worked the session reads %s", r.state(ctx, s).Status)
		return nil
	}
	gone := waitFor(ctx, settle, func() bool {
		listed, err = r.commandsOf(ctx, s, thread)
		return err != nil || len(listed) == 0
	})
	if err != nil {
		return err
	}
	switch working, complete, err := workingSubs(ctx, l, string(s.ref.ID)); {
	case err != nil:
		return err
	case len(working) != 0 || !complete:
		r.failed(id, "a sub-agent still works after an interrupt; the driver says %s", itsWords(ack.Note))
	case !gone:
		r.failed(id, "a command of a stopped sub-agent still runs; the driver says %s", itsWords(ack.Note))
	default:
		r.passed(id, "an interrupt stopped a sub-agent's turn and ended its command")
	}
	return nil
}

// ---- CX-ASK ---------------------------------------------------------------------

// answerer answers the approval requests of one session.
type answerer struct {
	r     *compatRun
	s     *compatSession
	nonce string // of the newest request that was answered
}

// next waits for the next request a person is asked, and reports false for a turn that
// ended with none.
func (a *answerer) next(ctx context.Context) (state fleet.SessionState, asked bool) {
	waitFor(ctx, turnTime, func() bool {
		state = a.r.state(ctx, a.s)
		if state.Status == fleet.StatusWaitingInput && state.Prompt != nil && state.Prompt.Nonce != a.nonce {
			asked = true
			return true
		}
		return running(a.s) == "" && state.Status != fleet.StatusWorking && state.Status != fleet.StatusWaitingInput
	})
	return state, asked
}

func (a *answerer) answer(ctx context.Context, state fleet.SessionState, response fleet.Response) error {
	a.nonce = state.Prompt.Nonce
	if !response.Cancel {
		response.Nonce = a.nonce
	}
	receipt, err := a.r.d.Respond(ctx, fleet.Request{}, a.s.ref, response)
	if err != nil {
		return fmt.Errorf("a request could not be answered: %w", err)
	}
	if receipt.Outcome != fleet.OutcomeSubmitted {
		return fmt.Errorf("an answer was not taken: %s, %s", receipt.Outcome, receipt.Reason)
	}
	return nil
}

// The driver's options, by their numbers.
const (
	choiceRefuse = 1
	choiceAllow  = 2
)

// expected is one request that must come, with words its question holds.
type expected struct {
	what  string
	words []string
}

// allow waits for that request, checks what a person is shown and allows it.
func (a *answerer) allow(ctx context.Context, want expected) (ok bool, err error) {
	const id = "CX-ASK"
	state, asked := a.next(ctx)
	if !asked {
		a.r.failed(id, "%s was not asked of a person", want.what)
		return false, nil
	}
	for _, word := range want.words {
		if !strings.Contains(state.Prompt.Question, word) {
			a.r.failed(id, "the question about %s does not show %q: %s", want.what, word, itsWords(state.Prompt.Question))
		}
	}
	choice := choiceAllow
	if !slices.Equal(state.Prompt.Options, []string{"Refuse", "Allow"}) {
		a.r.failed(id, "%s cannot be allowed: a person is offered %v", want.what, state.Prompt.Options)
		choice = choiceRefuse
	}
	return true, a.answer(ctx, state, fleet.Response{Choice: choice})
}

// approvals is CX-ASK.
func (r *compatRun) approvals(ctx context.Context) error {
	s, done, err := r.another(ctx, askMode)
	if err != nil {
		return err
	}
	defer done()
	a := &answerer{r: r, s: s}
	for _, part := range []func(context.Context, *answerer) error{r.askAllowed, r.askRefused, r.askCancelled, r.askInterrupted, r.askSub, r.askForged} {
		if err := part(ctx, a); err != nil {
			return err
		}
	}
	return nil
}

// askAllowed: each kind of call is asked of a person, shown as the driver reads it, and
// runs once allowed.
func (r *compatRun) askAllowed(ctx context.Context, a *answerer) error {
	const id, patch = "CX-ASK", "muster-compat-patched"
	notes := func(tool, text string) step { return step{Do: doTool, Server: notesServer, Tool: tool, Text: text} }
	if err := r.begin(ctx, a.s, "allowed",
		step{Do: doCommand, Command: "touch ask-command"},
		step{Do: doCommand, Command: "touch ask-command"},
		step{Do: doPatch, File: "ask-patch", Text: patch},
		notes(compatTool, "ask-tool"),
		notes(compatBare, ""),
		notes(compatReadOnly, "")); err != nil {
		return err
	}
	for _, want := range []expected{
		{"a command", []string{"touch ask-command"}},
		{"the same command again", []string{"touch ask-command"}},
		{"a change of a file", []string{"ask-patch", patch}},
		{"a tool-server call", []string{notesServer, compatTool, "ask-tool"}},
		{"a tool-server call without arguments", []string{notesServer, compatBare}},
		{"a tool-server call the server marks read-only", []string{notesServer, compatReadOnly}},
	} {
		if ok, err := a.allow(ctx, want); !ok || err != nil {
			return err
		}
	}
	if !r.idle(ctx, a.s) {
		r.failed(id, "the turn did not end after its requests were allowed")
		return nil
	}
	switch {
	case !a.s.has("ask-command") || !a.s.has("ask-patch"):
		r.failed(id, "an allowed command or change of a file did not happen")
	case !r.model.toolCalled("ask-tool") || !strings.Contains(r.model.said("allowed", 4), "written down"):
		r.failed(id, "an allowed tool-server call was not made")
	default:
		r.passed(id, "a command, a change of a file and a tool-server call, also one without arguments and one the server marks read-only, were asked of a person and ran once allowed")
	}
	// The change's request names only its item, which must have come before it.
	frames, err := r.journal(a.s)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, f := range frames {
		switch p := f.params(); {
		case f.in:
		case f.Method == "item/started" && p.Item != nil:
			seen[p.Item.ID] = true
		case f.Method == askChange && !seen[p.ItemID]:
			r.failed(id, "the request to change a file came before the item that says what changes")
		}
	}
	return nil
}

// askRefused: a refused call does not run, the model is told, and the turn goes on.
func (r *compatRun) askRefused(ctx context.Context, a *answerer) error {
	const id = "CX-ASK"
	if err := r.begin(ctx, a.s, "refused",
		step{Do: doCommand, Command: "touch ask-no"},
		step{Do: doPatch, File: "ask-no-patch", Text: "x"},
		step{Do: doTool, Server: notesServer, Tool: compatTool, Text: "ask-no-tool"},
		step{Do: doCommand, Command: "touch ask-after"}); err != nil {
		return err
	}
	for range 3 {
		state, asked := a.next(ctx)
		if !asked {
			r.failed(id, "a call was not asked of a person after an earlier one was refused")
			return nil
		}
		if err := a.answer(ctx, state, fleet.Response{Choice: choiceRefuse}); err != nil {
			return err
		}
	}
	if ok, err := a.allow(ctx, expected{"the call after the refused ones", []string{"touch ask-after"}}); !ok || err != nil {
		return err
	}
	r.idle(ctx, a.s)
	told := r.model.said("refused", 0) != "" && r.model.said("refused", 1) != "" && r.model.said("refused", 2) != ""
	switch {
	case a.s.has("ask-no") || a.s.has("ask-no-patch") || r.model.toolCalled("ask-no-tool"):
		r.failed(id, "a refused call ran")
	case !told:
		r.failed(id, "the model was not told of a refused call")
	case !a.s.has("ask-after"):
		r.failed(id, "the turn did not go on after a refusal")
	default:
		r.passed(id, "refused calls did not run, the model was told, and the turn went on")
	}
	return nil
}

// askCancelled: a cancelled command or change ends the turn, a cancelled tool-server call
// drops only that call.
func (r *compatRun) askCancelled(ctx context.Context, a *answerer) error {
	const id = "CX-ASK"
	for _, c := range []struct {
		name, what string
		call       step
		ends       bool
	}{
		{"cancelcommand", "a command", step{Do: doCommand, Command: "touch ask-cancel"}, true},
		{"cancelpatch", "a change of a file", step{Do: doPatch, File: "ask-cancel-patch", Text: "x"}, true},
		{"canceltool", "a tool-server call", step{Do: doTool, Server: notesServer, Tool: compatTool, Text: "ask-cancel-tool"}, false},
	} {
		if err := r.begin(ctx, a.s, c.name, c.call, step{Do: doCommand, Command: "touch next-" + c.name}); err != nil {
			return err
		}
		state, asked := a.next(ctx)
		if !asked {
			r.failed(id, "%s was not asked of a person", c.what)
			return nil
		}
		if err := a.answer(ctx, state, fleet.Response{Cancel: true}); err != nil {
			return err
		}
		state, asked = a.next(ctx)
		if !asked {
			state = r.state(ctx, a.s)
		}
		switch {
		case c.ends && (asked || r.model.said(c.name, 0) != ""):
			r.failed(id, "a cancel of %s did not end the turn", c.what)
		case c.ends && ended(a.s).Outcome != "interrupted":
			r.failed(id, "a turn that was cancelled at %s ended as %s", c.what, itsWords(ended(a.s).Outcome))
		case c.ends:
			r.passed(id, "a cancel of %s ended the turn", c.what)
		case !asked:
			r.failed(id, "a cancel of %s ended the turn; it drops only the call", c.what)
		case r.model.toolCalled("ask-cancel-tool"):
			r.failed(id, "a cancelled tool-server call was made")
		default:
			r.passed(id, "a cancel of %s dropped that call, and the turn went on", c.what)
		}
		if asked {
			if err := a.answer(ctx, state, fleet.Response{Choice: choiceRefuse}); err != nil {
				return err
			}
		}
		if !r.idle(ctx, a.s) {
			r.failed(id, "the turn did not end after a cancel of %s", c.what)
			return nil
		}
		if a.s.has("ask-cancel") || a.s.has("ask-cancel-patch") {
			r.failed(id, "a cancelled call ran")
		}
	}
	return nil
}

// askInterrupted: an interrupt takes the request back, and the next message is read.
func (r *compatRun) askInterrupted(ctx context.Context, a *answerer) error {
	const id = "CX-ASK"
	if err := r.begin(ctx, a.s, "halted", step{Do: doCommand, Command: "touch ask-halted"}); err != nil {
		return err
	}
	state, asked := a.next(ctx)
	if !asked {
		r.failed(id, "a command was not asked of a person")
		return nil
	}
	a.nonce = state.Prompt.Nonce
	if _, err := r.d.Interrupt(ctx, fleet.Request{}, a.s.ref); err != nil {
		return fmt.Errorf("the turn could not be stopped: %w", err)
	}
	back := waitFor(ctx, settle, func() bool { return running(a.s) == "" && r.state(ctx, a.s).Status == fleet.StatusIdle })
	if !back {
		r.failed(id, "after an interrupt the session still reads %s", r.state(ctx, a.s).Status)
		return nil
	}
	if _, err := r.play(ctx, a.s, "readnext"); err != nil {
		r.failed(id, "after an interrupt took a request back, the next message was not read: %s", err.Error())
		return nil
	}
	r.passed(id, "an interrupt took the request back, and the next message was read")
	return nil
}

// askSub: a sub-agent's request is a person's too, and an interrupt takes it back with the
// sub-agent's turn.
func (r *compatRun) askSub(ctx context.Context, a *answerer) error {
	const id = "CX-ASK"
	parent := func(name, child string) error {
		r.model.teach(child, step{Do: doCommand, Command: "touch ask-" + child})
		return r.begin(ctx, a.s, name, step{Do: doSpawn, Play: child}, step{Do: doWait})
	}
	if err := parent("parent", "asker"); err != nil {
		return err
	}
	if ok, err := a.allow(ctx, expected{"a sub-agent's command", []string{"sub-agent", "touch ask-asker"}}); !ok || err != nil {
		return err
	}
	if !waitFor(ctx, turnTime, func() bool { return a.s.has("ask-asker") && running(a.s) == "" }) {
		r.failed(id, "a sub-agent's allowed command did not run")
		return nil
	}
	r.passed(id, "a sub-agent's command was asked of a person and ran once allowed")

	if err := parent("parenttwo", "askertwo"); err != nil {
		return err
	}
	state, asked := a.next(ctx)
	if !asked {
		r.failed(id, "a second sub-agent's command was not asked of a person")
		return nil
	}
	a.nonce = state.Prompt.Nonce
	if _, err := r.d.Interrupt(ctx, fleet.Request{}, a.s.ref); err != nil {
		return fmt.Errorf("the turn could not be stopped: %w", err)
	}
	if !waitFor(ctx, settle, func() bool { return r.state(ctx, a.s).Status == fleet.StatusIdle }) {
		r.failed(id, "after an interrupt while a sub-agent's request was open the session reads %s", r.state(ctx, a.s).Status)
		return nil
	}
	if a.s.has("ask-askertwo") {
		r.failed(id, "a sub-agent's command ran although its request was never answered")
		return nil
	}
	r.passed(id, "an interrupt stopped the sub-agent and took its request back")
	return nil
}

// ---- CX-MESSAGING ---------------------------------------------------------------

// messaging is CX-MESSAGING.
func (r *compatRun) messaging(ctx context.Context) error {
	const id, mark = "CX-MESSAGING", "muster-compat-messaged"
	s, done, err := r.another(ctx, askMode)
	if err != nil {
		return err
	}
	defer done()
	raw, err := os.ReadFile(r.d.credentials.PathFor(DefaultRuntime, string(s.ref.ID)))
	token := string(bytes.TrimSpace(raw))
	if err != nil || token == "" {
		return errors.New("the session has no credential of its own to look for")
	}
	server := r.toolServer(s)
	switch st := r.state(ctx, s); {
	case st.MessagingTool == nil || !st.MessagingTool.Available:
		why := "nothing is said of it"
		if st.MessagingTool != nil {
			why = st.MessagingTool.Reason
		}
		r.failed(id, "the session's tool server does not read as connected: %s", why)
	default:
		r.passed(id, "the session's tool server reads as connected")
	}
	frames, err := r.journal(s)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(frames, func(f compatFrame) bool {
		p := f.params()
		return !f.in && f.Method == "mcpServer/startupStatus/updated" && p.ThreadID == string(s.ref.ID) && p.Name == server
	}) {
		r.passed(id, "the notice of a tool server names the thread and the server")
	} else {
		r.failed(id, "no notice names the thread and the session's tool server")
	}

	state, err := r.play(ctx, s, "messaged", step{Do: doTool, Server: server, Tool: compatTool, Text: mark})
	if err != nil {
		return err
	}
	switch {
	case state.Status == fleet.StatusWaitingInput:
		r.failed(id, "a person was asked about a call of the messaging tool")
	case !r.model.toolCalled(mark):
		r.failed(id, "the messaging tool was not called: the tool said %s", itsWords(r.model.said("messaged", 0)))
	case r.model.bearer(mark) != "Bearer "+token:
		r.failed(id, "the call did not carry the session's credential in the header it was given")
	default:
		r.passed(id, "the messaging tool was called with the session's credential, and nobody was asked")
	}

	for _, dir := range []struct{ what, path string }{{"signed-in home", r.d.seats.seatDir(s.s.record().Seat)}, {"folder", r.d.sessionDir(s.s.key)}} {
		found, err := filesWith(dir.path, []byte(token))
		if err != nil {
			return err
		}
		if len(found) > 0 {
			r.failed(id, "the credential is written in the session's %s: %s", dir.what, strings.Join(found, ", "))
		} else {
			r.passed(id, "the credential is in no file of the session's %s", dir.what)
		}
	}
	return nil
}

// filesWith are the files under dir that hold the text, in any case of its letters.
func filesWith(dir string, text []byte) (found []string, err error) {
	low := bytes.ToLower(text)
	err = filepath.WalkDir(dir, func(path string, e fs.DirEntry, err error) error {
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return nil // a file that went while it was looked at
		case err != nil || !e.Type().IsRegular():
			return err
		}
		raw, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if bytes.Contains(bytes.ToLower(raw), low) {
			name, _ := filepath.Rel(dir, path)
			found = append(found, name)
		}
		return err
	})
	return found, err
}

// ---- CX-MODEL -------------------------------------------------------------------

// models is CX-MODEL.
func (r *compatRun) models(ctx context.Context) error {
	const id = "CX-MODEL"
	s, done, err := r.another(ctx, autoMode)
	if err != nil {
		return err
	}
	defer done()
	l, err := r.link(s)
	if err != nil {
		return err
	}
	list, cancel := context.WithTimeout(ctx, settle)
	all, err := l.readModels(list)
	cancel()
	// One that is not the default, and the default one to change back to.
	listed := func(isDefault bool) (model, bool) {
		for _, m := range all {
			if !m.Hidden && m.Default == isDefault && len(m.Efforts) > 0 {
				return m, true
			}
		}
		return model{}, false
	}
	other, haveOther := listed(false)
	usual, haveUsual := listed(true)
	switch {
	case err != nil:
		r.failed(id, "the list of models could not be read: %s", itsWords(err.Error()))
		return nil
	case !haveOther || !haveUsual:
		r.failed(id, "the list of models does not name a default one and another a turn can change to")
		return nil
	}
	// An effort both take, since the session keeps it when the model is changed back. An
	// ordinary one: the server sends the highest to the model under another name.
	var effort string
	for _, e := range []string{"high", "medium", "low"} {
		if slices.Contains(other.Efforts, e) && slices.Contains(usual.Efforts, e) {
			effort = e
			break
		}
	}
	if effort == "" {
		r.failed(id, "the models %s and %s have no ordinary effort in common", usual.ID, other.ID)
		return nil
	}
	// switched has the next turn run on that model, and judges what reached the model and
	// what the server says of the thread.
	switched := func(play, when string, m model, effort string) error {
		// The model first: an effort is one the model of the next turn has.
		for _, c := range []struct {
			what, to string
			change   func(context.Context, fleet.Request, fleet.SessionRef, string) (fleet.DeliveryReceipt, error)
		}{{"model", m.ID, r.d.SwitchModel}, {"effort", effort, r.d.SwitchEffort}} {
			receipt, err := c.change(ctx, fleet.Request{}, s.ref, c.to)
			if err != nil || receipt.Outcome == fleet.OutcomeRefused {
				r.failed(id, "%s, the %s of the next turn could not be changed: %s", when, c.what, itsWords(receipt.Reason))
				return err
			}
		}
		if _, err := r.play(ctx, s, play); err != nil {
			return err
		}
		var sent struct {
			Model     string `json:"model"`
			Reasoning struct {
				Effort string `json:"effort"`
			} `json:"reasoning"`
		}
		_ = json.Unmarshal(r.model.last(play).raw, &sent)
		said := waitFor(ctx, settle, func() bool {
			s.s.mu.Lock()
			defer s.s.mu.Unlock()
			return s.s.view.Model == m.ID && s.s.view.Effort == effort
		})
		switch {
		case sent.Model != m.ID || sent.Reasoning.Effort != effort:
			r.failed(id, "%s, a turn that names %s and %s asked %s with %s", when, m.ID, effort, itsWords(sent.Model), itsWords(sent.Reasoning.Effort))
		case !said:
			r.failed(id, "%s, the server did not say that the thread is on the model and effort a turn named", when)
		default:
			r.passed(id, "%s, the model and effort of a turn reached the model and the thread's settings", when)
		}
		return nil
	}
	if err := switched("modelone", "in a new session", other, effort); err != nil {
		return err
	}
	why, err := r.kill(ctx, s)
	if err != nil {
		return err
	}
	if why != "" {
		r.errored(id, "the session did not come back, so a model after a resume is not known: %s", why)
		return nil
	}
	return switched("modeltwo", "after a resume", usual, effort)
}

// ---- CX-GAP ---------------------------------------------------------------------

// gap is CX-GAP: what the driver asks when records of the journal are gone.
func (r *compatRun) gap(ctx context.Context) error {
	const id = "CX-GAP"
	s, done, err := r.another(ctx, autoMode)
	if err != nil {
		return err
	}
	defer done()
	r.model.hold("gap")
	defer r.model.release("gap")
	if err := r.begin(ctx, s, "gap"); err != nil {
		return err
	}
	turn := running(s)
	var read struct {
		Thread struct {
			Status struct {
				Type string `json:"type"`
			} `json:"status"`
		} `json:"thread"`
	}
	refused, err := r.request(ctx, s, "thread/read", nil, &read)
	switch {
	case err != nil:
		return err
	case refused != nil:
		r.failed(id, "the thread could not be read: %s", itsWords(refused.Message))
	case read.Thread.Status.Type != "active":
		r.failed(id, "a thread with a running turn reads %s", itsWords(read.Thread.Status.Type))
	default:
		r.passed(id, "a thread with a running turn reads active")
	}
	var page struct {
		Data []struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		} `json:"data"`
	}
	refused, err = r.request(ctx, s, "thread/turns/list", map[string]any{"limit": 1, "sortDirection": "desc", "itemsView": "notLoaded"}, &page)
	switch {
	case err != nil:
		return err
	case refused != nil:
		r.failed(id, "the thread's turns could not be listed: %s", itsWords(refused.Message))
	case len(page.Data) != 1 || page.Data[0].ID != turn || page.Data[0].Status != "inProgress":
		r.failed(id, "the newest turn listed is not the running one: %d listed", len(page.Data))
	default:
		r.passed(id, "the newest turn listed is the running one")
	}
	r.model.release("gap")
	r.idle(ctx, s)
	return nil
}

// ---- CX-RESUME: what the session was told ---------------------------------------

// compatInstructions is in the developer instructions of one session.
const compatInstructions = "muster-compat-developer-instructions"

// keptInstructions is the part of CX-RESUME about developer instructions: they are there
// after a resume, after a compaction, and after a resume of a compacted conversation.
func (r *compatRun) keptInstructions(ctx context.Context) error {
	const id = "CX-RESUME"
	file := filepath.Join(r.dir, "instructions.txt")
	if err := os.WriteFile(file, []byte("Say nothing about "+compatInstructions+".\n"), 0o600); err != nil {
		return err
	}
	s, done, err := r.another(ctx, autoMode, func(spec *fleet.SessionSpec) { spec.ContextRef = fleet.AbsolutePath(file) })
	if err != nil {
		return err
	}
	defer done()
	there := func(play, when string) error {
		if _, err := r.play(ctx, s, play); err != nil {
			return err
		}
		if bytes.Contains(r.model.last(play).raw, []byte(compatInstructions)) {
			r.passed(id, "the developer instructions are there %s", when)
		} else {
			r.failed(id, "the developer instructions are not there %s", when)
		}
		return nil
	}
	resume := func() (bool, error) {
		why, err := r.kill(ctx, s)
		if err == nil && why != "" {
			r.errored(id, "the session with developer instructions did not come back: %s", why)
		}
		return why == "", err
	}
	if err := there("keptone", "in a new session"); err != nil {
		return err
	}
	if back, err := resume(); !back || err != nil {
		return err
	}
	if err := there("kepttwo", "after a resume"); err != nil {
		return err
	}
	before := ended(s).ID
	if refused, err := r.request(ctx, s, "thread/compact/start", nil, nil); err != nil || refused != nil {
		if refused != nil {
			err = fmt.Errorf("a compaction could not be started: %s", itsWords(refused.Message))
		}
		return err
	}
	if !waitFor(ctx, turnTime, func() bool { return ended(s).ID != before && running(s) == "" }) {
		return errors.New("a compaction did not end")
	}
	if err := there("keptthree", "after a compaction"); err != nil {
		return err
	}
	if !bytes.Contains(r.model.last("keptthree").raw, []byte(compactedWords)) {
		r.errored(id, "the conversation was not compacted, so what a compaction keeps is not known")
	}
	if back, err := resume(); !back || err != nil {
		return err
	}
	return there("keptfour", "after a resume of a compacted conversation")
}

// ---- CX-USAGE -------------------------------------------------------------------

// spentBy is what the model said the requests of those plays cost.
func (r *compatRun) spentBy(plays ...string) (sum tokens) {
	r.model.mu.Lock()
	defer r.model.mu.Unlock()
	for _, q := range r.model.asked {
		if slices.Contains(plays, q.play) {
			sum = sum.plus(q.spent)
		}
	}
	return sum
}

func sameFigures(a, b fleet.UsageFigures) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return bytes.Equal(x, y)
}

func figuresText(f fleet.UsageFigures) string {
	raw, _ := json.Marshal(f)
	return string(raw)
}

// usageFigures is CX-USAGE.
func (r *compatRun) usageFigures(ctx context.Context) error {
	const id = "CX-USAGE"
	s, done, err := r.another(ctx, autoMode)
	if err != nil {
		return err
	}
	closed := false
	defer func() {
		if !closed {
			done()
		}
	}()
	r.model.teach("counted", step{Do: doCommand, Command: "true"})
	if _, err := r.play(ctx, s, "spending", step{Do: doSpawn, Play: "counted"}, step{Do: doWait}, step{Do: doCommand, Command: "true"}); err != nil {
		return err
	}
	plays := []string{"spending", "counted"}
	// sum waits until the session says what the model did, and judges it.
	wrong := false // a sum that was wrong stays wrong, so it is said once
	sum := func(what string) bool {
		if wrong {
			return false
		}
		want := r.spentBy(plays...).figures()
		var got fleet.UsageFigures
		same := waitFor(ctx, settle, func() bool {
			u := r.state(ctx, s).Usage
			if u == nil {
				return false
			}
			got = u.Figures()
			return sameFigures(got, want)
		})
		if !same {
			r.failed(id, "%s, the session's sum is %s and the model reported %s", what, figuresText(got), figuresText(want))
			wrong = true
		}
		return same
	}
	if sum("after a turn with a sub-agent") {
		r.passed(id, "the sum is what the model reported for each request of the thread and its sub-agent, once")
	}
	frames, err := r.journal(s)
	if err != nil {
		return err
	}
	own := string(s.ref.ID)
	// The count of a turn of the session's own thread came before the turn's end.
	var counted, late, copied, sub bool
	turn := ended(s).ID
	over := false
	for _, f := range frames {
		p := f.params()
		switch {
		case f.in:
		case f.Method == "turn/completed" && p.Turn != nil && p.Turn.ID == turn:
			over = true
		case f.Method == "thread/tokenUsage/updated" && p.TurnID == turn:
			counted, late = true, late || over
		case f.Method == "thread/tokenUsage/updated" && p.ThreadID != own && p.TokenUsage != nil && !sub:
			sub, copied = true, p.TokenUsage.Total.Total > p.TokenUsage.Last.Total
		}
	}
	switch {
	case !counted:
		r.failed(id, "no count of the turn came")
	case late:
		r.failed(id, "a count of a turn came after the turn's end")
	case !sub:
		r.errored(id, "no count of the sub-agent came")
	default:
		r.passed(id, "a turn's count comes before its end; the first count of a sub-agent held a copy of its parent's: %v", copied)
	}

	// The provider's id of the account is in no file of the session's folder, the journal
	// included. The mask shows that the server did name it.
	found, err := filesWith(r.d.sessionDir(s.s.key), []byte(compatProvider))
	if err != nil {
		return err
	}
	masks, err := filesWith(r.d.sessionDir(s.s.key), []byte(masked(providerMask)))
	if err != nil {
		return err
	}
	switch {
	case len(found) > 0:
		r.failed(id, "the provider's id of the account is written in the session's folder: %s", strings.Join(found, ", "))
	case len(masks) == 0:
		r.errored(id, "the server named the account nowhere in the session's folder, so nothing is known of what it writes there")
	default:
		r.passed(id, "the provider's id of the account is in no file of the session's folder")
	}

	if err := r.limitRefused(ctx, s, sum); err != nil {
		return err
	}
	// A request that is served lifts the account's limit.
	if _, err := r.play(ctx, s, "served"); err != nil {
		return err
	}
	plays = append(plays, "served")
	sum("after a refused request and a served one")
	want := r.spentBy(plays...).figures()
	closed = true
	if _, err := r.d.Close(ctx, fleet.Request{}, s.ref); err != nil {
		return fmt.Errorf("the session could not be closed: %w", err)
	}
	for _, c := range r.d.DrainFinalUsage() {
		if c.ID == s.ref.ID {
			if got := c.Usage.Figures(); !sameFigures(got, want) {
				r.failed(id, "a close kept %s, and the model reported %s", figuresText(got), figuresText(want))
			} else {
				r.passed(id, "a close keeps the figure")
			}
			return nil
		}
	}
	r.failed(id, "a close kept no figure")
	return nil
}

// limitRefused is the part of CX-USAGE about a request a usage limit refuses.
func (r *compatRun) limitRefused(ctx context.Context, s *compatSession, sum func(string) bool) error {
	const id = "CX-USAGE"
	before := ended(s).ID
	if err := r.begin(ctx, s, "spent", step{Do: doLimit}); err != nil {
		return err
	}
	if !waitFor(ctx, turnTime, func() bool { return ended(s).ID != before && running(s) == "" }) {
		r.failed(id, "a turn whose request a usage limit refused did not end")
		return nil
	}
	resets := time.Unix(r.model.limitResets, 0).UTC()
	var state fleet.SessionState
	waitFor(ctx, settle, func() bool {
		state = r.state(ctx, s)
		return state.Status == fleet.StatusQuotaBlocked && state.Quota != nil && state.Quota.ResetsAt != nil
	})
	switch {
	case state.Status != fleet.StatusQuotaBlocked:
		r.failed(id, "after a usage limit refused a request the session reads %s", state.Status)
	case state.Quota == nil || state.Quota.ResetsAt == nil || !time.Time(*state.Quota.ResetsAt).Equal(resets):
		r.failed(id, "the session does not say when the limit that refused it lifts")
	default:
		r.passed(id, "a refused request reads quota_blocked until the limit's reset")
	}
	if sum("after a refused request") {
		r.passed(id, "a refused request costs nothing")
	}
	// The notice of the limit comes before the turn's end.
	turn := ended(s).ID
	frames, found, err := r.waitJournal(ctx, s, func(frames []compatFrame) bool {
		return slices.ContainsFunc(frames, func(f compatFrame) bool {
			p := f.params()
			return f.Method == "turn/completed" && p.Turn != nil && p.Turn.ID == turn
		})
	})
	if err != nil || !found {
		return cmpErr(err, "the end of the refused turn is not in the journal")
	}
	notice, ofTurn := false, false
	for _, f := range frames {
		p := f.params()
		switch {
		case f.in:
		case f.Method == "turn/started" && p.Turn != nil:
			ofTurn = p.Turn.ID == turn
		case f.Method == "turn/completed" && ofTurn:
			ofTurn = false
		case f.Method == "account/rateLimits/updated" && ofTurn && p.RateLimits != nil && p.RateLimits.Primary != nil:
			notice = notice || p.RateLimits.Primary.Used >= 100 && p.RateLimits.Primary.ResetsAt == r.model.limitResets
		}
	}
	if notice {
		r.passed(id, "the notice of the limit that refused comes before the turn's end")
	} else {
		r.failed(id, "no notice of the limit that refused came before the turn's end")
	}
	return nil
}

func cmpErr(err error, otherwise string) error {
	if err != nil {
		return err
	}
	return errors.New(otherwise)
}

// ---- CX-SIGNIN ------------------------------------------------------------------

// signIn is CX-SIGNIN: a renewal of the sign-in that is refused, and the move to another
// signed-in home of the account.
func (r *compatRun) signIn(ctx context.Context) error {
	const id = "CX-SIGNIN"
	s, done, err := r.another(ctx, autoMode)
	if err != nil {
		return err
	}
	defer done()
	if _, err := r.play(ctx, s, "signedin"); err != nil {
		return err
	}
	held := func() string {
		doc := r.d.seats.view()
		return doc.heldBy(s.s.key)
	}
	was := held()
	if err := r.begin(ctx, s, "signedout", step{Do: doSignOut}); err != nil {
		return err
	}
	if !waitFor(ctx, turnTime, func() bool { return running(s) == "" && ended(s).Outcome == "failed" }) {
		r.failed(id, "a turn whose renewal of the sign-in was refused did not fail")
		return nil
	}
	moved := waitFor(ctx, settle, func() bool {
		return held() != was && running(s) == "" && r.state(ctx, s).Status == fleet.StatusIdle
	})
	frames, err := r.journal(s)
	if err != nil {
		return err
	}
	var unauthorized, nobody bool
	var asked []string // the ids of the questions for the account after it
	for _, f := range frames {
		p := f.params()
		switch {
		case !f.in && f.Method == "turn/completed" && p.Turn != nil && p.Turn.Error != nil:
			unauthorized = unauthorized || string(p.Turn.Error.CodexErrorInfo) == `"`+causeUnauthorized+`"`
		case f.in && f.Method == "account/read" && unauthorized:
			asked = append(asked, string(f.ID))
		case !f.in && f.Method == "" && slices.Contains(asked, string(f.ID)):
			var answer map[string]json.RawMessage
			if json.Unmarshal(f.Result, &answer) == nil {
				nobody = nobody || string(answer["account"]) == "null"
			}
		}
	}
	switch {
	case !unauthorized:
		r.failed(id, "a refused renewal of the sign-in did not end the turn as %s: it ended as %s", causeUnauthorized, itsWords(ended(s).Cause))
	case !nobody:
		r.failed(id, "after a refused renewal the server still names the account, or does not answer")
	case !moved:
		r.failed(id, "the session did not go on in another signed-in home of the account: %s", r.state(ctx, s).Evidence)
	default:
		r.passed(id, "a refused renewal ended the turn as %s, the server then names nobody, and the session moved to another home", causeUnauthorized)
	}
	if !moved {
		return nil
	}
	if _, err := r.play(ctx, s, "signedagain"); err != nil {
		return err
	}
	if bytes.Contains(r.model.last("signedagain").raw, []byte(playWord+"signedin")) {
		r.passed(id, "the conversation went with it")
	} else {
		r.failed(id, "the conversation did not go to the other home")
	}
	return nil
}

// ---- CX-ITEMS -------------------------------------------------------------------

// afterColon is what follows the last colon.
func afterColon(id string) string { return id[strings.LastIndexByte(id, ':')+1:] }

// items is CX-ITEMS: what the record of a session reads of the server's messages.
func (r *compatRun) items(ctx context.Context) error {
	const id = "CX-ITEMS"
	s, done, err := r.another(ctx, autoMode)
	if err != nil {
		return err
	}
	defer done()
	r.model.teach("recorded", step{Do: doCommand, Command: "true"})
	if _, err := r.play(ctx, s, "items",
		step{Do: doCommand, Command: "touch item-ran"},
		step{Do: doCommand, Command: "touch item-denied # " + denyWord},
		step{Do: doSpawn, Play: "recorded"},
		step{Do: doWait}); err != nil {
		return err
	}
	const stopped = "exec sleep 124"
	r.model.teach("itemstopped", step{Do: doCommand, Command: stopped})
	if _, err := r.message(ctx, s, playWord+"itemstopped"); err != nil {
		return err
	}
	// commandItem is the id of the command's item with that line, at that notice.
	commandItem := func(frames []compatFrame, method, line string) string {
		for _, f := range frames {
			if p := f.params(); !f.in && f.Method == method && p.Item != nil && p.Item.Type == "commandExecution" && strings.Contains(p.Item.Command, line) {
				return p.Item.ID
			}
		}
		return ""
	}
	if _, _, err := r.waitJournal(ctx, s, func(f []compatFrame) bool { return commandItem(f, "item/started", stopped) != "" }); err != nil {
		return err
	}
	if _, err := r.d.Interrupt(ctx, fleet.Request{}, s.ref); err != nil {
		return fmt.Errorf("the turn could not be stopped: %w", err)
	}
	frames, completed, err := r.waitJournal(ctx, s, func(f []compatFrame) bool { return commandItem(f, "item/completed", stopped) != "" })
	if err != nil {
		return err
	}
	switch {
	case commandItem(frames, "item/started", stopped) == "":
		r.errored(id, "the command that was to be interrupted did not start")
	case !completed:
		r.failed(id, "a command that an interrupt ended has no completion")
	default:
		r.passed(id, "a command that an interrupt ended completes")
	}

	asked, err := askedOfGuard(r.guardLog)
	if err != nil {
		return err
	}
	var refusedCall string
	for _, a := range asked {
		if a.Event == "PreToolUse" && a.Thread == string(s.ref.ID) && bytes.Contains(a.Input, []byte("item-denied")) {
			refusedCall = a.Call
		}
	}
	ran := commandItem(frames, "item/started", "touch item-ran")
	var runs, blocked []string
	sub := false
	for _, f := range frames {
		p := f.params()
		switch {
		case f.in:
		case f.Method == "hook/completed" && p.Run != nil && p.Run.EventName == "preToolUse":
			if runs = append(runs, afterColon(p.Run.ID)); p.Run.Status == "blocked" {
				blocked = append(blocked, afterColon(p.Run.ID))
			}
		case (f.Method == "item/started" || f.Method == "item/completed") && p.Item != nil && p.Item.Type == "subAgentActivity":
			sub = sub || p.Item.AgentThreadID != ""
		}
	}
	switch {
	case ran == "" || !slices.Contains(runs, ran):
		r.failed(id, "no run of a hook ends with the id of the call it was for")
	case refusedCall == "":
		r.errored(id, "the guard was not told the id of the call it refused")
	case !slices.Contains(blocked, refusedCall):
		r.failed(id, "the run that refused a call does not end with that call's id")
	default:
		r.passed(id, "a hook's run id ends with the call's, also for a refused call")
	}
	if sub {
		r.passed(id, "a sub-agent comes as subAgentActivity")
	} else {
		r.failed(id, "no item subAgentActivity names the sub-agent's thread")
	}
	return nil
}

// ---- CX-TOOLS -------------------------------------------------------------------

// localTools are the other tools of the program that reach nothing outside the machine,
// by the end of the name the hook is given.
var localTools = []struct {
	name string
	call step
}{
	{"request_user_input_async", step{Do: doFunc, Namespace: "functions", Name: "request_user_input_async", Arguments: `{"questions":[{"title":"Which one?","options":["a","b"]}]}`}},
	{"request_user_input", step{Do: doNested, Name: "message_user__request_user_input", Arguments: `{"questions":[{"id":"q","header":"h","question":"Which?","options":[{"label":"a","description":"b"},{"label":"c","description":"d"}]}]}`}},
	{"send_message_to_user_async", step{Do: doFunc, Namespace: "functions", Name: "send_message_to_user_async", Arguments: `{"message":"muster compat"}`}},
	{"list_agent_models", step{Do: doFunc, Namespace: "functions", Name: "list_agent_models", Arguments: `{}`}},
	{"sleep", step{Do: doFunc, Namespace: "clock", Name: "sleep", Arguments: `{"duration_ms":10}`}},
	{"curr_time", step{Do: doNested, Name: "clock__curr_time", Arguments: `{}`}},
	{"list_agents", step{Do: doFunc, Namespace: agentTools, Name: "list_agents", Arguments: `{}`}},
	{"send_message", step{Do: doFunc, Namespace: agentTools, Name: "send_message", Arguments: `{"target":"/root/nobody","message":"x"}`}},
	{"followup_task", step{Do: doFunc, Namespace: agentTools, Name: "followup_task", Arguments: `{"target":"/root/nobody","message":"x"}`}},
	{"interrupt_agent", step{Do: doFunc, Namespace: agentTools, Name: "interrupt_agent", Arguments: `{"target":"/root/nobody"}`}},
	{"list_mcp_resources", step{Do: doNested, Name: "list_mcp_resources", Arguments: `{}`}},
	{"list_mcp_resource_templates", step{Do: doNested, Name: "list_mcp_resource_templates", Arguments: `{}`}},
	{"read_mcp_resource", step{Do: doNested, Name: "read_mcp_resource", Arguments: `{"server":"` + notesServer + `","uri":"muster://nothing"}`}},
	{"view_image", step{Do: doNested, Name: "view_image", Arguments: `{"path":"/nonexistent.png"}`}},
	{"create_goal", step{Do: doNested, Name: "goals__create_goal", Arguments: `{"objective":"muster compat"}`}},
	{"update_goal", step{Do: doNested, Name: "goals__update_goal", Arguments: `{"status":"complete"}`}},
}

// otherTools is CX-TOOLS.
func (r *compatRun) otherTools(ctx context.Context) error {
	const id = "CX-TOOLS"
	s, done, err := r.another(ctx, autoMode)
	if err != nil {
		return err
	}
	defer done()
	var steps []step
	for _, t := range localTools {
		steps = append(steps, t.call)
	}
	steps = append(steps, step{Do: doCommand, Command: "touch tools-after"})
	a := &answerer{r: r, s: s}
	if err := r.begin(ctx, s, "tools", steps...); err != nil {
		return err
	}
	// A question the program asks of a person is refused, and the turn goes on.
	for {
		state, asked := a.next(ctx)
		if !asked {
			break
		}
		if err := a.answer(ctx, state, fleet.Response{Choice: choiceRefuse}); err != nil {
			return err
		}
	}
	asked, err := askedOfGuard(r.guardLog)
	if err != nil {
		return err
	}
	var unasked []string
	for _, t := range localTools {
		if !slices.ContainsFunc(asked, func(g guardAsked) bool {
			return g.Event == "PreToolUse" && g.Thread == string(s.ref.ID) && strings.HasSuffix(g.Tool, t.name)
		}) {
			unasked = append(unasked, t.name)
		}
	}
	switch {
	case !s.has("tools-after"):
		r.failed(id, "the turn did not go on after its calls of the local tools and a question to the user")
	case len(unasked) > 0:
		r.failed(id, "these tools did not reach the hook, or the program no longer has them: %s", strings.Join(unasked, ", "))
	default:
		r.passed(id, "all %d other local tools reach the hook, and a turn goes on after a question to the user", len(localTools))
	}
	return nil
}
