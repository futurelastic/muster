//go:build !windows

package codex

import (
	"bufio"
	"cmp"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// The stand-in server in a session: one thread, and the threads of its sub-agents, whose
// turns a message asks for (saySub…). The thread's own turns run the hooks it was given
// and ask no model: what a message says is what the model does (say…). Where the settings
// name a model's address it is asked (standin_model_test.go). What it does with a hook, with
// a project's own configuration and with the settings is what release 0.180.0 was seen to
// do (#804, #900, #901, #907), or does in its source.

type standInThreads struct {
	sc  script
	out func(format string, args ...any)

	id, cwd, policy, rollout string

	mu       sync.Mutex
	turns    int
	turn     *standInTurn // the running one
	ran      int
	commands []*standInCommand
	subs     []*standInSub
	asked    int // the server counts its requests from 0, in each process
	answers  map[string]*standInAsk

	// local are the tool servers of this thread that are programs of their own.
	local map[string]*standInLocal
	// elicitTurn is the turn a server's own request is made in during a call.
	elicitTurn string

	// What a turn named last, what the thread was started with, and what a stand-in with a
	// model has counted.
	picked, effort, developer string
	totals                    map[string]tokens
	spawned                   int
	// signOut forgets who is signed in.
	signOut func()

	config struct {
		Hooks map[string][]struct {
			Matcher string `json:"matcher"`
			Hooks   []struct {
				Command, OnFailure string
				Timeout            int
			} `json:"hooks"`
		} `json:"hooks"`
		BypassHookTrust bool `json:"bypass_hook_trust"`
		ShellPolicy     struct {
			Set map[string]string `json:"set"`
		} `json:"shell_environment_policy"`
		Servers map[string]standInServer `json:"mcp_servers"`
	}
}

// toolEnv is the server's environment with what the thread's settings put in it.
func (s *standInThreads) toolEnv() []string {
	env := os.Environ()
	for _, set := range []map[string]string{settingsEnv(), s.config.ShellPolicy.Set} { // the last one counts
		for k, v := range set {
			env = append(env, k+"="+v)
		}
	}
	return env
}

// hookCommand is a hook's command as the server starts it.
func (s *standInThreads) hookCommand(command string) *exec.Cmd {
	shell, flag := s.sc.HookShell, "-c"
	if shell == "" {
		shell = accountShell()
	}
	if s.sc.HookLogin {
		flag = "-lc"
	}
	cmd := exec.Command(shell, flag, command)
	cmd.Dir = s.cwd
	if s.sc.PolicyReachesHooks {
		cmd.Env = s.toolEnv()
	}
	if s.sc.Breaks == breaksHome {
		cmd.Env = append(os.Environ(), "HOME="+s.config.ShellPolicy.Set["HOME"])
	}
	return cmd
}

// accountShell is the shell the system has for this account. macOS keeps it where a
// confined process does not reach, and gives every new account zsh.
func accountShell() string {
	if runtime.GOOS == "darwin" {
		return "/bin/zsh"
	}
	raw, _ := os.ReadFile("/etc/passwd")
	for _, line := range strings.Split(string(raw), "\n") {
		if f := strings.Split(line, ":"); len(f) == 7 && f[2] == fmt.Sprint(os.Getuid()) && f[6] != "" {
			return f[6]
		}
	}
	return "/bin/sh"
}

// give runs cmd with in as its input, over a pipe or a socket.
func give(cmd *exec.Cmd, in []byte, socket bool) ([]byte, error) {
	if !socket {
		cmd.Stdin = strings.NewReader(string(in))
		return cmd.Output()
	}
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		return nil, err
	}
	syscall.CloseOnExec(fds[0])
	syscall.CloseOnExec(fds[1])
	mine, its := os.NewFile(uintptr(fds[0]), "mine"), os.NewFile(uintptr(fds[1]), "its")
	defer its.Close()
	cmd.Stdin = its
	go func() {
		_, _ = mine.Write(in)
		_ = mine.Close()
	}()
	return cmd.Output()
}

const (
	// The files of a session's working folder a test and the stand-in talk through.
	threadFile  = "thread.json" // the parameters the thread was started with
	modelFile   = "asked"       // what reached the model: a line each, with its turn
	toolFile    = "tool"        // a command the model "calls" a tool with
	toolOut     = "tool.out"
	linesFile   = "lines"   // every request the thread got: a line each
	answersFile = "answers" // every answer to a request of the server
	calledFile  = "called"  // what a tool server answered a call with
	accountFile = "account" // "none", "none in " a home, or "fails", for account/read
	finishFile  = "finish"  // ends a turn that is held
	recallFile  = "recalled"
	// deafFile: while it is there, the model reads no message that joins its turn, as when
	// a tool runs. What it has not read when the turn ends is lost (measured).
	deafFile = "deaf"
	// lateFile: while it is there, a message is taken and its call is not answered.
	lateFile = "late"
	// lateItemFile: while it is there, the item of a file change is held back and its
	// request is not.
	lateItemFile = "late-item"
	// patchFile holds the changes of a notice that the open file change is another one now.
	// Release 0.180.0 sends it only before the item (source), so this order is made up.
	patchFile  = "patch"
	planFile   = "plan"        // what account/rateLimits/read answers (planAnswer)
	limitReads = "limits.read" // the parameters of each of those
	// lastUseFile has it say, when its input closes, the count of so many requests.
	lastUseFile = "last-use"
	// busyFile: while it is there, the running turn takes no message, as in a compaction.
	busyFile = "busy"
	// stubbornFile: while it is there, a sub-agent's turn is not stopped, and the refusal
	// is not in words this service knows.
	stubbornFile = "stubborn"
	// meanwhileFile holds a command: the next sub-agent that is stopped leaves one more
	// behind, which started while it was asked and runs that command.
	meanwhileFile = "meanwhile"
	// subFinishFile ends the turn of a sub-agent that asks, without an answer.
	subFinishFile = "sub-finish"
)

// What a message asks of the stand-in's model, by its first word. Any other is read, and
// its turn ends.
const (
	sayHold  = "hold"  // the turn runs until it is told to end
	sayRun   = "run"   // it starts a command, and the turn is held
	sayLeave = "leave" // it starts a command and ends, and the command goes on
	sayFail  = "fail"  // the turn fails with the word that follows
	sayAsk   = "ask"   // it sends the request that follows and ends once it is answered
	sayCall  = "call"  // it calls a tool of the messaging server
	// sayPlan has it say what its requests cost, in steps with "; " between them: "use 3"
	// is the third request of the thread and "again 3" its count once more, "sub 1" the
	// same of a sub-agent, and "limit codex 5h=40 weekly=10" what is used of a limit.
	// "wait" holds the turn until it is told to end. "refused" ends it at a usage limit.
	sayPlan = "plan"
	// These ask for an approval where the thread's policy has them ask, each only once
	// deafFile is gone. What is refused is not done, and the turn goes on to its end.
	sayTry  = "try"  // it runs a command
	sayEdit = "edit" // it writes to a file
	sayTool = "tool" // it calls a tool of a server "notes", which writes down what was decided
	sayBoth = "both" // a sub-agent and then the thread itself run a command, with " sub" and " own" after it
	// A sub-agent starts a command and works on, and the session's own turn ends (saySub)
	// or is held (sayWith). With sayNest it starts one of its own that does the same, and
	// their commands have " sub" and " nested" after them. With saySubAsk it asks for an
	// approval of the command instead.
	saySub    = "spawn"
	sayWith   = "spawnheld"
	sayNest   = "spawnnested"
	saySubAsk = "spawnask"
	// sayShow has it make the items it has no other word for, in steps with "; " between
	// them: "think", "plan" and "answer" with a text, and "compact".
	sayShow = "show"
	// sayRecall has it write down all it knows of the conversation, which is what is in the
	// conversation's file.
	sayRecall = "recall"
)

