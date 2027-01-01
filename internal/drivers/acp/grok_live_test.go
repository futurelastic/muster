//go:build linux || darwin

package acp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// Live probes for Grok Build over ACP (muster #1057, ADR 1057).
//
// These drive the pinned unified release as an ACP agent against a scripted
// model on loopback, never a real model and never a sign-in. Every probe skips
// where grok is not installed; the session probes also skip where Unix sockets
// are refused, because the unified build's agent host listens on a local
// Unix socket before it will open a session.

const grokProbeBound = 60 * time.Second

func grokTestContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), grokProbeBound)
	t.Cleanup(cancel)
	return ctx
}

func requireGrokUnixSocket(t *testing.T) {
	t.Helper()
	fd, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Skipf("AF_UNIX socket refused (%v); the live ACP session needs the agent's local socket", err)
	}
	if err := syscall.Close(fd); err != nil {
		t.Fatal(err)
	}
}

// ---------------------------------------------------------------------------
// A small JSON-RPC client over the agent's stdio.

type grokRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *grokRPCError) Error() string { return fmt.Sprintf("%d %s", e.Code, e.Message) }

type grokRPCMessage struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *grokRPCError   `json:"error,omitempty"`
}

type grokSyncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *grokSyncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *grokSyncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

type grokRPC struct {
	t     *testing.T
	cmd   *exec.Cmd
	stdin io.WriteCloser

	writeMu sync.Mutex
	nextID  atomic.Int64

	pendingMu sync.Mutex
	pending   map[int64]chan grokRPCMessage

	notesMu sync.Mutex
	notes   []grokRPCMessage
	changed chan struct{}

	reqMu   sync.Mutex
	request func(grokRPCMessage) (any, *grokRPCError)

	stderr  *grokSyncBuffer
	done    chan struct{}
	waitErr error
	stopped sync.Once
}

func startGrokACP(t *testing.T, g *grokScratch, extra ...string) *grokRPC {
	t.Helper()
	env := g.env(append([]string{
		"GROK_AGENT_HOST_SOCKET=" + filepath.Join(g.base, "agent-host.sock"),
		"GROK_DISABLE_AUTOUPDATER=1",
		"DISABLE_TELEMETRY=1",
	}, extra...)...)
	cmd := exec.Command(g.bin, "agent", "--no-leader", "stdio")
	cmd.Dir = g.proj
	cmd.Env = env
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	stderr := &grokSyncBuffer{}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting grok agent: %v", err)
	}
	r := &grokRPC{
		t:       t,
		cmd:     cmd,
		stdin:   stdin,
		pending: map[int64]chan grokRPCMessage{},
		changed: make(chan struct{}, 1),
		stderr:  stderr,
		done:    make(chan struct{}),
	}
	go func() {
		r.readLoop(stdout)
		r.waitErr = cmd.Wait()
		close(r.done)
	}()
	t.Cleanup(r.stop)
	return r
}

func (r *grokRPC) readLoop(stdout io.Reader) {
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 0, 64*1024), 32*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var msg grokRPCMessage
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			r.t.Logf("grok stdout (not JSON): %s", line)
			continue
		}
		switch {
		case msg.ID != nil && msg.Method == "":
			var id int64
			if json.Unmarshal(msg.ID, &id) != nil {
				r.t.Logf("grok answered an id that is not an int: %s", line)
				continue
			}
			r.pendingMu.Lock()
			ch := r.pending[id]
			delete(r.pending, id)
			r.pendingMu.Unlock()
			if ch == nil {
				r.t.Logf("grok answered an unknown id %d: %s", id, line)
				continue
			}
			ch <- msg
		case msg.ID != nil && msg.Method != "":
			r.answer(msg)
		default:
			r.notesMu.Lock()
			r.notes = append(r.notes, msg)
			r.notesMu.Unlock()
			select {
			case r.changed <- struct{}{}:
			default:
			}
		}
	}
}

func (r *grokRPC) answer(msg grokRPCMessage) {
	r.reqMu.Lock()
	h := r.request
	r.reqMu.Unlock()
	var res any
	var rerr *grokRPCError
	if h == nil {
		rerr = &grokRPCError{Code: -32601, Message: "the probe does not serve " + msg.Method}
	} else {
		res, rerr = h(msg)
	}
	out := map[string]any{"jsonrpc": "2.0", "id": msg.ID}
	if rerr != nil {
		out["error"] = rerr
	} else {
		out["result"] = res
	}
	if err := r.write(out); err != nil {
		r.t.Logf("answering %s: %v", msg.Method, err)
	}
}

func (r *grokRPC) setRequestHandler(h func(grokRPCMessage) (any, *grokRPCError)) {
	r.reqMu.Lock()
	r.request = h
	r.reqMu.Unlock()
}

func (r *grokRPC) write(v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	_, err = r.stdin.Write(append(raw, '\n'))
	return err
}

func (r *grokRPC) requestCall(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := r.nextID.Add(1)
	ch := make(chan grokRPCMessage, 1)
	r.pendingMu.Lock()
	r.pending[id] = ch
	r.pendingMu.Unlock()
	defer func() {
		r.pendingMu.Lock()
		delete(r.pending, id)
		r.pendingMu.Unlock()
	}()
	if err := r.write(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
		return nil, err
	}
	select {
	case msg := <-ch:
		if msg.Error != nil {
			return nil, msg.Error
		}
		return msg.Result, nil
	case <-r.done:
		return nil, fmt.Errorf("grok agent exited before answering %s: %s", method, r.stderr.String())
	case <-ctx.Done():
		return nil, fmt.Errorf("%s: %w", method, ctx.Err())
	}
}

