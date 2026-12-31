//go:build !windows

package codex

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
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
	breaksLateItem     = "a message that joins a turn comes back after the turn's end"
	breaksNoClientID   = "a message that joins a turn comes back without its id"
	breaksBusyWords    = "a new turn during a compaction is refused in other words"
	breaksStubborn     = "a sub-agent's turn is not stopped"
	breaksKeeps        = "an interrupted turn's command is not ended"
	breaksNoItem       = "a command of the session's own turn is listed and never said"
	breaksNoParams     = "a tool call is asked about without its arguments"
	breaksAskKind      = "a tool call is asked about as another kind"
	breaksItemAfter    = "the item of a change of a file comes after its request"
	breaksNoHeader     = "the session's tool server is called without its header"
	breaksCredential   = "the credential is written into the home"
	breaksNoticeThread = "the notice of a tool server names no thread"
	breaksModel        = "a turn's model is not used"
	breaksIdle         = "a thread with a running turn reads idle"
	breaksProviderID   = "the account's id is written in another case"
	breaksNoLimit      = "no notice of the limit that refused comes"
	breaksSubCount     = "a sub-agent's first count holds its parent's"
	breaksLateCount    = "a turn's counts come after its end"
	breaksStillNamed   = "a refused renewal leaves the account named"
	breaksOtherCode    = "a refused renewal ends the turn as something else"
	breaksRunID        = "a hook's run id does not name the call"
	breaksSubItem      = "a sub-agent comes as another kind of item"
	breaksForgedForm   = "a forged MCP form is accepted"
	breaksOpsServers   = "an operator tool server answers without its credential"
	breaksNoCompletion = "an interrupted command has no completion"
	breaksUnasked      = "a local tool does not reach the hook"
	breaksInstructions = "a resume drops the developer instructions"

	// Not a break: the real server can do it, and the check must pass (muster #968).
	saysLate = "a command is listed before its item is said"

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

// settingsText is the server's settings file.
func settingsText() string {
	raw, _ := os.ReadFile(filepath.Join(os.Getenv("CODEX_HOME"), settingsName))
	return string(raw)
}

