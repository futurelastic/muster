package codex

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
)

// The start gate (ADR 901 § 2): what has to be true of a started server before any
// real prompt. Its last step is one turn that asks the guard to prove itself on this
// very thread; the guard's answer blocks that prompt, so no model is asked.

// inbox keeps what a server says unasked while the gate looks for one of them.
type inbox struct {
	mu     sync.Mutex
	kept   []message
	closed bool
	more   chan struct{}
}

func newInbox() *inbox { return &inbox{more: make(chan struct{}, 1)} }

func (b *inbox) put(m message) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || (m.Method != "hook/completed" && m.Method != "turn/completed" && m.Method != "mcpServer/startupStatus/updated") {
		return
	}
	b.kept = append(b.kept, m)
	select {
	case b.more <- struct{}{}:
	default:
	}
}

// close drops what is kept and what still comes.
func (b *inbox) close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed, b.kept = true, nil
}

func (b *inbox) take() []message {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := b.kept
	b.kept = nil
	return out
}

// gateRequest is what the gate starts the thread with.
type gateRequest struct {
	seat      string
	account   string // the register's id of the seat's account
	thread    string // the thread to go on with, "" for a new one
	cwd       string
	policy    string
	developer string
	program   string // the guard's program in the session's copy
	home      string // the seat's, for the tools
	model     string // "" for the server's own choice, as effort
	effort    string
	messaging messagingStart
	servers   toolServersStart
}

// startedThread is the thread the gate made, or went on with. file is its conversation's, as the server names it.
type startedThread struct{ id, file string }

// gateError is why a start was refused. lost says that the seat's sign-in is not the
// registered one any more, so the seat is not used again.
type gateError struct {
	kind   fleet.ErrorKind
	reason string
	lost   bool
	again  bool // trying again can help
	text   string
}

func (e *gateError) Error() string { return e.text }

func gateRefusal(text string) *gateError {
	return &gateError{kind: fleet.ErrorUnsupported, text: text}
}

const (
	// askAPerson has a person decide about what Codex wants approved. The other choice has a
	// model decide, and the service would never be asked.
	askAPerson = "user"
	// seatProvider is the one a seat's sign-in is for.
	seatProvider = "openai"
)

// threadParams is what a thread is started and taken up again with. A resume takes from
// the conversation's file, where the session's tools can write, whatever is not named
// here (ADR 901 § 5): so each setting that decides who judges, what is confined or where
// requests go is named.
func threadParams(g gateRequest, shown bool) map[string]any {
	servers := g.messaging.servers(shown)
	extra := g.servers.rendered
	if shown {
		extra = g.servers.shown
	}
	if len(extra) > 0 {
		merged := make(map[string]any, len(servers)+len(extra))
		for k, v := range servers {
			merged[k] = v
		}
		for k, v := range extra {
			merged[k] = v
		}
		servers = merged
	}
	p := map[string]any{"cwd": g.cwd, "approvalPolicy": g.policy, "approvalsReviewer": askAPerson, "sandbox": "danger-full-access",
		"modelProvider": seatProvider, "config": threadConfig(g.program, g.home, servers)}
	if g.developer != "" {
		p["developerInstructions"] = g.developer
	}
	if g.thread != "" {
		p["threadId"], p["excludeTurns"] = g.thread, true
	}
	return p
}

// madeThread is the server's answer about a thread it started or took up again.
type madeThread struct {
	Thread struct {
		ID   string `json:"id"`
		Path string `json:"path"`
	} `json:"thread"`
	ApprovalPolicy    json.RawMessage `json:"approvalPolicy"`
	ApprovalsReviewer string          `json:"approvalsReviewer"`
	ModelProvider     string          `json:"modelProvider"`
	Sandbox           struct {
		Type string `json:"type"`
	} `json:"sandbox"`
}

func (m madeThread) asGiven(policy string) bool {
	var got string
	_ = json.Unmarshal(m.ApprovalPolicy, &got)
	return got == policy && m.ApprovalsReviewer == askAPerson && m.ModelProvider == seatProvider && m.Sandbox.Type == "dangerFullAccess"
}

// threadUnknown opens the server's refusal to go on with a thread it has no file of, as
// release 0.180.0 words it (measured; `muster compat` checks it as CX-UNKNOWN).
const threadUnknown = "no rollout found for "