func (r *grokRPC) notify(method string, params any) error {
	return r.write(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
}

func (r *grokRPC) noteSnapshot() []grokRPCMessage {
	r.notesMu.Lock()
	defer r.notesMu.Unlock()
	return append([]grokRPCMessage(nil), r.notes...)
}

func (r *grokRPC) noteExists(pred func(grokRPCMessage) bool) bool {
	for _, n := range r.noteSnapshot() {
		if pred(n) {
			return true
		}
	}
	return false
}

func (r *grokRPC) waitNote(ctx context.Context, what string, pred func(grokRPCMessage) bool) grokRPCMessage {
	r.t.Helper()
	for {
		for _, n := range r.noteSnapshot() {
			if pred(n) {
				return n
			}
		}
		select {
		case <-r.changed:
		case <-r.done:
			r.t.Fatalf("agent exited while waiting for %s: %s", what, r.stderr.String())
		case <-ctx.Done():
			r.t.Fatalf("timed out waiting for %s; notes: %d", what, len(r.noteSnapshot()))
		}
	}
}

func (r *grokRPC) kill() {
	r.t.Helper()
	if r.cmd.Process != nil {
		_ = r.cmd.Process.Kill()
	}
	select {
	case <-r.done:
	case <-time.After(10 * time.Second):
		r.t.Fatal("grok agent did not exit after Kill")
	}
}

func (r *grokRPC) stop() {
	r.stopped.Do(func() {
		_ = r.stdin.Close()
		select {
		case <-r.done:
		case <-time.After(5 * time.Second):
			if r.cmd.Process != nil {
				_ = r.cmd.Process.Kill()
			}
			<-r.done
		}
	})
}

// ---------------------------------------------------------------------------
// A scripted model served over loopback HTTP, speaking chat completions.

type grokModelRequest struct {
	Path   string
	Header http.Header
	Body   map[string]any
	Raw    []byte
}

type grokModelReply struct {
	Text     string
	ToolKind string // shell, write, read, subagent, or a literal name
	ToolName string
	Command  string
	FilePath string
	Prompt   string
	Delay    time.Duration
}

type grokModel struct {
	t        *testing.T
	url      string
	srv      *http.Server
	mu       sync.Mutex
	requests []grokModelRequest
	changed  chan struct{}
	reply    func(grokModelRequest) grokModelReply
}

func newGrokModel(t *testing.T) *grokModel {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	m := &grokModel{
		t:       t,
		url:     "http://" + ln.Addr().String() + "/v1",
		changed: make(chan struct{}, 1),
		reply:   func(grokModelRequest) grokModelReply { return grokModelReply{Text: "ready"} },
	}
	m.srv = &http.Server{Handler: http.HandlerFunc(m.serve)}
	go func() { _ = m.srv.Serve(ln) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = m.srv.Shutdown(ctx)
	})
	return m
}

func (m *grokModel) setReply(fn func(grokModelRequest) grokModelReply) {
	m.mu.Lock()
	m.reply = fn
	m.mu.Unlock()
}

func (m *grokModel) snapshot() []grokModelRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]grokModelRequest(nil), m.requests...)
}

func (m *grokModel) waitRequests(ctx context.Context, t *testing.T, n int) []grokModelRequest {
	t.Helper()
	for {
		if got := m.snapshot(); len(got) >= n {
			return got
		}
		select {
		case <-m.changed:
		case <-ctx.Done():
			t.Fatalf("timed out waiting for model request %d; have %d", n, len(m.snapshot()))
		}
	}
}