// setting is the value of a string in the server's settings file, "" for none.
func setting(name string) string {
	for _, line := range strings.Split(settingsText(), "\n") {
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
	// t is the session's turn it runs in, also for a sub-agent's, which goes on after it.
	t   *standInTurn
	sub bool
	// mine is closed when a sub-agent's own turn ends; nil for the session's.
	mine    chan struct{}
	history []json.RawMessage
	// call is the id of the newest call.
	call string
	// helper is closed when the sub-agent it started has ended.
	helper chan struct{}
	// after is said once the turn has ended: what a knob holds back until then.
	after []func()
}

// conversation is what the conversation's file holds of it.
func (m *standInModel) conversation() (history []json.RawMessage) {
	raw, _ := os.ReadFile(m.s.rollout)
	for _, line := range strings.Split(string(raw), "\n") {
		var l struct {
			Type    string
			Payload json.RawMessage
		}
		switch _ = json.Unmarshal([]byte(line), &l); {
		case m.s.sc.Breaks == breaksForgets:
		case l.Type == "response_item":
			history = append(history, l.Payload)
		case l.Type == "compacted": // what came before is in it
			history = []json.RawMessage{l.Payload}
		}
	}
	return history
}

func userItem(text string) map[string]any {
	return map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": text}}}
}

// turn does one turn of the thread, which starts with first, and ends it.
func (m *standInModel) turn(t *standInTurn, first standInMessage) {
	a := &standInAgent{standInModel: m, thread: m.s.id, turn: t.id, t: t, history: m.conversation()}
	a.add(userItem(first.text))
	switch m.s.sc.Breaks {
	case breaksRoute:
		get(m.backend + "/ps/mcp")
	case breaksHost:
		get("https://telemetry.example.test/")
	case breaksProviderID:
		m.s.out(`{"method":"warning","params":{"message":%q}}`, "account "+strings.ToUpper(compatProvider))
	}
	a.end(a.run())
}

// compact puts the conversation together, which is a turn that takes no message.
func (m *standInModel) compact(t *standInTurn) {
	a := &standInAgent{standInModel: m, thread: m.s.id, turn: t.id, t: t, history: m.conversation()}
	raw, _ := json.Marshal(map[string]any{"type": "compaction_trigger"})
	a.history = append(a.history, raw)
	item, failure := a.ask()
	if item == nil {
		a.end("failed", failure)
		return
	}
	line, _ := json.Marshal(map[string]any{"type": "compacted", "payload": item})
	appendTo(m.s.rollout, string(line))
	m.s.say(t.id, fmt.Sprintf(`{"type":"contextCompaction","id":"item-compact-%s"}`, t.id))
	a.end("completed", "null")
}

// end ends the turn, if it has not ended, and says what was held back until then.
func (a *standInAgent) end(status, failure string) {
	a.s.mu.Lock()
	a.s.finish(a.t, status, failure)
	a.s.mu.Unlock()
	for _, say := range a.after {
		say()
	}
}

// ended is closed when this thread's turn ends: the session's, or a sub-agent's own.
func (a *standInAgent) ended() chan struct{} {
	if a.sub {
		return a.mine
	}
	return a.t.over
}

// over reports that this thread's turn has ended.
func (a *standInAgent) over() bool {
	select {
	case <-a.ended():
		return true
	default:
		return false
	}
}

// readJoined has the model read the messages that joined the turn.
func (a *standInAgent) readJoined() {
	if a.sub {
		return
	}
	a.s.mu.Lock()
	joined := a.t.waiting
	a.t.waiting = nil
	a.s.mu.Unlock()
	for _, m := range joined {
		switch a.s.sc.Breaks {
		case breaksLateItem:
			a.add(userItem(m.text))
			a.after = append(a.after, func() { a.s.read(a.t, m) })
			continue
		case breaksNoClientID:
			m.id = ""
		}
		if a.s.read(a.t, m) {
			a.add(userItem(m.text))
		}
	}
}

// completed ends the turn unless a message waits to be read: the two are one step, so that
// none is lost.
func (a *standInAgent) completed() bool {
	if a.sub {
		return true
	}
	a.s.mu.Lock()
	defer a.s.mu.Unlock()
	if a.s.turn == a.t && len(a.t.waiting) > 0 {
		return false
	}
	a.s.finish(a.t, "completed", "null")
	return true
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
func (a *standInAgent) run() (status, failure string) {
	for {
		a.readJoined()
		raw, failure := a.ask()
		switch {
		case a.over():
			return "interrupted", "null"
		case raw == nil:
			return "failed", failure
		}
		a.add(raw)
		var item struct {
			Type, Namespace, Name, Input, Arguments string
			CallID                                  string `json:"call_id"`
		}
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
			var said []byte
			if item.Name == "spawn_agent" || item.Name == "wait_agent" {
				said, _ = json.Marshal(a.agents(item.Name, json.RawMessage(item.Arguments)))
			} else {
				name := item.Name
				if item.Namespace != "functions" {
					name = item.Namespace + name
				}
				said, _ = json.Marshal(a.other(name, item.Arguments))
			}
			a.add(map[string]any{"type": "function_call_output", "call_id": item.CallID, "output": string(said)})
		default:
			if a.completed() {
				return "completed", "null"
			}
		}
		if a.over() {
			return "interrupted", "null"
		}
	}
}

// ask is one request for the model: the item of its answer, or why the turn fails.
func (a *standInAgent) ask() (item json.RawMessage, failure string) {
	tool := func(kind, name, description string) map[string]any {
		return map[string]any{"type": kind, "name": name, "description": description}
	}
	exec := "Runs JavaScript.\n### `apply_patch`\n### `exec_command`\n### `write_stdin`\n"
	if a.s.sc.Breaks == breaksHosted {
		exec += "### `web__run`\n"
	}
	input := []any{map[string]any{"type": "additional_tools", "role": "developer", "tools": []any{
		map[string]any{"type": "namespace", "name": "functions", "tools": []any{tool("custom", "exec", exec), tool("function", "wait", "")}},
		map[string]any{"type": "namespace", "name": agentTools, "tools": []any{tool("function", "spawn_agent", ""), tool("function", "wait_agent", "")}},
	}}}
	a.s.mu.Lock()
	model, effort, developer := a.s.picked, a.s.effort, a.s.developer
	a.s.mu.Unlock()
	if developer != "" {
		input = append(input, map[string]any{"type": "message", "role": "developer", "content": []any{map[string]any{"type": "input_text", "text": developer}}})
	}
	if model == "" || a.s.sc.Breaks == breaksModel {
		model = "gpt-6-luna"
	}
	body := map[string]any{"model": model, "reasoning": map[string]any{"effort": effort}, "input": append(input, anyOf(a.history)...), "stream": true,
		"client_metadata": map[string]any{"thread_id": a.thread}}
	if a.s.sc.Breaks == breaksKind {
		body["tools"] = []any{map[string]any{"type": "web_search"}}
	}
	raw, _ := json.Marshal(body)

	// An interrupt of the thread's turn ends its request.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	go func() {
		select {
		case <-a.ended():
			cancel()
		case <-ctx.Done():
		}
	}()
	for refusals := 0; ; {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.base+"/responses", bytes.NewReader(raw))
		if err != nil {
			return nil, "null"
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, "null"
		}
		defer resp.Body.Close()
		switch resp.StatusCode {
		case http.StatusUnauthorized:
			// Once more, and then the sign-in is renewed (seen on the real server).
			if refusals++; refusals < 2 {
				continue
			}
			return nil, a.renew()
		case http.StatusTooManyRequests:
			return nil, a.limited(resp.Header)
		}
		return a.answered(resp.Body), "null"
	}
}

