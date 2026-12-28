package tmux

// # F-PROMPTHOOK: a raised prompt reaches its hook as this driver reads it (#663)
//
// While a dialog the agent raised is open, the driver fills it in from what the
// runtime handed a `PermissionRequest` hook (promptfacts.go). Those field names
// are no published contract. A renamed one does not break anything a caller
// sees — the prompt is then read from the screen alone, silently — which is why
// it has to be asked here.
//
// The candidate is run in a session of its own against a stand-in model endpoint
// on loopback that raises three dialogs: a question, a new file, and a command
// asked for by a sub-agent. No account, no spend, and a home directory of its
// own. Each payload is put through the code that reads it in service, against
// the screen the candidate drew.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/compat"
	"github.com/futurelastic/muster/internal/promptevent"
)

const (
	compatHookAskMark   = "CFCHOOKASK-5b1c07"
	compatHookWriteMark = "CFCHOOKWRITE-9e42d1"
	compatHookSubMark   = "CFCHOOKSUB-c3a8f5"
	// compatHookInnerMark is the sub-agent's own prompt.
	compatHookInnerMark = "CFCHOOKINNER-7d90e2"

	compatHookQuestion    = "Which way should the check go?"
	compatHookLabelOne    = "The first way"
	compatHookLabelTwo    = "The second way"
	compatHookDescription = "Takes the first way"
	compatHookCommand     = "touch cfc-hook-probe"
	compatHookCommandWhy  = "Create the probe file"
	compatHookFile        = "cfc-hook-written.txt"
	compatHookContent     = "written by the check\n"

	// compatHookKeyWait is how long a dialog stands before a key is sent to it.
	compatHookKeyWait = time.Second
)

// compatHookModel answers each marked prompt with the one tool call whose dialog
// the probe is after.
type compatHookModel struct {
	// dir is the session's working directory, where the new file goes.
	dir string
}

// calls are the tool call each mark is answered with. A later mark in the
// conversation wins: it is the turn under test.
func (m compatHookModel) call(body string) map[string]any {
	use := func(id, name string, input map[string]any) map[string]any {
		return map[string]any{"type": "tool_use", "id": id, "name": name, "input": input}
	}
	calls := map[string]map[string]any{
		compatHookAskMark: use("toolu_cfc_ask", "AskUserQuestion", map[string]any{"questions": []any{map[string]any{
			"question": compatHookQuestion, "header": "Way", "multiSelect": false, "options": []any{
				map[string]any{"label": compatHookLabelOne, "description": compatHookDescription},
				map[string]any{"label": compatHookLabelTwo, "description": "Takes the second way"},
			}}}}),
		compatHookWriteMark: use("toolu_cfc_write", "Write", map[string]any{
			"file_path": filepath.Join(m.dir, compatHookFile), "content": compatHookContent}),
		compatHookSubMark: use("toolu_cfc_agent", "Agent", map[string]any{
			"description": "probe", "prompt": compatHookInnerMark, "subagent_type": "general-purpose"}),
		compatHookInnerMark: use("toolu_cfc_bash", "Bash", map[string]any{
			"command": compatHookCommand, "description": compatHookCommandWhy}),
	}
	// The sub-agent's conversation holds its own mark and not the one that
	// started it; the main one holds both once it has made the call.
	best, at := "", -1
	for _, mark := range []string{compatHookAskMark, compatHookWriteMark, compatHookSubMark} {
		if i := strings.LastIndex(body, mark); i > at {
			best, at = mark, i
		}
	}
	if best == "" && strings.Contains(body, compatHookInnerMark) {
		best = compatHookInnerMark
	}
	call := calls[best]
	if call == nil || strings.Contains(body, fmt.Sprintf(`"tool_use_id":%q`, call["id"])) {
		return nil // nothing asked for, or already answered
	}
	return call
}

func (m compatHookModel) ServeHTTP(w http.ResponseWriter, req *http.Request) {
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
		Model     string `json:"model"`
		Stream    bool   `json:"stream"`
		MaxTokens int    `json:"max_tokens"`
	}
	_ = json.Unmarshal(body, &ask)
	block := map[string]any{"type": "text", "text": "ok"}
	// Title generation and every other small request gets plain text.
	if ask.MaxTokens > 128 {
		if call := m.call(string(body)); call != nil {
			block = call
		}
	}
	compatSay(w, ask.Model, ask.Stream, block)
}

// compatHookTurn is one dialog the probe raised.
type compatHookTurn struct {
	// raised says the dialog stood; shot is the look at it.
	raised bool
	shot   compatShot
	// request is what the PermissionRequest hook was handed, nil when nothing
	// arrived for this tool.
	request *promptevent.HookInput
}

// compatPromptHook is what the probe saw.
type compatPromptHook struct {
	ran bool
	// homeless says why nothing was judged: the session never reached a
	// composer.
	homeless        string
	ask, write, sub compatHookTurn
	// answered is what PostToolUse was handed once the question was answered,
	// and leftOpen whether the question's event survived it.
	answered *promptevent.HookInput
	leftOpen bool
	// submitted says a UserPromptSubmit hook ran.
	submitted bool
}