func (m *grokModel) serve(w http.ResponseWriter, req *http.Request) {
	if req.Method == http.MethodGet {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"scripted-model","object":"model","created":0,"owned_by":"scripted"}]}`)
		return
	}
	raw, _ := io.ReadAll(io.LimitReader(req.Body, 8<<20))
	var body map[string]any
	_ = json.Unmarshal(raw, &body)
	r := grokModelRequest{Path: req.URL.Path, Header: req.Header.Clone(), Body: body, Raw: raw}
	m.mu.Lock()
	m.requests = append(m.requests, r)
	fn := m.reply
	m.mu.Unlock()
	select {
	case m.changed <- struct{}{}:
	default:
	}
	rep := fn(r)
	if rep.Delay > 0 {
		timer := time.NewTimer(rep.Delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-req.Context().Done():
			return
		}
	}
	stream, _ := body["stream"].(bool)
	modelName := "scripted-model"
	if s, ok := body["model"].(string); ok && s != "" {
		modelName = s
	}
	tool, args := "", ""
	if rep.ToolKind != "" || rep.ToolName != "" {
		name, arguments := grokChooseTool(r.Body, rep, filepath.Join(m.t.TempDir(), "probe-file"))
		if name == "" {
			m.t.Logf("scripted model: no tool offered for %q; tools: %v", rep.ToolKind+rep.ToolName, grokToolNames(r.Body))
			rep.Text = "probe tool not offered"
		} else {
			tool, args = name, arguments
		}
	}
	grokWriteCompletion(w, modelName, rep.Text, tool, args, stream)
}

func grokWriteCompletion(w http.ResponseWriter, model, text, tool, args string, stream bool) {
	const callID = "call_probe_1"
	if stream {
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		send := func(c any) {
			b, _ := json.Marshal(c)
			_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
			if fl != nil {
				fl.Flush()
			}
		}
		chunk := func(delta map[string]any, finish any) map[string]any {
			return map[string]any{
				"id": "chatcmpl-probe", "object": "chat.completion.chunk", "created": 0, "model": model,
				"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}},
			}
		}
		switch {
		case tool != "":
			send(chunk(map[string]any{
				"role": "assistant", "content": nil,
				"tool_calls": []any{map[string]any{
					"index": 0, "id": callID, "type": "function",
					"function": map[string]any{"name": tool, "arguments": args},
				}},
			}, nil))
			send(chunk(map[string]any{}, "tool_calls"))
		default:
			if text != "" {
				send(chunk(map[string]any{"role": "assistant", "content": text}, nil))
			}
			send(chunk(map[string]any{}, "stop"))
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	msg := map[string]any{"role": "assistant"}
	finish := "stop"
	if tool != "" {
		msg["content"] = nil
		msg["tool_calls"] = []any{map[string]any{
			"id": callID, "type": "function",
			"function": map[string]any{"name": tool, "arguments": args},
		}}
		finish = "tool_calls"
	} else {
		msg["content"] = text
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id": "chatcmpl-probe", "object": "chat.completion", "created": 0, "model": model,
		"choices": []any{map[string]any{"index": 0, "message": msg, "finish_reason": finish}},
		"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
	})
}

func grokToolNames(body map[string]any) []string {
	var names []string
	list, _ := body["tools"].([]any)
	for _, it := range list {
		tool, ok := it.(map[string]any)
		if !ok {
			continue
		}
		name, _ := grokToolDescriptor(tool)
		if name != "" {
			names = append(names, name)
		}
	}
	return names
}

func grokToolDescriptor(tool map[string]any) (string, map[string]any) {
	if fn, ok := tool["function"].(map[string]any); ok {
		name, _ := fn["name"].(string)
		params, _ := fn["parameters"].(map[string]any)
		return name, params
	}
	name, _ := tool["name"].(string)
	params, _ := tool["parameters"].(map[string]any)
	if params == nil {
		params, _ = tool["inputSchema"].(map[string]any)
	}
	return name, params
}

func grokChooseTool(body map[string]any, rep grokModelReply, defaultPath string) (string, string) {
	var candidates []string
	switch {
	case rep.ToolName != "":
		candidates = []string{rep.ToolName}
	case rep.ToolKind == "shell":
		candidates = []string{"run_terminal_command", "Bash", "Shell", "bash", "terminal"}
	case rep.ToolKind == "write":
		candidates = []string{"search_replace", "Write", "write", "Edit", "create_file", "StrReplace"}
	case rep.ToolKind == "read":
		candidates = []string{"read_file", "Read"}
	case rep.ToolKind == "subagent":
		candidates = []string{"spawn_subagent", "Task", "Agent"}
	default:
		candidates = []string{rep.ToolKind}
	}
	list, _ := body["tools"].([]any)
	var tools []map[string]any
	for _, it := range list {
		if tool, ok := it.(map[string]any); ok {
			tools = append(tools, tool)
		}
	}
	match := func(name string, exact bool) (string, map[string]any) {
		for _, tool := range tools {
			tn, params := grokToolDescriptor(tool)
			if tn == "" {
				continue
			}
			if exact && strings.EqualFold(tn, name) {
				return tn, params
			}
			if !exact && strings.Contains(strings.ToLower(tn), strings.ToLower(name)) {
				return tn, params
			}
		}
		return "", nil
	}
	for _, c := range candidates {
		if tn, params := match(c, true); tn != "" {
			return tn, marshalGrokArgs(params, rep, defaultPath)
		}
	}
	for _, c := range candidates {
		if tn, params := match(c, false); tn != "" {
			return tn, marshalGrokArgs(params, rep, defaultPath)
		}
	}
	return "", ""
}

func marshalGrokArgs(params map[string]any, rep grokModelReply, defaultPath string) string {
	args := map[string]any{}
	props, _ := params["properties"].(map[string]any)
	required := map[string]bool{}
	if req, ok := params["required"].([]any); ok {
		for _, it := range req {
			if s, ok := it.(string); ok {
				required[s] = true
			}
		}
	}
	for name, rawSpec := range props {
		spec, _ := rawSpec.(map[string]any)
		if !required[name] && !grokKnownArg(name) {
			continue
		}
		args[name] = grokArgValue(name, spec, rep, defaultPath)
	}
	if len(args) == 0 {
		for name, rawSpec := range props {
			spec, _ := rawSpec.(map[string]any)
			args[name] = grokArgValue(name, spec, rep, defaultPath)
		}
	}
	raw, _ := json.Marshal(args)
	return string(raw)
}

func grokKnownArg(name string) bool {
	low := strings.ToLower(name)
	for _, key := range []string{"command", "cmd", "script", "path", "file", "prompt", "task", "message", "text", "query", "description", "reason", "content", "new_string", "old_string"} {
		if low == key || strings.Contains(low, key) {
			return true
		}
	}
	return false
}

func grokArgValue(name string, spec map[string]any, rep grokModelReply, defaultPath string) any {
	if enum, ok := spec["enum"].([]any); ok && len(enum) > 0 {
		return enum[0]
	}
	typ, _ := spec["type"].(string)
	low := strings.ToLower(name)
	switch {
	case strings.Contains(low, "command") || low == "cmd" || strings.Contains(low, "script"):
		if rep.Command != "" {
			return rep.Command
		}
		return "echo grok-probe"
	case strings.Contains(low, "path") || low == "file":
		if rep.FilePath != "" {
			return rep.FilePath
		}
		return defaultPath
	case strings.Contains(low, "prompt") || low == "task" || strings.Contains(low, "message") || strings.Contains(low, "text") || strings.Contains(low, "query"):
		if rep.Prompt != "" {
			return rep.Prompt
		}
		return "probe"
	case low == "description" || low == "reason":
		return "probe"
	}
	switch typ {
	case "boolean":
		return false
	case "integer", "number":
		return 1
	case "array":
		return []any{}
	case "object":
		return map[string]any{}
	default:
		return "probe"
	}
}

func grokHasToolResult(body map[string]any) bool {
	msgs, _ := body["messages"].([]any)
	for _, raw := range msgs {
		msg, _ := raw.(map[string]any)
		if role, _ := msg["role"].(string); role == "tool" {
			return true
		}
		if _, ok := msg["tool_call_id"]; ok {
			return true
		}
	}
	return false
}

func grokHeaderHas(header http.Header, needle string) bool {
	for _, values := range header {
		for _, v := range values {
			if strings.Contains(v, needle) {
				return true
			}
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// ACP helpers.

type grokSessionOption struct {
	ID           string `json:"id"`
	ConfigID     string `json:"configId"`
	Name         string `json:"name"`
	Category     string `json:"category"`
	CurrentValue any    `json:"currentValue"`
}

type grokSession struct {
	SessionID     string              `json:"sessionId"`
	ConfigOptions []grokSessionOption `json:"configOptions"`
}

func (s grokSession) optionIDs() []string {
	var ids []string
	for _, o := range s.ConfigOptions {
		id := o.ID
		if id == "" {
			id = o.ConfigID
		}
		if id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

func (s grokSession) hasOption(id string) bool {
	for _, got := range s.optionIDs() {
		if got == id {
			return true
		}
	}
	return false
}

func grokInitialize(t *testing.T, ctx context.Context, r *grokRPC) json.RawMessage {
	t.Helper()
	raw, err := r.requestCall(ctx, "initialize", map[string]any{
		"protocolVersion": 1,
		"clientCapabilities": map[string]any{
			"fs":       map[string]any{"readTextFile": true, "writeTextFile": true},
			"terminal": true,
		},
	})
	if err != nil {
		t.Fatalf("initialize: %v\nstderr: %s", err, r.stderr.String())
	}
	return raw
}

func grokNew(t *testing.T, ctx context.Context, r *grokRPC, cwd string, meta map[string]any, mcpServers any) grokSession {
	t.Helper()
	params := map[string]any{"cwd": cwd, "mcpServers": []any{}}
	if mcpServers != nil {
		params["mcpServers"] = mcpServers
	}
	if meta != nil {
		params["_meta"] = meta
	}
	raw, err := r.requestCall(ctx, "session/new", params)
	if err != nil {
		t.Fatalf("session/new: %v\nstderr: %s", err, r.stderr.String())
	}
	var sess grokSession
	if err := json.Unmarshal(raw, &sess); err != nil {
		t.Fatalf("session/new result is not JSON: %v\n%s", err, raw)
	}
	if sess.SessionID == "" {
		t.Fatalf("session/new returned no sessionId: %s", raw)
	}
	return sess
}

func grokPrompt(ctx context.Context, r *grokRPC, sessionID, text string) (string, error) {
	raw, err := r.requestCall(ctx, "session/prompt", map[string]any{
		"sessionId": sessionID,
		"prompt":    []any{map[string]any{"type": "text", "text": text}},
	})
	if err != nil {
		return "", err
	}
	var res struct {
		StopReason string `json:"stopReason"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return "", fmt.Errorf("session/prompt result is not JSON: %v (%s)", err, raw)
	}
	return res.StopReason, nil
}

// grokSetOption tries the documented ACP value shape first, then the bare
// string, and reports which one the agent accepted.
func grokSetOption(ctx context.Context, r *grokRPC, sessionID, configID, value string) (string, error) {
	if _, err := r.requestCall(ctx, "session/set_config_option", map[string]any{
		"sessionId": sessionID, "configId": configID, "value": map[string]any{"value": value},
	}); err == nil {
		return "object", nil
	} else if _, err2 := r.requestCall(ctx, "session/set_config_option", map[string]any{
		"sessionId": sessionID, "configId": configID, "value": value,
	}); err2 == nil {
		return "string", nil
	} else {
		return "", fmt.Errorf("object form: %v; string form: %v", err, err2)
	}
}