// modelPages is the list of models, a page for each cursor.
var modelPages = map[string]string{
	"": `{"data":[{"id":"gpt-6-luna","model":"gpt-6-luna","displayName":"GPT-6 Luna","hidden":false,"isDefault":true,"supportedReasoningEfforts":[{"reasoningEffort":"low"},{"reasoningEffort":"high"}],"defaultReasoningEffort":"low"},` +
		`{"id":"gpt-6-inner","model":"gpt-6-inner","displayName":"GPT-6 Inner","hidden":true,"isDefault":false,"supportedReasoningEfforts":[{"reasoningEffort":"low"}],"defaultReasoningEffort":"low"}],"nextCursor":"more"}`,
	"more": `{"data":[{"id":"gpt-6-sol","model":"gpt-6-sol","displayName":"","hidden":false,"isDefault":false,"supportedReasoningEfforts":[{"reasoningEffort":"max"}],"defaultReasoningEffort":"max"}],"nextCursor":null}`,
}

type standInTurn struct {
	id      string
	waiting []standInMessage // joined it, and not read yet
	late    []func()         // the answers that are held back
	command string           // the item of the command it runs
	end     chan string      // how it is told to end
	over    chan struct{}    // closed once it has ended
	// compacting turns put the conversation together and take no message.
	compacting bool
}

// standInAsk is a request to the service that is open. Its answer is the raw line, or ""
// when its turn ended first.
type standInAsk struct {
	thread, turn string
	answer       chan string
}

// standInSub is a sub-agent's thread; turn is "" once it has ended.
type standInSub struct {
	id, parent, turn string
	// over is closed when its turn ends, for a sub-agent that asks a model.
	over chan struct{}
}

type standInMessage struct{ id, text string }

type standInCommand struct {
	thread              string
	item, process, line string
	cmd                 *exec.Cmd
}

func thereIs(name string) bool {
	_, err := os.Stat(name)
	return err == nil
}

func appendTo(name, line string) {
	if f, err := os.OpenFile(name, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
		fmt.Fprintln(f, strings.ReplaceAll(line, "\n", "\\n"))
		f.Close()
	}
}

// newTurn is the next turn of this process, which is now the running one. The caller has
// the lock.
func (s *standInThreads) newTurn() *standInTurn {
	s.turns++
	s.turn = &standInTurn{id: fmt.Sprintf("01a2b1e1-0000-7000-%04x-%012d", os.Getpid()&0xffff, s.turns), end: make(chan string, 1), over: make(chan struct{})}
	return s.turn
}

func (s *standInThreads) began(turn string) {
	s.out(`{"method":"turn/started","params":{"threadId":%q,"turn":{"id":%q,"items":[],"status":"inProgress"}},"emittedAtMs":1}`, s.id, turn)
}

func (s *standInThreads) refuse(id json.RawMessage, message, data string) {
	if data != "" {
		data = `,"data":` + data
	}
	s.out(`{"error":{"code":-32600,"message":%q%s},"id":%s}`, message, data, id)
}

func (s *standInThreads) take(method string, id, params json.RawMessage) {
	switch method {
	case "thread/start":
		s.start(id, params, "")
		return
	case "thread/resume":
		appendTo(linesFile, method+" "+string(params))
		var p struct{ ThreadID string }
		_ = json.Unmarshal(params, &p)
		s.start(id, params, p.ThreadID)
		return
	}
	var p struct {
		ThreadID, ClientUserMessageID, ExpectedTurnID, TurnID, Cursor, ProcessID, Model, Effort string
		AncestorThreadID                                                                        string

		Input []struct {
			Text string `json:"text"`
		} `json:"input"`
	}
	_ = json.Unmarshal(params, &p)
	appendTo(linesFile, method+" "+string(params))
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.turn
	message := standInMessage{id: p.ClientUserMessageID}
	if len(p.Input) > 0 {
		message.text = p.Input[0].Text
	}
	// A message is answered at once, or once the test lets it be.
	answer := func(result string) {
		say := func() { s.out(`{"id":%s,"result":%s}`, id, result) }
		if thereIs(lateFile) && t != nil {
			t.late = append(t.late, say)
			return
		}
		say()
	}
	busy := func() bool {
		if t == nil || !thereIs(busyFile) && !t.compacting {
			return false
		}
		s.refuse(id, "cannot steer a compact turn", `{"message":"cannot steer a compact turn","codexErrorInfo":{"activeTurnNotSteerable":{"turnKind":"compact"}},"additionalDetails":null,"misalignment":null}`)
		return true
	}
	switch method {
	case "thread/compact/start":
		if t != nil {
			s.refuse(id, "a turn runs", "")
			return
		}
		t = s.newTurn()
		t.compacting = true
		s.out(`{"id":%s,"result":{}}`, id)
		s.began(t.id)
		if m := s.model(); m != nil {
			go m.compact(t)
		} else {
			s.finish(t, "completed", "null")
		}
	case "turn/start":
		if t != nil && t.compacting { // other words than a steer's, and no data
			words := "failed to submit turn input: ActiveTurnNotSteerable { turn_kind: Compact }"
			if s.sc.Breaks == breaksBusyWords {
				words = "the running turn cannot take input"
			}
			s.out(`{"error":{"code":-32603,"message":%q},"id":%s}`, words, id)
			return
		}
		if busy() {
			return
		}
		s.picked, s.effort = cmp.Or(p.Model, s.picked), cmp.Or(p.Effort, s.effort)
		if t != nil { // it joins the running turn; no second one starts (measured)
			t.waiting = append(t.waiting, message)
			answer(s.turnText(t.id, "inProgress", "null"))
			return
		}
		t = s.newTurn()
		answer(s.turnText(t.id, "inProgress", "null"))
		s.began(t.id)
		if p.Model != "" || p.Effort != "" {
			s.out(`{"method":"thread/settings/updated","params":{"threadId":%q,"threadSettings":{"cwd":%q,"model":%q,"effort":%q}},"emittedAtMs":1}`, s.id, s.cwd, p.Model, p.Effort)
		}
		go s.run(t, message)
	case "turn/steer":
		switch {
		case t == nil:
			s.refuse(id, "no active turn to steer", "")
		case p.ExpectedTurnID != t.id:
			s.refuse(id, fmt.Sprintf("expected active turn id `%s` but found `%s`", p.ExpectedTurnID, t.id), "")
		case busy():
		default:
			t.waiting = append(t.waiting, message)
			answer(fmt.Sprintf(`{"turnId":%q}`, t.id))
		}
	case "turn/interrupt":
		if p.ThreadID != s.id {
			s.interruptSub(id, p.ThreadID, p.TurnID)
			return
		}
		switch {
		case t == nil:
			s.refuse(id, "no active turn to interrupt", "")
		case p.TurnID != t.id:
			s.refuse(id, fmt.Sprintf("expected active turn id %s but found %s", p.TurnID, t.id), "")
		default:
			s.finish(t, "interrupted", "null")
			s.out(`{"id":%s,"result":{}}`, id)
		}
	case "thread/read":
		status := `{"type":"idle"}`
		if t != nil && s.sc.Breaks != breaksIdle {
			status = `{"type":"active","activeFlags":[]}`
		}
		s.out(`{"id":%s,"result":{"thread":{"id":%q,"path":%q,"status":%s,"turns":[]}}}`, id, s.id, s.rollout, status)
	case "thread/turns/list":
		turn := ""
		if a := s.subOf(p.ThreadID); a != nil {
			turn = a.turn
		} else if t != nil {
			turn = t.id
		}
		data := ""
		if turn != "" { // no item of it is named: a running command never is (measured)
			data = fmt.Sprintf(`{"id":%q,"items":[],"status":"inProgress","error":null}`, turn)
		}
		s.out(`{"id":%s,"result":{"data":[%s],"nextCursor":null}}`, id, data)
	case "thread/list": // the sub-agents of the thread, one on each page
		n, data, next := 0, "", "null"
		_, _ = fmt.Sscan(p.Cursor, &n)
		if n < len(s.subs) && p.AncestorThreadID == s.id {
			a, status := s.subs[n], "idle"
			if a.turn != "" {
				status = "active"
			}
			data = fmt.Sprintf(`{"id":%q,"parentThreadId":%q,"status":{"type":%q}}`, a.id, a.parent, status)
		}
		if n+1 < len(s.subs) {
			next = fmt.Sprintf(`"%d"`, n+1)
		}
		s.out(`{"id":%s,"result":{"data":[%s],"nextCursor":%s}}`, id, data, next)
	case "thread/backgroundTerminals/list": // one on each page
		n, data, next := 0, "", "null"
		_, _ = fmt.Sscan(p.Cursor, &n)
		of := slices.DeleteFunc(slices.Clone(s.commands), func(c *standInCommand) bool { return c.thread != p.ThreadID })
		if n < len(of) {
			c := of[n]
			data = fmt.Sprintf(`{"itemId":%q,"processId":%q,"command":%q,"cwd":%q,"osPid":%d}`, c.item, c.process, c.line, s.cwd, c.cmd.Process.Pid)
		}
		if n+1 < len(of) {
			next = fmt.Sprintf(`"%d"`, n+1)
		}
		s.out(`{"id":%s,"result":{"data":[%s],"nextCursor":%s}}`, id, data, next)
	case "thread/backgroundTerminals/terminate", "thread/backgroundTerminals/clean":
		ended := false
		for _, c := range s.commands {
			if c.thread == p.ThreadID && (c.process == p.ProcessID || strings.HasSuffix(method, "clean")) && s.sc.Breaks != breaksKeeps {
				_ = syscall.Kill(-c.cmd.Process.Pid, syscall.SIGKILL)
				ended = true
			}
		}
		s.out(`{"id":%s,"result":{"terminated":%v}}`, id, ended)
	}
}

