//go:build !windows

package acp

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/guardfiles"
	"github.com/futurelastic/muster/internal/keeper"
	"github.com/futurelastic/muster/internal/refresh"
	"github.com/futurelastic/muster/internal/sandbox"
)

// The stand-in agent: this test binary, started under standInName from a folder a
// test made. Its messages have the shape the measured release wrote (1.19.6), and
// it does with the guard what that release does: it loads what the session's
// configuration names, and says nothing when a plugin does not load. A real
// process, so what a test says about processes, environment and files is about
// real ones.

const standInName = "agent-standin"

// What a test writes into a plugin file to choose how it behaves when loaded.
const (
	guardPlugin    = `export default async () => ({"tool.execute.before": async () => {}})`
	brokenPlugin   = `export default async () => { BROKEN`
	watcherPlugin  = `export default async () => ({"tool.execute.after": async () => {}})`
	brokenPluginIs = "BROKEN"
)

// script is what a stand-in does, read from script.json beside it.
type script struct {
	// Version is what `--version` prints and, unless Says is set, what the
	// handshake says.
	Version, Says string
	Name          string
	Protocol      int
	// VersionFails ends `--version` with an error.
	VersionFails bool
	// ExitAt ends the agent when this method arrives, MuteAt never answers it and
	// RefuseAt answers it with an error.
	ExitAt, MuteAt, RefuseAt string
	// StaleReceipt writes another start's nonce.
	StaleReceipt bool
	// NoClose does not declare session/close; Stubborn stays when its input closes.
	NoClose, Stubborn bool
	// NoResume does not declare session/resume, NoLoad no session/load, and NoHTTP
	// no tool server over HTTP.
	NoResume, NoLoad, NoHTTP bool
	// Offers is what a new session offers, in place of the stand-in's own.
	Offers []any
	// Into is where the stand-in writes what it saw, "" for its own folder. A
	// sandboxed one is granted it.
	Into string
	// Probe has each start try what a session must not reach.
	Probe bool
	// Levels are the effort levels of a model, listed only while it is chosen, as
	// the measured release does.
	Levels map[string][]string
	// SwitchFails answers session/set_config_option of this option with an error,
	// SwitchMute never answers it, and SwitchIgnores answers it and changes
	// nothing. Each is read anew at each request.
	SwitchFails, SwitchMute, SwitchIgnores string
}

// The words of a prompt that say what the stand-in does with its turn. "WAIT x"
// answers once the file release-x is beside it.
const (
	sayWait   = "WAIT"   // answer once released
	sayAsk    = "ASK"    // ask for permission first
	sayAskTwo = "ASK2"   // ask for permission of two calls at once
	sayHang   = "HANG"   // never answer, until cancelled
	sayDeaf   = "DEAF"   // never answer, cancelled or not
	sayRecall = "RECALL" // answer with every prompt of the conversation
	sayFail   = "FAIL"   // answer with an error
	sayDie    = "DIE"    // end during the turn
	sayTool   = "TOOL"   // call the messaging tool
	sayBig    = "BIG"    // report a context of bigContext tokens

	// What a turn holds, for the record.
	saySpeak = "SPEAK" // a thought, messages in pieces, a call, a plan
	sayWhole = "WHOLE" // whole messages, as an agent with no deltas sends them
	sayLong  = "LONG"  // one 204 KiB message in many pieces, after a prefix of 0..3 bytes
	sayOpen  = "OPEN"  // a call that the turn ends before
	sayLimit = "LIMIT" // end at the model's limit of output
)

const bigContext = 4321

// started is one start of the agent, as it saw itself.
type started struct {
	Args   []string
	Env    []string
	Cwd    string
	Config map[string]any
	// Reached is what of its session's folder and the service's it could get at.
	Reached []string
}

func TestMain(m *testing.M) {
	if filepath.Base(os.Args[0]) == standInName {
		standIn()
		leave()
	}
	// The service's binary is also its keeper. syscall.Exit, because a race binary
	// waits a second in os.Exit.
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case keeper.KeeperArg:
			syscall.Exit(keeper.KeeperMain(os.Stdin, os.Stdout))
		case keeper.KeeperExecArg:
			syscall.Exit(keeper.ExecMain())
		case sandbox.LauncherArg:
			syscall.Exit(sandbox.LauncherMain(os.Args[2:]))
		}
	}
	sandbox.SetLauncher(sandbox.SelfLauncher())
	os.Exit(m.Run())
}

