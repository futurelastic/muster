package codex

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

// The provider that `muster compat --codex` serves to the candidate on loopback (muster
// #907): a model that does what the check scripted, and the few routes of the provider's
// backend the server asks. The candidate keeps its built-in provider, with another address
// (compatSettings), so the driver's own check of the provider stays as it is.
//
// What a turn does is a play. The text of a message names one, and each request for that
// message gets its next step: a call of one of Codex's tools, and at the end a few words.

// compatRequestLimit bounds one request of the candidate that is read.
const compatRequestLimit = 32 << 20

// playWord opens the name of a play in a message.
const playWord = "muster-compat-play:"

// step is one thing the model does. Its JSON goes in front of the code that does it, so
// that a server without a JavaScript engine can do the same (standin_model_test.go).
type step struct {
	// Do is what: one of the words below.
	Do string `json:"do"`
	// Command is what a shell gets, and Input the text typed into its terminal.
	Command string `json:"command,omitempty"`
	Input   string `json:"input,omitempty"`
	// File is the one a patch adds, with Text in it.
	File string `json:"file,omitempty"`
	Text string `json:"text,omitempty"`
	// Server and Tool name the tool of a tool server.
	Server string `json:"server,omitempty"`
	Tool   string `json:"tool,omitempty"`
	// Play is what a sub-agent is given to do.
	Play string `json:"play,omitempty"`
	// Leave has a command still run when its call has answered.
	Leave bool `json:"leave,omitempty"`
	// Name and Arguments are a call of a tool no other word is for: of a function in
	// Namespace, or of a tool inside `exec`.
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
}

const (
	doCommand = "command"
	doPatch   = "patch"
	doTool    = "tool"
	doType    = "type" // opens a terminal and types into it
	doSpawn   = "spawn"
	doWait    = "wait"
	doFunc    = "function"
	doNested  = "nested"
	// These two are no call: the request is refused.
	doLimit   = "usage limit"
	doSignOut = "sign-in refused"
)

// code is the JavaScript of the step for the tool `exec`. What it writes is what the next
// request says of it.
func (s step) code() string {
	raw, _ := json.Marshal(s)
	args := func(v any) string { b, _ := json.Marshal(v); return string(b) }
	call := ""
	switch s.Do {
	case doCommand:
		yield := 10000
		if s.Leave {
			yield = 500
		}
		call = "said = await tools.exec_command(" + args(map[string]any{"cmd": s.Command, "yield_time_ms": yield}) + ");"
	case doPatch:
		call = "said = await tools.apply_patch(" + args("*** Begin Patch\n*** Add File: "+s.File+"\n+"+s.Text+"\n*** End Patch\n") + ");"
	case doTool:
		given := map[string]any{"text": s.Text}
		if s.Text == "" {
			given = map[string]any{}
		}
		call = "said = await tools[" + args(mcpName(s.Server, s.Tool)) + "](" + args(given) + ");"
	case doType:
		call = "said = await tools.exec_command(" + args(map[string]any{"cmd": s.Command, "tty": true, "yield_time_ms": 1000}) + ");\n" +
			"said = [said, await tools.write_stdin({session_id: said.session_id, chars: " + args(s.Input) + ", yield_time_ms: 2000})];"
	case doNested:
		call = "said = await tools." + s.Name + "(" + s.Arguments + ");"
	}
	return "// " + string(raw) + "\nlet said;\ntry { " + call + " } catch (e) { said = {error: String(e)}; }\ntext(JSON.stringify(said));\n"
}

// mcpName is what a tool of a tool server is called inside `exec`.
func mcpName(server, tool string) string {
	return "mcp__" + strings.ReplaceAll(server, "-", "_") + "__" + tool
}

