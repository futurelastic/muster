//go:build unix

package opencode

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// The whole 2.x event path against a stand-in server, end to end: a real SSE
// /api/event connection, the bus's translation (wire2_event.go), and the 1.x
// handling the rest of the driver already had (subscribe.go). wire2_event_test.go
// is the translation table in isolation; this is what a subscription actually
// reports when a 2.x server writes those events.
//
// No real binary is needed: a stand-in server speaks the measured 2.x wire, the
// same reasoning the exchange seam already uses (wire2_exchange_test.go). The
// events are the recorded fixtures' types and shapes (testdata/v2, docs/adr/575).

// wire2BusStandIn is a server that speaks only 2.x for the whole bus path: the
// SSE /api/event stream and the two reads a translated permission event makes
// (docs/adr/575). It answers every other read with an empty object, which no read
// here treats as a fact, so the stand-in never has to model the whole 2.x API.
type wire2BusStandIn struct {
	t  *testing.T
	mu sync.Mutex

	conns map[int]*wire2BusConn
	next  int

	// active and permissions are the bodies served for GET /api/session/active
	// and GET /api/permission/request.
	active      string
	permissions string

	lastUser, lastPass string
}

// wire2BusConn is one open GET /api/event connection.
type wire2BusConn struct {
	events chan string
}

func (s *wire2BusStandIn) serveHTTP(w http.ResponseWriter, r *http.Request) {
	user, pass, _ := r.BasicAuth()
	s.mu.Lock()
	s.lastUser, s.lastPass = user, pass
	active, perms := s.active, s.permissions
	s.mu.Unlock()
	// 2.x always answers to the username the wire names, whatever the driver was
	// configured as (protocol.go, wire2Username).
	if user != wire2Username || pass != "pw" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/api/event":
		s.handleEvent(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/api/session/active":
		writeBody(w, active)
	case r.Method == http.MethodGet && r.URL.Path == "/api/permission/request":
		writeBody(w, perms)
	default:
		writeBody(w, `{"data":{}}`)
	}
}

// handleEvent serves GET /api/event as a 2.x runtime does: a text/event-stream of
// {type,data} frames, opened by server.connected. A frame's data is the event's
// payload; the envelope's own id/created/location/durable are 2.x bookkeeping the
// translation does not read.
func (s *wire2BusStandIn) handleEvent(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	flusher, _ := w.(http.Flusher)
	c := &wire2BusConn{events: make(chan string, 64)}
	s.mu.Lock()
	s.next++
	n := s.next
	s.conns[n] = c
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.conns, n)
		s.mu.Unlock()
	}()
	write := func(frame string) {
		_, _ = fmt.Fprint(w, frame)
		if flusher != nil {
			flusher.Flush()
		}
	}
	write("data: {\"type\":\"server.connected\",\"data\":{}}\n\n")
	for {
		select {
		case frame := <-c.events:
			write(frame)
		case <-r.Context().Done():
			return
		}
	}
}

// emit publishes one 2.x event to every open /api/event connection.
func (s *wire2BusStandIn) emit(typ string, data any) {
	raw, err := json.Marshal(map[string]any{"type": typ, "data": data})
	if err != nil {
		s.t.Fatalf("emit: %v", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.conns {
		c.events <- "data: " + string(raw) + "\n\n"
	}
}

// setActive / setAsks script the reads a translated permission event makes.
func (s *wire2BusStandIn) setActive(body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.active = body
}

func (s *wire2BusStandIn) setAsks(body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.permissions = body
}

// openConns reports how many GET /api/event connections are open.
func (s *wire2BusStandIn) openConns() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.conns)
}

func writeBody(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(body))
}