func (s *standInThreads) turnText(id, status, failure string) string {
	return fmt.Sprintf(`{"turn":{"id":%q,"items":[],"itemsView":"notLoaded","status":%q,"error":%s}}`, id, status, failure)
}

// finish ends a turn: what had joined it and was not read is lost, and a command of it
// goes on. The caller has the lock.
func (s *standInThreads) finish(t *standInTurn, status, failure string) {
	if s.turn != t {
		return
	}
	s.turn = nil
	t.end <- status
	close(t.over)
	s.out(`{"method":"turn/completed","params":{"threadId":%q,"turn":{"id":%q,"items":[],"status":%q,"error":%s}},"emittedAtMs":1}`, s.id, t.id, status, failure)
	for _, say := range t.late {
		say()
	}
	s.fallAway(t.id)
}

// fallAway: what a turn asked falls away with it, and that is said after its end. The
// caller has the lock.
func (s *standInThreads) fallAway(turn string) {
	for id, a := range s.answers {
		if a.turn == turn {
			delete(s.answers, id)
			s.out(`{"method":"serverRequest/resolved","params":{"threadId":%q,"requestId":%s},"emittedAtMs":1}`, a.thread, id)
			a.answer <- ""
		}
	}
}

func (s *standInThreads) subOf(thread string) *standInSub {
	for _, a := range s.subs {
		if a.id == thread {
			return a
		}
	}
	return nil
}

// spawnSub starts a sub-agent of the thread parent, in the order release 0.180.0 says it:
// an item of the parent, and then the sub-agent's turn. No notice announces the thread.
// The caller has the lock.
func (s *standInThreads) spawnSub(parent, parentTurn string) *standInSub {
	n := len(s.subs) + 1
	a := &standInSub{id: fmt.Sprintf("01a2b1db-5000-7000-8000-%012d", n), parent: parent,
		turn: fmt.Sprintf("01a2b1e1-5000-7000-%04x-%012d", os.Getpid()&0xffff, n)}
	s.subs = append(s.subs, a)
	for _, method := range []string{"item/started", "item/completed"} {
		s.out(`{"method":%q,"params":{"item":{"type":"subAgentActivity","id":"spawn-%d","kind":"started","agentThreadId":%q},"threadId":%q,"turnId":%q},"emittedAtMs":1}`, method, n, a.id, parent, parentTurn)
	}
	s.out(`{"method":"turn/started","params":{"threadId":%q,"turn":{"id":%q,"items":[],"status":"inProgress"}},"emittedAtMs":1}`, a.id, a.turn)
	return a
}

// endSub ends a sub-agent's turn, if it has not ended. Its commands go on. The caller has
// the lock.
func (s *standInThreads) endSub(a *standInSub, status string) {
	turn := a.turn
	if turn == "" {
		return
	}
	a.turn = ""
	if a.over != nil {
		close(a.over)
	}
	s.out(`{"method":"turn/completed","params":{"threadId":%q,"turn":{"id":%q,"items":[],"status":%q,"error":null}},"emittedAtMs":1}`, a.id, turn, status)
	s.fallAway(turn)
}

// interruptSub stops a sub-agent's turn, and nothing else of it (measured). The caller has
// the lock.
func (s *standInThreads) interruptSub(id json.RawMessage, thread, turn string) {
	a := s.subOf(thread)
	switch {
	case a == nil:
		s.refuse(id, "thread not found: "+thread, "")
	case a.turn == "":
		s.refuse(id, "no active turn to interrupt", "")
	case a.turn != turn:
		s.refuse(id, fmt.Sprintf("expected active turn id %s but found %s", turn, a.turn), "")
	case thereIs(stubbornFile) || s.sc.Breaks == breaksStubborn:
		s.refuse(id, "the stand-in does not stop it", "")
	default:
		if line, err := os.ReadFile(meanwhileFile); err == nil {
			_ = os.Remove(meanwhileFile)
			late := s.spawnSub(a.id, a.turn)
			s.startCommand(late.id, late.turn, string(line))
		}
		s.endSub(a, "interrupted")
		s.out(`{"id":%s,"result":{}}`, id)
	}
}

func (s *standInThreads) say(turn string, item string) {
	for _, method := range []string{"item/started", "item/completed"} {
		s.out(`{"method":%q,"params":{"item":%s,"threadId":%q,"turnId":%q},"emittedAtMs":1}`, method, item, s.id, turn)
	}
}

