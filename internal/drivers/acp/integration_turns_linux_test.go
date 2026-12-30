package acp

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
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
// shell command (the rest of the line), READ for a read of a file, FOUR for the
// same shell command four times in one answer, and CALL for the messaging tool.
type stubModel struct {
	release chan struct{}

	mu   sync.Mutex
	seen []string // the user messages of each request, joined
	with []string // the model and the effort level of each, as "m1 high"
}

func (m *stubModel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Model    string `json:"model"`
		Effort   string `json:"reasoning_effort"`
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
		m.with = append(m.with, strings.TrimSpace(body.Model+" "+body.Effort))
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
	// calls answers with the one call n times over.
	calls := func(n int, name string, arguments map[string]any) {
		raw, _ := json.Marshal(arguments)
		var list []any
		for i := range n {
			list = append(list, map[string]any{"index": i, "id": fmt.Sprintf("call_%d", i+1), "type": "function",
				"function": map[string]any{"name": name, "arguments": string(raw)}})
		}
		send(map[string]any{"role": "assistant", "tool_calls": list}, nil)
		send(map[string]any{}, "tool_calls")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}
	call := func(name string, arguments map[string]any) { calls(1, name, arguments) }
	if turn && !after {
		if _, path, ok := strings.Cut(last, "WRITE "); ok {
			call("write", map[string]any{"filePath": path, "content": "written by the stub\n"})
			return
		}
		if _, path, ok := strings.Cut(last, "READ "); ok {
			call("read", map[string]any{"filePath": path})
			return
		}
		if _, command, ok := strings.Cut(last, "FOUR "); ok {
			calls(4, "bash", map[string]any{"command": command, "description": "run it"})
			return
		}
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
	answer := "ok"
	if turn && strings.Contains(last, "LONG") {
		answer = strings.Repeat("é", fleet.MaxTurnTextBytes) + "·tail-visible"
	}
	send(map[string]any{"role": "assistant", "content": answer}, nil)
	send(map[string]any{}, "stop")
	fmt.Fprint(w, "data: [DONE]\n\n")
}

func (m *stubModel) requests() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.seen...)
}

