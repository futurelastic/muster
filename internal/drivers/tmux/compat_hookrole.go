package tmux

// # F-HOOKROLE: what a `Stop` hook hands over reaches the model as `user` (#749)
//
// A message that waits for a session's next turn is another session's words,
// handed to the model by a `Stop` hook that exits 2. It is safe to do that only
// while the runtime gives the model that text in the `user` role. Other ways of
// handing text over reach the newer models as `system`, and nothing in the
// runtime's own record says which role a request carried, so this asks: the
// candidate is run once, in its print mode, against a stand-in model endpoint on
// loopback that reads the request. No account, no spend, and a home directory of
// its own.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/futurelastic/muster/internal/compat"
)

const compatHookRoleMark = "CFHOOKROLE-2f7c91"

// compatHookRole is what the probe saw.
type compatHookRole struct {
	mu       sync.Mutex
	requests int
	// roles are the roles of the messages that carried the hook's text, inSystem
	// that the request's system prompt did.
	roles    []string
	inSystem bool
	output   string
}

func (r *compatHookRole) see(body []byte) {
	var req struct {
		System   json.RawMessage `json:"system"`
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if json.Unmarshal(body, &req) != nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.requests++
	mark := []byte(compatHookRoleMark)
	r.inSystem = r.inSystem || bytes.Contains(req.System, mark)
	for _, m := range req.Messages {
		if bytes.Contains(m.Content, mark) && !slices.Contains(r.roles, m.Role) {
			r.roles = append(r.roles, m.Role)
		}
	}
}

// ServeHTTP answers every request for a message with one short turn.
func (r *compatHookRole) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		http.NotFound(w, req)
		return
	}
	body, _ := io.ReadAll(io.LimitReader(req.Body, 16<<20))
	if strings.Contains(req.URL.Path, "count_tokens") {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"input_tokens":1}`)
		return
	}
	var ask struct {
		Model  string `json:"model"`
		Stream bool   `json:"stream"`
	}
	_ = json.Unmarshal(body, &ask)
	r.see(body)
	compatSay(w, ask.Model, ask.Stream, map[string]any{"type": "text", "text": "ok"})
}

// compatSay answers a request for a message with these blocks, text and tool
// calls, as the model does.
func compatSay(w http.ResponseWriter, model string, stream bool, blocks ...map[string]any) {
	reason := "end_turn"
	for _, block := range blocks {
		if block["type"] == "tool_use" {
			reason = "tool_use"
		}
	}
	message := map[string]any{"id": "msg_" + randomNonce()[:12], "type": "message", "role": "assistant", "model": model,
		"content": []any{}, "stop_reason": nil, "stop_sequence": nil,
		"usage": map[string]any{"input_tokens": 1, "output_tokens": 1}}
	if !stream {
		message["content"], message["stop_reason"] = blocks, reason
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(message)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	events := []map[string]any{{"type": "message_start", "message": message}}
	for i, block := range blocks {
		open, delta := map[string]any{"type": "text", "text": ""}, map[string]any{"type": "text_delta", "text": block["text"]}
		if block["type"] == "tool_use" {
			input, _ := json.Marshal(block["input"])
			open = map[string]any{"type": "tool_use", "id": block["id"], "name": block["name"], "input": map[string]any{}}
			delta = map[string]any{"type": "input_json_delta", "partial_json": string(input)}
		}
		events = append(events,
			map[string]any{"type": "content_block_start", "index": i, "content_block": open},
			map[string]any{"type": "content_block_delta", "index": i, "delta": delta},
			map[string]any{"type": "content_block_stop", "index": i})
	}
	events = append(events,
		map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": reason, "stop_sequence": nil},
			"usage": map[string]any{"output_tokens": 1}},
		map[string]any{"type": "message_stop"})
	for _, ev := range events {
		raw, _ := json.Marshal(ev)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev["type"], raw)
	}
}

func (h *compatHarness) addHookRole(s *compat.Suite) {
	const probe = "hook.role"
	s.Probes = append(s.Probes, compat.Probe{ID: probe, Stage: 1, Budget: 90 * time.Second, Run: h.probeHookRole})
	s.Checks = append(s.Checks, compat.Check{ID: "F-HOOKROLE", Probes: []string{probe}, Eval: h.evalHookRole})
}

func (h *compatHarness) probeHookRole(ctx context.Context) error {
	seen := &h.ev.hookRole
	home, err := os.MkdirTemp("", "cfc-role-")
	if err != nil {
		return fmt.Errorf("scratch directory: %w", err)
	}
	defer os.RemoveAll(home)
	// Exit 2 once, and let the turn the text keeps going end.
	command := `case "$(cat)" in *'"stop_hook_active":true'*) exit 0 ;; esac; echo ` + compatHookRoleMark + ` >&2; exit 2`
	out, err := h.runPrint(ctx, seen, home, command, "say ok")
	seen.mu.Lock()
	seen.output = trimLine(out)
	seen.mu.Unlock()
	return err
}

// runPrint runs the candidate once in its print mode, in home and with nothing of
// the operator's, against model and with command as its `Stop` hook. It returns
// what the candidate printed. How the candidate ended is evidence, not an error.
func (h *compatHarness) runPrint(ctx context.Context, model http.Handler, home, command, prompt string, args ...string) (string, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", fmt.Errorf("stand-in model endpoint: %w", err)
	}
	srv := &http.Server{Handler: model, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(l) }()
	defer srv.Close()

	settings, err := json.Marshal(map[string]any{"hooks": map[string]any{"Stop": []any{map[string]any{
		"matcher": "", "hooks": []any{map[string]any{"type": "command", "command": command, "timeout": 10}},
	}}}})
	if err != nil {
		return "", err
	}
	args = append([]string{"-p", prompt, "--settings", string(settings), "--strict-mcp-config"}, args...)
	cmd := exec.CommandContext(ctx, h.cand.Resolved, args...)
	cmd.Env = append(compatBaseEnv(func(name string) string {
		switch name {
		case "HOME":
			return home
		case "SHELL":
			return "/bin/sh"
		}
		return h.getenv(name)
	}),
		"CLAUDE_CONFIG_DIR="+home,
		"ANTHROPIC_BASE_URL=http://"+l.Addr().String(),
		"ANTHROPIC_API_KEY="+compatPermKey,
		"NO_PROXY=127.0.0.1",
		"DISABLE_TELEMETRY=1",
		"DISABLE_ERROR_REPORTING=1",
		"CLAUDE_CODE_MAX_RETRIES=0",
	)
	cmd.Dir = home
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	cmd.WaitDelay = 2 * time.Second
	err = cmd.Run()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		return out.String(), fmt.Errorf("running the candidate: %w", err)
	}
	return out.String(), nil
}

func (h *compatHarness) evalHookRole() compat.Verdict {
	r := &h.ev.hookRole
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case r.requests == 0:
		return compat.Errored("the candidate made no model request to the stand-in endpoint (its first line of output: " + r.output + ")")
	case r.inSystem || slices.ContainsFunc(r.roles, func(role string) bool { return role != "user" }):
		return compat.Failed(fmt.Sprintf("what a Stop hook wrote with exit 2 reached the model in role(s) %s (system prompt: %v), not `user` alone: "+
			"a waiting message would carry another session's words with more weight than the person's own", strings.Join(r.roles, ", "), r.inSystem))
	case len(r.roles) == 0:
		return compat.Failed("what a Stop hook wrote with exit 2 never reached the model: a waiting message would not be read")
	}
	return compat.Passed("what a Stop hook wrote with exit 2 reached the model in role `user` only")
}