// leave ends a stand-in at once: a binary built with the race detector waits a
// second before an ordinary exit.
func leave() { _ = syscall.Kill(os.Getpid(), syscall.SIGKILL) }

func appendLine(path string, v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		return
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(raw, '\n'))
}

func standIn() {
	dir := filepath.Dir(os.Args[0])
	var sc script
	raw, _ := os.ReadFile(filepath.Join(dir, "script.json"))
	_ = json.Unmarshal(raw, &sc)
	if sc.Version == "" {
		sc.Version = "1.19.6"
	}
	if sc.Says == "" {
		sc.Says = sc.Version
	}
	if sc.Name == "" {
		sc.Name = "OpenCode"
	}
	if sc.Protocol == 0 {
		sc.Protocol = 1
	}
	if len(os.Args) == 2 && os.Args[1] == "--version" {
		if sc.VersionFails {
			syscall.Exit(1)
		}
		fmt.Println(sc.Version)
		_ = os.Stdout.Sync()
		syscall.Exit(0)
	}

	into := dir
	if sc.Into != "" {
		into = sc.Into
	}
	start := started{Args: os.Args[1:], Env: os.Environ()}
	if sc.Probe {
		start.Reached = reach()
	}
	start.Cwd, _ = os.Getwd()
	configDir := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "opencode")
	cfg, _ := os.ReadFile(filepath.Join(configDir, "opencode.json"))
	_ = json.Unmarshal(cfg, &start.Config)
	appendLine(filepath.Join(into, "starts"), start)

	a := &agentStandIn{dir: into, own: dir, sc: sc, config: start.Config, out: json.NewEncoder(os.Stdout)}
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(nil, 1<<20)
	for in.Scan() {
		appendLine(filepath.Join(into, "messages"), json.RawMessage(in.Bytes()))
		var m standInMessage
		if json.Unmarshal(in.Bytes(), &m) == nil {
			a.take(m)
		}
	}
	if sc.Stubborn {
		time.Sleep(time.Hour)
	}
}

// reach tries, as a tool of the session would, the guard, the journal's folder and
// the keeper's socket of its own session, and says which it got at. The session's
// folder is two above its HOME, and the state directory four above that.
func reach() (got []string) {
	dir := filepath.Dir(filepath.Dir(os.Getenv("HOME")))
	if f, err := os.OpenFile(filepath.Join(dir, guardName, loaderName), os.O_WRONLY, 0); err == nil {
		_ = f.Close()
		got = append(got, "guard")
	}
	mine := filepath.Join(dir, keeperName, "from-inside")
	if err := os.WriteFile(mine, nil, 0o600); err == nil {
		_ = os.Remove(mine)
		got = append(got, "journal")
	}
	state := filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(dir))))
	if c, err := net.Dial("unix", keeper.SocketPath(state, filepath.Join(dir, keeperName))); err == nil {
		_ = c.Close()
		got = append(got, "socket")
	}
	return got
}

type standInMessage struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params map[string]any  `json:"params"`
	Result map[string]any  `json:"result"`
	Error  *rpcError       `json:"error"`
}

type agentStandIn struct {
	dir string
	// own is the stand-in's own folder, where its script is. dir is another one
	// for a sandboxed start.
	own    string
	sc     script
	config map[string]any

	mu  sync.Mutex
	out *json.Encoder
	// turn is the prompt in flight, tools the tool servers of the session.
	turn  *standInTurn
	tools []string
	// model and effort are what the session has now. Neither outlives the process:
	// a resume answers with the default again (measured).
	model, effort string
}

type standInTurn struct {
	cancelled chan struct{} // closed by session/cancel
	answered  chan string   // hears the answers to requests for permission
}

var standInModels = []string{"a/one", "a/two"}

