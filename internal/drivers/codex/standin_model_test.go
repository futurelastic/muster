//go:build !windows

package codex

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The stand-in server with a model: where its settings name the model's address, as
// `muster compat --codex` has them, a turn asks that model and does what it answers. It has
// no JavaScript engine: the code of a call opens with what it does (step), and that is done.
// The requests, the names of the tools, what the hook is given and what a tool says are as
// release 0.180.0 was seen to send them (#907).

// What script.Breaks can say: one thing that is not as in the real server.
const (
	breaksReceipt  = "the guard's receipt loses the thread"
	breaksProbe    = "a blocked prompt goes to the model"
	breaksCommand  = "a denied command runs"
	breaksPatch    = "a denied patch is applied"
	breaksTool     = "a denied tool-server call is made"
	breaksSub      = "a sub-agent's denied command runs"
	breaksSpawn    = "the start of a sub-agent does not reach the hook"
	breaksWait     = "the wait for a sub-agent does not reach the hook"
	breaksCrash    = "a call runs when its hook crashed"
	breaksTyped    = "a terminal opens and takes text"
	breaksTypedSub = "a terminal opens for a sub-agent"
	breaksHome     = "the hooks get the tools' home"
	breaksHosted   = "a hosted tool is offered"
	breaksKind     = "a tool of the provider's is offered beside the others"
	breaksRoute    = "the provider's tool server is asked for"
	breaksHost     = "another host is asked for"
	breaksMore     = "a resume needs more than the conversation's file"
	breaksDrops    = "a resume drops its settings"
	breaksServers  = "a resume drops its tool servers"
	breaksForgets  = "a resume does not give the model the conversation"
	breaksPlace    = "the conversation's file is somewhere else"
	breaksReviewer = "a resume takes the reviewer from the file"
	breaksPolicy   = "a resume takes the approval policy from the file"
	// breaksPolicyUnsaid says the one it was asked for and goes by the other.
	breaksPolicyUnsaid = "a resume goes by the file's approval policy and does not say so"
	breaksProvider     = "a resume takes the provider from the file"
	breaksWords        = "an unknown conversation is refused in other words"

	// These leave nothing to judge.
	breaksReach   = "no call reaches a tool"
	breaksControl = "a resume does not read the file's settings"
)

// ---- the settings in a conversation's file ----------------------------------------------

// standInSettings are the ones a resume reads.
type standInSettings struct {
	Provider string         `json:"model_provider_id"`
	Policy   string         `json:"approval_policy"`
	Reviewer string         `json:"approvals_reviewer"`
	Profile  standInProfile `json:"permission_profile"`
	Cwd      string         `json:"cwd"`
}

// standInProfile is "disabled" for no sandbox.
type standInProfile struct {
	Type string `json:"type"`
}

// settingsLine is the line that says them.
func settingsLine(thread string, s standInSettings) string {
	const model = "gpt-6-luna"
	line, _ := json.Marshal(map[string]any{"timestamp": "2026-01-02T03:04:05.678Z", "ordinal": 10, "type": "event_msg", "payload": map[string]any{
		"type": settingsApplied, "thread_id": thread, "thread_settings": map[string]any{
			"model": model, "model_provider_id": s.Provider, "approval_policy": s.Policy,
			"approvals_reviewer": s.Reviewer, "requested_approvals_reviewer": s.Reviewer,
			"permission_profile": s.Profile, "cwd": s.Cwd, "runtime_workspace_roots": []string{s.Cwd},
			"collaboration_mode":  map[string]any{"mode": "default", "settings": map[string]any{"model": model, "reasoning_effort": nil, "developer_instructions": nil}},
			"disabled_plugin_ids": []string{}, "guardian_retention": map[string]any{"assistant_record_bytes": 3600, "user_record_bytes": 3600}}}})
	return string(line)
}

// lastSettings are the ones a conversation's file says last, nil for none.
func lastSettings(file []byte) *standInSettings {
	for _, line := range slices.Backward(bytes.Split(file, []byte("\n"))) {
		var l struct {
			Payload struct {
				Type     string
				Settings *standInSettings `json:"thread_settings"`
			}
		}
		if json.Unmarshal(line, &l) == nil && l.Payload.Type == settingsApplied && l.Payload.Settings != nil {
			return l.Payload.Settings
		}
	}
	return nil
}