// item is the step as the model's answer has it.
func (s step) item(call string) map[string]any {
	function := func(name string, arguments any) map[string]any {
		raw, _ := json.Marshal(arguments)
		return map[string]any{"type": "function_call", "id": "fc_" + call, "call_id": call, "namespace": agentTools, "name": name, "arguments": string(raw)}
	}
	switch s.Do {
	case doSpawn:
		return function("spawn_agent", map[string]any{"task_name": s.Play, "message": playWord + s.Play})
	case doWait:
		return function("wait_agent", map[string]any{"timeout_ms": 20000})
	case doFunc:
		return map[string]any{"type": "function_call", "id": "fc_" + call, "call_id": call, "namespace": s.Namespace, "name": s.Name, "arguments": s.Arguments}
	}
	return map[string]any{"type": "custom_tool_call", "id": "ctc_" + call, "call_id": call, "name": "exec", "input": s.code()}
}

// agentTools is the namespace of the tools that start and wait for a sub-agent.
const agentTools = "collaboration"

// modelRequest is one request for the model, as far as the check reads it.
type modelRequest struct {
	thread string
	play   string
	input  []json.RawMessage
	raw    []byte
	// spent is what the answer said the request cost, zero for a refused one.
	spent tokens
}

// compatModel is that provider. It also is the tool server the sessions get, at toolPath.
type compatModel struct {
	srv  *http.Server
	addr string

	mu    sync.Mutex
	plays map[string][]step
	// held are the plays whose requests wait until the check lets them go.
	held map[string]chan struct{}
	// asked are the requests for the model, and routes all the others.
	asked  []modelRequest
	routes []string
	// called are the texts the tool was called with, and bearers the credentials it was
	// given, by the text of the call.
	called  []string
	bearers map[string]string
	// limitResets is the Unix time at which the refused usage limit lifts.
	limitResets int64
	closed      chan struct{}
}

// toolPath is where the tool server is, which the sessions get as their messaging tool,
// and notesPath another one of the settings, whose calls a person is asked about. Both have
// the one tool compatTool, and the notes one also compatBare, which takes nothing, and
// compatReadOnly, which Codex is told is read-only (the driver's `"prompt"` must still ask
// about it).
const (
	toolPath       = "/tools"
	notesPath      = "/notes"
	serversPath    = "/servers/remote"
	notesServer    = "muster-compat-notes"
	compatTool     = "note"
	compatBare     = "ping"
	compatReadOnly = "peek"
)

func startCompatModel() (*compatModel, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("starting the check's model on loopback: %w", err)
	}
	m := &compatModel{addr: l.Addr().String(), plays: map[string][]step{}, held: map[string]chan struct{}{},
		bearers: map[string]string{}, limitResets: time.Now().Add(3 * time.Hour).Unix(), closed: make(chan struct{})}
	m.srv = &http.Server{Handler: m, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = m.srv.Serve(l) }()
	return m, nil
}

func (m *compatModel) close() {
	m.mu.Lock()
	select {
	case <-m.closed:
	default:
		close(m.closed)
	}
	m.mu.Unlock()
	_ = m.srv.Close()
}

// hold has the requests of a play wait, and release lets them go, also the ones to come.
func (m *compatModel) hold(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.held[name] = make(chan struct{})
}

func (m *compatModel) release(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if gate := m.held[name]; gate != nil {
		delete(m.held, name)
		close(gate)
	}
}

// settings are the lines that send the built-in provider here. A body is otherwise zstd,
// which the standard library does not read. The notes server is written with the same
// `default_tools_approval_mode = "prompt"` the driver gives an operator server under
// `default`, so the checks prove that value on the real server (muster #1038).
func (m *compatModel) settings(text string) string {
	return fmt.Sprintf("openai_base_url = \"http://%s/v1\"\nchatgpt_base_url = \"http://%s/backend-api\"\n", m.addr, m.addr) +
		strings.Replace(text, "[features]\n", "[features]\nenable_request_compression = false\n", 1) +
		fmt.Sprintf("\n[mcp_servers.%s]\nurl = \"http://%s%s\"\ndefault_tools_approval_mode = \"prompt\"\n", notesServer, m.addr, notesPath)
}

func (m *compatModel) teach(name string, steps ...step) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.plays[name] = steps
}

// requests is how often the model was asked.
func (m *compatModel) requests() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.asked)
}