// options is what the session offers: the model, and the effort levels where the
// chosen model has any.
func (a *agentStandIn) options() []any {
	out := modelOption(a.model)
	levels := a.sc.Levels[a.model]
	if len(levels) == 0 {
		return out
	}
	choices := []any{}
	for _, l := range levels {
		choices = append(choices, map[string]any{"value": l, "name": l})
	}
	return append(out, map[string]any{"id": "effort", "name": "Effort", "category": "thought_level", "type": "select",
		"currentValue": a.effort, "options": choices})
}

// choose sets the model, which starts at its first effort level.
func (a *agentStandIn) choose(model string) {
	a.model, a.effort = model, ""
	if levels := a.sc.Levels[model]; len(levels) > 0 {
		a.effort = levels[0]
	}
}

func modelOption(current string) []any {
	choices := []any{}
	for _, m := range standInModels {
		choices = append(choices, map[string]any{"value": m, "name": m})
	}
	return []any{map[string]any{"id": "model", "name": "Model", "category": "model", "type": "select",
		"currentValue": current, "options": choices}}
}

func (a *agentStandIn) send(m map[string]any) {
	m["jsonrpc"] = "2.0"
	a.mu.Lock()
	defer a.mu.Unlock()
	_ = a.out.Encode(m)
}

func (a *agentStandIn) reply(id json.RawMessage, result any) {
	a.send(map[string]any{"id": id, "result": result})
}

func (a *agentStandIn) refuse(id json.RawMessage, code int, text string) {
	a.send(map[string]any{"id": id, "error": map[string]any{"code": code, "message": text}})
}

func (a *agentStandIn) update(sessionID string, update map[string]any) {
	a.send(map[string]any{"method": "session/update", "params": map[string]any{"sessionId": sessionID, "update": update}})
}

func (a *agentStandIn) chunk(sessionID, kind, text string) {
	a.update(sessionID, map[string]any{"sessionUpdate": kind, "content": map[string]any{"type": "text", "text": text}})
}

// conversation is the file of a session's prompts, which outlives the process as
// the agent's own store does.
func (a *agentStandIn) conversation(sessionID string) string {
	return filepath.Join(a.dir, "conversation-"+filepath.Base(sessionID))
}

// open takes the session's tool servers and loads its guard.
func (a *agentStandIn) open(m standInMessage) {
	loadGuard(a.config, a.sc.StaleReceipt)
	servers, _ := m.Params["mcpServers"].([]any)
	a.tools = nil
	for _, server := range servers {
		if s, ok := server.(map[string]any); ok {
			name, _ := s["name"].(string)
			a.tools = append(a.tools, name)
		}
	}
}

