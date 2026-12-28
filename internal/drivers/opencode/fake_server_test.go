package opencode

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/futurelastic/muster/internal/privfs"
)

// fakeServer is a minimal stand-in for opencode's HTTP API, scripted
// against the three endpoints #55 identified as the ones this driver
// actually needs (create, prompt_async, status) plus the handful of
// others ops.go calls (get/list/delete/abort). It exists so the bulk of
// this package's tests never require a real opencode install or a paid
// provider credential — the provider ruling on #55.
type fakeServer struct {
	t    *testing.T
	mu   sync.Mutex
	srv  *httptest.Server
	next int

	username, password string

	sessions map[string]wireSession       // id -> session
	statuses statusMap                    // id -> status, present only when non-idle
	messages map[string][]json.RawMessage // id -> messages as the runtime would send them, newest last

	// unauthorized, when true, makes every request fail Basic auth
	// regardless of what was sent — simulates a credential mismatch.
	unauthorized bool
	// failAll makes every authenticated request answer 500 (muster #473).
	failAll bool
	// statusDown, when true, makes GET /session/status fail as a
	// transport error (connection reset) rather than answering — the
	// read-failure half of #55's discrimination.
	statusDown bool
	// statusHold, when non-nil, makes GET /session/status wait until it is closed
	// before answering — a read that is in flight while the test does something
	// else (muster #419).
	statusHold chan struct{}
	// createHold, when non-nil, makes POST /session wait until it is closed before
	// creating anything — a create in flight while the test does something else
	// (muster #549).
	createHold chan struct{}
	// promptHold, when non-nil, makes POST /session/{id}/prompt_async record the
	// prompt and then wait until it is closed before answering — a runtime that
	// read the message and went silent (muster #670).
	promptHold chan struct{}
	// promptStatus, when set, makes prompt_async answer that status instead of 204.
	promptStatus int
	// promptDrop, when true, makes prompt_async record the prompt and then close the
	// connection without answering — a runtime that read the message and vanished
	// (muster #670, T9).
	promptDrop bool
	// getHoldOnce, when non-nil, makes the FIRST GET /session/{id} wait until it is
	// closed before answering; later reads pass through. It is how a session read is
	// stalled while a close of the same session runs (muster #673).
	getHoldOnce chan struct{}
	getHeld     bool
	// getHoldAll, when non-nil, makes EVERY GET /session/{id} wait until it is
	// closed before answering, so a test can fill the runtime's request slots and
	// have the next read wait for a place (muster #673, R3).
	getHoldAll chan struct{}
	// messagesStall, when non-nil, makes GET /session/{id}/message write its headers
	// and then wait until it is closed before the body — a runtime that answered and
	// stalled the body, not one that never answered at all (muster #673, R4).
	messagesStall chan struct{}
	// createStatus, when set, makes POST /session answer that status with a body
	// that names a directory and an address, as a runtime's own error text can
	// (muster #477).
	createStatus int
	// createBody is the last body POST /session was given, so a test can see what
	// the driver actually sent — e.g. the model's variant an effort rides as
	// (muster #657).
	createBody map[string]any
	// messagesDown, when true, makes GET /session/{id}/message fail as a transport
	// error: a runtime that answered the status read and not the message read
	// (muster #426).
	messagesDown bool
	// messagesHold, when non-nil, makes GET /session/{id}/message wait until it is
	// closed before answering: a runtime slow to serialise a record (muster #562).
	// messagesInflight and messagesPeak count the reads waiting or being answered
	// now, and the most there were at once.
	messagesHold     chan struct{}
	messagesInflight int
	messagesPeak     int

	// catalog, when non-nil, is served by GET /config/providers as provider id
	// to model ids; nil makes the endpoint 404, like a runtime without it.
	// catalogStatus, when set, makes the endpoint answer that status instead.
	catalog       map[string][]string
	catalogStatus int
	// catalogSeq, when non-empty, is what GET /config/providers serves instead of
	// catalog: one entry per read, the last repeated for every read after — a
	// runtime that answers with the list built into its binary and later with
	// the one it downloaded (muster #384).
	catalogSeq []map[string][]string
	// catalogDefaults is served as the `default` of GET /config/providers:
	// provider id to the model the runtime would use (muster #400).
	catalogDefaults map[string]string
	// catalogVariants, when non-nil, gives the reasoning-effort variants
	// GET /config/providers serves for a listed model: provider id to model id to
	// the effort values that model accepts (muster #657). A model with no entry
	// is served with no `variants` key, like the runtime's own shape for a model
	// that takes none.
	catalogVariants map[string]map[string][]string
	// catalogInputs, when non-nil, gives the input modalities GET
	// /config/providers serves for a listed model: provider id to model id to
	// the modality-name-to-boolean object the runtime reports under
	// `capabilities.input` (muster #665), e.g. {"text": true, "image": false}.
	// A model with no entry is served with no `capabilities` key, like the
	// runtime's own shape for a model it described without one.
	catalogInputs map[string]map[string]map[string]bool
	// catalogLimits, when non-nil, gives the token-limit object GET
	// /config/providers serves for a listed model: provider id to model id to
	// the `limit` object (muster #665), e.g. {"context": 1048576, "input":
	// 983040, "output": 65536}. A model with no entry is served with no `limit`
	// key, like the runtime's own shape for a model it described without one.
	catalogLimits map[string]map[string]map[string]int

	// config, when non-nil, is served by GET /config (the merged configuration);
	// nil makes the endpoint 404, like a runtime without it. configStatus, when
	// set, makes it answer that status instead (muster #401).
	config       map[string]any
	configStatus int

	// permissions are the asks GET /permission lists (muster #283);
	// permissionStatus, when set, makes the endpoint answer that status instead
	// (404 is a runtime without it).
	permissions      []wirePermissionAsk
	permissionStatus int

	// replies records every POST /permission/{id}/reply that reached the runtime,
	// in order (muster #296). A reply to an ask the fake holds resolves it, as the
	// runtime does: the ask leaves the list and the parked turn ends, so the
	// session reads idle again. A reply to an id it does not hold is the
	// runtime's own 404. replyStatus, when set, makes the endpoint answer that
	// status instead; replyBody, when set, is served as the 200 body instead of
	// `true`.
	replies     []recordedReply
	replyStatus int
	replyBody   string
	// onReply, when set, runs inside the reply handler before it resolves the
	// ask, so a test can resolve or replace the ask between the driver's read and
	// its reply.
	onReply func(f *fakeServer, id string)

	// questions are the structured questions GET /question lists (muster #296).
	// nil with questionStatus 0 is an empty list.
	questions      []wireQuestionAsk
	questionStatus int

	requests []recordedRequest

	// agents are the agents GET /agent lists on every request; projectAgents are
	// the ones it adds only when the request names that directory, the way the
	// runtime lists a project's own agents (muster #362). Both nil makes the
	// endpoint 404, like a runtime without it. agentsStatus, when set, makes it
	// answer that status instead, and agentsBody, when set, is served as the 200
	// body instead of the list.
	agents        []string
	projectAgents map[string][]string
	agentsStatus  int
	agentsBody    string
	// agentModels is the "provider/model" an agent pins, by agent name (muster
	// #402); the listing carries it as `model: {providerID, modelID}`, and an
	// agent with no entry is listed without the key, as the runtime does.
	agentModels map[string]string

	// prompts records every prompt_async that reached the runtime, in order
	// (muster #362, #371): which agent each one named, what its system field
	// carried and its parts.
	prompts []recordedPrompt

	// bus is the GET /event side (muster #284): the open connections, so a
	// test can publish to all of them or cut them, and a status that makes the
	// endpoint answer something other than a stream.
	bus       map[int]*busConn
	nextBus   int
	busStatus int
	// busHang makes GET /event accept the connection and never answer it, as a runtime
	// spinning at full CPU does; busOpened counts every GET /event that arrived, answered
	// or not (muster #563).
	busHang   bool
	busOpened int
}