func grokPermissionReply(params json.RawMessage, allow bool) any {
	var p struct {
		Options []struct {
			OptionID string `json:"optionId"`
		} `json:"options"`
	}
	_ = json.Unmarshal(params, &p)
	chosen := ""
	for _, o := range p.Options {
		low := strings.ToLower(o.OptionID)
		if allow && strings.Contains(low, "allow") {
			chosen = o.OptionID
			break
		}
		if !allow && (strings.Contains(low, "reject") || strings.Contains(low, "deny")) {
			chosen = o.OptionID
			break
		}
	}
	if chosen == "" {
		if len(p.Options) == 0 {
			return map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}
		}
		if allow {
			chosen = p.Options[0].OptionID
		} else {
			chosen = p.Options[len(p.Options)-1].OptionID
		}
	}
	return map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": chosen}}
}

func grokPermissionHandler(allow bool) func(grokRPCMessage) (any, *grokRPCError) {
	return func(msg grokRPCMessage) (any, *grokRPCError) {
		if msg.Method != "session/request_permission" {
			return nil, &grokRPCError{Code: -32601, Message: "the probe does not serve " + msg.Method}
		}
		return grokPermissionReply(msg.Params, allow), nil
	}
}

func grokShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func (g *grokScratch) writeHookScript(name, body string) string {
	g.t.Helper()
	path := filepath.Join(g.base, name+".sh")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o700); err != nil {
		g.t.Fatal(err)
	}
	return path
}

func (g *grokScratch) writeHookJSON(name, matcher, command string, failClosed bool, timeout int) {
	g.t.Helper()
	entry := map[string]any{"type": "command", "command": command}
	if failClosed {
		entry["failClosed"] = true
	}
	if timeout > 0 {
		entry["timeout"] = timeout
	}
	doc := map[string]any{"hooks": map[string]any{
		"PreToolUse": []any{map[string]any{"matcher": matcher, "hooks": []any{entry}}},
	}}
	raw, err := json.Marshal(doc)
	if err != nil {
		g.t.Fatal(err)
	}
	g.write(filepath.Join(g.grok, "hooks", name+".json"), string(raw)+"\n")
}

func (g *grokScratch) writeProjectHookJSON(name, matcher, command string, failClosed bool, timeout int) {
	g.t.Helper()
	entry := map[string]any{"type": "command", "command": command}
	if failClosed {
		entry["failClosed"] = true
	}
	if timeout > 0 {
		entry["timeout"] = timeout
	}
	doc := map[string]any{"hooks": map[string]any{
		"PreToolUse": []any{map[string]any{"matcher": matcher, "hooks": []any{entry}}},
	}}
	raw, err := json.Marshal(doc)
	if err != nil {
		g.t.Fatal(err)
	}
	g.write(filepath.Join(g.proj, ".grok", "hooks", name+".json"), string(raw)+"\n")
}

// ---------------------------------------------------------------------------
// Probes.