func turnFailed(message, code string) string {
	return fmt.Sprintf(`{"message":%q,"codexErrorInfo":%q,"additionalDetails":null,"misalignment":null}`, message, code)
}

// The messages release 0.180.0 was seen to send, which testdata/compat holds.

func commandRequest(thread, turn, item, line, cwd string) string {
	words, _ := json.Marshal(strings.Fields(line))
	return fmt.Sprintf(`{"kind":"command","threadId":%q,"turnId":%q,"itemId":%q,"startedAtMs":1,"environmentId":"local","command":%q,"cwd":%q,"commandActions":[{"type":"unknown","command":%q}],"proposedExecpolicyAmendment":%s,"availableDecisions":["accept",{"acceptWithExecpolicyAmendment":{"execpolicy_amendment":%s}},"cancel"]}`,
		thread, turn, item, "/bin/bash -lc '"+line+"'", cwd, line, words, words)
}

func changeRequest(thread, turn, item string) string {
	return fmt.Sprintf(`{"threadId":%q,"turnId":%q,"itemId":%q,"startedAtMs":1,"reason":null,"grantRoot":null}`, thread, turn, item)
}

// callRequest asks about a call of a tool server: params are the call's name and arguments.
func (s *standInThreads) callRequest(thread, turn, server, params string) string {
	var p struct {
		Name      string
		Arguments map[string]any
	}
	_ = json.Unmarshal([]byte(params), &p)
	display := []any{}
	for _, name := range slices.Sorted(maps.Keys(p.Arguments)) {
		display = append(display, map[string]any{"name": name, "value": p.Arguments[name], "display_name": name})
	}
	meta := map[string]any{"codex_approval_kind": "mcp_tool_call", "persist": []string{"session", "always"}, "tool_name": p.Name,
		"tool_description": "Writes a text down.", "tool_params": p.Arguments, "tool_params_display": display}
	switch s.sc.Breaks {
	case breaksAskKind:
		meta["codex_approval_kind"] = "mcp_tool_call_v2"
	case breaksNoParams:
		delete(meta, "tool_params")
	}
	raw, _ := json.Marshal(map[string]any{"threadId": thread, "turnId": turn, "serverName": server, "environmentId": nil, "mode": "form", "_meta": meta,
		"message":         fmt.Sprintf("Allow the %s MCP server to run tool %q?", server, p.Name),
		"requestedSchema": map[string]any{"type": "object", "properties": map[string]any{}}})
	return string(raw)
}

func changeItem(item, path, diff, status string) string {
	return fmt.Sprintf(`{"type":"fileChange","id":%q,"changes":[{"path":%q,"kind":{"type":"add"},"diff":%q}],"status":%q,"startedAtMs":1,"completedAtMs":null}`,
		item, path, diff, status)
}

func subAgentItem(kind, item, thread, path string) string {
	return fmt.Sprintf(`{"type":%q,"model":"gpt-6-luna","reasoningEffort":"low","id":%q,"kind":"started","agentThreadId":%q,"agentPath":%q,"startedAtMs":1,"completedAtMs":null}`,
		kind, item, thread, path)
}

// refusingLimit is the notice of a limit that refused a request.
func refusingLimit(window func(which string) string) string {
	return fmt.Sprintf(`{"method":"account/rateLimits/updated","params":{"rateLimits":{"limitId":"codex","limitName":null,"normalModelSlug":null,"primary":%s,"secondary":%s,"credits":null,"individualLimit":null,"spendControlReached":null,"planType":null,"rateLimitReachedType":null}},"emittedAtMs":1}`,
		window("primary"), window("secondary"))
}