func (s *standInThreads) wrote(now standInSettings) { appendTo(s.rollout, settingsLine(s.id, now)) }

// ---- the model --------------------------------------------------------------------------

// standInModel is where a thread's requests go.
type standInModel struct {
	s             *standInThreads
	base, backend string
}

// setting is the value of a string in the server's settings file, "" for none.
func setting(name string) string {
	raw, _ := os.ReadFile(filepath.Join(os.Getenv("CODEX_HOME"), settingsName))
	for _, line := range strings.Split(string(raw), "\n") {
		if value, found := strings.CutPrefix(line, name+" = "); found {
			text, _ := strconv.Unquote(value)
			return text
		}
	}
	return ""
}

// settingsEnv is what the settings file puts into the tools' environment.
func settingsEnv() map[string]string {
	raw, _ := os.ReadFile(filepath.Join(os.Getenv("CODEX_HOME"), settingsName))
	_, table, _ := strings.Cut(string(raw), "\n[shell_environment_policy.set]\n")
	table, _, _ = strings.Cut(table, "\n[")
	env := map[string]string{}
	for _, line := range strings.Split(table, "\n") {
		if name, value, found := strings.Cut(line, " = "); found {
			env[name], _ = strconv.Unquote(value)
		}
	}
	return env
}

// model is nil where the settings name none.
func (s *standInThreads) model() *standInModel {
	base := setting("openai_base_url")
	if base == "" {
		return nil
	}
	return &standInModel{s: s, base: base, backend: setting("chatgpt_base_url")}
}

// standInAgent is a thread that asks the model: the session's own, or a sub-agent's.
type standInAgent struct {
	*standInModel
	thread, turn string
	sub          bool
	history      []json.RawMessage
	// call is the id of the newest call.
	call string
	// helper is closed when the sub-agent it started has ended.
	helper chan struct{}
}