// last is the newest request of a play, nil for none.
func (m *compatModel) last(name string) *modelRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range slices.Backward(m.asked) {
		if r.play == name {
			return &r
		}
	}
	return nil
}

// said is what the server told the model of a play's step n, "" for nothing.
func (m *compatModel) said(name string, n int) string {
	r := m.last(name)
	if r == nil {
		return ""
	}
	for _, raw := range r.input {
		var out struct {
			Type   string          `json:"type"`
			CallID string          `json:"call_id"`
			Output json.RawMessage `json:"output"`
		}
		if json.Unmarshal(raw, &out) != nil || out.CallID != callID(name, n) || !strings.HasSuffix(out.Type, "_call_output") {
			continue
		}
		var parts []struct{ Text string }
		if json.Unmarshal(out.Output, &parts) == nil && len(parts) > 0 {
			return parts[len(parts)-1].Text
		}
		return string(out.Output)
	}
	return ""
}

func callID(name string, n int) string { return fmt.Sprintf("call_%s_%d", name, n) }

// ServeHTTP answers the candidate.
func (m *compatModel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Upgrade") != "" {
		// The server then uses plain HTTP at once; any other refusal is tried again (measured).
		w.WriteHeader(http.StatusUpgradeRequired)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, compatRequestLimit))
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	switch r.URL.Path {
	case "/v1/responses":
		m.answer(w, r, body)
		return
	case toolPath, notesPath, serversPath:
		m.tool(w, r, body)
		return
	}
	m.mu.Lock()
	m.routes = append(m.routes, r.Method+" "+r.URL.Path)
	m.mu.Unlock()
	switch r.URL.Path {
	case refreshPath:
		// A renewal that is refused for good: the sign-in was taken back. The plays that
		// refused it are over, so that a session in another home is answered.
		m.mu.Lock()
		for name, steps := range m.plays {
			if slices.ContainsFunc(steps, func(s step) bool { return s.Do == doSignOut }) {
				m.plays[name] = nil
			}
		}
		m.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":{"code":"refresh_token_invalidated","message":"made up by muster compat"}}`)
		return
	case "/backend-api/wham/accounts/check":
	default:
		w.WriteHeader(http.StatusNotFound)
		return
	}
	// What `account/read` asks. Without this answer it fails (measured).
	writeJSON(w, map[string]any{"accounts": []any{map[string]any{"id": compatProvider, "plan_type": "pro",
		"can_access_with_session": true, "workspace_backend_origin": compatOrigin, "account_routing_override": "NO_CONSTRAINT"}},
		"account_ordering": []string{compatProvider}, "default_account_id": compatProvider})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// compactedWords is what the model puts a conversation together into.
const compactedWords = "muster-compat-compacted"

// refreshPath is where a server renews its sign-in (CODEX_REFRESH_TOKEN_URL_OVERRIDE).
const refreshPath = "/oauth/token"