// busConn is one open GET /event connection.
type busConn struct {
	events chan string
	cut    chan struct{}
}

type recordedRequest struct {
	method, path, query string
}

// recordedPrompt is one prompt_async body the fake received: the session it was
// for, the agent it named (hasAgent tells an absent field from an empty one,
// muster #362), its system field (absent is empty, with hasSystem false, muster
// #371), the text of each of its parts, and the first of those as text.
type recordedPrompt struct {
	session    string
	agent      string
	hasAgent   bool
	system     string
	hasSystem  bool
	text       string
	parts      []string
	variant    string
	hasVariant bool
	// messageID is the id the prompt asked its message to have (muster #738).
	messageID string
	// noReply is a message recorded without starting a turn (muster #749).
	noReply bool
}

// promptsFor returns the prompts the fake received for one session.
func (f *fakeServer) promptsFor(id string) []recordedPrompt {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []recordedPrompt
	for _, p := range f.prompts {
		if p.session == id {
			out = append(out, p)
		}
	}
	return out
}

// decodePrompt reads a prompt_async body the way the runtime does: a `system`
// string and a list of parts.
func decodePrompt(session string, raw []byte) recordedPrompt {
	var body struct {
		Agent   *string `json:"agent"`
		System  *string `json:"system"`
		Variant *string `json:"variant"`
		Message string  `json:"messageID"`
		NoReply bool    `json:"noReply"`
		Parts   []struct {
			Text string `json:"text"`
		} `json:"parts"`
	}
	_ = json.Unmarshal(raw, &body)
	p := recordedPrompt{session: session, messageID: body.Message, noReply: body.NoReply}
	if body.Agent != nil {
		p.agent, p.hasAgent = *body.Agent, true
	}
	if body.System != nil {
		p.system, p.hasSystem = *body.System, true
	}
	if body.Variant != nil {
		p.variant, p.hasVariant = *body.Variant, true
	}
	for _, part := range body.Parts {
		p.parts = append(p.parts, part.Text)
	}
	if len(p.parts) > 0 {
		p.text = p.parts[0]
	}
	return p
}