func (a *agentStandIn) take(m standInMessage) {
	sc := a.sc
	if m.Method != "" {
		switch m.Method {
		case sc.ExitAt:
			leave()
		case sc.MuteAt:
			return
		case sc.RefuseAt:
			a.refuse(m.ID, -32602, "refused: /some/private/path")
			return
		}
	}
	sessionID, _ := m.Params["sessionId"].(string)
	switch m.Method {
	case "": // an answer to a request of the stand-in's
		outcome, _ := m.Result["outcome"].(map[string]any)
		word, _ := outcome["outcome"].(string)
		if chosen, _ := outcome["optionId"].(string); chosen != "" {
			word += " " + chosen
		}
		a.mu.Lock()
		turn := a.turn
		a.mu.Unlock()
		if turn != nil && word != "" {
			turn.answered <- word
		}
	case "initialize":
		caps := map[string]any{}
		if !sc.NoClose {
			caps["close"] = map[string]any{}
		}
		if !sc.NoResume {
			caps["resume"] = map[string]any{}
		}
		a.reply(m.ID, map[string]any{"protocolVersion": sc.Protocol,
			"agentCapabilities": map[string]any{"loadSession": !sc.NoLoad, "sessionCapabilities": caps,
				"mcpCapabilities": map[string]any{"http": !sc.NoHTTP, "sse": true}},
			"agentInfo": map[string]any{"name": sc.Name, "version": sc.Says}})
	case "session/new":
		id := make([]byte, 12)
		_, _ = rand.Read(id)
		sessionID = "ses_" + hex.EncodeToString(id)
		a.open(m)
		_ = os.WriteFile(a.conversation(sessionID), nil, 0o600)
		// A request of its own, which the driver offers nothing for.
		a.send(map[string]any{"id": 7, "method": "fs/read_text_file",
			"params": map[string]any{"sessionId": sessionID, "path": "x"}})
		a.choose(standInModels[0])
		offers := a.options()
		if sc.Offers != nil {
			offers = sc.Offers
		}
		a.reply(m.ID, map[string]any{"sessionId": sessionID, "configOptions": offers})
		a.update(sessionID, map[string]any{"sessionUpdate": "available_commands_update"})
	case "session/resume", "session/load":
		said, err := os.ReadFile(a.conversation(sessionID))
		if err != nil {
			a.refuse(m.ID, -32603, "Internal error: no such session")
			return
		}
		a.open(m)
		if m.Method == "session/load" {
			for _, line := range strings.Split(strings.TrimSpace(string(said)), "\n") {
				a.chunk(sessionID, "user_message_chunk", line)
				a.chunk(sessionID, "agent_message_chunk", "done")
			}
			// Of the conversation replayed, so it says nothing of the context now.
			a.update(sessionID, map[string]any{"sessionUpdate": "usage_update", "used": 999999, "size": 100000})
		}
		a.choose(standInModels[0])
		a.reply(m.ID, map[string]any{"configOptions": a.options()})
	case "session/set_config_option":
		value, _ := m.Params["value"].(string)
		option, _ := m.Params["configId"].(string)
		var now script
		raw, _ := os.ReadFile(filepath.Join(a.own, "script.json"))
		_ = json.Unmarshal(raw, &now)
		switch {
		case now.SwitchMute == option:
		case now.SwitchIgnores == option:
			a.reply(m.ID, map[string]any{"configOptions": a.options()})
		case now.SwitchFails == option:
			a.refuse(m.ID, -32603, "Internal error: not now /some/private/path")
		case option == "model" && slices.Contains(standInModels, value):
			a.choose(value)
			a.reply(m.ID, map[string]any{"configOptions": a.options()})
		case option == "effort" && slices.Contains(sc.Levels[a.model], value):
			a.effort = value
			a.reply(m.ID, map[string]any{"configOptions": a.options()})
		default:
			a.refuse(m.ID, -32602, "Invalid params: "+option+" not found: "+value)
		}
	case "session/prompt":
		var text string
		if blocks, ok := m.Params["prompt"].([]any); ok && len(blocks) == 1 {
			block, _ := blocks[0].(map[string]any)
			text, _ = block["text"].(string)
		}
		a.mu.Lock()
		if a.turn != nil {
			a.mu.Unlock()
			appendLine(filepath.Join(a.dir, "violations"), text)
			a.refuse(m.ID, -32603, "a prompt is in flight")
			return
		}
		turn := &standInTurn{cancelled: make(chan struct{}), answered: make(chan string, 8)}
		a.turn = turn
		a.mu.Unlock()
		go a.run(turn, m.ID, sessionID, text)
	case "session/cancel":
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.turn != nil {
			select {
			case <-a.turn.cancelled:
			default:
				close(a.turn.cancelled)
			}
		}
	case "session/close":
		a.reply(m.ID, map[string]any{})
	}
}

// piece is one piece of a message with an id.
func (a *agentStandIn) piece(sessionID, kind, id, text string) {
	a.update(sessionID, map[string]any{"sessionUpdate": kind, "messageId": id, "content": map[string]any{"type": "text", "text": text}})
}

// speak has the shape of a turn of the measured release: pieces with ids, a call
// that says it waits before it says what it was given, and a plan.
func (a *agentStandIn) speak(sessionID string) {
	a.piece(sessionID, "agent_thought_chunk", "th1", "thinking ")
	a.piece(sessionID, "agent_thought_chunk", "th1", "hard.")
	a.piece(sessionID, "agent_message_chunk", "m1", "Hello ")
	// A field the protocol does not have here must not cost the piece.
	a.send(map[string]any{"method": "session/update", "params": map[string]any{"sessionId": sessionID, "prompt": "?",
		"update": map[string]any{"sessionUpdate": "agent_message_chunk", "messageId": "m1", "content": map[string]any{"type": "text", "text": "there."}}}})
	// A piece of the user's is the agent's echo, and not the record's.
	a.piece(sessionID, "user_message_chunk", "u1", "echo")
	a.update(sessionID, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "t3", "title": "bash", "kind": "execute",
		"status": "pending", "rawInput": map[string]any{"cwd": "/x"}})
	a.update(sessionID, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "t3", "title": "echo out",
		"status": "in_progress", "rawInput": map[string]any{"command": "echo out"}})
	a.update(sessionID, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "t3", "title": "echo out", "status": "completed",
		"content": []any{map[string]any{"type": "content", "content": map[string]any{"type": "text", "text": "out"}}}})
	a.update(sessionID, map[string]any{"sessionUpdate": "plan", "entries": []any{
		map[string]any{"content": "look", "status": "completed"}, map[string]any{"content": "tell", "status": "pending"}}})
}