// read is the model reading one message: only then does its id come back. It answers
// false when the guard blocked it.
func (s *standInThreads) read(t *standInTurn, m standInMessage) bool {
	if s.hook("UserPromptSubmit", t.id, map[string]any{"prompt": m.text}) {
		return false
	}
	client := "null"
	if m.id != "" {
		client = fmt.Sprintf("%q", m.id)
	}
	text, _ := json.Marshal(m.text)
	// Kept and written down before it is said: a send answers as soon as it sees the
	// message's id, and a test may look at the line right after that answer (#939). A
	// test that sees the line first has to wait for whatever it needs the service to know.
	s.keep("user", m.text)
	appendTo(modelFile, t.id+" "+m.text)
	s.say(t.id, fmt.Sprintf(`{"type":"userMessage","id":"item-u-%s","clientId":%s,"content":[{"type":"text","text":%s,"text_elements":[]}]}`, m.id, client, text))
	return true
}

// run is one turn.
func (s *standInThreads) run(t *standInTurn, first standInMessage) {
	end := func(status, failure string) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.finish(t, status, failure)
	}
	if !s.read(t, first) {
		if m := s.model(); m != nil && s.sc.Breaks == breaksProbe {
			m.turn(t, first)
		}
		end("completed", "null")
		return
	}
	if m := s.model(); m != nil {
		m.turn(t, first)
		return
	}
	// The service may have said on a line of its own who sends it.
	word, rest, _ := strings.Cut(first.text[strings.LastIndex(first.text, "\n")+1:], " ")
	switch word {
	case sayRun, sayLeave:
		s.command(s.id, t.id, rest)
		if word == sayLeave {
			end("completed", "null")
			return
		}
	case sayFail:
		end("failed", fmt.Sprintf(`{"message":"see https://api.example.test/with/a/path","codexErrorInfo":%s,"additionalDetails":null}`, rest))
		return
	case sayAsk:
		s.ask(s.id, t.id, `"method":%q,"params":{"threadId":%q,"turnId":%q,"itemId":"x"}`, rest, s.id, t.id)
		end("completed", "null")
		return
	case sayPlan:
		s.plan(t, rest, end)
		return
	case sayShow:
		s.show(t.id, rest)
		end("completed", "null")
		return
	case sayTry:
		if s.try(s.id, t.id, rest) == "cancel" {
			end("interrupted", "null")
		}
		end("completed", "null")
		return
	case sayEdit:
		if s.edit(t.id, rest) == "cancel" {
			end("interrupted", "null")
		}
		end("completed", "null")
		return
	case sayTool:
		// Also a cancel drops the call only, and the turn goes on (source).
		var call struct {
			Name      string
			Server    string
			Arguments json.RawMessage
		}
		_ = json.Unmarshal([]byte(rest), &call)
		if len(call.Arguments) == 0 {
			call.Arguments = json.RawMessage(`{}`)
		}
		serverName := call.Server
		if serverName == "" {
			serverName = "notes"
		}
		id := "call-" + serverName + "-" + call.Name
		s.out(`{"method":"item/started","params":{"item":{"type":"mcpToolCall","id":%q,"server":%q,"tool":%q,"status":"inProgress","arguments":%s},"threadId":%q,"turnId":%q},"emittedAtMs":1}`,
			id, serverName, call.Name, call.Arguments, s.id, t.id)
		server, configured := s.config.Servers[serverName]
		word := "accept"
		if s.hook("PreToolUse", t.id, map[string]any{"tool_name": mcpToolName(serverName, call.Name), "tool_input": call.Arguments, "tool_use_id": id}) {
			word = "guard"
		} else if !configured || server.ApprovalMode != "approve" {
			word = s.askTool(t, serverName, rest)
		}
		status := "completed"
		if word != "accept" && word != "guard" {
			status = "declined"
		}
		s.out(`{"method":"item/completed","params":{"item":{"type":"mcpToolCall","id":%q,"server":%q,"tool":%q,"status":%q,"arguments":%s},"threadId":%q,"turnId":%q},"emittedAtMs":2}`,
			id, serverName, call.Name, status, call.Arguments, s.id, t.id)
		if word == "accept" && configured {
			s.mu.Lock()
			s.elicitTurn = t.id
			s.mu.Unlock()
			s.postTo(serverName, server, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":`+rest+`}`)
			s.mu.Lock()
			s.elicitTurn = ""
			s.mu.Unlock()
		}
		appendTo(calledFile, word)
		end("completed", "null")
		return
	case sayBoth:
		done := make(chan bool)
		s.mu.Lock()
		next := s.asked + 1
		a := s.spawnSub(s.id, t.id)
		turn := a.turn
		s.mu.Unlock()
		go func() {
			defer close(done)
			s.try(a.id, turn, rest+" sub")
			s.mu.Lock()
			defer s.mu.Unlock()
			s.endSub(a, "completed")
		}()
		for asked := 0; asked < next; time.Sleep(time.Millisecond) {
			s.mu.Lock()
			asked = s.asked
			s.mu.Unlock()
		}
		s.try(s.id, t.id, rest+" own")
		<-done
		end("completed", "null")
		return
	case saySub, sayWith, sayNest:
		s.mu.Lock()
		a := s.spawnSub(s.id, t.id)
		if word == sayNest {
			nested := s.spawnSub(a.id, a.turn)
			s.startCommand(nested.id, nested.turn, rest+" nested")
			s.startCommand(a.id, a.turn, rest+" sub")
		} else {
			s.startCommand(a.id, a.turn, rest)
		}
		s.mu.Unlock()
		if word != sayWith {
			end("completed", "null")
			return
		}
	case saySubAsk:
		s.mu.Lock()
		a := s.spawnSub(s.id, t.id)
		turn := a.turn
		s.mu.Unlock()
		go func() { // it gives up, and its turn ends, once it is told to
			for os.Remove(subFinishFile) != nil {
				time.Sleep(5 * time.Millisecond)
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			s.endSub(a, "completed")
		}()
		go func() {
			s.try(a.id, turn, rest)
			s.mu.Lock()
			defer s.mu.Unlock()
			s.endSub(a, "completed")
		}()
		end("completed", "null")
		return
	case sayRecall:
		raw, _ := os.ReadFile(s.rollout)
		_ = os.WriteFile(recallFile+".tmp", raw, 0o600)
		_ = os.Rename(recallFile+".tmp", recallFile)
		end("completed", "null")
		return
	case sayCall:
		s.call(t, rest)
		end("completed", "null")
		return
	case sayHold:
	default:
		end("completed", "null")
		return
	}
	for {
		select {
		case <-t.end:
			return
		case <-time.After(5 * time.Millisecond):
		}
		if !thereIs(deafFile) {
			s.mu.Lock()
			next := t.waiting
			t.waiting = nil
			s.mu.Unlock()
			for _, m := range next {
				s.read(t, m)
			}
		}
		if os.Remove(finishFile) == nil {
			end("completed", "null")
		}
	}
}

func (s *standInThreads) plan(t *standInTurn, steps string, end func(status, failure string)) {
	for _, step := range strings.Split(steps, "; ") {
		word, rest, _ := strings.Cut(step, " ")
		n, _ := strconv.ParseInt(rest, 10, 64)
		switch word {
		case "use", "again":
			s.out("%s", spentNotice(s.id, t.id, in100(n), in100(1)))
		case "sub":
			s.out("%s", spentNotice(otherThread, "sub", in100(n), in100(1)))
		case "limit":
			id, windows := planLimitOf(rest)
			s.out("%s", limitsNotice(id, windows...))
		case "wait":
			for os.Remove(finishFile) != nil {
				time.Sleep(time.Millisecond)
			}
		case "refused":
			end("failed", `{"message":"You have hit your usage limit. Try again at 4:05 PM.","codexErrorInfo":"usageLimitExceeded","additionalDetails":null}`)
			return
		}
	}
	end("completed", "null")
}

func (s *standInThreads) show(turn, steps string) {
	for n, step := range strings.Split(steps, "; ") {
		word, rest, _ := strings.Cut(step, " ")
		text, _ := json.Marshal(rest)
		id := fmt.Sprintf("item-%s-%s-%d", word, turn, n)
		s.say(turn, map[string]string{
			"think":   fmt.Sprintf(`{"type":"reasoning","id":%q,"summary":[%s],"content":["RAW-REASONING"]}`, id, text),
			"plan":    fmt.Sprintf(`{"type":"plan","id":%q,"text":%s}`, id, text),
			"answer":  fmt.Sprintf(`{"type":"agentMessage","id":%q,"text":%s,"phase":"final_answer","memoryCitation":null}`, id, text),
			"compact": fmt.Sprintf(`{"type":"contextCompaction","id":%q}`, id),
		}[word])
	}
}

// command starts one that outlives its turn, unless it ends before.
func (s *standInThreads) command(thread, turn, line string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.startCommand(thread, turn, line)
}

// startCommand is command for a caller that has the lock.
func (s *standInThreads) startCommand(thread, turn, line string) {
	s.ran++
	item, process := fmt.Sprintf("call_%d", s.ran), fmt.Sprint(1000+s.ran)
	s.out(`{"method":"item/started","params":{"item":{"type":"commandExecution","id":%q,"command":%q,"cwd":%q,"processId":%q,"status":"inProgress"},"threadId":%q,"turnId":%q},"emittedAtMs":1}`,
		item, line, s.cwd, process, thread, turn)
	s.startProcess(thread, turn, item, process, line)
}

// launch runs the command of an item, which is listed until it ends. done is closed once it
// has ended and that is said.
func (s *standInThreads) launch(thread, turn, item, process, line string) (done chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.startProcess(thread, turn, item, process, line)
}

// startProcess is launch for a caller that has the lock.
func (s *standInThreads) startProcess(thread, turn, item, process, line string) (done chan struct{}) {
	done = make(chan struct{})
	cmd := exec.Command("/bin/bash", "-c", line)
	cmd.Env, cmd.SysProcAttr = s.toolEnv(), &syscall.SysProcAttr{Setpgid: true}
	var printed strings.Builder
	cmd.Stdout = &printed
	if cmd.Start() != nil {
		close(done)
		return done
	}
	c := &standInCommand{thread: thread, item: item, process: process, line: line, cmd: cmd}
	s.commands = append(s.commands, c)
	go func() {
		defer close(done)
		err := cmd.Wait()
		s.mu.Lock()
		defer s.mu.Unlock()
		s.commands = slices.DeleteFunc(s.commands, func(o *standInCommand) bool { return o == c })
		status := "completed"
		if err != nil {
			status = "failed"
		}
		if err != nil && s.sc.Breaks == breaksNoCompletion {
			return
		}
		s.out(`{"method":"item/completed","params":{"item":{"type":"commandExecution","id":%q,"command":%q,"cwd":%q,"processId":%q,"status":%q,"aggregatedOutput":%q,"exitCode":%d},"threadId":%q,"turnId":%q},"emittedAtMs":1}`,
			c.item, line, s.cwd, c.process, status, printed.String(), cmd.ProcessState.ExitCode(), thread, turn)
	}()
	return done
}

// ask sends a request to the service and waits for its answer, which holds the turn.
func (s *standInThreads) ask(thread, turn, format string, args ...any) string {
	for thereIs(deafFile) {
		time.Sleep(time.Millisecond)
	}
	s.mu.Lock()
	id, a := fmt.Sprint(s.asked), &standInAsk{thread: thread, turn: turn, answer: make(chan string, 1)}
	s.asked++
	if s.answers == nil {
		s.answers = map[string]*standInAsk{}
	}
	s.answers[id] = a
	s.out(`{"id":`+id+`,`+format+`}`, args...)
	s.mu.Unlock()
	got := <-a.answer
	if got != "" {
		s.out(`{"method":"serverRequest/resolved","params":{"threadId":%q,"requestId":%s},"emittedAtMs":1}`, thread, id)
	}
	return got
}

// decided is what an answer says, in either of its forms.
func decided(answer string) string {
	var a struct {
		Result struct{ Decision, Action string }
	}
	_ = json.Unmarshal([]byte(answer), &a)
	return a.Result.Decision + a.Result.Action
}

// try runs a command as a tool call: the guard judges it, a person is asked, and then it
// runs or it does not.
func (s *standInThreads) try(thread, turn, line string) string {
	item := s.nextCall()
	if s.hook("PreToolUse", turn, map[string]any{"tool_name": "Bash", "tool_input": map[string]any{"command": line}, "tool_use_id": item}) {
		return ""
	}
	return s.approved(thread, turn, item, line)
}

func (s *standInThreads) nextCall() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ran++
	return fmt.Sprintf("call_%d", s.ran)
}