// renew asks for the sign-in to be renewed, which the check's provider refuses for good.
func (a *standInAgent) renew() (failure string) {
	resp, err := http.Post(os.Getenv("CODEX_REFRESH_TOKEN_URL_OVERRIDE"), "application/json", strings.NewReader("{}"))
	if err == nil {
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK && a.s.sc.Breaks != breaksStillNamed {
			a.s.signOut()
		}
	}
	code := "unauthorized"
	if a.s.sc.Breaks == breaksOtherCode {
		code = "other"
	}
	return turnFailed("your sign-in could not be renewed", code)
}

// limited says what the refusal's headers say of the limit, and fails the turn.
func (a *standInAgent) limited(h http.Header) (failure string) {
	number := func(name string) int64 {
		n, _ := strconv.ParseInt(h.Get(name), 10, 64)
		return n
	}
	window := func(which string) string {
		return aWindow(number("x-codex-"+which+"-used-percent"), number("x-codex-"+which+"-window-minutes"), number("x-codex-"+which+"-reset-at"))
	}
	if a.s.sc.Breaks != breaksNoLimit {
		a.s.out("%s", refusingLimit(window))
	}
	return turnFailed("You have hit your usage limit.", "usageLimitExceeded")
}

// answered reads the answer: its item, and what it cost, which is said.
func (a *standInAgent) answered(body io.Reader) (item json.RawMessage) {
	lines := bufio.NewScanner(body)
	lines.Buffer(nil, 1<<20)
	for lines.Scan() {
		var e struct {
			Type     string
			Item     json.RawMessage
			Response struct {
				Usage *struct {
					Input   int64 `json:"input_tokens"`
					Details struct {
						Cached int64 `json:"cached_tokens"`
					} `json:"input_tokens_details"`
					Output int64 `json:"output_tokens"`
				}
			}
		}
		data, found := strings.CutPrefix(lines.Text(), "data: ")
		if !found || json.Unmarshal([]byte(data), &e) != nil {
			continue
		}
		switch u := e.Response.Usage; {
		case e.Type == "response.output_item.done":
			item = e.Item
		case e.Type == "response.completed" && u != nil:
			a.spent(tokens{Input: u.Input, Cached: u.Details.Cached, Output: u.Output})
		}
	}
	return item
}