func (h *compatHarness) addPromptHook(s *compat.Suite) {
	const probe = "prompt.hooks"
	s.Probes = append(s.Probes, compat.Probe{ID: probe, Stage: 2, Needs: []string{"world.up"}, Budget: 2 * time.Minute, Run: h.probePromptHook})
	s.Checks = append(s.Checks, compat.Check{ID: "F-PROMPTHOOK", Probes: []string{probe}, Eval: h.evalPromptHook})
}

// hookCalls are the hook payloads captured so far in dir. A file still being
// written does not parse and is read again later.
func hookCalls(dir string) []promptevent.HookInput {
	files, _ := filepath.Glob(filepath.Join(dir, "call.*"))
	var out []promptevent.HookInput
	for _, f := range files {
		raw, err := os.ReadFile(f)
		var in promptevent.HookInput
		if err == nil && json.Unmarshal(raw, &in) == nil {
			out = append(out, in)
		}
	}
	return out
}

// awaitHookCall waits for a captured call of this event and tool.
func awaitHookCall(ctx context.Context, dir, event, tool string) *promptevent.HookInput {
	deadline := time.Now().Add(compatDialogWait)
	for {
		for _, in := range hookCalls(dir) {
			if in.Event == event && in.Tool == tool {
				return &in
			}
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (h *compatHarness) probePromptHook(ctx context.Context) error {
	r := &h.ev.promptHook
	w := h.world

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("stand-in model endpoint: %w", err)
	}
	srv := &http.Server{Handler: compatHookModel{dir: w.dirs["h"]}, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(l) }()
	defer srv.Close()
	env, err := w.standInHome("hookhome", "h", l.Addr().String())
	if err != nil {
		return err
	}

	calls := filepath.Join(w.scratch, "hookcalls")
	if err := os.MkdirAll(calls, 0o700); err != nil {
		return fmt.Errorf("scratch directory: %w", err)
	}
	capture := fmt.Sprintf(`f=$(mktemp %s) && cat > "$f"; exit 0`, shQuote(filepath.Join(calls, "call.XXXXXX")))
	hooks := promptHooks("unused", calls)
	for i := range hooks {
		hooks[i].command = capture
	}
	settings, err := withHooks(nil, hooks)
	if err != nil {
		return err
	}
	w.extraArgs[w.label+"-hook"] = []string{"--settings", string(settings)}

	ref, err := w.createEnv(ctx, "hook", "h", env, func(sp *fleet.SessionSpec) {
		sp.PermissionMode = string(fleet.PermissionModeDefault)
	})
	if err != nil {
		return fmt.Errorf("creating the prompt-hook session: %w", err)
	}
	r.ran = true
	if shot, ok := w.waitShot(ctx, ref, compatBootWait, compatReady); !ok {
		p, _ := shot.prompt()
		r.homeless = "the session showed " + describePrompt(p) + " instead of a composer"
		return nil
	}
	row, ok := w.paneOf(ctx, ref)
	if !ok {
		return errors.New("the prompt-hook session is gone")
	}
	keys := func(args ...string) error {
		out, err := w.tmux(ctx, append([]string{"send-keys", "-t", row.paneID}, args...)...)
		if err != nil {
			return fmt.Errorf("sending keys: %v: %s", err, strings.TrimSpace(out))
		}
		return nil
	}
	// Idle, not only a composer: one is drawn under a turn that still runs, and
	// keys typed then can be lost to the dialog that is closing.
	composer := func() bool {
		_, ok := w.waitShot(ctx, ref, compatDialogWait, func(s compatShot) bool {
			p, _ := s.prompt()
			return p == nil && compatReady(s) && s.state.Status == fleet.StatusIdle
		})
		return ok
	}
	raise := func(t *compatHookTurn, mark, tool string) error {
		if err := keys("-l", mark); err != nil {
			return err
		}
		if err := keys("C-m"); err != nil {
			return err
		}
		t.shot, t.raised = w.waitShot(ctx, ref, compatDialogWait, func(s compatShot) bool {
			p, _ := s.prompt()
			return p != nil
		})
		// Looked for even when no dialog was read: a hook that ran says the
		// call was made.
		t.request = awaitHookCall(ctx, calls, promptevent.EventPermissionRequest, tool)
		// A dialog that has just been painted can lose the first key sent to it
		// (measured: an answer sent at once left the question standing).
		select {
		case <-time.After(compatHookKeyWait):
		case <-ctx.Done():
			return ctx.Err()
		}
		return nil
	}

	if err := raise(&r.ask, compatHookAskMark, "AskUserQuestion"); err != nil {
		return err
	}
	if !r.ask.raised {
		return nil // evidence: the check says what it saw
	}
	spool := promptevent.Spool{Dir: filepath.Join(w.scratch, "hookspool")}
	if err := os.MkdirAll(spool.Dir, 0o700); err != nil {
		return err
	}
	if r.ask.request != nil {
		if err := spool.Hook(*r.ask.request, time.Now()); err != nil {
			return err
		}
	}
	if err := keys("C-m"); err != nil { // the first option
		return err
	}
	if !composer() {
		return nil
	}
	if r.answered = awaitHookCall(ctx, calls, promptevent.EventPostToolUse, "AskUserQuestion"); r.answered != nil {
		if err := spool.Hook(*r.answered, time.Now()); err != nil {
			return err
		}
		open, err := spool.Open()
		if err != nil {
			return err
		}
		r.leftOpen = len(open) > 0
	}

	if err := raise(&r.write, compatHookWriteMark, "Write"); err != nil {
		return err
	}
	if !r.write.raised {
		return nil
	}
	if err := keys("Escape"); err != nil {
		return err
	}
	if !composer() {
		return nil
	}
	if err := raise(&r.sub, compatHookSubMark, "Bash"); err != nil {
		return err
	}
	for _, in := range hookCalls(calls) {
		r.submitted = r.submitted || in.Event == promptevent.EventUserPromptSubmit
	}
	return nil
}

// filledFrom is the dialog of t filled in from its own payload, by the code that
// does it in service.
func filledFrom(t compatHookTurn) (*fleet.SessionPrompt, bool) {
	p, _ := readPrompt(t.shot.sc)
	if p == nil || t.request == nil {
		return nil, false
	}
	out, _, ok := promptevent.Apply(p, []promptevent.Event{{Tool: t.request.Tool, Input: t.request.Input, Agent: t.request.Agent}})
	return out, ok
}

func (h *compatHarness) evalPromptHook() compat.Verdict {
	r := &h.ev.promptHook
	switch {
	case !r.ran:
		return compat.Errored("the prompt-hook session was never started")
	case r.homeless != "":
		return compat.Errored(r.homeless)
	}
	for _, t := range []struct {
		name string
		turn compatHookTurn
	}{{"question", r.ask}, {"new file", r.write}, {"sub-agent's command", r.sub}} {
		if !t.turn.raised {
			p, _ := t.turn.shot.prompt()
			return compat.Failed(fmt.Sprintf("the %s dialog never stood (%s), so what its hook is handed could not be read", t.name, describePrompt(p)))
		}
		if t.turn.request == nil {
			return compat.Failed(fmt.Sprintf("no PermissionRequest hook was handed the %s under the event and tool names this driver reads: its dialog is read from the screen alone", t.name))
		}
	}

	if _, ok := filledFrom(r.ask); !ok {
		return compat.Failed("the question's hook input no longer matches its own dialog (tool_input.questions[].question, .options[].label): it is read from the screen alone")
	}
	// Read off the input itself: the screen shows the description too, so the
	// filled prompt would not say it was gone.
	var asked struct {
		Questions []struct {
			MultiSelect *bool `json:"multiSelect"`
			Options     []struct {
				Description string `json:"description"`
			} `json:"options"`
		} `json:"questions"`
	}
	_ = json.Unmarshal(r.ask.request.Input, &asked)
	if len(asked.Questions) != 1 || len(asked.Questions[0].Options) == 0 || asked.Questions[0].Options[0].Description != compatHookDescription {
		return compat.Failed("the question's hook input no longer carries tool_input.questions[].options[].description")
	}
	if asked.Questions[0].MultiSelect == nil {
		return compat.Failed("the question's hook input no longer carries tool_input.questions[].multiSelect")
	}
	var file struct {
		Path    string `json:"file_path"`
		Content string `json:"content"`
	}
	_ = json.Unmarshal(r.write.request.Input, &file)
	if filepath.Base(file.Path) != compatHookFile || file.Content != compatHookContent {
		return compat.Failed("the new file's hook input no longer carries tool_input.file_path and .content")
	}
	var command struct {
		Command     string `json:"command"`
		Description string `json:"description"`
	}
	_ = json.Unmarshal(r.sub.request.Input, &command)
	if command.Command != compatHookCommand || command.Description != compatHookCommandWhy {
		return compat.Failed("the command's hook input no longer carries tool_input.command and .description")
	}
	if r.sub.request.Agent == "" {
		return compat.Failed("a sub-agent's permission request no longer carries agent_id, so the end of the main turn would drop a prompt that is still open")
	}
	if _, ok := filledFrom(r.sub); !ok {
		return compat.Failed("the command's hook input no longer matches its own dialog: it is read from the screen alone")
	}
	switch {
	case r.answered == nil:
		return compat.Failed("no PostToolUse hook was handed the answered question: its event would stay open until the next prompt")
	case r.leftOpen:
		return compat.Failed("what PostToolUse was handed does not hold the request's input, so an answered question's event stays open")
	case !r.submitted:
		return compat.Failed("no UserPromptSubmit hook ran: a refused dialog's event would never be dropped")
	}
	return compat.Passed("a question, a new file and a sub-agent's command each reached PermissionRequest as this driver reads them, matched their dialogs, and the answered question's event was dropped on PostToolUse")
}