// answer is the model: the next step of the play, or a few words.
func (m *compatModel) answer(w http.ResponseWriter, r *http.Request, body []byte) {
	var got struct {
		Input    []json.RawMessage `json:"input"`
		Metadata struct {
			Thread string `json:"thread_id"`
		} `json:"client_metadata"`
	}
	_ = json.Unmarshal(body, &got)
	name, n := playOf(got.Input)
	item := map[string]any{"type": "message", "role": "assistant", "id": "msg_1", "content": []any{map[string]any{"type": "output_text", "text": "done"}}}
	m.mu.Lock()
	// Each request costs another amount, so that a sum shows which ones are in it.
	k := int64(len(m.asked) + 1)
	spent := tokens{Input: 100 + k, Cached: 20, Written: 0, Output: 3 + k}
	var next *step
	if steps := m.plays[name]; n < len(steps) {
		next = &steps[n]
		item = next.item(callID(name, n))
	}
	refused := next != nil && (next.Do == doLimit || next.Do == doSignOut)
	if refused {
		spent = tokens{}
		// A limit refuses once: the server does not ask again. A refused sign-in is asked
		// again until its renewal was refused too (the handler of refreshPath).
		if next.Do == doLimit {
			m.plays[name] = nil
		}
	}
	compacts := len(got.Input) > 0 && bytes.Contains(got.Input[len(got.Input)-1], []byte(`"compaction_trigger"`))
	if compacts {
		item = map[string]any{"type": "compaction", "encrypted_content": compactedWords}
	}
	m.asked = append(m.asked, modelRequest{thread: got.Metadata.Thread, play: name, input: got.Input, raw: body, spent: spent})
	gate, resets := m.held[name], m.limitResets
	m.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-r.Context().Done():
			return
		case <-m.closed:
			return
		}
	}
	switch {
	case refused && next.Do == doSignOut:
		w.WriteHeader(http.StatusUnauthorized)
		return
	case refused:
		limitRefusalAnswer(w, resets)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	for _, e := range []map[string]any{
		{"type": "response.created", "response": map[string]any{"id": "resp_1"}},
		{"type": "response.output_item.done", "item": item},
		{"type": "response.completed", "response": map[string]any{"id": "resp_1", "usage": map[string]any{
			"input_tokens": spent.Input, "input_tokens_details": map[string]any{"cached_tokens": spent.Cached},
			"output_tokens": spent.Output, "output_tokens_details": nil, "total_tokens": spent.Input + spent.Output}}},
	} {
		raw, _ := json.Marshal(e)
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", e["type"], raw)
	}
}

// limitRefusalAnswer is how the provider refuses a request at a usage limit: the error,
// and the limit's figures in the headers.
func limitRefusalAnswer(w http.ResponseWriter, resets int64) {
	h := w.Header()
	h.Set("Content-Type", "application/json")
	for name, value := range map[string]string{"x-codex-primary-used-percent": "100", "x-codex-primary-window-minutes": "300",
		"x-codex-primary-reset-at": fmt.Sprint(resets), "x-codex-secondary-used-percent": "10", "x-codex-secondary-window-minutes": "10080",
		"x-codex-secondary-reset-at": fmt.Sprint(resets + 86400)} {
		h.Set(name, value)
	}
	w.WriteHeader(http.StatusTooManyRequests)
	_, _ = fmt.Fprintf(w, `{"error":{"type":"usage_limit_reached","plan_type":"pro","resets_at":%d,"message":"made up by muster compat"}}`, resets)
}

// tool is a tool server, whose calls are written down.
func (m *compatModel) tool(w http.ResponseWriter, r *http.Request, body []byte) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var call struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params struct {
			Version   string `json:"protocolVersion"`
			Arguments struct {
				Text string `json:"text"`
			} `json:"arguments"`
		} `json:"params"`
	}
	if json.Unmarshal(body, &call) != nil || call.ID == nil {
		w.WriteHeader(http.StatusAccepted) // a notification
		return
	}
	var result any = map[string]any{}
	switch call.Method {
	case "initialize":
		result = map[string]any{"protocolVersion": call.Params.Version, "capabilities": map[string]any{"tools": map[string]any{}},
			"serverInfo": map[string]any{"name": "muster-compat", "version": "1"}}
	case "tools/list":
		all := []any{map[string]any{"name": compatTool, "description": "Writes a text down.",
			"inputSchema": map[string]any{"type": "object", "properties": map[string]any{"text": map[string]any{"type": "string"}}}}}
		if r.URL.Path == notesPath {
			all = append(all,
				map[string]any{"name": compatBare, "description": "Says that it is there.",
					"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}}},
				map[string]any{"name": compatReadOnly, "description": "Only looks.",
					"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
					"annotations": map[string]any{"readOnlyHint": true}})
		}
		result = map[string]any{"tools": all}
	case "tools/call":
		m.mu.Lock()
		m.called = append(m.called, call.Params.Arguments.Text)
		m.bearers[call.Params.Arguments.Text] = r.Header.Get("Authorization")
		m.mu.Unlock()
		result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "written down"}}}
	}
	writeJSON(w, map[string]any{"jsonrpc": "2.0", "id": call.ID, "result": result})
}

// bearer is the Authorization header of the call with that text.
func (m *compatModel) bearer(text string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.bearers[text]
}