func (m *stubModel) askedWith() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.with) == 0 {
		return ""
	}
	return m.with[len(m.with)-1]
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
			"models": map[string]any{"m1": map[string]any{"name": "m1", "limit": map[string]any{"context": 100000, "output": 4000}},
				// A model with effort levels, which the agent lists only while it is chosen.
				"m2": map[string]any{"name": "m2", "limit": map[string]any{"context": 100000, "output": 4000}, "reasoning": true,
					"variants": map[string]any{"low": map[string]any{"reasoningEffort": "low"}, "high": map[string]any{"reasoningEffort": "high"}}}}}}})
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
	// The record has both sides, and each message of the agent once.
	record := all(t, d, s)
	for _, want := range []string{"user text WAIT first-message", "assistant text ok", "user text third-message"} {
		if !slices.Contains(record, want) {
			t.Errorf("the record has no %q: %q", want, record)
		}
	}
	if !slices.ContainsFunc(record, func(e string) bool {
		return strings.HasPrefix(e, "assistant tool "+messagingName) && strings.Contains(e, " completed ") && strings.HasSuffix(e, " -> none")
	}) {
		t.Errorf("the record has no call of the messaging tool: %q", record)
	}
	// And over a restart of the service.
	mustQueue(t, d, s, "WAIT fourth-message")
	eventually(t, "the model is asked", func() bool { return len(model.requests()) == 5 })
	eventually(t, "the message is in the record", func() bool { return slices.Contains(all(t, d, s), "user text WAIT fourth-message") })
	before := all(t, d, s)
	must(t, d.Shutdown())
	d = open(t, cfg)
	waitStatus(t, d, s, fleet.StatusWorking)
	if got := all(t, d, s); !slices.Equal(got, before) {
		t.Errorf("after a restart the record is %q, was %q", got, before)
	}
	model.release <- struct{}{}
	if st := answered(t, d, s, model, 5); st.LastTurn != nil {
		t.Errorf("the turn over the restart ended %+v", st.LastTurn)
	}
	if got := all(t, d, s); !slices.Equal(got, append(before, "assistant text ok")) {
		t.Errorf("after the turn the record is %q", got)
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

// asksFirst has the real agent ask before a shell command.
func asksFirst(t *testing.T, cfg Config) {
	t.Helper()
	file := cfg.SessionEnv[0].FromFile
	raw, err := os.ReadFile(file)
	must(t, err)
	var inline map[string]any
	must(t, json.Unmarshal(raw, &inline))
	inline["permission"] = map[string]any{"bash": "ask", "edit": "ask"}
	raw, err = json.Marshal(inline)
	must(t, err)
	must(t, os.WriteFile(file, raw, 0o600))
}

// The real agent's requests: each answer does what it says, one that is pending
// over a restart of the service can be answered, and after an interrupt with one
// pending the next message is answered.
func TestRealAgent_PermissionRequests(t *testing.T) {
	r, cfg, model := realTurns(t)
	asksFirst(t, cfg)
	d := open(t, cfg)
	cwd := t.TempDir()
	s := mustCreate(t, d, in(cwd))
	ran := func(name string) bool { _, err := os.Stat(filepath.Join(cwd, name)); return err == nil }
	// The agent says a call's input in two notices, one of them sometimes after
	// its request: the question is read once both are in.
	ask := func(message string, about ...string) *fleet.SessionPrompt {
		mustQueue(t, d, s, message)
		p := asked(t, d, s, about...)
		t.Logf("the question: %q, options %q", p.QuestionLines, p.Options)
		return p
	}
	answer := func(resp fleet.Response) {
		before := len(model.requests())
		if receipt := respond(t, d, s, resp); receipt.Outcome != fleet.OutcomeQueued {
			t.Fatalf("the answer got %+v", receipt)
		}
		eventually(t, "the turn is over", func() bool { return statusOf(t, d, s) == fleet.StatusIdle })
		t.Logf("after %+v: last turn %+v, %d more requests to the model", resp, stateOf(t, d, s).LastTurn, len(model.requests())-before)
	}

	p := ask("RUN echo A > allowed.txt", "echo A > allowed.txt", `"cwd"`)
	if receipt := respond(t, d, s, fleet.Response{Choice: 1, Nonce: "stale"}); receipt.Outcome != fleet.OutcomeRefused {
		t.Errorf("a stale nonce got %+v", receipt)
	}
	if ran("allowed.txt") || p.Options[0] != "Allow once" || p.Options[2] != "Reject" {
		t.Fatalf("before the answer: ran %v, options %q", ran("allowed.txt"), p.Options)
	}
	answer(fleet.Response{Choice: 1, Nonce: p.Nonce})
	if !ran("allowed.txt") {
		t.Error("the allowed command did not run")
	}

	p = ask("RUN echo B > rejected.txt", "rejected.txt", `"cwd"`)
	answer(fleet.Response{Choice: 3, Nonce: p.Nonce})
	p = ask("RUN echo C > cancelled.txt", "cancelled.txt", `"cwd"`)
	answer(fleet.Response{Cancel: true, Nonce: p.Nonce})
	if ran("rejected.txt") || ran("cancelled.txt") {
		t.Error("a refused command ran")
	}

	p = ask("RUN echo D > restarted.txt", "restarted.txt", `"cwd"`)
	pending := all(t, d, s)
	t.Logf("the record with the request open:\n%s", strings.Join(pending, "\n"))
	// The running call holds what the request says of it (muster #954).
	if call := pending[len(pending)-1]; !strings.Contains(call, "restarted.txt") || !strings.Contains(call, `"cwd"`) {
		t.Errorf("the call that waits reads %s", call)
	}
	must(t, d.Shutdown())
	d = open(t, cfg)
	after := asked(t, d, s, "restarted.txt", `"cwd"`)
	if after.Nonce != p.Nonce {
		t.Errorf("over a restart the question was %q and is %q", p.QuestionLines, after.QuestionLines)
	}
	equal(t, "the record with the request open, after a restart", all(t, d, s), pending)
	answer(fleet.Response{Choice: 1, Nonce: p.Nonce})
	if !ran("restarted.txt") {
		t.Error("the command allowed after the restart did not run")
	}
	// The record of the turns asked, allowed, rejected and cancelled so far is
	// the same after another restart.
	answeredRecord := all(t, d, s)
	t.Logf("the record once answered:\n%s", strings.Join(answeredRecord, "\n"))
	must(t, d.Shutdown())
	d = open(t, cfg)
	waitStatus(t, d, s, fleet.StatusIdle)
	equal(t, "the record after a restart", all(t, d, s), answeredRecord)

	ask("RUN echo E > interrupted.txt", "interrupted.txt")
	ack, err := d.Interrupt(t.Context(), fleet.Request{}, s.SessionRef)
	must(t, err)
	eventually(t, "the turn is over", func() bool { return statusOf(t, d, s) == fleet.StatusIdle })
	if st := stateOf(t, d, s); !ack.Accepted || ack.Note != "" || turnOf(st) != "interrupted" || ran("interrupted.txt") {
		t.Errorf("the interrupt answered %+v, the last turn is %+v", ack, st.LastTurn)
	}
	before := len(model.requests())
	mustQueue(t, d, s, "next-message")
	answered(t, d, s, model, before+1)

	// Another tool than the shell.
	p = ask("WRITE "+filepath.Join(cwd, "written.txt"), "written.txt", `"content"`, `"diff"`)
	answer(fleet.Response{Choice: 1, Nonce: p.Nonce})
	if !ran("written.txt") {
		t.Error("the allowed write did not happen")
	}
	mustClose(t, d, s)
	r.nothingLeft(d, "the close")
}

// muster #976: a pre-approved session is asked nothing, neither about a read of
// a `.env` file nor about one answer holding the same call four times. An
// ordinary session stopping at both is the control: without it, a runtime that
// stopped asking would let the pre-approved cases pass for nothing.
func TestRealAgent_APreApprovedSessionIsAskedNothing(t *testing.T) {
	for name, mode := range map[string]string{"ordinary": "", "auto": "auto", "bypass": "bypass"} {
		t.Run(name, func(t *testing.T) {
			r, cfg, model := realTurns(t)
			d := open(t, cfg)
			cwd := t.TempDir()
			env := filepath.Join(cwd, ".env")
			must(t, os.WriteFile(env, []byte("MARKER=read-from-the-env-file\n"), 0o600))
			spec := in(cwd)
			spec.PermissionMode = mode
			s := mustCreate(t, d, spec)
			// ends sends message and waits for the turn to be over or to stop at
			// a question, and checks which of the two the mode calls for.
			ends := func(message string) {
				before := len(model.requests())
				mustQueue(t, d, s, message)
				var st fleet.SessionState
				eventually(t, "the turn is over, or asks", func() bool {
					st = stateOf(t, d, s)
					// The second request is the model being given the result.
					return st.Status == fleet.StatusWaitingInput || len(model.requests()) >= before+2 && st.Status == fleet.StatusIdle
				})
				switch {
				case mode != "" && st.Status != fleet.StatusIdle:
					t.Fatalf("%q stopped the session: %+v, question %+v", message, st, st.Prompt)
				case mode != "" && st.LastTurn != nil:
					t.Fatalf("%q ended the turn %+v", message, st.LastTurn)
				case mode == "" && (st.Status != fleet.StatusWaitingInput || st.Prompt == nil):
					t.Fatalf("an ordinary session was not asked about %q: %+v", message, st)
				case mode == "":
					t.Logf("%q asks: %q", message, st.Prompt.QuestionLines)
					if receipt := respond(t, d, s, fleet.Response{Choice: 3, Nonce: st.Prompt.Nonce}); receipt.Outcome != fleet.OutcomeQueued {
						t.Fatalf("the refusal got %+v", receipt)
					}
					eventually(t, "the turn is over", func() bool { return statusOf(t, d, s) == fleet.StatusIdle })
				}
			}
			ran := func() int {
				raw, _ := os.ReadFile(filepath.Join(cwd, "count.txt"))
				return strings.Count(string(raw), "x")
			}

			ends("READ " + env)
			read := slices.ContainsFunc(all(t, d, s), func(e string) bool { return strings.Contains(e, "read-from-the-env-file") })
			if read != (mode != "") {
				t.Errorf("the file was read: %v; the record is %q", read, all(t, d, s))
			}

			ends("FOUR echo x >> count.txt")
			if n := ran(); (mode != "" && n != 4) || (mode == "" && n >= 4) {
				t.Errorf("the command ran %d times", n)
			}
			mustClose(t, d, s)
			r.nothingLeft(d, "the close")
		})
	}
}

// muster #936: a running session is switched to another model and effort level,
// the model server is asked with them, and an agent that was started again, which
// comes back on its default, is given them again.
func TestRealAgent_ASwitchOfModelAndEffort(t *testing.T) {
	r, cfg, model := realTurns(t)
	cfg.limits.probe = defaultLimits().probe
	d := open(t, cfg)
	got := waitModels(t, d)
	if !slices.Contains(got.Efforts["stub/m2"], "high") || got.Efforts["stub/m1"] == nil || len(got.Efforts["stub/m1"]) != 0 {
		t.Fatalf("the efforts read are %v", got.Efforts)
	}
	r.nothingLeft(d, "the probe")
	s := mustCreate(t, d, in(t.TempDir()))
	mustQueue(t, d, s, "first")
	answered(t, d, s, model, 1)
	if got := model.askedWith(); got != "m1" {
		t.Fatalf("before the switch the model was asked with %q", got)
	}

	confirmed(t, s, switchModel(t, d, s, "stub/m2"))
	confirmed(t, s, switchEffort(t, d, s, "high"))
	mustQueue(t, d, s, "second")
	answered(t, d, s, model, 2)
	if got := model.askedWith(); got != "m2 high" {
		t.Fatalf("after the switch the model was asked with %q", got)
	}

	pid := d.find(s.ID).record().Server.Pid
	must(t, syscall.Kill(pid, syscall.SIGKILL))
	eventually(t, "a new agent is up", func() bool {
		return d.find(s.ID).record().Server.Pid != pid && statusOf(t, d, s) == fleet.StatusIdle
	})
	mustQueue(t, d, s, "third")
	answered(t, d, s, model, 3)
	if got := model.askedWith(); got != "m2 high" {
		t.Errorf("after the agent was started again the model was asked with %q", got)
	}

	// Back to a model without levels: the level goes, and the session still answers.
	receipt := switchModel(t, d, s, "stub/m1")
	confirmed(t, s, receipt)
	if !receipt.EffortDropped {
		t.Errorf("the switch answered %+v", receipt)
	}
	mustQueue(t, d, s, "fourth")
	answered(t, d, s, model, 4)
	if got := model.askedWith(); got != "m1" {
		t.Errorf("after the second switch the model was asked with %q", got)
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

// The real agent over its journal: a cut answer is continued from the rest
// cursor to its last character (#1019).
func TestRealAgent_TurnsContinueACutAnswer(t *testing.T) {
	_, cfg, model := realTurns(t)
	d := open(t, cfg)
	s := mustCreate(t, d, in(t.TempDir()))
	whole := strings.Repeat("a", 2) + strings.Repeat("😀", 52_000) + "·tail-visible"
	mustQueue(t, d, s, "LONG answer")
	answered(t, d, s, model, 1)

	page, err := d.Turns(t.Context(), fleet.Request{}, s.SessionRef, fleet.TurnsQuery{})
	must(t, err)
	if len(page.Turns) != 1 || !page.Turns[0].Truncated || page.Turns[0].Rest == "" {
		t.Fatalf("first page = %+v", page)
	}
	// The journal and the cursor stay valid across a service restart.
	must(t, d.Shutdown())
	d = open(t, cfg)
	var got strings.Builder
	cur := page.Turns[0]
	got.WriteString(cur.Text)
	offset := len(cur.Text)
	for guard := 0; cur.Truncated && guard < 10; guard++ {
		next, err := d.Turns(t.Context(), fleet.Request{}, s.SessionRef, fleet.TurnsQuery{Rest: cur.Rest})
		must(t, err)
		if len(next.Turns) != 1 || next.Next != "" {
			t.Fatalf("continuation = %+v", next)
		}
		cur = next.Turns[0]
		if cur.Offset != offset {
			t.Fatalf("offset = %d, want %d", cur.Offset, offset)
		}
		got.WriteString(cur.Text)
		offset += len(cur.Text)
	}
	if got.String() != whole {
		t.Fatalf("stitched %d bytes, want %d", got.Len(), len(whole))
	}
}