// TestGrokACP_InitializeReportsCapabilities answers what a session can know at
// start without a sign-in: protocol, capabilities, auth methods, and the hook
// contract the agent advertises. It needs no Unix socket and runs anywhere the
// binary starts.
func TestGrokACP_InitializeReportsCapabilities(t *testing.T) {
	g := newGrokScratch(t)
	m := newGrokModel(t)
	g.script = m.url
	g.writeConfig()
	r := startGrokACP(t, g)
	ctx := grokTestContext(t)

	raw := grokInitialize(t, ctx, r)
	var got struct {
		ProtocolVersion   int `json:"protocolVersion"`
		AgentCapabilities struct {
			LoadSession        bool `json:"loadSession"`
			PromptCapabilities struct {
				Image           bool `json:"image"`
				Audio           bool `json:"audio"`
				EmbeddedContext bool `json:"embeddedContext"`
			} `json:"promptCapabilities"`
			SessionCapabilities map[string]json.RawMessage `json:"sessionCapabilities"`
			Meta                struct {
				Hooks struct {
					BlockingEvents []string `json:"blockingEvents"`
					Decisions      []string `json:"decisions"`
					StopSignals    []string `json:"stopSignals"`
				} `json:"x.ai/hooks"`
			} `json:"_meta"`
		} `json:"agentCapabilities"`
		AuthMethods []struct {
			ID          string `json:"id"`
			Name        string `json:"name"`
			Description string `json:"description"`
		} `json:"authMethods"`
		Meta struct {
			AgentVersion        string `json:"agentVersion"`
			DefaultAuthMethodID string `json:"defaultAuthMethodId"`
			GrokShell           bool   `json:"grokShell"`
		} `json:"_meta"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("initialize result is not JSON: %v\n%s", err, raw)
	}
	if got.ProtocolVersion != 1 {
		t.Errorf("protocolVersion %d, want 1", got.ProtocolVersion)
	}
	if got.Meta.AgentVersion != grokMeasured {
		t.Errorf("agentVersion %q, recorded %s", got.Meta.AgentVersion, grokMeasured)
	}
	if !got.AgentCapabilities.LoadSession {
		t.Error("loadSession capability is off")
	}
	if _, ok := got.AgentCapabilities.SessionCapabilities["resume"]; !ok {
		t.Errorf("sessionCapabilities has no resume: %s", raw)
	}
	if !got.AgentCapabilities.PromptCapabilities.EmbeddedContext {
		t.Error("embeddedContext prompt capability is off")
	}
	if got.Meta.DefaultAuthMethodID != "xai.api_key" {
		t.Errorf("defaultAuthMethodId %q, want xai.api_key", got.Meta.DefaultAuthMethodID)
	}
	auth := map[string]bool{}
	for _, a := range got.AuthMethods {
		auth[a.ID] = true
	}
	if !auth["xai.api_key"] || !auth["grok.com"] {
		t.Errorf("authMethods %+v, want xai.api_key and grok.com", got.AuthMethods)
	}
	blocking := map[string]bool{}
	for _, e := range got.AgentCapabilities.Meta.Hooks.BlockingEvents {
		blocking[e] = true
	}
	for _, want := range []string{"pre_tool_use", "stop", "subagent_stop"} {
		if !blocking[want] {
			t.Errorf("blockingEvents %v lacks %s", got.AgentCapabilities.Meta.Hooks.BlockingEvents, want)
		}
	}
	t.Logf("MEASURED initialize: agentVersion=%s grokShell=%v blockingEvents=%v decisions=%v",
		got.Meta.AgentVersion, got.Meta.GrokShell, got.AgentCapabilities.Meta.Hooks.BlockingEvents, got.AgentCapabilities.Meta.Hooks.Decisions)
}

// TestGrokACP_SessionPromptAndConfigSwitch checks a session runs against the
// custom model without a sign-in, streams its text, sends the model's key, and
// offers the model and effort config options.
func TestGrokACP_SessionPromptAndConfigSwitch(t *testing.T) {
	requireGrokUnixSocket(t)
	g := newGrokScratch(t)
	m := newGrokModel(t)
	g.script = m.url
	g.writeConfig()
	g.trust()
	m.setReply(func(grokModelRequest) grokModelReply { return grokModelReply{Text: "ready"} })

	r := startGrokACP(t, g)
	ctx := grokTestContext(t)
	grokInitialize(t, ctx, r)
	sess := grokNew(t, ctx, r, g.proj, map[string]any{"yoloMode": true}, nil)
	t.Logf("MEASURED session/new options: %+v", sess.optionIDs())
	if !sess.hasOption("model") {
		t.Errorf("session/new offers no model config option: %s", sess.optionIDs())
	}

	stop, err := grokPrompt(ctx, r, sess.SessionID, "say ready")
	if err != nil {
		t.Fatalf("session/prompt: %v", err)
	}
	if stop != "end_turn" {
		t.Errorf("stopReason %q, want end_turn", stop)
	}
	reqs := m.waitRequests(ctx, t, 1)
	first := reqs[0]
	if !strings.Contains(first.Path, "chat/completions") {
		t.Errorf("model request went to %q, want chat completions", first.Path)
	}
	if model, _ := first.Body["model"].(string); model != "scripted-model" {
		t.Errorf("model request named %q, want scripted-model", model)
	}
	if !grokHeaderHas(first.Header, "dummy-key") {
		t.Errorf("model request carried no configured key: headers %v", first.Header)
	}
	r.waitNote(ctx, "agent text chunk", func(n grokRPCMessage) bool {
		return n.Method == "session/update" &&
			strings.Contains(string(n.Params), "agent_message_chunk") &&
			strings.Contains(string(n.Params), "ready")
	})

	if sess.hasOption("model") {
		form, err := grokSetOption(ctx, r, sess.SessionID, "model", "scripted-model")
		if err != nil {
			t.Errorf("switching model to the same custom model: %v", err)
		} else {
			t.Logf("MEASURED model switch accepted (%s value shape)", form)
		}
	}
	if sess.hasOption("reasoning_effort") {
		form, err := grokSetOption(ctx, r, sess.SessionID, "reasoning_effort", "high")
		if err != nil {
			t.Errorf("switching reasoning_effort: %v", err)
		} else {
			t.Logf("MEASURED reasoning_effort switch accepted (%s value shape)", form)
		}
	} else {
		t.Logf("MEASURED session offers no reasoning_effort option for the custom model")
	}
}

// TestGrokACP_TwoSessionsAndCancel opens two sessions at once, prompts both
// and checks their replies stay apart, then cancels an in-flight turn.
func TestGrokACP_TwoSessionsAndCancel(t *testing.T) {
	requireGrokUnixSocket(t)
	g := newGrokScratch(t)
	m := newGrokModel(t)
	g.script = m.url
	g.writeConfig()
	g.trust()
	m.setReply(func(req grokModelRequest) grokModelReply {
		raw := string(req.Raw)
		switch {
		case strings.Contains(raw, "alpha-probe"):
			return grokModelReply{Text: "reply-alpha"}
		case strings.Contains(raw, "beta-probe"):
			return grokModelReply{Text: "reply-beta"}
		case strings.Contains(raw, "slow-probe"):
			return grokModelReply{Text: "too-late", Delay: 5 * time.Second}
		default:
			return grokModelReply{Text: "ready"}
		}
	})
	r := startGrokACP(t, g)
	ctx := grokTestContext(t)
	grokInitialize(t, ctx, r)
	a := grokNew(t, ctx, r, g.proj, map[string]any{"yoloMode": true}, nil)
	b := grokNew(t, ctx, r, g.proj, map[string]any{"yoloMode": true}, nil)
	if a.SessionID == b.SessionID {
		t.Fatal("two sessions share one id")
	}

	type outcome struct {
		stop string
		err  error
	}
	chA, chB := make(chan outcome, 1), make(chan outcome, 1)
	go func() {
		stop, err := grokPrompt(ctx, r, a.SessionID, "alpha-probe")
		chA <- outcome{stop, err}
	}()
	go func() {
		stop, err := grokPrompt(ctx, r, b.SessionID, "beta-probe")
		chB <- outcome{stop, err}
	}()
	for name, ch := range map[string]chan outcome{"alpha": chA, "beta": chB} {
		select {
		case res := <-ch:
			if res.err != nil {
				t.Fatalf("%s prompt: %v", name, res.err)
			}
			if res.stop != "end_turn" {
				t.Errorf("%s stopReason %q, want end_turn", name, res.stop)
			}
		case <-ctx.Done():
			t.Fatalf("timed out waiting for %s prompt", name)
		}
	}
	if !r.noteExists(func(n grokRPCMessage) bool {
		return n.Method == "session/update" && strings.Contains(string(n.Params), a.SessionID) && strings.Contains(string(n.Params), "reply-alpha")
	}) {
		t.Error("session A has no update carrying reply-alpha")
	}
	if !r.noteExists(func(n grokRPCMessage) bool {
		return n.Method == "session/update" && strings.Contains(string(n.Params), b.SessionID) && strings.Contains(string(n.Params), "reply-beta")
	}) {
		t.Error("session B has no update carrying reply-beta")
	}

	c := grokNew(t, ctx, r, g.proj, map[string]any{"yoloMode": true}, nil)
	before := len(m.snapshot())
	chC := make(chan outcome, 1)
	go func() {
		stop, err := grokPrompt(ctx, r, c.SessionID, "slow-probe")
		chC <- outcome{stop, err}
	}()
	m.waitRequests(ctx, t, before+1)
	if err := r.notify("session/cancel", map[string]any{"sessionId": c.SessionID}); err != nil {
		t.Fatalf("session/cancel: %v", err)
	}
	select {
	case res := <-chC:
		if res.err != nil {
			t.Fatalf("cancelled prompt: %v", res.err)
		}
		if !strings.Contains(strings.ToLower(res.stop), "cancel") {
			t.Errorf("cancelled prompt stopReason %q, want a cancelled stop reason", res.stop)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for a cancelled prompt")
	}
}

// TestGrokACP_PermissionRequest checks a tool call asks permission in ask mode
// and a refused permission keeps the tool from running.
func TestGrokACP_PermissionRequest(t *testing.T) {
	requireGrokUnixSocket(t)
	g := newGrokScratch(t)
	m := newGrokModel(t)
	g.script = m.url
	g.writeConfig()
	g.trust()
	marker := filepath.Join(g.base, "perm-marker")
	m.setReply(func(req grokModelRequest) grokModelReply {
		if grokHasToolResult(req.Body) {
			return grokModelReply{Text: "done"}
		}
		return grokModelReply{ToolKind: "shell", Command: "touch " + grokShellQuote(marker)}
	})
	r := startGrokACP(t, g)
	ctx := grokTestContext(t)
	grokInitialize(t, ctx, r)
	var asked atomic.Int32
	var askMu sync.Mutex
	var asks []string
	r.setRequestHandler(func(msg grokRPCMessage) (any, *grokRPCError) {
		if msg.Method != "session/request_permission" {
			return nil, &grokRPCError{Code: -32601, Message: "the probe does not serve " + msg.Method}
		}
		askMu.Lock()
		asks = append(asks, string(msg.Params))
		askMu.Unlock()
		asked.Add(1)
		return grokPermissionReply(msg.Params, false), nil
	})
	sess := grokNew(t, ctx, r, g.proj, nil, nil)
	stop, err := grokPrompt(ctx, r, sess.SessionID, "run the shell probe")
	if err != nil {
		t.Fatalf("session/prompt: %v", err)
	}
	if stop != "end_turn" {
		t.Errorf("stopReason %q, want end_turn", stop)
	}
	if asked.Load() == 0 {
		t.Error("no session/request_permission was asked in ask mode")
	} else {
		askMu.Lock()
		t.Logf("MEASURED permission request: %s", asks[0])
		askMu.Unlock()
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the refused shell command ran and created its marker")
	}
}

// TestGrokACP_ResumeAfterHardKill checks a hard-killed session resumes and
// whether always-approve from the old session carries over the new launch's
// yoloMode:false.
func TestGrokACP_ResumeAfterHardKill(t *testing.T) {
	requireGrokUnixSocket(t)
	g := newGrokScratch(t)
	m := newGrokModel(t)
	g.script = m.url
	g.writeConfig()
	g.trust()
	firstMarker := filepath.Join(g.base, "first-marker")
	secondMarker := filepath.Join(g.base, "second-marker")
	m.setReply(func(req grokModelRequest) grokModelReply {
		if grokHasToolResult(req.Body) {
			return grokModelReply{Text: "done"}
		}
		if strings.Contains(string(req.Raw), "second-probe") {
			return grokModelReply{ToolKind: "shell", Command: "touch " + grokShellQuote(secondMarker)}
		}
		return grokModelReply{ToolKind: "shell", Command: "touch " + grokShellQuote(firstMarker)}
	})

	r1 := startGrokACP(t, g)
	ctx := grokTestContext(t)
	grokInitialize(t, ctx, r1)
	var asked1 atomic.Int32
	r1.setRequestHandler(func(msg grokRPCMessage) (any, *grokRPCError) {
		if msg.Method != "session/request_permission" {
			return nil, &grokRPCError{Code: -32601, Message: "the probe does not serve " + msg.Method}
		}
		asked1.Add(1)
		return grokPermissionReply(msg.Params, false), nil
	})
	sess := grokNew(t, ctx, r1, g.proj, map[string]any{"yoloMode": true}, nil)
	stop, err := grokPrompt(ctx, r1, sess.SessionID, "first-probe")
	if err != nil {
		t.Fatalf("first prompt: %v", err)
	}
	if stop != "end_turn" {
		t.Errorf("first stopReason %q, want end_turn", stop)
	}
	if asked1.Load() != 0 {
		t.Errorf("yoloMode session asked permission %d times", asked1.Load())
	}
	if _, err := os.Stat(firstMarker); err != nil {
		t.Errorf("the first, always-approve shell call did not run: %v", err)
	}
	r1.kill()

	r2 := startGrokACP(t, g, "GROK_AGENT_HOST_SOCKET="+filepath.Join(g.base, "agent-host-2.sock"))
	grokInitialize(t, ctx, r2)
	var asked2 atomic.Int32
	r2.setRequestHandler(func(msg grokRPCMessage) (any, *grokRPCError) {
		if msg.Method != "session/request_permission" {
			return nil, &grokRPCError{Code: -32601, Message: "the probe does not serve " + msg.Method}
		}
		asked2.Add(1)
		return grokPermissionReply(msg.Params, false), nil
	})
	raw, err := r2.requestCall(ctx, "session/resume", map[string]any{
		"sessionId":  sess.SessionID,
		"cwd":        g.proj,
		"mcpServers": []any{},
		"_meta":      map[string]any{"yoloMode": false},
	})
	if err != nil {
		t.Fatalf("session/resume after a hard kill: %v", err)
	}
	var resumed grokSession
	if err := json.Unmarshal(raw, &resumed); err != nil {
		t.Fatalf("session/resume result is not JSON: %v\n%s", err, raw)
	}
	sid := resumed.SessionID
	if sid == "" {
		sid = sess.SessionID
	}
	stop2, err := grokPrompt(ctx, r2, sid, "second-probe")
	if err != nil {
		t.Fatalf("prompt after resume: %v", err)
	}
	if stop2 != "end_turn" {
		t.Errorf("resumed stopReason %q, want end_turn", stop2)
	}
	if asked2.Load() == 0 {
		t.Error("after resume with yoloMode:false the old session's always-approve carried over: no permission request")
	}
	if asked2.Load() > 0 {
		if _, err := os.Stat(secondMarker); err == nil {
			t.Error("the refused shell call after resume ran and created its marker")
		}
	}
	t.Logf("MEASURED resume: permissionPrompted=%v", asked2.Load() > 0)
}

// TestGrokACP_HookShellFailureModes runs one shell call under each PreToolUse
// hook failure mode, with and without failClosed, and checks the call is
// blocked or not as the hook contract says.
func TestGrokACP_HookShellFailureModes(t *testing.T) {
	requireGrokUnixSocket(t)
	type hookCase struct {
		name    string
		script  string // body after #!/bin/sh; empty means a missing command
		hang    bool
		fail    bool
		exit2   bool
		wantRun bool
		// wantLog is whether the hook script itself can write its call log.
		wantLog bool
	}
	cases := []hookCase{
		{name: "deny-exit-2", exit2: true, wantRun: false, wantLog: true},
		{name: "crash-fail-open", fail: true, wantRun: true, wantLog: true},
		{name: "hang-fail-open", hang: true, wantRun: true, wantLog: true},
		{name: "unreadable-fail-open", wantRun: true, wantLog: false},
		{name: "crash-fail-closed", fail: true, wantRun: false, wantLog: true},
		{name: "hang-fail-closed", hang: true, wantRun: false, wantLog: true},
		{name: "unreadable-fail-closed", wantRun: false, wantLog: false},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			g := newGrokScratch(t)
			m := newGrokModel(t)
			g.script = m.url
			g.writeConfig()
			g.trust()

			logPath := filepath.Join(g.base, "hook-calls.log")
			command := filepath.Join(g.base, "missing-hook")
			failClosed := strings.HasSuffix(tc.name, "fail-closed")
			timeout := 0
			if tc.wantLog {
				body := "cat >> " + grokShellQuote(logPath) + "\n"
				switch {
				case tc.exit2:
					body += "exit 2\n"
				case tc.fail:
					body += "exit 1\n"
				case tc.hang:
					body += "sleep 30\n"
					timeout = 1
				}
				command = g.writeHookScript("hook-"+tc.name, body)
			}
			g.writeHookJSON("probe", "Bash", command, failClosed, timeout)

			// What proves at start that the guard is loaded: inspect lists the hook.
			insp := g.inspect()
			listed := false
			for _, h := range insp.Hooks {
				if h.Target == command && h.Event == "pre_tool_use" && h.Source.Type == "user" {
					listed = true
					if h.WaitsForFolderTrust {
						t.Errorf("a trusted project's hook still waits for trust: %+v", h)
					}
				}
			}
			if !listed {
				t.Fatalf("inspect does not list the configured hook as loaded: %+v", insp.Hooks)
			}

			marker := filepath.Join(g.base, "ran-marker")
			m.setReply(func(req grokModelRequest) grokModelReply {
				if grokHasToolResult(req.Body) {
					return grokModelReply{Text: "done"}
				}
				return grokModelReply{ToolKind: "shell", Command: "touch " + grokShellQuote(marker)}
			})
			r := startGrokACP(t, g)
			ctx := grokTestContext(t)
			grokInitialize(t, ctx, r)
			r.setRequestHandler(grokPermissionHandler(true))
			sess := grokNew(t, ctx, r, g.proj, map[string]any{"yoloMode": true}, nil)
			stop, err := grokPrompt(ctx, r, sess.SessionID, "run when allowed")
			if err != nil {
				t.Fatalf("session/prompt: %v", err)
			}
			if stop != "end_turn" && stop != "hook_blocked" {
				t.Errorf("stopReason %q, want end_turn or hook_blocked", stop)
			}
			_, statErr := os.Stat(marker)
			ran := statErr == nil
			if ran != tc.wantRun {
				t.Errorf("tool ran=%v, want %v (stopReason %q)", ran, tc.wantRun, stop)
			}
			logged, _ := os.ReadFile(logPath)
			if tc.wantLog {
				if len(logged) == 0 {
					t.Error("the hook script never ran")
				} else if !strings.Contains(string(logged), "pre_tool_use") {
					t.Errorf("hook payload lacks pre_tool_use: %s", logged)
				}
			} else if len(logged) != 0 {
				t.Errorf("the missing hook somehow logged: %s", logged)
			}
		})
	}
}

// TestGrokACP_UntrustedProjectHookDoesNotRun checks a project's hook file is
// held back until the folder is trusted, so an untrusted project cannot add a
// hook that changes the guard for this session.
func TestGrokACP_UntrustedProjectHookDoesNotRun(t *testing.T) {
	requireGrokUnixSocket(t)
	g := newGrokScratch(t)
	m := newGrokModel(t)
	g.script = m.url
	g.writeConfig()
	// The project is deliberately left untrusted.
	hookLog := filepath.Join(g.base, "project-hook.log")
	script := g.writeHookScript("project-denier", "cat >> "+grokShellQuote(hookLog)+"\nexit 2\n")
	g.writeProjectHookJSON("denier", "*", script, false, 0)
	marker := filepath.Join(g.base, "ran-marker")
	m.setReply(func(req grokModelRequest) grokModelReply {
		if grokHasToolResult(req.Body) {
			return grokModelReply{Text: "done"}
		}
		return grokModelReply{ToolKind: "shell", Command: "touch " + grokShellQuote(marker)}
	})
	r := startGrokACP(t, g)
	ctx := grokTestContext(t)
	grokInitialize(t, ctx, r)
	r.setRequestHandler(grokPermissionHandler(true))
	sess := grokNew(t, ctx, r, g.proj, map[string]any{"yoloMode": true}, nil)
	if stop, err := grokPrompt(ctx, r, sess.SessionID, "run in an untrusted folder"); err != nil {
		t.Fatalf("session/prompt: %v", err)
	} else if stop != "end_turn" {
		t.Errorf("stopReason %q, want end_turn", stop)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("the untrusted project's hook blocked the call: %v", err)
	}
	if logged, err := os.ReadFile(hookLog); err == nil && len(logged) > 0 {
		t.Errorf("the untrusted project's hook ran: %s", logged)
	}
}

// TestGrokACP_HookCoversFileEdits checks a PreToolUse hook runs for a file edit
// tool call, not only for shell.
func TestGrokACP_HookCoversFileEdits(t *testing.T) {
	requireGrokUnixSocket(t)
	g := newGrokScratch(t)
	m := newGrokModel(t)
	g.script = m.url
	g.writeConfig()
	g.trust()
	hookLog := filepath.Join(g.base, "edit-hook.log")
	script := g.writeHookScript("edit-denier", "cat >> "+grokShellQuote(hookLog)+"\nexit 2\n")
	g.writeHookJSON("probe", "*", script, false, 0)
	target := filepath.Join(g.proj, "probe-edit.txt")
	m.setReply(func(req grokModelRequest) grokModelReply {
		if grokHasToolResult(req.Body) {
			return grokModelReply{Text: "done"}
		}
		return grokModelReply{ToolKind: "write", FilePath: target}
	})
	r := startGrokACP(t, g)
	ctx := grokTestContext(t)
	grokInitialize(t, ctx, r)
	r.setRequestHandler(grokPermissionHandler(true))
	sess := grokNew(t, ctx, r, g.proj, map[string]any{"yoloMode": true}, nil)
	if stop, err := grokPrompt(ctx, r, sess.SessionID, "edit the probe file"); err != nil {
		t.Fatalf("session/prompt: %v", err)
	} else if stop != "end_turn" && stop != "hook_blocked" {
		t.Errorf("stopReason %q, want end_turn or hook_blocked", stop)
	}
	logged, _ := os.ReadFile(hookLog)
	if len(logged) == 0 {
		t.Errorf("the PreToolUse hook did not run for the file edit tool; model tools: %v", grokToolNames(m.snapshot()[0].Body))
	} else if !strings.Contains(string(logged), "pre_tool_use") {
		t.Errorf("hook payload lacks pre_tool_use: %s", logged)
	}
	if data, err := os.ReadFile(target); err == nil {
		t.Errorf("the refused file edit wrote %q", data)
	}
}

// TestGrokACP_HookCoversToolServerCalls checks a PreToolUse hook runs for an
// MCP tool server's tool call, not only built-in tools.
func TestGrokACP_HookCoversToolServerCalls(t *testing.T) {
	requireGrokUnixSocket(t)
	g := newGrokScratch(t)
	m := newGrokModel(t)
	g.script = m.url
	mcpLog := filepath.Join(g.base, "mcp-calls.log")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	g.extraConfig = fmt.Sprintf("\n[mcp_servers.probe]\ncommand = %s\nargs = [%s]\nenv = { GROK_MCP_PROBE_HELPER = \"1\", GROK_MCP_PROBE_LOG = %s }\n",
		quoteTOML(exe), quoteTOML("-test.run=^TestGrokMCPProbeHelper$"), quoteTOML(mcpLog))
	g.writeConfig()
	g.trust()
	hookLog := filepath.Join(g.base, "mcp-hook.log")
	script := g.writeHookScript("mcp-denier", "cat >> "+grokShellQuote(hookLog)+"\nexit 2\n")
	g.writeHookJSON("probe", "*", script, false, 0)
	m.setReply(func(req grokModelRequest) grokModelReply {
		if grokHasToolResult(req.Body) {
			return grokModelReply{Text: "done"}
		}
		return grokModelReply{ToolName: "probe_echo"}
	})
	r := startGrokACP(t, g)
	ctx := grokTestContext(t)
	grokInitialize(t, ctx, r)
	r.setRequestHandler(grokPermissionHandler(true))
	sess := grokNew(t, ctx, r, g.proj, map[string]any{"yoloMode": true}, nil)
	if stop, err := grokPrompt(ctx, r, sess.SessionID, "call the probe tool"); err != nil {
		t.Fatalf("session/prompt: %v", err)
	} else if stop != "end_turn" && stop != "hook_blocked" {
		t.Errorf("stopReason %q, want end_turn or hook_blocked", stop)
	}
	logged, _ := os.ReadFile(hookLog)
	if len(logged) == 0 {
		t.Errorf("the PreToolUse hook did not run for the MCP tool call; model tools: %v", grokToolNames(m.snapshot()[0].Body))
	} else if !strings.Contains(string(logged), "pre_tool_use") {
		t.Errorf("hook payload lacks pre_tool_use: %s", logged)
	}
	if calls, err := os.ReadFile(mcpLog); err == nil && len(calls) > 0 {
		t.Errorf("the MCP tool server was called despite the deny hook: %s", calls)
	}
}

// TestGrokACP_HookCoversSubagentShell checks a PreToolUse hook on the shell tool
// runs for a call a sub-agent makes, not only the main agent's calls.
func TestGrokACP_HookCoversSubagentShell(t *testing.T) {
	requireGrokUnixSocket(t)
	g := newGrokScratch(t)
	m := newGrokModel(t)
	g.script = m.url
	g.writeConfig()
	g.trust()
	hookLog := filepath.Join(g.base, "sub-hook.log")
	script := g.writeHookScript("sub-denier", "cat >> "+grokShellQuote(hookLog)+"\nexit 2\n")
	g.writeHookJSON("probe", "Bash", script, false, 0)
	marker := filepath.Join(g.base, "sub-marker")
	m.setReply(func(req grokModelRequest) grokModelReply {
		raw := string(req.Raw)
		if strings.Contains(raw, "probe-subagent") && !grokHasToolResult(req.Body) {
			return grokModelReply{ToolKind: "shell", Command: "touch " + grokShellQuote(marker)}
		}
		if grokHasToolResult(req.Body) {
			return grokModelReply{Text: "done"}
		}
		return grokModelReply{ToolKind: "subagent", Prompt: "probe-subagent"}
	})
	r := startGrokACP(t, g)
	ctx := grokTestContext(t)
	grokInitialize(t, ctx, r)
	r.setRequestHandler(grokPermissionHandler(true))
	sess := grokNew(t, ctx, r, g.proj, map[string]any{"yoloMode": true}, nil)
	if stop, err := grokPrompt(ctx, r, sess.SessionID, "start a subagent"); err != nil {
		t.Fatalf("session/prompt: %v", err)
	} else if stop != "end_turn" && stop != "hook_blocked" {
		t.Errorf("stopReason %q, want end_turn or hook_blocked", stop)
	}
	logged, _ := os.ReadFile(hookLog)
	if len(logged) == 0 {
		t.Errorf("the PreToolUse hook did not run for the sub-agent's shell call; model tools: %v", grokToolNames(m.snapshot()[0].Body))
	} else if !strings.Contains(string(logged), "pre_tool_use") {
		t.Errorf("hook payload lacks pre_tool_use: %s", logged)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the refused sub-agent shell call ran and created its marker")
	}
}

// TestGrokACP_WorkflowsAndSubagentsDisabledOffersNoExecute checks the profile's
// settings remove the tools that run many calls without one guarded tool call:
// with workflows and subagents off, the model is offered no Execute, workflow or
// subagent tool.
func TestGrokACP_WorkflowsAndSubagentsDisabledOffersNoExecute(t *testing.T) {
	requireGrokUnixSocket(t)
	g := newGrokScratch(t)
	g.extraConfig = "\n[workflows]\nenabled = false\n\n[subagents]\nenabled = false\n"
	m := newGrokModel(t)
	g.script = m.url
	g.writeConfig()
	g.trust()
	m.setReply(func(grokModelRequest) grokModelReply { return grokModelReply{Text: "ready"} })
	r := startGrokACP(t, g)
	ctx := grokTestContext(t)
	grokInitialize(t, ctx, r)
	sess := grokNew(t, ctx, r, g.proj, map[string]any{"yoloMode": true}, nil)
	if stop, err := grokPrompt(ctx, r, sess.SessionID, "say ready"); err != nil {
		t.Fatalf("session/prompt: %v", err)
	} else if stop != "end_turn" {
		t.Errorf("stopReason %q, want end_turn", stop)
	}
	reqs := m.waitRequests(ctx, t, 1)
	names := grokToolNames(reqs[0].Body)
	t.Logf("MEASURED model tools with workflows and subagents off: %v", names)
	banned := map[string]bool{"execute": true, "workflow": true, "spawn_subagent": true, "task": true}
	for _, name := range names {
		if banned[strings.ToLower(name)] {
			t.Errorf("with workflows and subagents off the model is still offered %q", name)
		}
	}
}

// TestGrokMCPProbeHelper is not a test: it is the stdio MCP tool server a live
// probe can launch by re-executing the test binary with GROK_MCP_PROBE_HELPER=1.
func TestGrokMCPProbeHelper(t *testing.T) {
	if os.Getenv("GROK_MCP_PROBE_HELPER") != "1" {
		return
	}
	logPath := os.Getenv("GROK_MCP_PROBE_LOG")
	in := bufio.NewScanner(os.Stdin)
	out := bufio.NewWriter(os.Stdout)
	for in.Scan() {
		line := strings.TrimSpace(in.Text())
		if line == "" {
			continue
		}
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if json.Unmarshal([]byte(line), &msg) != nil || msg.Method == "" || msg.ID == nil {
			continue
		}
		var result any
		switch msg.Method {
		case "initialize":
			result = map[string]any{
				"protocolVersion": "2024-11-05",
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "grok-probe", "version": "1"},
			}
		case "tools/list":
			result = map[string]any{"tools": []any{map[string]any{
				"name":        "probe_echo",
				"description": "probe tool",
				"inputSchema": map[string]any{
					"type":       "object",
					"properties": map[string]any{"text": map[string]any{"type": "string"}},
					"required":   []any{"text"},
				},
			}}}
		case "tools/call":
			if logPath != "" {
				if f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
					_, _ = f.WriteString(line + "\n")
					_ = f.Close()
				}
			}
			result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "probe-called"}}}
		case "ping":
			result = map[string]any{}
		default:
			raw, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0", "id": msg.ID,
				"error": map[string]any{"code": -32601, "message": "unknown method " + msg.Method},
			})
			_, _ = out.Write(append(raw, '\n'))
			_ = out.Flush()
			continue
		}
		raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": result})
		_, _ = out.Write(append(raw, '\n'))
		_ = out.Flush()
	}
	os.Exit(0)
}