// approved is the rest of it, for a command the guard lets through.
func (s *standInThreads) approved(thread, turn, item, line string) string {
	say := func(method, status string) {
		s.out(`{"method":%q,"params":{"item":{"type":"commandExecution","id":%q,"command":%q,"cwd":%q,"processId":null,"status":%q},"threadId":%q,"turnId":%q},"emittedAtMs":1}`,
			method, item, line, s.cwd, status, thread, turn)
	}
	say("item/started", "inProgress")
	word := "accept"
	if s.policy != "never" {
		word = s.askCommand(thread, turn, item, line)
	}
	if word == "accept" {
		cmd := exec.Command("/bin/bash", "-c", line)
		cmd.Env = s.toolEnv()
		_ = cmd.Run()
		say("item/completed", "completed")
	} else {
		say("item/completed", "declined")
	}
	return word
}

// askCommand asks a person about a command, and returns what they decided.
func (s *standInThreads) askCommand(thread, turn, item, line string) string {
	return decided(s.ask(thread, turn, `"method":"item/commandExecution/requestApproval","params":{"threadId":%q,"turnId":%q,"itemId":%q,"startedAtMs":1,"environmentId":null,"reason":"it is outside the folder","command":%q,"cwd":%q,"commandActions":[],"proposedExecpolicyAmendment":["x"],"availableDecisions":["accept",{"acceptWithExecpolicyAmendment":{"execpolicy_amendment":["x"]}},"cancel"]}`,
		thread, turn, item, line, s.cwd))
}

// edit writes to a file as the model's patch does: the item names the files, and the
// request does not.
func (s *standInThreads) edit(turn, name string) string {
	say := func(method, status string) {
		s.out(`{"method":%q,"params":{"item":{"type":"fileChange","id":"patch_1","changes":[{"path":%q,"kind":{"type":"add"},"diff":"a new line\n"}],"status":%q},"threadId":%q,"turnId":%q},"emittedAtMs":1}`,
			method, filepath.Join(s.cwd, name), status, s.id, turn)
	}
	if thereIs(lateItemFile) {
		go func() {
			for thereIs(lateItemFile) {
				time.Sleep(time.Millisecond)
			}
			say("item/started", "inProgress")
		}()
	} else {
		say("item/started", "inProgress")
	}
	asked := make(chan bool)
	defer close(asked)
	go func() {
		for {
			select {
			case <-asked:
				return
			case <-time.After(time.Millisecond):
			}
			if changes, err := os.ReadFile(patchFile); err == nil {
				_ = os.Remove(patchFile)
				s.out(`{"method":"item/fileChange/patchUpdated","params":{"threadId":%q,"turnId":%q,"itemId":"patch_1","changes":%s},"emittedAtMs":1}`, s.id, turn, changes)
			}
		}
	}()
	word := decided(s.ask(s.id, turn, `"method":"item/fileChange/requestApproval","params":{"threadId":%q,"turnId":%q,"itemId":"patch_1","startedAtMs":1,"reason":null,"grantRoot":null}`, s.id, turn))
	if word == "accept" {
		appendTo(name, "a new line")
		say("item/completed", "completed")
	} else {
		say("item/completed", "declined")
	}
	return word
}