// newWire2BusRig builds a driver pointed at a stand-in 2.x server whose bus is
// the point: it is the same WithBaseURL/withSharedWire2 seam the exchange tests
// use, with an /api/event stream behind it.
func newWire2BusRig(t *testing.T) (*Driver, *server, *wire2BusStandIn) {
	t.Helper()
	s := &wire2BusStandIn{t: t, conns: map[int]*wire2BusConn{}, active: `{"data":{}}`, permissions: `{"data":[]}`}
	httpSrv := httptest.NewServer(http.HandlerFunc(s.serveHTTP))
	t.Cleanup(httpSrv.Close)
	d, err := New(context.Background(), "test-machine",
		WithBaseURL(httpSrv.URL),
		WithCredential("opencode", "pw"),
		withSharedWire2(),
		withStatusTTL(0, 0),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(d.stopFeeds)
	if d.shared.wire != wire2 {
		t.Fatalf("the shared server is not on the 2.x wire: %v", d.shared.wire)
	}
	return d, d.shared, s
}

// attachBus subscribes, waits for the 2.x bus connection, and asserts the driver
// presented the username the 2.x wire names.
func attachBus(t *testing.T, d *Driver, s *wire2BusStandIn) driver.EventStream {
	t.Helper()
	stream := subscribe(t, d, driver.SubscribeFilter{})
	waitFor(t, "the 2.x bus connection", func() bool { return s.openConns() == 1 })
	s.mu.Lock()
	user := s.lastUser
	s.mu.Unlock()
	if user != wire2Username {
		t.Fatalf("the bus was opened as %q, want %q", user, wire2Username)
	}
	return stream
}

func TestWire2EventIntegration_ATurnGoesBusyThenIdleOnTheBus(t *testing.T) {
	d, srv, s := newWire2BusRig(t)
	d.markSeen("ses_1", knownSession{srv: srv, cwd: fleet.AbsolutePath("/work/x")})
	stream := attachBus(t, d, s)

	s.emit("session.execution.started", map[string]any{"sessionID": "ses_1"})
	p := statePayload(t, next(t, stream))
	if p.Ref.ID != "ses_1" || p.State.Status != fleet.StatusWorking {
		t.Fatalf("execution.started -> %+v, want working on ses_1", p)
	}

	// A 2.x turn is a sequence of steps. A step opening and closing is the record
	// moving, never the turn ending: no state event comes from it.
	s.emit("session.step.started", map[string]any{"sessionID": "ses_1", "assistantMessageID": "msg_1"})
	s.emit("session.step.ended", map[string]any{"sessionID": "ses_1", "assistantMessageID": "msg_1"})
	silent(t, stream, "a step boundary is not a turn end")

	s.emit("session.execution.succeeded", map[string]any{"sessionID": "ses_1"})
	p = statePayload(t, next(t, stream))
	if p.Ref.ID != "ses_1" || p.State.Status != fleet.StatusIdle || p.State.LastTurn != nil {
		t.Fatalf("execution.succeeded -> %+v, want idle with no failed turn", p)
	}
}

func TestWire2EventIntegration_AFailedTurnCarriesItsReasonThroughTheIdle(t *testing.T) {
	d, srv, s := newWire2BusRig(t)
	d.markSeen("ses_1", knownSession{srv: srv, cwd: fleet.AbsolutePath("/work/x")})
	stream := attachBus(t, d, s)

	// 2.x names a failure twice: the step failure is the turn's error, and the
	// execution failure is only the idle that ends the turn and carries it back
	// (docs/adr/575). The idle must not announce a turn end before its failure
	// has been read, so the step failure comes first.
	s.emit("session.execution.started", map[string]any{"sessionID": "ses_1"})
	if got := statePayload(t, next(t, stream)).State.Status; got != fleet.StatusWorking {
		t.Fatalf("first = %s, want working", got)
	}
	errObj := map[string]any{"type": "provider.invalid-request", "message": "stub refused"}
	s.emit("session.step.failed", map[string]any{"sessionID": "ses_1", "assistantMessageID": "msg_1", "error": errObj})
	s.emit("session.execution.failed", map[string]any{"sessionID": "ses_1", "error": errObj})

	p := statePayload(t, next(t, stream))
	if p.State.Status != fleet.StatusIdle {
		t.Fatalf("execution.failed -> %s, want idle", p.State.Status)
	}
	if p.State.LastTurn == nil || p.State.LastTurn.Outcome != "failed" {
		t.Fatalf("the idle carried no failed turn: %+v", p.State.LastTurn)
	}
	if want := "provider.invalid-request: stub refused"; p.State.LastTurn.Reason != want {
		t.Errorf("LastTurn.Reason = %q, want %q", p.State.LastTurn.Reason, want)
	}
}

func TestWire2EventIntegration_ARetryCarriesTheProvidersMessage(t *testing.T) {
	d, srv, s := newWire2BusRig(t)
	d.markSeen("ses_1", knownSession{srv: srv, cwd: fleet.AbsolutePath("/work/x")})
	stream := attachBus(t, d, s)

	// A retryable provider refusal: 2.x schedules the retry and names why under
	// error. The subscriber must read it as the turn's reason — retryable, with
	// the provider's own words — not as a retry with an empty reason (rework #700).
	s.emit("session.retry.scheduled", map[string]any{
		"sessionID": "ses_1", "attempt": 2,
		"error": map[string]any{"type": "provider.internal", "message": "overloaded", "status": 503},
	})

	p := statePayload(t, next(t, stream))
	if p.Ref.ID != "ses_1" || p.State.Status != fleet.StatusWorking {
		t.Fatalf("retry.scheduled -> %+v, want working on ses_1", p)
	}
	if p.State.LastTurn == nil || !p.State.LastTurn.Retryable {
		t.Fatalf("the retry carried no retryable turn: %+v", p.State.LastTurn)
	}
	if want := "overloaded"; p.State.LastTurn.Reason != want {
		t.Errorf("LastTurn.Reason = %q, want the provider's message %q", p.State.LastTurn.Reason, want)
	}
}

func TestWire2EventIntegration_APermissionAskIsAWaitingPrompt(t *testing.T) {
	d, srv, s := newWire2BusRig(t)
	d.markSeen("ses_1", knownSession{srv: srv, cwd: fleet.AbsolutePath("/work/x")})
	stream := attachBus(t, d, s)

	// The session's own status still reads busy, and the ask is what stops it.
	s.setActive(`{"data":{"ses_1":{"type":"running"}}}`)
	s.setAsks(`{"data":[{"action":"shell","id":"per_1","resources":["echo hi"],"save":["echo *"],"sessionID":"ses_1"}]}`)
	s.emit("permission.asked", map[string]any{"sessionID": "ses_1"})

	p := statePayload(t, next(t, stream))
	if p.Ref.ID != "ses_1" || p.State.Status != fleet.StatusWaitingInput || p.State.WaitingOn != fleet.WaitingPrompt {
		t.Fatalf("permission.asked -> %+v, want waiting-input on a prompt", p)
	}
	if p.State.Prompt == nil || p.State.Prompt.Kind != fleet.PromptToolPermission {
		t.Fatalf("the ask carries no tool-permission prompt: %+v", p.State.Prompt)
	}
	// The state stops the turn on the ask: the ready-made question names it, and
	// the options are the three answering it sends (permission.go, askOptions).
	if want := "the runtime is asking permission to use shell: echo hi"; p.State.Prompt.Question != want {
		t.Errorf("Prompt.Question = %q, want %q", p.State.Prompt.Question, want)
	}
	if len(p.State.Prompt.Options) != 3 {
		t.Errorf("Prompt.Options = %v, want the three an ask is answered with", p.State.Prompt.Options)
	}
	// The ask id 2.x answered with is carried, session id and all: it is what an
	// answer turns back into POST /api/session/{id}/permission/{id}/reply
	// (wire2_ask.go). A 1.x caller answers the ask it was shown, so the id must
	// survive the translation whole.
	if want := encode2xAskID("ses_1", "per_1"); p.State.Prompt.Nonce != want {
		t.Errorf("Prompt.Nonce = %q, want %q", p.State.Prompt.Nonce, want)
	}
}

func TestWire2EventIntegration_AParentsIdleIsHeldWhileItsSubTaskRuns(t *testing.T) {
	d, srv, s := newWire2BusRig(t)
	d.markSeen("ses_p", knownSession{srv: srv, cwd: fleet.AbsolutePath("/work/x")})
	stream := attachBus(t, d, s)

	// 2.x names the parent on the child's session.created. The child is a session
	// of its own, not one this driver holds; its running is the parent's work, so
	// the parent's own turn end must not read as idle while it is still going.
	s.emit("session.created", map[string]any{"sessionID": "ses_c", "parentID": "ses_p"})
	s.emit("session.execution.started", map[string]any{"sessionID": "ses_c"})

	// The parent's turn ends; the child is still running, so nothing is emitted.
	s.emit("session.execution.succeeded", map[string]any{"sessionID": "ses_p"})
	silent(t, stream, "the parent's idle is held while its sub-task runs")

	// The sub-task ends: now the parent's held idle is released.
	s.emit("session.execution.succeeded", map[string]any{"sessionID": "ses_c"})
	p := statePayload(t, next(t, stream))
	if p.Ref.ID != "ses_p" || p.State.Status != fleet.StatusIdle {
		t.Fatalf("the released idle -> %+v, want idle on ses_p", p)
	}
}

func TestWire2EventIntegration_AHeldIdleIsDroppedWhenTheParentStartsAgain(t *testing.T) {
	d, srv, s := newWire2BusRig(t)
	d.markSeen("ses_p", knownSession{srv: srv, cwd: fleet.AbsolutePath("/work/x")})
	stream := attachBus(t, d, s)

	s.emit("session.created", map[string]any{"sessionID": "ses_c", "parentID": "ses_p"})
	s.emit("session.execution.started", map[string]any{"sessionID": "ses_c"})

	// The parent's turn ends while the sub-task runs: held.
	s.emit("session.execution.succeeded", map[string]any{"sessionID": "ses_p"})
	silent(t, stream, "the parent's idle is held while its sub-task runs")

	// The parent starts its next turn: the held idle is stale, whatever the
	// sub-task is doing, because the parent is working again.
	s.emit("session.execution.started", map[string]any{"sessionID": "ses_p"})
	if p := statePayload(t, next(t, stream)); p.Ref.ID != "ses_p" || p.State.Status != fleet.StatusWorking {
		t.Fatalf("the parent's next turn -> %+v, want working on ses_p", p)
	}

	// The sub-task ends; the stale held idle must not be released.
	s.emit("session.execution.succeeded", map[string]any{"sessionID": "ses_c"})
	silent(t, stream, "the stale held idle is not released when the sub-task ends")

	// The parent's own turn ends with no sub-task left: the idle is real.
	s.emit("session.execution.succeeded", map[string]any{"sessionID": "ses_p"})
	p := statePayload(t, next(t, stream))
	if p.Ref.ID != "ses_p" || p.State.Status != fleet.StatusIdle {
		t.Fatalf("the parent's own idle -> %+v, want idle on ses_p", p)
	}
}

// ---- the six cases the plan names, against a real 2.x server -------------------
//
// muster #700, rework: the stand-in above is the translation table, but the plan
// on #575 requires these six to be green on the real 2.6.6 wire. They are opt-in
// and skip cleanly, exactly as the probe and the rig do:
//
//	FLEET_OPENCODE_INTEGRATION=1     the family gate
//	FLEET_OPENCODE_V2_BIN=<path>     a 2.x binary (the recorded run used 2.6.6)
//
// The probe's stub cannot express two of the cases — a retryable 503 and a
// subagent tool call — so this file carries its own stub (v2WireStub) rather
// than change another part's file (rework #700).

// v2WireEnv is the environment every case here starts its runtime with: the file
// watcher is what keeps a start from freezing (ADR 575).
var v2WireEnv = map[string]string{"OPENCODE_DISABLE_FILEWATCHER": "1"}

// v2WireStub is the stub provider the two cases the probe's stub cannot express
// need. It is a *v2Stub, so startV2 takes it unchanged, but its handler is its own:
//
//	RETRY503    the first two requests fail retryably (503); the third answers, so
//	            the runtime schedules two retries, about 2 s and 6 s apart
//	SUBAGENT    a subagent tool call whose child is asked to answer slowly, so the
//	            parent's turn ends first
//	SLOW        one word every 500 ms, so the child outlives its parent
//	anything    the text "done ok"
type v2WireStub struct {
	mu      sync.Mutex
	retries int
}

func newV2WireStub(t *testing.T) (*v2Stub, *v2WireStub) {
	t.Helper()
	w := &v2WireStub{}
	s := &v2Stub{}
	s.Server = httptest.NewServer(http.HandlerFunc(w.serve))
	t.Cleanup(s.Close)
	return s, w
}

func (w *v2WireStub) serve(rw http.ResponseWriter, r *http.Request) {
	var body struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	last, hasToolResult := "", false
	for _, m := range body.Messages {
		switch m.Role {
		case "tool":
			hasToolResult = true
		case "user":
			last = v2WireText(m.Content)
		}
	}

	// A retryable refusal, twice: the runtime retries, and each retry is a
	// session.retry.scheduled the subscriber must read with the provider's message.
	if strings.TrimSpace(last) == "RETRY503" {
		w.mu.Lock()
		w.retries++
		n := w.retries
		w.mu.Unlock()
		if n <= 2 {
			rw.Header().Set("Content-Type", "application/json")
			rw.WriteHeader(http.StatusServiceUnavailable)
			_, _ = fmt.Fprint(rw, `{"error":{"message":"overloaded","type":"server_error","code":"overloaded"}}`)
			return
		}
	}

	rw.Header().Set("Content-Type", "text/event-stream")
	fl, _ := rw.(http.Flusher)
	chunk := func(delta map[string]any, finish any, usage map[string]any) bool {
		o := map[string]any{"id": "x", "object": "chat.completion.chunk", "created": 1, "model": "m",
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}}
		if usage != nil {
			o["usage"] = usage
		}
		raw, _ := json.Marshal(o)
		if _, err := fmt.Fprintf(rw, "data: %s\n\n", raw); err != nil {
			return false
		}
		if fl != nil {
			fl.Flush()
		}
		return true
	}
	done := func() {
		_, _ = fmt.Fprint(rw, "data: [DONE]\n\n")
		if fl != nil {
			fl.Flush()
		}
	}
	usage := map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15}

	switch {
	case strings.Contains(last, "SLOW"):
		chunk(map[string]any{"role": "assistant", "content": ""}, nil, nil)
		for i := 0; i < 10; i++ {
			if !chunk(map[string]any{"content": fmt.Sprintf("w%d ", i)}, nil, nil) {
				return
			}
			select {
			case <-time.After(500 * time.Millisecond):
			case <-r.Context().Done():
				return
			}
		}
		chunk(map[string]any{}, "stop", usage)
		done()
	case strings.Contains(last, "SUBAGENT") && !hasToolResult:
		// The subagent tool, with a slow child, so the parent's turn ends first
		// (rework #700; the tool's arguments are agent/description/prompt).
		args, _ := json.Marshal(map[string]any{
			"agent": "general", "description": "wire subagent", "prompt": "SLOW child work",
		})
		chunk(map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{
			"index": 0, "id": "call_1", "type": "function",
			"function": map[string]any{"name": "subagent", "arguments": ""}}}}, nil, nil)
		for i := 0; i < len(args); i += 20 {
			end := i + 20
			if end > len(args) {
				end = len(args)
			}
			chunk(map[string]any{"tool_calls": []any{map[string]any{
				"index": 0, "function": map[string]any{"arguments": string(args[i:end])}}}}, nil, nil)
		}
		chunk(map[string]any{}, "tool_calls", usage)
		done()
	default:
		chunk(map[string]any{"role": "assistant", "content": "done"}, nil, nil)
		chunk(map[string]any{"content": " ok"}, nil, nil)
		chunk(map[string]any{}, "stop", usage)
		done()
	}
}