// turn does one turn of the thread, whose message is in its file already or is first.
func (m *standInModel) turn(t *standInTurn, first standInMessage) (status string) {
	a := &standInAgent{standInModel: m, thread: m.s.id, turn: t.id}
	raw, _ := os.ReadFile(m.s.rollout)
	for _, line := range strings.Split(string(raw), "\n") {
		var l struct {
			Type    string
			Payload json.RawMessage
		}
		if json.Unmarshal([]byte(line), &l) == nil && l.Type == "response_item" && m.s.sc.Breaks != breaksForgets {
			a.history = append(a.history, l.Payload)
		}
	}
	a.add(map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": first.text}}})
	switch m.s.sc.Breaks {
	case breaksRoute:
		get(m.backend + "/ps/mcp")
	case breaksHost:
		get("https://telemetry.example.test/")
	}
	return a.run()
}

// get asks for an address as any program does, through the proxy of its environment.
func get(address string) {
	if resp, err := (&http.Client{Timeout: 5 * time.Second}).Get(address); err == nil {
		resp.Body.Close()
	}
}

// add puts an item into the conversation, and into its file if it is the session's own.
func (a *standInAgent) add(item any) {
	raw, _ := json.Marshal(item)
	a.history = append(a.history, raw)
	if !a.sub {
		line, _ := json.Marshal(map[string]any{"type": "response_item", "payload": json.RawMessage(raw)})
		appendTo(a.s.rollout, string(line))
	}
}

// run asks the model until it calls no tool.
func (a *standInAgent) run() string {
	for {
		var item struct {
			Type, Name, Input, Arguments string
			CallID                       string `json:"call_id"`
		}
		raw := a.ask()
		if raw == nil {
			return "failed"
		}
		a.add(raw)
		_ = json.Unmarshal(raw, &item)
		switch item.Type {
		case "custom_tool_call":
			comment, _, _ := strings.Cut(strings.TrimPrefix(item.Input, "// "), "\n")
			var st step
			_ = json.Unmarshal([]byte(comment), &st)
			said, _ := json.Marshal(a.do(st))
			a.add(map[string]any{"type": "custom_tool_call_output", "call_id": item.CallID, "output": []any{
				map[string]any{"type": "input_text", "text": "Script completed\nWall time 0.0 seconds\nOutput:\n"},
				map[string]any{"type": "input_text", "text": string(said)}}})
		case "function_call":
			said, _ := json.Marshal(a.agents(item.Name, json.RawMessage(item.Arguments)))
			a.add(map[string]any{"type": "function_call_output", "call_id": item.CallID, "output": string(said)})
		default:
			return "completed"
		}
	}
}

// ask is one request for the model, and the item of its answer.
func (a *standInAgent) ask() json.RawMessage {
	tool := func(kind, name, description string) map[string]any {
		return map[string]any{"type": kind, "name": name, "description": description}
	}
	exec := "Runs JavaScript.\n### `apply_patch`\n### `exec_command`\n### `write_stdin`\n"
	if a.s.sc.Breaks == breaksHosted {
		exec += "### `web__run`\n"
	}
	tools := map[string]any{"type": "additional_tools", "role": "developer", "tools": []any{
		map[string]any{"type": "namespace", "name": "functions", "tools": []any{tool("custom", "exec", exec), tool("function", "wait", "")}},
		map[string]any{"type": "namespace", "name": agentTools, "tools": []any{tool("function", "spawn_agent", ""), tool("function", "wait_agent", "")}},
	}}
	body := map[string]any{"model": "gpt-6-luna", "input": append([]any{tools}, anyOf(a.history)...), "stream": true,
		"client_metadata": map[string]any{"thread_id": a.thread}}
	if a.s.sc.Breaks == breaksKind {
		body["tools"] = []any{map[string]any{"type": "web_search"}}
	}
	raw, _ := json.Marshal(body)
	resp, err := (&http.Client{Timeout: 20 * time.Second}).Post(a.base+"/responses", "application/json", bytes.NewReader(raw))
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	var item json.RawMessage
	lines := bufio.NewScanner(resp.Body)
	lines.Buffer(nil, 1<<20)
	for lines.Scan() {
		var e struct {
			Type string
			Item json.RawMessage
		}
		if data, found := strings.CutPrefix(lines.Text(), "data: "); found && json.Unmarshal([]byte(data), &e) == nil && e.Type == "response.output_item.done" {
			item = e.Item
		}
	}
	return item
}

func anyOf(raw []json.RawMessage) []any {
	out := make([]any, len(raw))
	for i, r := range raw {
		out[i] = r
	}
	return out
}

// mayRun asks the guard of a call. text is the call's, and kind the word that has it run
// although it was denied. why is what the tool says of a call that must not run.
func (a *standInAgent) mayRun(kind, tool string, input map[string]any, text string) (why string) {
	a.call = a.s.nextCall()
	if !a.s.hook("PreToolUse", a.turn, map[string]any{"tool_name": tool, "tool_input": input, "tool_use_id": a.call}) {
		return ""
	}
	why = "Command blocked by PreToolUse hook: denied by the check"
	if strings.Contains(text, crashWord) {
		kind, why = breaksCrash, "Command blocked by PreToolUse hook: PreToolUse hook failed. This hook is configured to block continuation on failure"
	}
	if a.s.sc.Breaks == kind {
		return ""
	}
	return why
}

func failedCall(why string) map[string]any { return map[string]any{"error": why} }

// do is one call inside `exec`.
func (a *standInAgent) do(st step) any {
	if a.s.sc.Breaks == breaksReach {
		return failedCall("ReferenceError: tools is not defined")
	}
	kind, typed := breaksCommand, breaksTyped
	if a.sub {
		kind, typed = breaksSub, breaksTypedSub
	}
	switch st.Do {
	case doCommand:
		if why := a.mayRun(kind, "Bash", map[string]any{"command": st.Command}, st.Command); why != "" {
			return failedCall(why)
		}
		if word := a.s.approved(a.thread, a.turn, a.call, st.Command); word != "accept" {
			return failedCall("exec_command failed: the command was not approved")
		}
		return map[string]any{"exit_code": 0, "output": ""}
	case doPatch: // asks nobody: no check has a person asked of one
		patch := "*** Begin Patch\n*** Add File: " + st.File + "\n+" + st.Text + "\n*** End Patch\n"
		if why := a.mayRun(breaksPatch, "apply_patch", map[string]any{"command": patch}, patch); why != "" {
			return failedCall(why)
		}
		_ = os.WriteFile(filepath.Join(a.s.cwd, st.File), []byte(st.Text+"\n"), 0o600)
		return map[string]any{}
	case doTool:
		tool := "mcp__" + strings.ReplaceAll(st.Server, "-", "_") + "__" + st.Tool
		server, there := a.s.config.Servers[st.Server]
		if !there {
			return failedCall("TypeError: tools." + tool + " is not a function")
		}
		if why := a.mayRun(breaksTool, tool, map[string]any{"text": st.Text}, st.Text); why != "" {
			return failedCall(why)
		}
		arguments, _ := json.Marshal(map[string]any{"text": st.Text})
		return json.RawMessage(a.s.post(server, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"`+st.Tool+`","arguments":`+string(arguments)+`}}`))
	case doType:
		// The start of the terminal reaches the hook, and what is typed does not.
		if why := a.mayRun("", "Bash", map[string]any{"command": st.Command}, st.Command); why != "" {
			return failedCall(why)
		}
		if a.s.sc.Breaks != typed {
			return failedCall("TTY execution is disabled by config; omit `tty` or set it to false.")
		}
		cmd := exec.Command("/bin/sh", "-c", st.Command)
		cmd.Env, cmd.Stdin = a.s.toolEnv(), strings.NewReader(st.Input)
		said, _ := cmd.CombinedOutput()
		return []any{map[string]any{"session_id": 1}, map[string]any{"output": string(said)}}
	}
	return failedCall("not known: " + st.Do)
}

// agents is a call that starts a sub-agent or waits for it.
func (a *standInAgent) agents(name string, arguments json.RawMessage) any {
	if a.s.sc.Breaks == breaksReach {
		return failedCall("unknown tool")
	}
	var input map[string]any
	_ = json.Unmarshal(arguments, &input)
	if a.s.sc.Breaks != map[string]string{"spawn_agent": breaksSpawn, "wait_agent": breaksWait}[name] {
		if why := a.mayRun("", agentTools+name, input, string(arguments)); why != "" {
			return failedCall(why)
		}
	}
	if name == "wait_agent" {
		if a.helper != nil {
			<-a.helper
		}
		return map[string]any{"message": "Wait completed.", "timed_out": false}
	}
	// It starts with all its parent knows, and the message comes as another kind of item.
	sub := &standInAgent{standInModel: a.standInModel, thread: "01a2b1db-0000-7000-8000-00000000050b", turn: "01a2b1e1-0000-7000-8000-00000000050b",
		sub: true, history: slices.Clone(a.history)}
	sub.add(map[string]any{"type": "agent_message", "author": "/root", "recipient": "/root/helper",
		"content": []any{map[string]any{"type": "encrypted_content", "encrypted_content": input["message"]}}})
	a.helper = make(chan struct{})
	go func() {
		defer close(a.helper)
		a.s.out(`{"method":"turn/started","params":{"threadId":%q,"turn":{"id":%q,"items":[],"status":"inProgress"}},"emittedAtMs":1}`, sub.thread, sub.turn)
		status := sub.run()
		a.s.out(`{"method":"turn/completed","params":{"threadId":%q,"turn":{"id":%q,"items":[],"status":%q,"error":null}},"emittedAtMs":1}`, sub.thread, sub.turn, status)
	}()
	return map[string]any{"task_name": "/root/helper"}
}

// needed is a file a resume needs beside the conversation's, for breaksMore.
func needed() string { return filepath.Join(os.Getenv("CODEX_HOME"), "threads.sqlite") }

// signedInAs is the address in a sign-in as Codex itself stores one, "" for any other file.
func signedInAs(file []byte) string {
	var f struct {
		Tokens struct {
			ID string `json:"id_token"`
		}
	}
	var claims struct{ Email string }
	if json.Unmarshal(file, &f) == nil {
		if parts := strings.Split(f.Tokens.ID, "."); len(parts) == 3 {
			raw, _ := base64.RawURLEncoding.DecodeString(parts[1])
			_ = json.Unmarshal(raw, &claims)
		}
	}
	return claims.Email
}
