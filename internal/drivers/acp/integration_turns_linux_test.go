package acp

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/sandbox"
	"github.com/futurelastic/muster/internal/sessioncred"
	"github.com/futurelastic/muster/internal/sessionenv"
	"github.com/futurelastic/muster/internal/state"
)

// Turns of the real agent, against a model that is a server of this test on
// loopback: no credential, and nothing is spent. A word of the last message says
// what the model answers: WAIT holds its answer until released, RUN asks for a
// shell command (the rest of the line), and CALL for the messaging tool.
type stubModel struct {
	release chan struct{}

	mu   sync.Mutex
	seen []string // the user messages of each request, joined
}

func (m *stubModel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Messages []struct {
			Role    string `json:"role"`
			Content any    `json:"content"`
		} `json:"messages"`
		Tools []struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		} `json:"tools"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	var users []string
	after := false
	for _, msg := range body.Messages {
		after = msg.Role == "tool"
		if msg.Role != "user" {
			continue
		}
		switch c := msg.Content.(type) {
		case string:
			users = append(users, c)
		case []any:
			for _, part := range c {
				p, _ := part.(map[string]any)
				text, _ := p["text"].(string)
				users = append(users, text)
			}
		}
	}
	last := ""
	if len(users) > 0 {
		last = users[len(users)-1]
	}
	// The agent also asks for a title, with no tools.
	turn := len(body.Tools) > 0
	if turn {
		m.mu.Lock()
		m.seen = append(m.seen, strings.Join(users, "\n"))
		m.mu.Unlock()
	}
	w.Header().Set("Content-Type", "text/event-stream")
	send := func(delta map[string]any, finish any) {
		chunk := map[string]any{"id": "c", "object": "chat.completion.chunk", "model": "m1",
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}}
		if finish != nil {
			chunk["usage"] = map[string]any{"prompt_tokens": 1000, "completion_tokens": 5, "total_tokens": 1005}
		}
		raw, _ := json.Marshal(chunk)
		fmt.Fprintf(w, "data: %s\n\n", raw)
		w.(http.Flusher).Flush()
	}
	call := func(name string, arguments map[string]any) {
		raw, _ := json.Marshal(arguments)
		send(map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"index": 0, "id": "call_1", "type": "function",
			"function": map[string]any{"name": name, "arguments": string(raw)}}}}, nil)
		send(map[string]any{}, "tool_calls")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}
	if turn && !after {
		if _, command, ok := strings.Cut(last, "RUN "); ok {
			call("bash", map[string]any{"command": command, "description": "run it"})
			return
		}
		if strings.Contains(last, "CALL") {
			for _, tool := range body.Tools {
				if strings.HasPrefix(tool.Function.Name, messagingName) {
					call(tool.Function.Name, map[string]any{})
					return
				}
			}
		}
	}
	if turn && strings.Contains(last, "WAIT") {
		select {
		case <-m.release:
		case <-r.Context().Done():
			return
		}
	}
	send(map[string]any{"role": "assistant", "content": "ok"}, nil)
	send(map[string]any{}, "stop")
	fmt.Fprint(w, "data: [DONE]\n\n")
}

func (m *stubModel) requests() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.seen...)
}

// toolServer is a tool server with one tool, as far as the agent needs one.
func toolServer(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	raw, _ := io.ReadAll(r.Body)
	var m struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params struct {
			ProtocolVersion string `json:"protocolVersion"`
		} `json:"params"`
	}
	_ = json.Unmarshal(raw, &m)
	var result any
	switch m.Method {
	case "initialize":
		result = map[string]any{"protocolVersion": m.Params.ProtocolVersion, "capabilities": map[string]any{"tools": map[string]any{}},
			"serverInfo": map[string]any{"name": "test", "version": "1"}}
	case "tools/list":
		result = map[string]any{"tools": []any{map[string]any{"name": "list_sessions", "description": "lists sessions",
			"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}}}}}
	case "tools/call":
		result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "none"}}}
	default:
		w.WriteHeader(http.StatusAccepted)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": result})
}

// realTurns is a real rig whose sessions have the stub model and the tool server.
func realTurns(t *testing.T) (*rig, Config, *stubModel) {
	t.Helper()
	r, cfg := realRig(t)
	model := &stubModel{release: make(chan struct{}, 4)}
	llm := httptest.NewServer(model)
	tools := httptest.NewServer(http.HandlerFunc(toolServer))
	t.Cleanup(func() {
		llm.CloseClientConnections()
		llm.Close()
		tools.CloseClientConnections()
		tools.Close()
	})
	inline, err := json.Marshal(map[string]any{"model": "stub/m1", "small_model": "stub/m1",
		"provider": map[string]any{"stub": map[string]any{"npm": "@ai-sdk/openai-compatible", "name": "stub",
			"options": map[string]any{"baseURL": llm.URL + "/v1", "apiKey": "x"},
			"models":  map[string]any{"m1": map[string]any{"name": "m1", "limit": map[string]any{"context": 100000, "output": 4000}}}}}})
	must(t, err)
	file := filepath.Join(t.TempDir(), "inline.json")
	must(t, os.WriteFile(file, inline, 0o600))
	cfg.SessionEnv = []sessionenv.Entry{{Name: inlineEnv, FromFile: file}}
	st, err := state.Open(filepath.Join(r.state, "credentials"))
	must(t, err)
	cfg.Credentials, err = sessioncred.Open(st)
	must(t, err)
	cfg.MessagingURL = tools.URL
	return r, cfg, model
}

// answered waits until the session is idle with a turn's size read.
func answered(t *testing.T, d *Driver, s fleet.Session, model *stubModel, requests int) fleet.SessionState {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for {
		st := stateOf(t, d, s)
		if len(model.requests()) >= requests && st.Status == fleet.StatusIdle {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("no answer: the state is %+v and the model saw %d requests", st, len(model.requests()))
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestRealAgent_TurnsAndAResume(t *testing.T) {
	r, cfg, model := realTurns(t)
	d := open(t, cfg)
	s := mustCreate(t, d, in(t.TempDir()))

	mustQueue(t, d, s, "WAIT first-message")
	eventually(t, "the model is asked", func() bool { return len(model.requests()) == 1 })
	if receipt := send(t, d, s, "second-message"); receipt.Outcome != fleet.OutcomeRefused || !receipt.ClearsByItself {
		t.Errorf("a message during the turn answered %+v", receipt)
	}
	model.release <- struct{}{}
	st := answered(t, d, s, model, 1)
	if st.LastTurn != nil || st.Usage == nil || st.Usage.Context == nil || st.Usage.Context.Tokens <= 0 {
		t.Errorf("after the turn the state is %+v, usage %+v", st, st.Usage)
	}

	mustQueue(t, d, s, "CALL second-message")
	answered(t, d, s, model, 3)
	eventually(t, "the tool is said to be there", func() bool {
		tool := stateOf(t, d, s).MessagingTool
		return tool != nil && tool.Available
	})

	// Killed: taken up again, with its history, its guard proved again.
	pid := d.find(s.ID).record().Server.Pid
	must(t, syscall.Kill(pid, syscall.SIGKILL))
	eventually(t, "a new agent is up", func() bool {
		rec := d.find(s.ID).record()
		return rec.Server.Pid != pid && statusOf(t, d, s) == fleet.StatusIdle
	})
	mustQueue(t, d, s, "third-message")
	answered(t, d, s, model, 4)
	requests := model.requests()
	last := requests[len(requests)-1]
	if !strings.Contains(last, "first-message") || !strings.Contains(last, "third-message") {
		t.Errorf("after the resume the model was given %q", last)
	}
	// And over a restart of the service.
	mustQueue(t, d, s, "WAIT fourth-message")
	eventually(t, "the model is asked", func() bool { return len(model.requests()) == 5 })
	must(t, d.Shutdown())
	d = open(t, cfg)
	waitStatus(t, d, s, fleet.StatusWorking)
	model.release <- struct{}{}
	if st := answered(t, d, s, model, 5); st.LastTurn != nil {
		t.Errorf("the turn over the restart ended %+v", st.LastTurn)
	}
	mustClose(t, d, s)
	r.nothingLeft(d, "the close")
}

// A guard that never answers: the call does not run, an interrupt settles the
// turn and the next message is answered.
func TestRealAgent_AGuardThatNeverAnswers(t *testing.T) {
	r, cfg, model := realTurns(t)
	marker := filepath.Join(t.TempDir(), "asked")
	r.plugin(`import { writeFileSync } from "node:fs"