// v2WireText reads a message's content: a plain string, or the text of its parts.
func v2WireText(raw json.RawMessage) string {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	var parts []struct {
		Text string `json:"text"`
	}
	_ = json.Unmarshal(raw, &parts)
	var b strings.Builder
	for _, p := range parts {
		b.WriteString(p.Text)
		b.WriteString(" ")
	}
	return b.String()
}

// newV2WireDriver points a driver at a real 2.x server on the 2.x wire, the same
// seam wire2_rig_integration_test.go uses.
func newV2WireDriver(t *testing.T, r *v2Runtime) *Driver {
	t.Helper()
	d, err := New(context.Background(), "test-machine",
		WithBaseURL(r.base),
		WithCredential(v2User, v2Password),
		withSharedWire2(),
		withStatusTTL(0, 0),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(d.stopFeeds)
	if d.shared == nil || d.shared.wire != wire2 {
		t.Fatalf("the driver is not on the 2.x wire: %+v", d.shared)
	}
	return d
}

// v2WireCreate makes a session on the real server and returns its id.
func v2WireCreate(t *testing.T, r *v2Runtime, extra map[string]any) string {
	t.Helper()
	body := map[string]any{"title": "wire", "model": map[string]any{"providerID": "stub", "id": "m"}}
	for k, v := range extra {
		body[k] = v
	}
	raw := r.must("POST", "/api/session", body)
	id, _ := jsonGet(raw, "data", "id").(string)
	if id == "" {
		t.Fatalf("no session id in %s", truncate(raw, 300))
	}
	return id
}

// wire2StateFor reads state events until one's state satisfies want, or fails.
func wire2StateFor(t *testing.T, s driver.EventStream, limit time.Duration, want func(fleet.SessionState) bool) fleet.SessionStatePayload {
	t.Helper()
	deadline := time.Now().Add(limit)
	for {
		ctx, cancel := context.WithDeadline(context.Background(), deadline)
		ev, err := s.Next(ctx)
		cancel()
		if err != nil {
			t.Fatalf("no matching state event within %s: %v", limit, err)
		}
		if ev.Kind != fleet.EventSessionState {
			continue
		}
		p, ok := ev.Payload.(fleet.SessionStatePayload)
		if !ok {
			continue
		}
		if want(p.State) {
			return p
		}
	}
}

// wire2NoIdle fails if an idle state event arrives within d. Non-idle events are
// read past: the session may report working again while the held idle is not out.
func wire2NoIdle(t *testing.T, s driver.EventStream, d time.Duration, why string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	for {
		ev, err := s.Next(ctx)
		if err != nil {
			return
		}
		if ev.Kind != fleet.EventSessionState {
			continue
		}
		if p, ok := ev.Payload.(fleet.SessionStatePayload); ok && p.State.Status == fleet.StatusIdle {
			t.Fatalf("%s: an idle arrived: %+v", why, p)
		}
	}
}

// wire2Poll reads a route until until says so, or fails.
func wire2Poll(t *testing.T, r *v2Runtime, limit time.Duration, until func() bool) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for {
		if until() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("condition not met in %s", limit)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// jsonList is a body's data array.
func jsonList(raw []byte) []any {
	d, _ := jsonGet(raw, "data").([]any)
	return d
}

// v2WireFirstUserMessage is the id of a session's first user message.
func v2WireFirstUserMessage(t *testing.T, r *v2Runtime, sid string) string {
	t.Helper()
	_, raw, err := r.call("GET", "/api/session/"+sid+"/message", nil)
	if err != nil {
		t.Fatalf("read messages of %s: %v", sid, err)
	}
	for _, m := range jsonList(raw) {
		mm, _ := m.(map[string]any)
		if mm["type"] == "user" {
			id, _ := mm["id"].(string)
			return id
		}
	}
	return ""
}

// v2EventSessionID is the session a 2.x event names in its data.
func v2EventSessionID(e v2Event) string {
	s, _ := jsonGet(e.data, "data", "sessionID").(string)
	return s
}

// v2EventCreatesChild is a session.created naming sid as the parent.
func v2EventCreatesChild(e v2Event, sid string) bool {
	if e.typ != "session.created" {
		return false
	}
	p, _ := jsonGet(e.data, "data", "parentID").(string)
	return p == sid
}

// v2EventEndsSession is a 2.x event that ends sid's turn.
func v2EventEndsSession(e v2Event, sid string) bool {
	switch e.typ {
	case "session.execution.succeeded", "session.execution.failed", "session.execution.interrupted":
		return v2EventSessionID(e) == sid
	}
	return false
}

// TestV2Wire_StreamOfATurn: a real turn goes busy, then idle, on the subscriber.
func TestV2Wire_StreamOfATurn(t *testing.T) {
	bin := requireV2Probe(t)
	stub := newV2Stub(t)
	r := startV2(t, stub, v2Opts{bin: bin, env: v2WireEnv})
	if _, ok := r.ready(60 * time.Second); !ok {
		t.Fatalf("the 2.x server never became ready; log:\n%s", readLog(r.log))
	}
	d := newV2WireDriver(t, r)
	sid := v2WireCreate(t, r, nil)
	d.markSeen(sid, knownSession{srv: d.shared, cwd: fleet.AbsolutePath(r.work)})
	stream := subscribe(t, d, driver.SubscribeFilter{})

	r.must("POST", "/api/session/"+sid+"/prompt", map[string]any{"text": "say done"})

	if p := wire2StateFor(t, stream, 30*time.Second, func(s fleet.SessionState) bool { return s.Status == fleet.StatusWorking }); p.Ref.ID != sid {
		t.Fatalf("working -> %+v, want working on %s", p, sid)
	}
	if p := wire2StateFor(t, stream, 30*time.Second, func(s fleet.SessionState) bool { return s.Status == fleet.StatusIdle }); p.Ref.ID != sid {
		t.Fatalf("idle -> %+v, want idle on %s", p, sid)
	}
}

// TestV2Wire_AskIsAnswered: an ask stops the turn as a waiting prompt, and each of
// the three answers is accepted and ends the turn.
func TestV2Wire_AskIsAnswered(t *testing.T) {
	bin := requireV2Probe(t)
	for _, arm := range []struct {
		name   string
		choice int
	}{{"once", 1}, {"always", 2}, {"reject", 3}} {
		arm := arm
		t.Run(arm.name, func(t *testing.T) {
			stub := newV2Stub(t)
			r := startV2(t, stub, v2Opts{bin: bin, env: v2WireEnv})
			if _, ok := r.ready(60 * time.Second); !ok {
				t.Fatalf("the 2.x server never became ready; log:\n%s", readLog(r.log))
			}
			d := newV2WireDriver(t, r)
			// The rule rides on the create body, so it is in force from the first
			// prompt (TestV2Probe_PermissionRulesHoldFromFirstPrompt).
			sid := v2WireCreate(t, r, map[string]any{
				"permissions": []any{map[string]any{"action": "shell", "resource": "*", "effect": "ask"}},
			})
			d.markSeen(sid, knownSession{srv: d.shared, cwd: fleet.AbsolutePath(r.work)})
			stream := subscribe(t, d, driver.SubscribeFilter{})

			r.must("POST", "/api/session/"+sid+"/prompt", map[string]any{"text": "TOOL:shell echo hi"})

			p := wire2StateFor(t, stream, 30*time.Second, func(s fleet.SessionState) bool { return s.Status == fleet.StatusWaitingInput })
			if p.State.Prompt == nil || p.State.Prompt.Kind != fleet.PromptToolPermission {
				t.Fatalf("waiting-input carries no tool-permission prompt: %+v", p.State.Prompt)
			}
			// The ask id 2.x answered with is carried, session id and all: it is
			// what an answer turns back into the session-scoped reply route.
			ref := fleet.SessionRef{Machine: d.machine, ID: sid}
			receipt, err := d.Respond(context.Background(), testReq, ref, fleet.Response{Choice: arm.choice, Nonce: p.State.Prompt.Nonce})
			if err != nil {
				t.Fatalf("Respond(%d): %v", arm.choice, err)
			}
			if receipt.Outcome != fleet.OutcomeSubmitted {
				t.Fatalf("Respond(%d) = %s, want submitted (%s)", arm.choice, receipt.Outcome, receipt.Reason)
			}
			if p := wire2StateFor(t, stream, 30*time.Second, func(s fleet.SessionState) bool { return s.Status == fleet.StatusIdle }); p.Ref.ID != sid {
				t.Fatalf("after the answer, idle -> %+v, want idle on %s", p, sid)
			}
		})
	}
}

// TestV2Wire_RetryKeepsTheModelWaitOpen: a retryable refusal is reported as
// working, with the provider's own message as the turn's reason, and leaves the
// announced-message watch open across the retry.
func TestV2Wire_RetryKeepsTheModelWaitOpen(t *testing.T) {
	bin := requireV2Probe(t)
	stub, w := newV2WireStub(t)
	r := startV2(t, stub, v2Opts{bin: bin, env: v2WireEnv})
	if _, ok := r.ready(60 * time.Second); !ok {
		t.Fatalf("the 2.x server never became ready; log:\n%s", readLog(r.log))
	}
	d := newV2WireDriver(t, r)
	sid := v2WireCreate(t, r, nil)
	d.markSeen(sid, knownSession{srv: d.shared, cwd: fleet.AbsolutePath(r.work)})
	stream := subscribe(t, d, driver.SubscribeFilter{})

	r.must("POST", "/api/session/"+sid+"/prompt", map[string]any{"text": "RETRY503"})

	p := wire2StateFor(t, stream, 30*time.Second, func(s fleet.SessionState) bool {
		return s.LastTurn != nil && s.LastTurn.Retryable
	})
	if !strings.Contains(p.State.LastTurn.Reason, "overloaded") {
		t.Errorf("LastTurn.Reason = %q, want the provider's message", p.State.LastTurn.Reason)
	}
	// The retry opens an announced message and nothing has closed it: the wedge
	// watch still sees a model wait (wedge.go, upstreamTrack.waiting).
	if kind, _ := d.shared.upstream.waiting(time.Now()); kind != "open-message" {
		t.Errorf("the retry left the model wait as %q, want open-message", kind)
	}
	if p := wire2StateFor(t, stream, 40*time.Second, func(s fleet.SessionState) bool { return s.Status == fleet.StatusIdle }); p.Ref.ID != sid {
		t.Fatalf("idle -> %+v, want idle on %s", p, sid)
	}
	if w.retries < 2 {
		t.Errorf("the stub saw %d requests, want at least two retried", w.retries)
	}
}

// TestV2Wire_NoIdleWhileASubagentRuns: the parent's own turn ends while its child
// runs; no idle may arrive before the child ends.
func TestV2Wire_NoIdleWhileASubagentRuns(t *testing.T) {
	bin := requireV2Probe(t)
	stub, _ := newV2WireStub(t)
	r := startV2(t, stub, v2Opts{bin: bin, env: v2WireEnv})
	if _, ok := r.ready(60 * time.Second); !ok {
		t.Fatalf("the 2.x server never became ready; log:\n%s", readLog(r.log))
	}
	// The raw 2.x stream first, so the child's creation and end are seen as they
	// happen, whoever the driver reports them to.
	raw := r.subscribe()
	d := newV2WireDriver(t, r)
	sid := v2WireCreate(t, r, nil)
	d.markSeen(sid, knownSession{srv: d.shared, cwd: fleet.AbsolutePath(r.work)})
	stream := subscribe(t, d, driver.SubscribeFilter{})

	r.must("POST", "/api/session/"+sid+"/prompt", map[string]any{"text": "SUBAGENT run"})

	childEv, _, ok := raw.waitFor(0, 30*time.Second, func(e v2Event) bool { return v2EventCreatesChild(e, sid) })
	if !ok {
		t.Fatalf("no child session was created for %s; log:\n%s", sid, readLog(r.log))
	}
	child := v2EventSessionID(childEv)
	if child == "" {
		t.Fatalf("the child session.created named no session id: %s", truncate(childEv.data, 300))
	}

	// The parent's turn ends first; the child runs on.
	if _, _, ok := raw.waitFor(0, 30*time.Second, func(e v2Event) bool { return v2EventEndsSession(e, sid) }); !ok {
		t.Fatalf("the parent's turn never ended")
	}
	wire2NoIdle(t, stream, 2*time.Second, "the parent's idle is held while the subagent runs")

	// The child ends: only now may the parent's held idle be released. What comes
	// after is not asserted — 2.x starts the parent's next turn by itself, so the
	// subscriber may see idle, working, idle within a few milliseconds.
	if _, _, ok := raw.waitFor(0, 30*time.Second, func(e v2Event) bool { return v2EventEndsSession(e, child) }); !ok {
		t.Fatalf("the child's turn never ended")
	}
	wire2StateFor(t, stream, 30*time.Second, func(s fleet.SessionState) bool { return s.Status == fleet.StatusIdle })
}

// TestV2Wire_RevertMovesTheRecord: staging a revert removes nothing, committing it
// lands the move. The driver's own record event waits on a separate #575 part
// (GET /session/{id}/message is not registered on 2.x), so this asserts the raw
// 2.x event order the translation reads (rework #700).
func TestV2Wire_RevertMovesTheRecord(t *testing.T) {
	bin := requireV2Probe(t)
	stub := newV2Stub(t)
	r := startV2(t, stub, v2Opts{bin: bin, env: v2WireEnv})
	if _, ok := r.ready(60 * time.Second); !ok {
		t.Fatalf("the 2.x server never became ready; log:\n%s", readLog(r.log))
	}
	d := newV2WireDriver(t, r)
	sid := v2WireCreate(t, r, nil)
	d.markSeen(sid, knownSession{srv: d.shared, cwd: fleet.AbsolutePath(r.work)})
	stream := subscribe(t, d, driver.SubscribeFilter{})

	r.must("POST", "/api/session/"+sid+"/prompt", map[string]any{"text": "say done"})
	wire2StateFor(t, stream, 30*time.Second, func(s fleet.SessionState) bool { return s.Status == fleet.StatusIdle })

	mid := v2WireFirstUserMessage(t, r, sid)
	if mid == "" {
		t.Fatalf("the session has no user message to revert")
	}
	before := v2MessageCount(r, sid)
	if before == 0 {
		t.Fatalf("the session has no messages")
	}

	raw := r.subscribe()
	// Staging names the revert and removes nothing: the record has not moved.
	r.must("POST", "/api/session/"+sid+"/revert/stage", map[string]any{"messageID": mid})
	if _, _, ok := raw.waitFor(0, 30*time.Second, func(e v2Event) bool { return e.typ == "session.revert.staged" }); !ok {
		t.Fatalf("staging sent no session.revert.staged")
	}
	if got := v2MessageCount(r, sid); got != before {
		t.Errorf("staging removed messages: %d, want %d", got, before)
	}

	// Committing lands the revert: the messages are gone. This is the record move
	// the translation reports as message.removed.
	r.must("POST", "/api/session/"+sid+"/revert/commit", map[string]any{})
	if _, _, ok := raw.waitFor(0, 30*time.Second, func(e v2Event) bool { return e.typ == "session.revert.committed" }); !ok {
		t.Fatalf("committing sent no session.revert.committed")
	}
	wire2Poll(t, r, 30*time.Second, func() bool { return v2MessageCount(r, sid) < before })
}