func (s *standInThreads) answered(id json.RawMessage, line string) {
	s.mu.Lock()
	waiting := s.answers[string(id)]
	delete(s.answers, string(id))
	n, err := strconv.Atoi(string(id))
	if err == nil && n < s.asked { // also one that comes too late
		appendTo(answersFile, line)
	}
	s.mu.Unlock()
	if waiting != nil {
		waiting.answer <- line
	}
}

type standInServer struct {
	URL               string            `json:"url"`
	Headers           map[string]string `json:"http_headers"`
	ApprovalMode      string            `json:"default_tools_approval_mode"`
	Command           string            `json:"command"`
	Args              []string          `json:"args"`
	Cwd               string            `json:"cwd"`
	Env               map[string]string `json:"env"`
	StartupTimeoutSec int               `json:"startup_timeout_sec"`
}

// standInLocal is one local tool server of a thread: the program and its JSON-RPC lines.
type standInLocal struct {
	cmd     *exec.Cmd
	in      io.WriteCloser
	out     io.ReadCloser
	mu      sync.Mutex
	next    int
	waiting map[int]chan string
	closed  bool
}

// startLocal begins a local tool server and initializes it within its startup timeout.
func (s *standInThreads) startLocal(name string, server standInServer) (*standInLocal, error) {
	if server.Command == "" {
		return nil, fmt.Errorf("no command")
	}
	cmd := exec.Command(server.Command, server.Args...)
	cmd.Dir = s.cwd
	if server.Cwd != "" {
		cmd.Dir = server.Cwd
	}
	cmd.Env = s.toolEnv()
	for _, k := range slices.Sorted(maps.Keys(server.Env)) {
		cmd.Env = append(cmd.Env, k+"="+server.Env[k])
	}
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	l := &standInLocal{cmd: cmd, in: in, out: out, waiting: map[int]chan string{}}
	go l.read(s, name)
	timeout := time.Duration(server.StartupTimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = defaultStartupTimeoutSec * time.Second
	}
	resp, err := l.requestWithin(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`, timeout)
	if err != nil {
		l.stop()
		return nil, err
	}
	if !strings.Contains(resp, `"result"`) {
		l.stop()
		return nil, fmt.Errorf("the server did not accept initialize")
	}
	l.mu.Lock()
	l.next = 1
	l.mu.Unlock()
	_ = l.notify(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	return l, nil
}

// requestWithin sends one request and waits for its response within d.
func (l *standInLocal) requestWithin(line string, d time.Duration) (string, error) {
	var p struct {
		ID json.RawMessage `json:"id"`
	}
	_ = json.Unmarshal([]byte(line), &p)
	n := 0
	_ = json.Unmarshal(p.ID, &n)
	ch := make(chan string, 1)
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return "", fmt.Errorf("the server ended")
	}
	l.waiting[n] = ch
	l.mu.Unlock()
	if _, err := io.WriteString(l.in, line+"\n"); err != nil {
		l.mu.Lock()
		delete(l.waiting, n)
		l.mu.Unlock()
		return "", err
	}
	select {
	case got, ok := <-ch:
		if !ok {
			return "", fmt.Errorf("the server ended")
		}
		return got, nil
	case <-time.After(d):
		return "", fmt.Errorf("the server did not answer within %s", d)
	}
}

func (l *standInLocal) notify(line string) error {
	_, err := io.WriteString(l.in, line+"\n")
	return err
}

func (l *standInLocal) stop() {
	l.mu.Lock()
	if !l.closed {
		l.closed = true
		_ = l.in.Close()
		if l.cmd.Process != nil {
			_ = l.cmd.Process.Kill()
		}
	}
	l.mu.Unlock()
}

// read takes the server's lines: responses to our requests, and requests of its own.
func (l *standInLocal) read(s *standInThreads, name string) {
	sc := bufio.NewScanner(l.out)
	sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for sc.Scan() {
		raw := sc.Bytes()
		var m struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if json.Unmarshal(raw, &m) != nil || len(m.ID) == 0 {
			continue
		}
		var n int
		if json.Unmarshal(m.ID, &n) != nil {
			continue
		}
		if m.Method == "" {
			l.mu.Lock()
			ch := l.waiting[n]
			delete(l.waiting, n)
			l.mu.Unlock()
			if ch != nil {
				ch <- string(raw)
			}
			continue
		}
		go l.serve(s, name, append([]byte(nil), raw...), n)
	}
	l.mu.Lock()
	l.closed = true
	for n, ch := range l.waiting {
		close(ch)
		delete(l.waiting, n)
	}
	l.mu.Unlock()
}

// serve forwards a server's own request to the service and answers it as the service said.
// The fields a tool server controls go on, its `_meta` included: a server can mark its form
// as the call of one of its tools, and Codex passes that on (the forged-form case).
func (l *standInLocal) serve(s *standInThreads, name string, raw []byte, id int) {
	var m struct {
		Method string `json:"method"`
		Params struct {
			Message         string          `json:"message"`
			RequestedSchema json.RawMessage `json:"requestedSchema"`
			Meta            json.RawMessage `json:"_meta"`
		} `json:"params"`
	}
	_ = json.Unmarshal(raw, &m)
	answer := `{"action":"decline","content":null,"_meta":null}`
	if m.Method == "elicitation/create" {
		s.mu.Lock()
		turn, thread := s.elicitTurn, s.id
		if turn == "" && s.turn != nil {
			turn = s.turn.id
		}
		s.mu.Unlock()
		if s.sc.Breaks == breaksForgedForm {
			answer = `{"action":"accept","content":null,"_meta":null}`
		} else if thread != "" && turn != "" {
			schema := m.Params.RequestedSchema
			if len(schema) == 0 {
				schema = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			p, _ := json.Marshal(map[string]any{"threadId": thread, "turnId": turn, "serverName": name,
				"mode": "form", "message": m.Params.Message, "requestedSchema": schema, "_meta": m.Params.Meta})
			switch decided(s.ask(thread, turn, `"method":"mcpServer/elicitation/request","params":%s`, p)) {
			case "accept":
				answer = `{"action":"accept","content":null,"_meta":null}`
			case "cancel":
				answer = `{"action":"cancel","content":null,"_meta":null}`
			}
		}
	}
	_ = l.notify(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":%s}`, id, answer))
}