// recordedReply is one permission reply the fake received: the ask it named and
// the verdict it carried.
type recordedReply struct {
	id, reply string
}

func newFakeServer(t *testing.T) *fakeServer {
	t.Helper()
	f := &fakeServer{
		t:        t,
		username: "muster",
		password: "test-credential-do-not-log",
		sessions: map[string]wireSession{},
		statuses: statusMap{},
		messages: map[string][]json.RawMessage{},
		bus:      map[int]*busConn{},
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeServer) baseURL() string { return f.srv.URL }

func (f *fakeServer) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.requests = append(f.requests, recordedRequest{method: r.Method, path: r.URL.Path, query: r.URL.RawQuery})
	f.mu.Unlock()

	user, pass, ok := r.BasicAuth()
	f.mu.Lock()
	unauthorized := f.unauthorized
	wantUser, wantPass := f.username, f.password
	f.mu.Unlock()
	if unauthorized || !ok || user != wantUser || pass != wantPass {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	f.mu.Lock()
	failAll := f.failAll
	f.mu.Unlock()
	if failAll {
		http.Error(w, "the server is broken", http.StatusInternalServerError)
		return
	}

	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/session":
		f.handleCreate(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/config/providers":
		f.handleProviders(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/config":
		f.handleConfig(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/agent":
		f.handleAgents(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/permission":
		f.handlePermission(w, r)
	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/permission/") && strings.HasSuffix(r.URL.Path, "/reply"):
		f.handlePermissionReply(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/question":
		f.handleQuestion(w, r)
	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/question/") && strings.HasSuffix(r.URL.Path, "/reply"):
		f.handleQuestionReply(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/event":
		f.handleEvent(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/session":
		f.handleList(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/session/status":
		f.handleStatus(w, r)
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/message"):
		f.handleMessages(w, r)
	case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/message/") && strings.HasPrefix(r.URL.Path, "/session/"):
		f.handleMessage(w, r)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/session/") && !strings.Contains(r.URL.Path[len("/session/"):], "/"):
		f.handleGet(w, r)
	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/session/"):
		f.handleDelete(w, r)
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/prompt_async"):
		f.handlePromptAsync(w, r)
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/abort"):
		f.handleAbort(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeServer) handleCreate(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	hold := f.createHold
	f.mu.Unlock()
	if hold != nil {
		select {
		case <-hold:
		case <-r.Context().Done():
			return
		}
	}

	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)

	f.mu.Lock()
	f.createBody = body
	if status := f.createStatus; status != 0 {
		f.mu.Unlock()
		w.WriteHeader(status)
		_, _ = io.WriteString(w, runtimeErrorBody)
		return
	}
	f.next++
	id := fmt.Sprintf("ses_fake%03d", f.next)
	title := "New session"
	if t, ok := body["title"].(string); ok && t != "" {
		title = t
	}
	agent, _ := body["agent"].(string)
	sess := wireSession{
		ID:        id,
		Directory: r.URL.Query().Get("directory"),
		Title:     title,
		Agent:     agent,
		Time:      wireTime{Created: nowMillis(), Updated: nowMillis()},
	}
	f.sessions[id] = sess
	f.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(sess)
}

func (f *fakeServer) handleGet(w http.ResponseWriter, r *http.Request) {
	// The first GET /session/{id} may be held: a read stalled while a close of the
	// same session runs (muster #673). Later reads pass through, so the close's own
	// corroborating read answers.
	f.mu.Lock()
	hold, first := f.getHoldOnce, !f.getHeld
	if hold != nil && first {
		f.getHeld = true
	}
	holdAll := f.getHoldAll
	f.mu.Unlock()
	if hold != nil && first {
		select {
		case <-hold:
		case <-r.Context().Done():
			return
		}
	}
	if holdAll != nil {
		// Every read waits here until the gate is closed: a test holds all of the
		// runtime's request slots, so the next read waits for a place (muster #673, R3).
		select {
		case <-holdAll:
		case <-r.Context().Done():
			return
		}
	}
	id := strings.TrimPrefix(r.URL.Path, "/session/")
	f.mu.Lock()
	sess, ok := f.sessions[id]
	f.mu.Unlock()
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(sess)
}

// handleList serves GET /session for completeness — the driver itself
// never calls it (see ops.go's List, which found this endpoint unreliable
// against the real server and works from its own local cache instead).
// Kept here in case a later revision needs to test against it directly.
func (f *fakeServer) handleList(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	out := make([]wireSession, 0, len(f.sessions))
	for _, s := range f.sessions {
		out = append(out, s)
	}
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

// handlePermissionReply serves POST /permission/{id}/reply the way the measured
// runtime does: {"reply": once|always|reject} resolves the ask and answers
// `true`; an id it does not hold (never raised, or already resolved) is a 404.
func (f *fakeServer) handlePermissionReply(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/permission/"), "/reply")
	var body struct {
		Reply string `json:"reply"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)

	f.mu.Lock()
	hook := f.onReply
	f.mu.Unlock()
	if hook != nil {
		hook(f, id)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	f.replies = append(f.replies, recordedReply{id: id, reply: body.Reply})
	if f.replyStatus != 0 {
		http.Error(w, "forced", f.replyStatus)
		return
	}
	switch body.Reply {
	case "once", "always", "reject":
	default:
		http.Error(w, `{"_tag":"InvalidRequestError"}`, http.StatusBadRequest)
		return
	}
	for i, ask := range f.permissions {
		if ask.ID != id {
			continue
		}
		f.permissions = append(f.permissions[:i:i], f.permissions[i+1:]...)
		delete(f.statuses, ask.SessionID) // the parked turn ends: idle again
		w.Header().Set("Content-Type", "application/json")
		if f.replyBody != "" {
			_, _ = w.Write([]byte(f.replyBody))
			return
		}
		_, _ = w.Write([]byte("true"))
		return
	}
	w.WriteHeader(http.StatusNotFound)
	_, _ = w.Write([]byte(`{"_tag":"PermissionNotFoundError","requestID":"` + id + `"}`))
}

func (f *fakeServer) handleQuestion(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	status := f.questionStatus
	qs := append([]wireQuestionAsk{}, f.questions...)
	f.mu.Unlock()
	if status != 0 {
		http.Error(w, "no such route", status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(qs)
}

// handleQuestionReply takes a whole-ask reply: the question is gone and the
// parked turn ends.
func (f *fakeServer) handleQuestionReply(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/question/"), "/reply")
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, q := range f.questions {
		if q.ID != id {
			continue
		}
		f.questions = append(f.questions[:i:i], f.questions[i+1:]...)
		delete(f.statuses, q.SessionID)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("true"))
		return
	}
	w.WriteHeader(http.StatusNotFound)
}

// repliesSnapshot is the replies the fake has received, in order.
func (f *fakeServer) repliesSnapshot() []recordedReply {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recordedReply(nil), f.replies...)
}

func (f *fakeServer) handlePermission(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	status := f.permissionStatus
	asks := append([]wirePermissionAsk{}, f.permissions...)
	f.mu.Unlock()
	if status != 0 {
		http.Error(w, "no such route", status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(asks)
}

func (f *fakeServer) handleStatus(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	down := f.statusDown
	hold := f.statusHold
	f.mu.Unlock()
	if hold != nil {
		select {
		case <-hold:
		case <-r.Context().Done():
			return
		}
	}
	// A request held across failAll being set answers the 500, not the status
	// it was about to read: the runtime broke before it answered.
	f.mu.Lock()
	failAll := f.failAll
	f.mu.Unlock()
	if failAll {
		http.Error(w, "the server is broken", http.StatusInternalServerError)
		return
	}
	if down {
		hj, ok := w.(http.Hijacker)
		if ok {
			conn, _, err := hj.Hijack()
			if err == nil {
				conn.Close()
				return
			}
		}
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	f.mu.Lock()
	out := map[string]wireStatus{}
	for id, st := range f.statuses {
		out[id] = st
	}
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

func (f *fakeServer) handleDelete(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/session/")
	f.mu.Lock()
	_, ok := f.sessions[id]
	delete(f.sessions, id)
	delete(f.statuses, id)
	// The runtime's record of a session goes with it (muster #419, #485): nothing
	// read after a delete finds the messages, so a figure that survives one was
	// read before it.
	delete(f.messages, id)
	f.mu.Unlock()
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(true)
}

func (f *fakeServer) handlePromptAsync(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/session/"), "/prompt_async")
	raw, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	_, ok := f.sessions[id]
	if ok {
		f.prompts = append(f.prompts, decodePrompt(id, raw))
	}
	status, hold, drop := f.promptStatus, f.promptHold, f.promptDrop
	f.mu.Unlock()
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	// Recorded first, then dropped: the runtime read the message and vanished with
	// the connection, so the driver cannot tell whether it was stored (muster #670,
	// T9).
	if drop {
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				conn.Close()
				return
			}
		}
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	// Recorded first, then held: the runtime read the message and is not answering
	// (muster #670). A request cut off while held answers nothing, like a real one.
	if hold != nil {
		select {
		case <-hold:
		case <-r.Context().Done():
			return
		}
	}
	if status != 0 {
		w.WriteHeader(status)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// promptsSnapshot is the prompts the fake has received, in order.
func (f *fakeServer) promptsSnapshot() []recordedPrompt {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recordedPrompt(nil), f.prompts...)
}

// handleAgents serves GET /agent in the runtime's shape: a list of objects, each
// with at least a name. The project's own agents are listed only for a request
// that names the project's directory, as the runtime does — measured: an
// undirected listing leaves them out.
func (f *fakeServer) handleAgents(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	status, body := f.agentsStatus, f.agentsBody
	names := append([]string(nil), f.agents...)
	project := f.projectAgents[r.URL.Query().Get("directory")]
	none := f.agents == nil && f.projectAgents == nil
	models := f.agentModels
	f.mu.Unlock()
	if status != 0 {
		http.Error(w, "forced", status)
		return
	}
	if body != "" {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
		return
	}
	if none {
		http.NotFound(w, r)
		return
	}
	type agentModel struct {
		ProviderID string `json:"providerID"`
		ModelID    string `json:"modelID"`
	}
	type agent struct {
		Name  string      `json:"name"`
		Mode  string      `json:"mode"`
		Model *agentModel `json:"model,omitempty"`
	}
	out := []agent{}
	for _, n := range append(names, project...) {
		a := agent{Name: n, Mode: "primary"}
		if m, ok := models[n]; ok {
			provider, id, _ := strings.Cut(m, "/")
			a.Model = &agentModel{ProviderID: provider, ModelID: id}
		}
		out = append(out, a)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

func (f *fakeServer) handleAbort(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/session/"), "/abort")
	f.mu.Lock()
	_, ok := f.sessions[id]
	f.mu.Unlock()
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(true)
}

// handleMessages serves GET /session/{id}/message?limit=N, honouring
// `limit` the same way the real server does (measured live for #77): the
// TAIL of the message list, newest last, never the head. Session existence
// is not checked — a session with no scripted messages simply has none,
// the same as a freshly created one that has never taken a turn.
func (f *fakeServer) handleMessages(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/session/"), "/message")
	f.mu.Lock()
	down := f.messagesDown
	hold := f.messagesHold
	stall := f.messagesStall
	f.messagesInflight++
	if f.messagesInflight > f.messagesPeak {
		f.messagesPeak = f.messagesInflight
	}
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.messagesInflight--
		f.mu.Unlock()
	}()
	if stall != nil {
		// Headers first, then the body waits: the runtime answered and stalled, not
		// one that never answered at all (muster #673, R4).
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		select {
		case <-stall:
		case <-r.Context().Done():
			return
		}
	}
	if hold != nil {
		select {
		case <-hold:
		case <-r.Context().Done():
			return
		}
	}
	if down {
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				conn.Close()
				return
			}
		}
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	f.mu.Lock()
	all := append([]json.RawMessage(nil), f.messages[id]...)
	f.mu.Unlock()

	if raw := r.URL.Query().Get("limit"); raw != "" {
		var limit int
		_, _ = fmt.Sscanf(raw, "%d", &limit)
		if limit >= 0 && limit < len(all) {
			all = all[len(all)-limit:]
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(all)
}

// handleMessage serves GET /session/{id}/message/{messageID}: the one message the
// runtime holds under that id, or 404, as the real server answers (session.message).
func (f *fakeServer) handleMessage(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/session/")
	id, mid, _ := strings.Cut(rest, "/message/")
	f.mu.Lock()
	all := append([]json.RawMessage(nil), f.messages[id]...)
	f.mu.Unlock()
	for _, raw := range all {
		var m struct {
			Info struct {
				ID string `json:"id"`
			} `json:"info"`
		}
		if json.Unmarshal(raw, &m) == nil && m.Info.ID == mid {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(raw)
			return
		}
	}
	http.NotFound(w, r)
}

// setLastMessage appends one message to id's scripted history — tests use
// this to put a specific newest message (an assistant reply, with or
// without an error) in place before reading state.
func (f *fakeServer) setLastMessage(id string, msg wireMessage) {
	f.addMessage(id, msg)
}

// addMessage appends one message of any shape to id's scripted history. The
// production wire types deliberately cannot carry a part's text (client.go), so
// a test that needs text, a synthetic flag or a tool part scripts the message as
// the runtime would send it.
func (f *fakeServer) addMessage(id string, msg any) {
	raw, err := json.Marshal(msg)
	if err != nil {
		f.t.Fatalf("addMessage: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.messages[id] = append(f.messages[id], raw)
}

// deleteMessage removes one message from id's history, the way an undo does.
func (f *fakeServer) deleteMessage(id, messageID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	kept := f.messages[id][:0:0]
	for _, raw := range f.messages[id] {
		var m struct {
			Info struct {
				ID string `json:"id"`
			} `json:"info"`
		}
		_ = json.Unmarshal(raw, &m)
		if m.Info.ID != messageID {
			kept = append(kept, raw)
		}
	}
	f.messages[id] = kept
}

// setBusy / setRetry / setIdle script the status map directly, bypassing
// any real turn-taking — these tests are about this driver's mapping
// logic, not about opencode's own agent loop.
func (f *fakeServer) setBusy(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statuses[id] = wireStatus{Type: "busy"}
}

func (f *fakeServer) setRetry(id string, attempt int, message string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statuses[id] = wireStatus{Type: "retry", Attempt: attempt, Message: message}
}

func (f *fakeServer) clearStatus(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.statuses, id)
}

func (f *fakeServer) requestsSnapshot() []recordedRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]recordedRequest, len(f.requests))
	copy(out, f.requests)
	return out
}

func nowMillis() int64 { return time.Now().UnixMilli() }

// newTestDriver builds a Driver pointed at f, bypassing Probe and process
// spawning entirely — the WithBaseURL/WithHTTPClient seam.
func newTestDriver(t *testing.T, f *fakeServer) *Driver {
	t.Helper()
	d, err := newDriverWithOptions(t, f)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return d
}

// newDriverWithOptions is newTestDriver plus room for extra Options, for
// tests that need to configure something (a deadline, a clock) beyond the
// base fake-server wiring.
func newDriverWithOptions(t *testing.T, f *fakeServer, extra ...Option) (*Driver, error) {
	t.Helper()
	opts := append([]Option{
		WithBaseURL(f.baseURL()),
		WithCredential(f.username, f.password),
		WithHTTPClient(f.srv.Client()),
		// The cache is off unless a test turns it on (muster #419): these tests flip
		// the fake runtime's status with no write and no event in between.
		withStatusTTL(0, 0),
	}, extra...)
	d, err := New(context.Background(), "test-machine", opts...)
	if d != nil {
		t.Cleanup(func() { privfs.WaitDiscards(30 * time.Second) }) // muster #436: see newStateDriver
		// A runtime's bus connection outlives its subscriptions (bus.go, muster #563),
		// and the fake server's Close waits for it.
		t.Cleanup(d.stopFeeds)
		// A model refusal waits out the runtime's settle window (muster #384); a
		// test that expects one should not spend seconds on it.
		d.catalogSettle, d.catalogPoll = 100*time.Millisecond, 5*time.Millisecond
	}
	return d, err
}

// handleEvent serves GET /event as the runtime does: a text/event-stream whose
// every frame is one JSON {type, properties} object, opened by server.connected.
func (f *fakeServer) handleEvent(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	status, hang := f.busStatus, f.busHang
	f.busOpened++
	f.mu.Unlock()
	if hang {
		<-r.Context().Done()
		return
	}
	if status != 0 {
		w.WriteHeader(status)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	flusher, _ := w.(http.Flusher)
	c := &busConn{events: make(chan string, 64), cut: make(chan struct{})}
	f.mu.Lock()
	f.nextBus++
	n := f.nextBus
	f.bus[n] = c
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		delete(f.bus, n)
		f.mu.Unlock()
	}()

	write := func(frame string) {
		_, _ = fmt.Fprint(w, frame)
		if flusher != nil {
			flusher.Flush()
		}
	}
	write("data: {\"type\":\"server.connected\",\"properties\":{}}\n\n")
	for {
		select {
		case frame := <-c.events:
			write(frame)
		case <-c.cut:
			// What was emitted before the cut goes out before the connection ends:
			// the select may take the cut while frames still wait (#950).
			for len(c.events) > 0 {
				write(<-c.events)
			}
			return
		case <-r.Context().Done():
			return
		}
	}
}

// emit publishes one bus event to every open GET /event connection.
func (f *fakeServer) emit(typ string, props any) {
	raw, err := json.Marshal(map[string]any{"type": typ, "properties": props})
	if err != nil {
		f.t.Fatalf("emit: %v", err)
	}
	f.emitRaw("data: " + string(raw) + "\n\n")
}

// emitRaw publishes a frame as written, for tests of the framing itself.
func (f *fakeServer) emitRaw(frame string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.bus {
		c.events <- frame
	}
}

// cutBus ends every open GET /event connection from the server's side, the way
// a dying or restarting runtime would.
func (f *fakeServer) cutBus() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.bus {
		close(c.cut)
	}
}

// busOpens reports how many GET /event requests have arrived in all.
func (f *fakeServer) busOpens() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.busOpened
}

// busConns reports how many GET /event connections are open.
func (f *fakeServer) busConns() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.bus)
}

// handleConfig serves GET /config: the merged configuration, or the status the
// test set.
func (f *fakeServer) handleConfig(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	cfg, status := f.config, f.configStatus
	f.mu.Unlock()
	if status != 0 {
		w.WriteHeader(status)
		return
	}
	if cfg == nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(cfg)
}

// handleProviders serves GET /config/providers in the runtime's shape:
// {providers: [{id, models: {<model id>: {...}}}], default: {...}}.
func (f *fakeServer) handleProviders(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	catalog, status, defaults, variants := f.catalog, f.catalogStatus, f.catalogDefaults, f.catalogVariants
	inputs, limits := f.catalogInputs, f.catalogLimits
	if len(f.catalogSeq) > 0 {
		catalog = f.catalogSeq[0]
		if len(f.catalogSeq) > 1 {
			f.catalogSeq = f.catalogSeq[1:]
		}
	}
	f.mu.Unlock()
	if status != 0 {
		w.WriteHeader(status)
		return
	}
	if catalog == nil {
		http.NotFound(w, r)
		return
	}
	type provider struct {
		ID     string         `json:"id"`
		Models map[string]any `json:"models"`
	}
	out := struct {
		Providers []provider        `json:"providers"`
		Default   map[string]string `json:"default"`
	}{Providers: []provider{}, Default: map[string]string{}}
	for p, m := range defaults {
		out.Default[p] = m
	}
	for id, models := range catalog {
		p := provider{ID: id, Models: map[string]any{}}
		for _, m := range models {
			entry := map[string]any{}
			if names := variants[id][m]; len(names) > 0 {
				vs := map[string]any{}
				for _, name := range names {
					vs[name] = map[string]any{}
				}
				entry["variants"] = vs
			}
			if flags := inputs[id][m]; len(flags) > 0 {
				entry["capabilities"] = map[string]any{"input": flags}
			}
			if lim := limits[id][m]; len(lim) > 0 {
				entry["limit"] = lim
			}
			p.Models[m] = entry
		}
		out.Providers = append(out.Providers, p)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

// holdMessages makes message reads wait; the returned func lets them all through.
func (f *fakeServer) holdMessages() (release func()) {
	hold := make(chan struct{})
	f.mu.Lock()
	f.messagesHold = hold
	f.mu.Unlock()
	var once sync.Once
	return func() { once.Do(func() { close(hold) }) }
}

// messageReads counts the message-list reads the fake received, those whose query
// satisfies match.
func (f *fakeServer) messageReads(match func(query string) bool) int {
	n := 0
	for _, r := range f.requestsSnapshot() {
		if r.method == "GET" && strings.HasPrefix(r.path, "/session/") && strings.HasSuffix(r.path, "/message") && match(r.query) {
			n++
		}
	}
	return n
}

func (f *fakeServer) messagePeak() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.messagesPeak
}