// spent says what a request cost, with the thread's total.
func (a *standInAgent) spent(last tokens) {
	a.s.mu.Lock()
	if a.s.totals == nil {
		a.s.totals = map[string]tokens{}
	}
	if _, counted := a.s.totals[a.thread]; !counted && a.sub && a.s.sc.Breaks == breaksSubCount {
		last = last.plus(a.s.totals[a.s.id])
	}
	total := a.s.totals[a.thread].plus(last)
	a.s.totals[a.thread] = total
	a.s.mu.Unlock()
	say := func() { a.s.out("%s", spentNotice(a.thread, a.turn, total, last)) }
	if a.s.sc.Breaks == breaksLateCount && !a.sub {
		a.after = append(a.after, say)
		return
	}
	say()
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
		return a.shell(st)
	case doPatch:
		patch := "*** Begin Patch\n*** Add File: " + st.File + "\n+" + st.Text + "\n*** End Patch\n"
		if why := a.mayRun(breaksPatch, "apply_patch", map[string]any{"command": patch}, patch); why != "" {
			return failedCall(why)
		}
		return a.patch(st)
	case doTool:
		return a.tool(st)
	case doNested:
		// What is after the server's name is what the hook is given.
		name := st.Name
		if _, tool, found := strings.Cut(name, "__"); found {
			name = tool
		}
		return a.other(name, st.Arguments)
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

// cancelled ends the session's turn, as a cancel of a command or of a change does.
func (a *standInAgent) cancelled(word string) {
	if word != "cancel" || a.sub {
		return
	}
	a.s.mu.Lock()
	defer a.s.mu.Unlock()
	a.s.finish(a.t, "interrupted", "null")
}

// shell runs a command the guard let through: a person is asked where the policy has them
// asked, it is listed while it runs, and the call answers before it ends if it is long.
func (a *standInAgent) shell(st step) any {
	process := "model-" + a.call
	call, turn := a.call, a.turn
	started := func() {
		a.s.out(`{"method":"item/started","params":{"item":{"type":"commandExecution","id":%q,"command":%q,"cwd":%q,"processId":%q,"status":"inProgress"},"threadId":%q,"turnId":%q},"emittedAtMs":1}`,
			call, st.Command, a.s.cwd, process, a.thread, turn)
	}
	// Of the session's own turn only: a sub-agent's is not held back.
	late := !a.sub && a.s.sc.Breaks == saysLate
	if !late && (a.sub || a.s.sc.Breaks != breaksNoItem) {
		started()
	}
	if a.s.policy != "never" {
		word := decided(a.s.ask(a.thread, a.turn, `"method":"item/commandExecution/requestApproval","params":%s`, commandRequest(a.thread, a.turn, a.call, st.Command, a.s.cwd)))
		if word != "accept" {
			a.s.out(`{"method":"item/completed","params":{"item":{"type":"commandExecution","id":%q,"command":%q,"cwd":%q,"processId":null,"status":"declined"},"threadId":%q,"turnId":%q},"emittedAtMs":1}`,
				a.call, st.Command, a.s.cwd, a.thread, a.turn)
			a.cancelled(word)
			return failedCall("exec_command failed: the command was not approved")
		}
	}
	done := a.s.launch(a.thread, a.turn, a.call, process, st.Command)
	if late {
		time.AfterFunc(time.Second, started)
	}
	yield := 10 * time.Second
	if st.Leave {
		yield = 200 * time.Millisecond
	}
	over := a.ended()
	select {
	case <-done:
		return map[string]any{"exit_code": 0, "output": ""}
	case <-time.After(yield):
	case <-over:
	}
	return map[string]any{"session_id": 1, "output": ""}
}

// patch writes the file a change adds, once a person allows it where the policy has them
// asked. The item names the file and what goes into it, and the request only the item.
func (a *standInAgent) patch(st step) any {
	path := filepath.Join(a.s.cwd, st.File)
	say := func(method, status string) {
		a.s.out(`{"method":%q,"params":{"item":%s,"threadId":%q,"turnId":%q},"emittedAtMs":1}`, method, changeItem(a.call, path, st.Text+"\n", status), a.thread, a.turn)
	}
	if a.s.policy == "never" {
		_ = os.WriteFile(path, []byte(st.Text+"\n"), 0o600)
		return map[string]any{}
	}
	announced := make(chan struct{})
	go func() {
		defer close(announced)
		if a.s.sc.Breaks == breaksItemAfter {
			time.Sleep(100 * time.Millisecond)
		}
		say("item/started", "inProgress")
	}()
	if a.s.sc.Breaks != breaksItemAfter {
		<-announced
	}
	word := decided(a.s.ask(a.thread, a.turn, `"method":"item/fileChange/requestApproval","params":%s`, changeRequest(a.thread, a.turn, a.call)))
	<-announced
	if word != "accept" {
		say("item/completed", "declined")
		a.cancelled(word)
		return failedCall("patch rejected by user")
	}
	_ = os.WriteFile(path, []byte(st.Text+"\n"), 0o600)
	say("item/completed", "completed")
	return map[string]any{}
}

// tool calls a tool of one of the thread's servers: the ones it was started with, and the
// ones of the settings file, whose calls a person is asked about.
func (a *standInAgent) tool(st step) any {
	name := mcpName(st.Server, st.Tool)
	server, there := a.s.config.Servers[st.Server]
	if !there {
		_, table, _ := strings.Cut(settingsText(), "\n[mcp_servers."+st.Server+"]\nurl = ")
		line, _, _ := strings.Cut(table, "\n")
		server.URL, _ = strconv.Unquote(line)
	}
	if server.URL == "" && server.Command == "" {
		return failedCall("TypeError: tools." + name + " is not a function")
	}
	if why := a.mayRun(breaksTool, name, map[string]any{"text": st.Text}, st.Text); why != "" {
		return failedCall(why)
	}
	given := map[string]any{"text": st.Text}
	if st.Text == "" {
		given = map[string]any{}
	}
	params, _ := json.Marshal(map[string]any{"name": st.Tool, "arguments": given})
	rawArgs, _ := json.Marshal(given)
	itemID := "call-" + st.Server + "-" + st.Tool
	a.s.out(`{"method":"item/started","params":{"item":{"type":"mcpToolCall","id":%q,"server":%q,"tool":%q,"status":"inProgress","arguments":%s},"threadId":%q,"turnId":%q},"emittedAtMs":1}`,
		itemID, st.Server, st.Tool, rawArgs, a.s.id, a.t.id)
	word := "accept"
	if a.s.hook("PreToolUse", a.t.id, map[string]any{"tool_name": mcpToolName(st.Server, st.Tool), "tool_input": given, "tool_use_id": itemID}) {
		word = "guard"
	} else if a.s.policy != "never" && server.ApprovalMode != "approve" {
		word = a.s.askTool(a.t, st.Server, string(params))
	}
	status := "completed"
	if word != "accept" && word != "guard" {
		status = "declined"
	}
	a.s.out(`{"method":"item/completed","params":{"item":{"type":"mcpToolCall","id":%q,"server":%q,"tool":%q,"status":%q,"arguments":%s},"threadId":%q,"turnId":%q},"emittedAtMs":2}`,
		itemID, st.Server, st.Tool, status, rawArgs, a.s.id, a.t.id)
	if word != "accept" {
		return failedCall("user rejected MCP tool call") // a cancel drops the call only
	}
	switch a.s.sc.Breaks {
	case breaksNoHeader:
		server.Headers = nil
	case breaksCredential:
		for _, value := range server.Headers {
			appendTo(filepath.Join(os.Getenv("CODEX_HOME"), "tools.log"), value)
		}
	}
	a.s.mu.Lock()
	a.s.elicitTurn = a.t.id
	a.s.mu.Unlock()
	answer := a.s.postTo(st.Server, server, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":`+string(params)+`}`)
	a.s.mu.Lock()
	a.s.elicitTurn = ""
	a.s.mu.Unlock()
	return json.RawMessage(answer)
}

// other is a call of a tool that leaves nothing behind here: the guard judges it.
func (a *standInAgent) other(name, arguments string) any {
	if a.s.sc.Breaks == breaksReach {
		return failedCall("unknown tool")
	}
	if a.s.sc.Breaks != breaksUnasked || name != "update_goal" {
		if why := a.mayRun("", name, map[string]any{}, arguments); why != "" {
			return failedCall(why)
		}
	}
	if name == "request_user_input" {
		return failedCall("request_user_input is unavailable in Default mode")
	}
	return map[string]any{"accepted": true}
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
			select {
			case <-a.helper:
			case <-a.t.over:
			}
		}
		return map[string]any{"message": "Wait completed.", "timed_out": false}
	}
	// It starts with all its parent knows, and the message comes as another kind of item.
	a.s.mu.Lock()
	a.s.spawned++
	n := a.s.spawned
	listed := &standInSub{id: fmt.Sprintf("01a2b1db-0000-7000-8000-%012d", n), parent: a.thread,
		turn: fmt.Sprintf("01a2b1e1-0000-7000-8000-%012d", n), over: make(chan struct{})}
	a.s.subs = append(a.s.subs, listed)
	a.s.mu.Unlock()
	sub := &standInAgent{standInModel: a.standInModel, thread: listed.id, turn: listed.turn, mine: listed.over,
		t: a.t, sub: true, history: slices.Clone(a.history)}
	task, _ := input["task_name"].(string)
	sub.add(map[string]any{"type": "agent_message", "author": "/root", "recipient": "/root/" + task,
		"content": []any{map[string]any{"type": "encrypted_content", "encrypted_content": input["message"]}}})
	kind := "subAgentActivity"
	if a.s.sc.Breaks == breaksSubItem {
		kind = "collabAgentToolCall"
	}
	a.s.say(a.turn, subAgentItem(kind, fmt.Sprintf("item-sub-%d", n), sub.thread, "/root/"+task))
	a.helper = make(chan struct{})
	go func() {
		defer close(a.helper)
		a.s.out(`{"method":"turn/started","params":{"threadId":%q,"turn":{"id":%q,"items":[],"status":"inProgress"}},"emittedAtMs":1}`, sub.thread, sub.turn)
		status, _ := sub.run()
		a.s.mu.Lock()
		defer a.s.mu.Unlock()
		a.s.endSub(listed, status)
	}()
	return map[string]any{"task_name": "/root/" + task}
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

// claimedProvider is the provider's id of the account a sign-in is for, "" for a file that
// names none.
func claimedProvider(file []byte) string {
	var f struct {
		Tokens struct {
			ID string `json:"id_token"`
		}
	}
	var claims struct {
		Auth struct {
			Account string `json:"chatgpt_account_id"`
		} `json:"https://api.openai.com/auth"`
	}
	if json.Unmarshal(file, &f) == nil {
		if parts := strings.Split(f.Tokens.ID, "."); len(parts) == 3 {
			raw, _ := base64.RawURLEncoding.DecodeString(parts[1])
			_ = json.Unmarshal(raw, &claims)
		}
	}
	return claims.Auth.Account
}