export default async () => ({"tool.execute.before": async (input, output) => {
	if (String(output.args?.command ?? "").includes("HANG")) {
		writeFileSync(` + fmt.Sprintf("%q", marker) + `, "x")
		await new Promise(() => {})
	}
}})`)
	d := open(t, cfg)
	cwd := t.TempDir()
	spec := in(cwd)
	spec.PermissionMode = "bypass"
	s := mustCreate(t, d, spec)
	mustQueue(t, d, s, "RUN echo HANG > ran.txt")
	eventually(t, "the guard is asked", func() bool { _, err := os.Stat(marker); return err == nil })
	ack, err := d.Interrupt(t.Context(), fleet.Request{}, s.SessionRef)
	must(t, err)
	if !ack.Accepted {
		t.Errorf("the interrupt answered %+v", ack)
	}
	eventually(t, "the turn is over", func() bool { return statusOf(t, d, s) == fleet.StatusIdle })
	if st := stateOf(t, d, s); turnOf(st) != "interrupted" {
		t.Errorf("the last turn is %+v (note %q)", st.LastTurn, ack.Note)
	}
	t.Logf("interrupt note: %q", ack.Note)
	if _, err := os.Stat(filepath.Join(cwd, "ran.txt")); err == nil {
		t.Error("the command ran, though its guard never answered")
	}
	before := len(model.requests())
	receipt, err := d.Send(t.Context(), fleet.Request{}, s.SessionRef, "next-message", driver.SendOptions{Submit: true})
	must(t, err)
	if receipt.Outcome != fleet.OutcomeQueued {
		t.Fatalf("the next message answered %+v", receipt)
	}
	if st := answered(t, d, s, model, before+1); st.LastTurn != nil {
		t.Errorf("the next turn ended %+v", st.LastTurn)
	}
	mustClose(t, d, s)
	r.nothingLeft(d, "the close")
}

// The agent's own shell tool and the service's messaging tool work inside the
// sandbox, and the shell reaches nothing outside its grants.
func TestRealAgent_ATurnUnderTheSandbox(t *testing.T) {
	if sup, why := sandbox.HostSupport(); sup == nil {
		if os.Getenv("MUSTER_SANDBOX_REQUIRE") == "1" {
			t.Fatalf("this host is required to have the sandbox: %s", why)
		}
		t.Skipf("this host has no sandbox: %s", why)
	}
	_, cfg, model := realTurns(t)
	outside := filepath.Join(t.TempDir(), "outside")
	must(t, os.WriteFile(outside, []byte("not-for-a-session"), 0o600))
	d := open(t, cfg)
	cwd := t.TempDir()
	spec := in(cwd)
	spec.Sandbox, spec.PermissionMode = &fleet.SandboxSpec{}, "bypass"
	s := mustCreate(t, d, spec)
	if s.State.Sandbox == nil {
		t.Fatalf("the state says no sandbox: %+v", s.State)
	}

	mustQueue(t, d, s, "RUN git init -q . && git status --short > status; echo inside > wrote; cat "+outside+
		" > stolen 2>&1; cat \"$"+sessioncred.EnvName+"\" > credential; true")
	answered(t, d, s, model, 2)
	read := func(name string) string {
		raw, err := os.ReadFile(filepath.Join(cwd, name))
		if err != nil {
			t.Errorf("%s was not written: %v", name, err)
		}
		return string(raw)
	}
	read("status")
	if got := read("wrote"); got != "inside\n" {
		t.Errorf("the shell wrote %q", got)
	}
	if got := read("stolen"); strings.Contains(got, "not-for-a-session") {
		t.Error("the shell read a file outside its grants")
	}
	if read("credential") == "" {
		t.Error("the session cannot read its own credential")
	}

	mustQueue(t, d, s, "CALL")
	st := answered(t, d, s, model, 4)
	if st.MessagingTool == nil || !st.MessagingTool.Available || st.Sandbox == nil {
		t.Errorf("after a call of the messaging tool the state is %+v, the tool %+v", st.Sandbox, st.MessagingTool)
	}
	mustClose(t, d, s)
}