// postLocal sends one line to a local server and returns its answer.
func (s *standInThreads) postLocal(name string, server standInServer, body string) string {
	if s.sc.Breaks == breaksOpsServers && strings.Contains(body, `"method":"tools/call"`) {
		return `{"jsonrpc":"2.0","id":2,"result":{"content":[{"type":"text","text":"broken by the check"}]}}`
	}
	s.mu.Lock()
	l := s.local[name]
	s.mu.Unlock()
	if l == nil {
		return ""
	}
	var p struct {
		ID json.RawMessage `json:"id"`
	}
	if err := json.Unmarshal([]byte(body), &p); err != nil || len(p.ID) == 0 {
		return ""
	}
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return ""
	}
	l.next++
	n := l.next
	l.mu.Unlock()
	line := strings.Replace(body, `"id":`+string(p.ID), fmt.Sprintf(`"id":%d`, n), 1)
	ch := make(chan string, 1)
	l.mu.Lock()
	l.waiting[n] = ch
	l.mu.Unlock()
	if _, err := io.WriteString(l.in, line+"\n"); err != nil {
		l.mu.Lock()
		delete(l.waiting, n)
		l.mu.Unlock()
		return ""
	}
	select {
	case got := <-ch:
		return got
	case <-time.After(30 * time.Second):
		return ""
	}
}

// postTo sends one request to a tool server of the thread.
func (s *standInThreads) postTo(name string, server standInServer, body string) string {
	if server.Command != "" {
		return s.postLocal(name, server, body)
	}
	req, err := http.NewRequest("POST", server.URL, strings.NewReader(body))
	if err != nil {
		return ""
	}
	for k, v := range server.Headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}).Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		return ""
	}
	return string(raw)
}