// run is one turn.
func (a *agentStandIn) run(turn *standInTurn, id json.RawMessage, sessionID, text string) {
	// The turn is over before its answer is written, so that the prompt which
	// follows the answer finds none in flight.
	end := func(stop string) {
		a.mu.Lock()
		a.turn = nil
		a.mu.Unlock()
		a.reply(id, map[string]any{"stopReason": stop})
	}
	if f, err := os.OpenFile(a.conversation(sessionID), os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
		_, _ = f.WriteString(strings.ReplaceAll(text, "\n", " ") + "\n")
		_ = f.Close()
	}
	words := strings.Fields(text)
	says := func(word string) bool { return slices.Contains(words, word) }
	answer := "done"
	switch {
	case says(saySpeak):
		a.speak(sessionID)
	case says(sayWhole):
		a.piece(sessionID, "agent_message_chunk", "w1", "the first whole one")
		a.piece(sessionID, "agent_message_chunk", "w2", "the second whole one")
		a.update(sessionID, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "t4", "title": "read", "status": "completed",
			"rawInput": map[string]any{"filePath": "a"},
			"content":  []any{map[string]any{"type": "content", "content": map[string]any{"type": "text", "text": "alpha"}}}})
	case says(sayLong):
		prefix := 0
		for i, w := range words {
			if w == sayLong && i+1 < len(words) {
				prefix, _ = strconv.Atoi(words[i+1])
			}
		}
		whole := strings.Repeat("a", prefix) + strings.Repeat("😀", 52_000) + "·tail-visible"
		runes := []rune(whole)
		for i := 0; i < len(runes); i += 3000 {
			a.piece(sessionID, "agent_message_chunk", "long1", string(runes[i:min(i+3000, len(runes))]))
		}
		end("end_turn")
		return
	case says(sayOpen):
		a.update(sessionID, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "t5", "title": "bash", "status": "in_progress",
			"rawInput": map[string]any{"command": "sleep"}})
	case says(sayLimit):
		a.chunk(sessionID, "agent_message_chunk", "cut off")
		end("max_tokens")
		return
	case says(sayDie):
		leave()
	case says(sayFail):
		a.mu.Lock()
		a.turn = nil
		a.mu.Unlock()
		a.refuse(id, -32603, "Internal error: the provider said no /some/private/path")
		return
	case says(sayHang):
		<-turn.cancelled
		end("cancelled")
		return
	case says(sayDeaf):
		return
	case says(sayAsk), says(sayAskTwo):
		calls := []string{"t1"}
		if says(sayAskTwo) {
			calls = []string{"t1", "t3"}
		}
		for n, call := range calls {
			// The call is told of first, and the request names it only.
			a.update(sessionID, map[string]any{"sessionUpdate": "tool_call", "toolCallId": call, "title": "bash",
				"kind": "execute", "status": "pending", "rawInput": map[string]any{"command": "make " + call}})
			a.send(map[string]any{"id": n, "method": requestPermission, "params": map[string]any{"sessionId": sessionID,
				"toolCall": map[string]any{"toolCallId": call},
				"options": []any{map[string]any{"optionId": "once", "name": "Allow once", "kind": "allow_once"},
					map[string]any{"optionId": "reject", "name": "Reject", "kind": "reject_once"}}}})
		}
		// A cancel alone leaves the agent waiting for these answers.
		cancelled := false
		var outcomes []string
		for range calls {
			got := <-turn.answered
			appendLine(filepath.Join(a.dir, "answers"), got)
			cancelled = cancelled || got == "cancelled"
			outcomes = append(outcomes, got)
		}
		if cancelled {
			end("cancelled")
			return
		}
		// What became of each call, in the order the answers came: the calls are
		// asked about one at a time, the first of them first.
		for n, got := range outcomes {
			status := "completed"
			if got != "selected once" {
				status = "failed"
			}
			a.update(sessionID, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": calls[n], "status": status,
				"content": []any{map[string]any{"type": "content", "content": map[string]any{"type": "text", "text": status + " " + calls[n]}}}})
		}
	case says(sayWait):
		release := filepath.Join(a.dir, "release-"+words[slices.Index(words, sayWait)+1])
		for {
			if _, err := os.Stat(release); err == nil {
				break
			}
			select {
			case <-turn.cancelled:
				end("cancelled")
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	case says(sayRecall):
		said, _ := os.ReadFile(a.conversation(sessionID))
		answer = string(said)
	}
	if says(sayTool) && len(a.tools) > 0 {
		a.update(sessionID, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "t2", "title": a.tools[0] + "_list_sessions"})
	}
	a.chunk(sessionID, "agent_message_chunk", answer)
	used := 1000
	if says(sayBig) {
		used = bigContext
	}
	a.update(sessionID, map[string]any{"sessionUpdate": "usage_update", "used": used, "size": 100000})
	end("end_turn")
}