// pass takes a started server through the gate and returns its thread. It is the one way
// to a thread: a new one and one that goes on are given the same, because Codex keeps
// nothing of it (measured), and prove the same. An error that is neither a *gateError
// nor final is ctx's own.
func (d *Driver) pass(ctx context.Context, l *link, box *inbox, g gateRequest) (thread startedThread, err error) {
	defer box.close()
	outer := ctx
	ctx, cancel := context.WithTimeout(ctx, d.limits.gate)
	defer cancel()
	// step turns a failed step into a refusal: what the server said is not repeated.
	step := func(err error, what string) error {
		switch {
		case outer.Err() != nil:
			return outer.Err()
		case errors.Is(err, errServerVersion):
			return gateRefusal("the codex server did not say it is version " + d.candidate.runs() + ", the only one this service runs")
		case errors.Is(err, errServerGone):
			return gateRefusal("the codex server stopped while " + what + " (" + exitText(l.ended()) + ")")
		case errors.Is(err, context.DeadlineExceeded):
			return gateRefusal("the codex server did not answer in time while " + what)
		}
		return gateRefusal("the codex server refused while " + what)
	}

	// The journal of a session that was started before can be long.
	select {
	case <-l.live:
	case <-l.done:
		return thread, step(errServerGone, "it was started")
	case <-ctx.Done():
		return thread, step(ctx.Err(), "its journal was read")
	}
	if err := l.handshake(ctx, map[string]any{"experimentalApi": true}); err != nil {
		return thread, step(err, "it was started")
	}
	if err := d.checkAccount(ctx, l, g.seat, g.account); err != nil {
		var refused *gateError
		if errors.As(err, &refused) {
			return thread, refused
		}
		return thread, step(err, "it was asked for its account")
	}

	if err := d.checkModel(ctx, l, g.model, g.effort); err != nil {
		var refused *gateError
		if errors.As(err, &refused) {
			return thread, refused
		}
		return thread, step(err, "it was asked for its models")
	}

	params := func(shown bool) map[string]any { return threadParams(g, shown) }
	method, doing := "thread/start", "a thread was started"
	if g.thread != "" {
		method, doing = "thread/resume", "its conversation was taken up again"
	}
	var made madeThread
	masks := append(g.messaging.masks(), g.servers.masks(g.servers.env)...)
	if err := l.callAs(ctx, method, params(false), params(true), masks, &made); err != nil {
		var refused *rpcError
		if g.thread != "" && errors.As(err, &refused) && strings.HasPrefix(refused.Message, threadUnknown) {
			return thread, final("Codex no longer knows its conversation")
		}
		return thread, step(err, doing)
	}
	switch {
	case !isThreadID(made.Thread.ID):
		return thread, gateRefusal("the codex server named no usable thread")
	case g.thread != "" && made.Thread.ID != g.thread:
		return thread, gateRefusal("the codex server took up another conversation than the session's")
	case !made.asGiven(g.policy):
		// A machine-wide Codex configuration can change them, and so can what the
		// conversation's file says.
		return thread, gateRefusal("the codex server started the thread with other approval or sandbox settings, or another provider, than it was given")
	}
	if err := waitToolServers(ctx, l, box, made.Thread.ID, g.servers.names); err != nil {
		var refused *gateError
		if errors.As(err, &refused) {
			return thread, refused
		}
		return thread, step(err, "its tool servers started")
	}
	if err := d.probe(ctx, l, box, made.Thread.ID); err != nil {
		var refused *gateError
		if errors.As(err, &refused) {
			return thread, refused
		}
		return thread, step(err, "the guard was asked to prove itself")
	}
	return startedThread{id: made.Thread.ID, file: made.Thread.Path}, nil
}

// waitToolServers waits until each operator tool server reports ready. A server
// that reports failed or cancelled did so after connecting; retrying the create
// will not help until the operator repairs it. Not reporting ready within the
// gate's time stays retryable.
func waitToolServers(ctx context.Context, l *link, box *inbox, thread string, names []string) error {
	if len(names) == 0 {
		return nil
	}
	wanted := make(map[string]bool, len(names))
	for _, name := range names {
		wanted[name] = true
	}
	ready := map[string]bool{}
	for len(ready) < len(wanted) {
		for _, m := range box.take() {
			if m.Method != "mcpServer/startupStatus/updated" {
				continue
			}
			var u struct {
				ThreadID string `json:"threadId"`
				Name     string `json:"name"`
				Status   string `json:"status"`
			}
			if json.Unmarshal(m.Params, &u) != nil || !wanted[u.Name] || (u.ThreadID != "" && u.ThreadID != thread) {
				continue
			}
			switch u.Status {
			case "ready":
				ready[u.Name] = true
			case "failed", "error", "cancelled":
				return gateRefusal("this machine's codex tool server " + u.Name + " did not start (" + u.Status + "); an operator must repair it")
			}
		}
		if len(ready) == len(wanted) {
			break
		}
		select {
		case <-box.more:
		case <-l.done:
			return errServerGone
		case <-ctx.Done():
			return &gateError{kind: fleet.ErrorUnreachable, again: true,
				text: "this machine's codex tool servers did not report ready before the start timed out; try again"}
		}
	}
	return nil
}