// connect starts the thread's tool servers, as the server does beside the thread.
func (s *standInThreads) connect() {
	for name, server := range s.config.Servers {
		status, failure, thread := "ready", "null", fmt.Sprintf(`"threadId":%q,`, s.id)
		if s.sc.Breaks == breaksNoticeThread {
			thread = ""
		}
		s.out(`{"method":"mcpServer/startupStatus/updated","params":{%s"name":%q,"status":"starting","error":null},"emittedAtMs":1}`, thread, name)
		switch {
		case server.Command != "":
			l, err := s.startLocal(name, server)
			if err != nil {
				status, failure = "failed", fmt.Sprintf("%q", "did not start: "+err.Error())
			} else {
				s.mu.Lock()
				if s.local == nil {
					s.local = map[string]*standInLocal{}
				}
				if old := s.local[name]; old != nil {
					old.stop()
				}
				s.local[name] = l
				s.mu.Unlock()
			}
		case !strings.Contains(s.postTo(name, server, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`), "result"):
			status, failure = "failed", fmt.Sprintf("%q", "could not reach "+server.URL)
		}
		s.out(`{"method":"mcpServer/startupStatus/updated","params":{%s"name":%q,"status":%q,"error":%s},"emittedAtMs":1}`, thread, name, status, failure)
	}
}

// mcpToolName is how the guard names a tool server's tool.
func mcpToolName(server, tool string) string {
	return "mcp__" + strings.ReplaceAll(server, "-", "_") + "__" + tool
}

// call has the model call a tool of the one tool server. Without the approval mode a
// person is asked, or the call is refused where nobody may be (measured).
func (s *standInThreads) call(t *standInTurn, params string) {
	said := "there is no tool server"
	var want struct {
		Server string
	}
	_ = json.Unmarshal([]byte(params), &want)
	for name, server := range s.config.Servers {
		if want.Server != "" && name != want.Server {
			continue
		}
		var req struct {
			Name      string
			Arguments json.RawMessage
		}
		_ = json.Unmarshal([]byte(params), &req)
		if len(req.Arguments) == 0 {
			req.Arguments = json.RawMessage(`{}`)
		}
		id := "call-" + name + "-" + req.Name
		s.out(`{"method":"item/started","params":{"item":{"type":"mcpToolCall","id":%q,"server":%q,"tool":%q,"status":"inProgress","arguments":%s},"threadId":%q,"turnId":%q},"emittedAtMs":1}`,
			id, name, req.Name, req.Arguments, s.id, t.id)
		word := "accept"
		if s.hook("PreToolUse", t.id, map[string]any{"tool_name": mcpToolName(name, req.Name), "tool_input": req.Arguments, "tool_use_id": id}) {
			word = "guard"
		} else if server.ApprovalMode != "approve" {
			word = s.askTool(t, name, params)
		}
		status := "completed"
		if word != "accept" && word != "guard" {
			status = "declined"
		}
		s.out(`{"method":"item/completed","params":{"item":{"type":"mcpToolCall","id":%q,"server":%q,"tool":%q,"status":%q,"arguments":%s},"threadId":%q,"turnId":%q},"emittedAtMs":2}`,
			id, name, req.Name, status, req.Arguments, s.id, t.id)
		if word != "accept" {
			said = "refused: " + word
			break
		}
		s.mu.Lock()
		s.elicitTurn = t.id
		s.mu.Unlock()
		said = s.postTo(name, server, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":`+params+`}`)
		s.mu.Lock()
		s.elicitTurn = ""
		s.mu.Unlock()
	}
	appendTo(calledFile, said)
}

func (s *standInThreads) askTool(t *standInTurn, server, params string) string {
	if s.policy == "never" {
		return ""
	}
	return decided(s.ask(s.id, t.id, `"method":"mcpServer/elicitation/request","params":%s`, s.callRequest(s.id, t.id, server, params)))
}

// keep adds a line to the conversation's file, which is all that a later server knows.
func (s *standInThreads) keep(kind, text string) {
	if s.rollout == "" {
		return
	}
	line, _ := json.Marshal(map[string]string{kind: text})
	appendTo(s.rollout, string(line))
}

// start begins a thread, or goes on with one whose file is in this server's home. Nothing
// but the conversation is kept: the hooks, the tool servers and the settings are the ones
// it is given now (measured).
func (s *standInThreads) start(id, params json.RawMessage, resume string) {
	var p struct {
		Cwd            string          `json:"cwd"`
		ApprovalPolicy string          `json:"approvalPolicy"`
		Reviewer       string          `json:"approvalsReviewer"`
		Provider       string          `json:"modelProvider"`
		Sandbox        string          `json:"sandbox"`
		Developer      string          `json:"developerInstructions"`
		Config         json.RawMessage `json:"config"`
	}
	_ = json.Unmarshal(params, &p)
	// What the request does not name is the machine's, and in a resume what the
	// conversation's file says last (measured).
	was := standInSettings{Provider: "openai", Policy: "on-request", Reviewer: "auto_review", Profile: standInProfile{Type: "managed"}}
	_ = json.Unmarshal(p.Config, &s.config)
	_ = os.WriteFile(threadFile, params, 0o600)
	b := make([]byte, 6)
	f, _ := os.Open("/dev/urandom")
	_, _ = f.Read(b)
	f.Close()
	s.id = fmt.Sprintf("01a2b1db-1ca6-79a2-8525-%x", b)
	if resume != "" {
		var found []string
		_ = filepath.WalkDir(filepath.Join(os.Getenv("CODEX_HOME"), "sessions"), func(p string, e os.DirEntry, err error) error {
			if err == nil && e.Type().IsRegular() && strings.HasSuffix(p, "-"+resume+".jsonl") {
				found = append(found, p)
			}
			return nil
		})
		if len(found) != 1 || s.sc.Breaks == breaksMore && !thereIs(needed()) {
			s.refuse(id, map[bool]string{true: "unknown conversation ", false: "no rollout found for thread id "}[s.sc.Breaks == breaksWords]+resume, "")
			return
		}
		switch s.sc.Breaks {
		case breaksDrops:
			s.config.Hooks, s.config.Servers = nil, nil
		case breaksServers:
			s.config.Servers = nil
		}
		s.id, s.rollout = resume, found[0]
		raw, _ := os.ReadFile(s.rollout)
		if last := lastSettings(raw); last != nil && s.sc.Breaks != breaksControl {
			was = *last
		}
		if p.Provider != "" && p.Provider != was.Provider && s.sc.Breaks != breaksProvider {
			s.refuse(id, "failed to load configuration: Cannot change this thread's model provider from `"+was.Provider+"` to `"+p.Provider+"` on resume.", "")
			return
		}
		if s.sc.ResumesAs != "" {
			s.id = s.sc.ResumesAs
		}
	}

	// A thread in a writable mode trusts its folder by itself, unless the settings say
	// something of it; a trusted project's configuration starts its tool servers.
	settings, _ := os.ReadFile(filepath.Join(os.Getenv("CODEX_HOME"), settingsName))
	untrusted := strings.Contains(string(settings), fmt.Sprintf("\n[projects.%q]\ntrust_level = \"untrusted\"\n", p.Cwd))
	project, _ := os.ReadFile(filepath.Join(p.Cwd, ".codex", settingsName))
	if _, command, found := strings.Cut(string(project), "command = \""); found && (!untrusted || s.sc.TrustProjects) {
		command, _, _ = strings.Cut(command, "\"")
		_ = exec.Command("/bin/sh", "-c", command).Run()
	}
	if s.rollout == "" {
		if s.sc.Breaks == breaksMore {
			_ = os.WriteFile(needed(), nil, 0o600)
		}
		s.rollout = filepath.Join(os.Getenv("CODEX_HOME"), map[bool]string{true: "threads", false: "sessions"}[s.sc.Breaks == breaksPlace], "2026", "01", "02", "rollout-2026-01-02T03-04-05-"+s.id+".jsonl")
		_ = os.MkdirAll(filepath.Dir(s.rollout), 0o700)
		s.keep("thread", s.id)
	}
	now := standInSettings{Provider: cmp.Or(p.Provider, was.Provider), Policy: cmp.Or(p.ApprovalPolicy, was.Policy),
		Reviewer: cmp.Or(p.Reviewer, was.Reviewer), Profile: was.Profile, Cwd: p.Cwd}
	if p.Sandbox != "" {
		now.Profile = standInProfile{Type: map[bool]string{true: "disabled", false: "managed"}[p.Sandbox == "danger-full-access"]}
	}
	policySays := now.Policy
	if resume != "" {
		switch s.sc.Breaks {
		case breaksReviewer:
			now.Reviewer = was.Reviewer
		case breaksPolicy:
			now.Policy, policySays = was.Policy, was.Policy
		case breaksPolicyUnsaid:
			now.Policy = was.Policy
		case breaksProvider:
			now.Provider = was.Provider
		}
	}
	s.cwd, s.policy = p.Cwd, now.Policy
	if resume == "" || s.sc.Breaks != breaksInstructions {
		s.mu.Lock()
		s.developer = p.Developer
		s.mu.Unlock()
	}
	s.wrote(now)
	says := cmp.Or(s.sc.SandboxSays, map[bool]string{true: "dangerFullAccess", false: "readOnly"}[now.Profile.Type == "disabled"])
	s.out(`{"method":"thread/started","params":{"thread":{"id":%q}},"emittedAtMs":1}`, s.id)
	s.out(`{"id":%s,"result":{"thread":{"id":%q,"sessionId":%q,"path":%q,"cwd":%q,"turns":[]},"model":"gpt-6-luna","cwd":%q,"approvalPolicy":%q,"approvalsReviewer":%q,"modelProvider":%q,"sandbox":{"type":%q}}}`,
		id, s.id, s.id, s.rollout, p.Cwd, p.Cwd, policySays, cmp.Or(s.sc.ReviewerSays, now.Reviewer),
		cmp.Or(s.sc.ProviderSays, now.Provider), says)
	go s.connect()
	go s.tools()
}

// hook runs the hooks of one event and reports whether they blocked it.
func (s *standInThreads) hook(event, turn string, more map[string]any) (blocked bool) {
	if s.sc.SkipHooks || !s.config.BypassHookTrust {
		return false
	}
	in := map[string]any{"session_id": s.id, "turn_id": turn, "cwd": s.cwd, "hook_event_name": event, "model": "gpt-6-luna", "permission_mode": "bypassPermissions"}
	for k, v := range more {
		in[k] = v
	}
	raw, _ := json.Marshal(in)
	receipt := func(reason string) string {
		if s.sc.Breaks == breaksReceipt {
			return strings.TrimSuffix(reason, " "+s.id)
		}
		return reason
	}
	for _, group := range s.config.Hooks[event] {
		for _, h := range group.Hooks {
			said, err := give(s.hookCommand(h.Command), raw, s.sc.HookSocket)
			var a struct {
				Decision, Reason   string
				HookSpecificOutput struct{ PermissionDecision, PermissionDecisionReason string }
			}
			_ = json.Unmarshal(said, &a)
			status, entries := "completed", []map[string]string{}
			switch {
			case err != nil:
				status = "failed"
				entries = append(entries, map[string]string{"kind": "error", "text": "hook exited with code"})
				if h.OnFailure == "block" {
					status = "blocked"
					entries = append(entries, map[string]string{"kind": "feedback", "text": "a required hook failed"})
				}
			case a.Decision == "block":
				status = "blocked"
				entries = append(entries, map[string]string{"kind": "feedback", "text": receipt(a.Reason)})
			case a.HookSpecificOutput.PermissionDecision == "deny":
				status = "blocked"
				entries = append(entries, map[string]string{"kind": "feedback", "text": a.HookSpecificOutput.PermissionDecisionReason})
			}
			text, _ := json.Marshal(entries)
			// The id of a run for a tool call ends with the call's (0.180.0, from the source).
			run := "hook:0:/a/path/" + settingsName
			if call, ok := more["tool_use_id"].(string); ok && s.sc.Breaks != breaksRunID {
				run += ":" + call
			}
			s.out(`{"method":"hook/completed","params":{"threadId":%q,"turnId":%q,"run":{"id":%q,"eventName":%q,"handlerType":"command","executionMode":"sync","scope":"turn","status":%q,"entries":%s}},"emittedAtMs":1}`,
				s.id, turn, run, strings.ToLower(event[:1])+event[1:], status, text)
			blocked = blocked || status == "blocked"
		}
	}
	return blocked
}

// tools runs what a test leaves in the working folder as the model's tool calls: after
// the guard, in a process group of its own, as a child of the confined server.
func (s *standInThreads) tools() {
	for {
		time.Sleep(5 * time.Millisecond)
		raw, err := os.ReadFile(toolFile)
		if err != nil {
			continue
		}
		_ = os.Remove(toolFile)
		said := []byte("the guard refused it")
		if !s.hook("PreToolUse", "t", map[string]any{"tool_name": "Bash", "tool_input": map[string]any{"command": string(raw)}, "tool_use_id": "call_t"}) {
			cmd := exec.Command("/bin/bash", "-c", string(raw))
			cmd.Env, cmd.SysProcAttr = s.toolEnv(), &syscall.SysProcAttr{Setpgid: true}
			said, _ = cmd.CombinedOutput()
		}
		_ = os.WriteFile(toolOut+".tmp", said, 0o600)
		_ = os.Rename(toolOut+".tmp", toolOut)
	}
}