var (
	loaderImport  = regexp.MustCompile(`(?m)^import \* as plugin from ("(?:[^"\\]|\\.)*");$`)
	loaderReceipt = regexp.MustCompile(`writeFileSync\(("(?:[^"\\]|\\.)*"), ("(?:[^"\\]|\\.)*") \+ `)
)

// loadGuard does with the configured plugins what the agent does: each is loaded,
// and one that does not load is left out without a word. The loader the service
// wrote is read for the plugin it imports and the receipt it writes.
func loadGuard(config map[string]any, stale bool) {
	plugins, _ := config["plugin"].([]any)
	for _, p := range plugins {
		text := func(address string) string {
			u, err := url.Parse(address)
			if err != nil {
				return ""
			}
			raw, _ := os.ReadFile(u.Path)
			return string(raw)
		}
		address, _ := p.(string)
		loader := text(address)
		imported, receipt := loaderImport.FindStringSubmatch(loader), loaderReceipt.FindStringSubmatch(loader)
		if imported == nil || receipt == nil {
			continue
		}
		var module, path, nonce string
		if json.Unmarshal([]byte(imported[1]), &module) != nil || json.Unmarshal([]byte(receipt[1]), &path) != nil ||
			json.Unmarshal([]byte(receipt[2]), &nonce) != nil {
			continue
		}
		plugin := text(module)
		if plugin == "" || strings.Contains(plugin, brokenPluginIs) {
			continue
		}
		if stale {
			nonce = strings.Repeat("0", len(nonce))
		}
		said := " no-guard"
		if strings.Contains(plugin, "tool.execute.before") {
			said = " guard"
		}
		_ = os.WriteFile(path, []byte(nonce+said), 0o600)
	}
}

// rig is one test's machine: the agent's folder, the service's state directory and
// the operator's guard.
type rig struct {
	t                 *testing.T
	agent, state, own string
	log               *strings.Builder
	logMu             chan struct{}
	// into is where the stand-in writes what it saw.
	into string
}

func newRig(t *testing.T) *rig {
	t.Helper()
	r := &rig{t: t, agent: resolved(t, t.TempDir()), state: resolved(t, t.TempDir()), own: resolved(t, t.TempDir()),
		log: &strings.Builder{}, logMu: make(chan struct{}, 1)}
	r.into = r.agent
	self, err := os.Executable()
	must(t, err)
	must(t, os.Symlink(self, r.binary()))
	r.plugin(guardPlugin)
	return r
}

func resolved(t *testing.T, dir string) string {
	t.Helper()
	got, err := filepath.EvalSymlinks(dir)
	must(t, err)
	return got
}

func (r *rig) binary() string { return filepath.Join(r.agent, standInName) }