// checkAccount refuses a server whose sign-in is not the seat's: a tool of an earlier
// session can have replaced it. An answer that fails is asked for again, because it
// means "not known".
func (d *Driver) checkAccount(ctx context.Context, l *link, seat, account string) error {
	ctx, cancel := context.WithTimeout(ctx, d.limits.name)
	defer cancel()
	for {
		a, named, _, err := l.readAccount(ctx)
		if err == nil {
			doc := d.seats.view()
			switch {
			case named && isAccount(&doc, account, a.Email):
				d.learnProvider(l, seat, a.ProviderID)
				return nil
			case named:
				return &gateError{kind: fleet.ErrorConflict, reason: fleet.ReasonSignInRequired, lost: true, again: true,
					text: "the signed-in home taken for this session holds the sign-in of another account, and is not used again; create again to take another one"}
			}
			return &gateError{kind: fleet.ErrorConflict, reason: fleet.ReasonSignInRequired, lost: true, again: true,
				text: "the signed-in home taken for this session is no longer signed in, and is not used again; create again to take another one"}
		}
		if errors.Is(err, errServerGone) {
			return err
		}
		select {
		case <-ctx.Done():
			return &gateError{kind: fleet.ErrorUnreachable, again: true,
				text: "Codex could not say which account the session's signed-in home belongs to"}
		case <-time.After(d.limits.retry):
		}
	}
}

// probe asks the guard to prove itself on the thread. Only a hook that ran for this
// turn, blocked it, and gave back this start's nonce with this thread's id is proof;
// a turn that was blocked or that completed is not (measured).
func (d *Driver) probe(ctx context.Context, l *link, box *inbox, thread string) error {
	var b [16]byte
	_, _ = rand.Read(b[:]) // never fails (crypto/rand)
	nonce := hex.EncodeToString(b[:])
	var started struct {
		Turn struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	err := l.call(ctx, "turn/start", map[string]any{"threadId": thread, "input": []any{
		map[string]any{"type": "text", "text": probeWord + " " + nonce, "text_elements": []any{}}}}, &started)
	if err != nil {
		return err
	}
	turn := started.Turn.ID
	proved := false
	for {
		for _, m := range box.take() {
			switch m.Method {
			case "hook/completed":
				proved = proved || (turn != "" && isProof(m.Params, thread, turn, nonce))
			case "turn/completed":
				var done struct {
					ThreadID string `json:"threadId"`
					Turn     struct {
						ID string `json:"id"`
					} `json:"turn"`
				}
				if json.Unmarshal(m.Params, &done) != nil || done.ThreadID != thread || done.Turn.ID != turn {
					continue
				}
				if !proved {
					return gateRefusal("the guard did not prove that it is loaded: its program must answer the probe, or this Codex did not run it")
				}
				return nil
			}
		}
		select {
		case <-box.more:
		case <-l.done:
			return errServerGone
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func isProof(raw json.RawMessage, thread, turn, nonce string) bool {
	var h struct {
		ThreadID string `json:"threadId"`
		TurnID   string `json:"turnId"`
		Run      struct {
			EventName string `json:"eventName"`
			Status    string `json:"status"`
			Entries   []struct {
				Kind string `json:"kind"`
				Text string `json:"text"`
			} `json:"entries"`
		} `json:"run"`
	}
	if json.Unmarshal(raw, &h) != nil || h.ThreadID != thread || h.TurnID != turn ||
		h.Run.EventName != "userPromptSubmit" || h.Run.Status != "blocked" {
		return false
	}
	for _, e := range h.Run.Entries {
		if e.Kind == "feedback" && e.Text == proofWord+" "+nonce+" "+thread {
			return true
		}
	}
	return false
}

// isThreadID bounds what becomes the session's id, which is part of an address.
func isThreadID(s string) bool {
	if s == "" || len(s) > 100 {
		return false
	}
	for _, c := range s {
		if c != '-' && (c < '0' || c > '9') && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
			return false
		}
	}
	return true
}