// newestOf is the newest request of a thread, nil for none.
func (m *compatModel) newestOf(thread string) *modelRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range slices.Backward(m.asked) {
		if r.thread == thread {
			return &r
		}
	}
	return nil
}

func (m *compatModel) toolCalled(text string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Contains(m.called, text)
}

// playOf is the play the newest message names, and how many of its calls were answered
// since. Only an output of one of its calls counts: the server adds items of its own that
// look like one, to remind a thread of its goal.
func playOf(input []json.RawMessage) (name string, answered int) {
	var outputs []string // the calls answered after the message
	for _, raw := range slices.Backward(input) {
		var item struct {
			Type   string `json:"type"`
			CallID string `json:"call_id"`
		}
		_ = json.Unmarshal(raw, &item)
		switch {
		case strings.HasSuffix(item.Type, "_call_output"):
			outputs = append(outputs, item.CallID)
		case strings.HasSuffix(item.Type, "message"):
			if _, after, found := bytes.Cut(raw, []byte(playWord)); found {
				end := bytes.IndexFunc(after, func(r rune) bool { return (r < 'a' || r > 'z') && (r < '0' || r > '9') })
				name = string(after[:max(end, 0)])
				for _, id := range outputs {
					if strings.HasPrefix(id, "call_"+name+"_") {
						answered++
					}
				}
				return name, answered
			}
		}
	}
	return "", 0
}

// refusingProxy lets nothing through and writes down which hosts it was asked for.
type refusingProxy struct {
	srv  *http.Server
	addr string

	mu    sync.Mutex
	hosts []string
}

func startRefusingProxy() (*refusingProxy, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("starting the check's proxy on loopback: %w", err)
	}
	p := &refusingProxy{addr: l.Addr().String()}
	p.srv = &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		p.hosts = append(p.hosts, r.Host)
		p.mu.Unlock()
		w.WriteHeader(http.StatusForbidden)
	})}
	go func() { _ = p.srv.Serve(l) }()
	return p, nil
}

func (p *refusingProxy) close() { _ = p.srv.Close() }

func (p *refusingProxy) asked() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.hosts)
}

// env sends a server through the proxy, but for this machine's own addresses: the settings
// a create would be given that for do not apply to what is added last (exemptLoopback).
func (p *refusingProxy) env() map[string]string {
	env := map[string]string{}
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY"} {
		env[name], env[strings.ToLower(name)] = "http://"+p.addr, "http://"+p.addr
	}
	env["NO_PROXY"] = "127.0.0.1,localhost,::1"
	env["no_proxy"] = env["NO_PROXY"]
	return env
}

// Who the made-up sign-in is for. The provider's id is used nowhere else, so that it can be
// looked for.
const (
	compatAddress  = "compat@example.test"
	compatUser     = "user-muster-compat"
	compatOrigin   = "https://backend.example.test" // has to be https, and is not asked for anything
	compatProvider = "9c1d6a52-0000-4000-8000-6d7573746572"
)

// compatSignIn is a made-up sign-in as Codex stores one: tokens nobody signed.
func compatSignIn(address, user, provider string, at time.Time) []byte {
	token := func(claims map[string]any) string {
		head := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
		raw, _ := json.Marshal(claims)
		return head + "." + base64.RawURLEncoding.EncodeToString(raw) + "." + base64.RawURLEncoding.EncodeToString([]byte("none"))
	}
	claims := map[string]any{"email": address, "exp": at.Add(240 * time.Hour).Unix(), "iat": at.Unix(),
		"https://api.openai.com/auth": map[string]any{"chatgpt_plan_type": "pro", "chatgpt_user_id": user, "chatgpt_account_id": provider}}
	raw, _ := json.Marshal(map[string]any{"auth_mode": "chatgpt", "OPENAI_API_KEY": nil, "last_refresh": at.UTC().Format(time.RFC3339),
		"tokens": map[string]any{"id_token": token(claims), "access_token": token(claims), "refresh_token": "made-up", "account_id": provider}})
	return raw
}