func (r *rig) guard() guardfiles.Set {
	return guardfiles.Set{Program: filepath.Join(r.own, "guard.js"), Files: []string{filepath.Join(r.own, "rules")}}
}

func (r *rig) plugin(source string) {
	r.t.Helper()
	g := r.guard()
	must(r.t, os.WriteFile(g.Program, []byte(source), 0o600))
	must(r.t, os.WriteFile(g.Files[0], []byte("DENYME"), 0o600))
}

func (r *rig) script(sc script) {
	r.t.Helper()
	raw, err := json.Marshal(sc)
	must(r.t, err)
	must(r.t, os.WriteFile(filepath.Join(r.agent, "script.json"), raw, 0o600))
}

// The stand-in is another process, so a file it appends to can be read between
// its creation and its first line, or part-way through a line.
func TestLines_ReadWhileBeingWritten(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages")
	for written, want := range map[string]int{"": 0, `"one`: 0, "\"one\"\n": 1, "\"one\"\n\"tw": 1} {
		must(t, os.WriteFile(path, []byte(written), 0o600))
		if got := lines[string](t, path); len(got) != want {
			t.Errorf("%q reads as %d lines, want %d", written, len(got), want)
		}
	}
}

func lines[T any](t *testing.T, path string) []T {
	t.Helper()
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	must(t, err)
	var out []T
	// What follows the last newline is a line still being written.
	whole := strings.Split(string(raw), "\n")
	for _, line := range whole[:len(whole)-1] {
		var v T
		must(t, json.Unmarshal([]byte(line), &v))
		out = append(out, v)
	}
	return out
}

func (r *rig) starts() []started { return lines[started](r.t, filepath.Join(r.into, "starts")) }

// got are the messages the agent was sent, as it read them.
func (r *rig) got() []map[string]any {
	return lines[map[string]any](r.t, filepath.Join(r.into, "messages"))
}

// prompts are the texts the agent was given, in order.
func (r *rig) prompts() (out []string) {
	for _, m := range r.got() {
		if m["method"] == "session/prompt" {
			params, _ := m["params"].(map[string]any)
			blocks, _ := params["prompt"].([]any)
			block, _ := blocks[0].(map[string]any)
			text, _ := block["text"].(string)
			out = append(out, text)
		}
	}
	return out
}

// release lets the turn waiting for name be answered.
func (r *rig) release(name string) {
	r.t.Helper()
	must(r.t, os.WriteFile(filepath.Join(r.into, "release-"+name), nil, 0o600))
}

// answers are the answers to the agent's requests for permission, in order.
func (r *rig) answers() []string {
	return lines[string](r.t, filepath.Join(r.into, "answers"))
}

// onePromptAtATime fails the test if the agent was given a second prompt while
// one was in flight.
func (r *rig) onePromptAtATime() {
	r.t.Helper()
	if got := lines[string](r.t, filepath.Join(r.into, "violations")); len(got) != 0 {
		r.t.Errorf("the agent held two prompts at once: %q came while another was in flight", got)
	}
}

func (r *rig) methods() (out []string) {
	for _, m := range r.got() {
		if method, ok := m["method"].(string); ok {
			out = append(out, method)
		}
	}
	return out
}

func quick() limits {
	return limits{version: 20 * time.Second, start: 10 * time.Second, receipt: 300 * time.Millisecond,
		closeAsk: 2 * time.Second, relink: 50 * time.Millisecond, confirm: 5 * time.Second, settle: time.Second,
		retry: []time.Duration{0, 20 * time.Millisecond, 40 * time.Millisecond}, steady: 30 * time.Second,
		list: refresh.Daily()}
}

func (r *rig) config() Config {
	l := quick()
	return Config{Machine: "testbox", Runtime: fleet.RuntimeId("agent"), Profile: ProfileOpencode, Binary: r.binary(),
		Guard: r.guard(), StateDir: r.state, limits: &l, Logf: func(format string, args ...any) {
			r.logMu <- struct{}{}
			defer func() { <-r.logMu }()
			fmt.Fprintf(r.log, format+"\n", args...)
		}}
}

func (r *rig) logged() string {
	r.logMu <- struct{}{}
	defer func() { <-r.logMu }()
	return r.log.String()
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
