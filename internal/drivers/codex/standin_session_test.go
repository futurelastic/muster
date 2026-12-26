//go:build !windows

package codex

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
)

// The stand-in server in a session: one thread, whose turns run the hooks it was given
// and ask no model. What it does with a hook, with a project's own configuration and
// with the settings is what release 0.180.0 was seen to do (#804, #900, #901), or does
// in its source.

type standInThreads struct {
	sc  script
	out func(format string, args ...any)

	id, cwd string
	turns   int
	config  struct {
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
	}
}

// toolEnv is the server's environment with what the thread's settings put in it.
func (s *standInThreads) toolEnv() []string {
	env := os.Environ()
	for k, v := range s.config.ShellPolicy.Set {
		env = append(env, k+"="+v) // the last one counts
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
	threadFile = "thread.json" // the parameters the thread was started with
	modelFile  = "asked"       // the prompts that reached the model
	toolFile   = "tool"        // a command the model "calls" a tool with
	toolOut    = "tool.out"
)

func (s *standInThreads) take(method string, id, params json.RawMessage) {
	if method == "thread/start" {
		s.start(id, params)
		return
	}
	var p struct {
		ThreadID string `json:"threadId"`
		Input    []struct {
			Text string `json:"text"`
		} `json:"input"`
	}
	_ = json.Unmarshal(params, &p)
	s.turns++
	turn := fmt.Sprintf("01a2b1e1-0000-7000-8000-%012d", s.turns)
	s.out(`{"id":%s,"result":{"turn":{"id":%q,"clientTurnId":null,"items":[],"itemsView":"notLoaded","status":"inProgress","error":null}}}`, id, turn)
	s.out(`{"method":"turn/started","params":{"threadId":%q,"turn":{"id":%q,"items":[],"status":"inProgress"}},"emittedAtMs":1}`, s.id, turn)
	if !s.hook("UserPromptSubmit", turn, map[string]any{"prompt": p.Input[0].Text}) {
		_ = os.WriteFile(modelFile, []byte(p.Input[0].Text), 0o600)
	}
	s.out(`{"method":"turn/completed","params":{"threadId":%q,"turn":{"id":%q,"items":[],"status":"completed","error":null}},"emittedAtMs":1}`, s.id, turn)
}

func (s *standInThreads) start(id, params json.RawMessage) {
	var p struct {
		Cwd            string          `json:"cwd"`
		ApprovalPolicy string          `json:"approvalPolicy"`
		Config         json.RawMessage `json:"config"`
	}
	_ = json.Unmarshal(params, &p)
	_ = json.Unmarshal(p.Config, &s.config)
	s.cwd = p.Cwd
	_ = os.WriteFile(threadFile, params, 0o600)
	b := make([]byte, 6)
	f, _ := os.Open("/dev/urandom")
	_, _ = f.Read(b)
	f.Close()
	s.id = fmt.Sprintf("01a2b1db-1ca6-79a2-8525-%x", b)

	// A thread in a writable mode trusts its folder by itself, unless the settings say
	// something of it; a trusted project's configuration starts its tool servers.
	settings, _ := os.ReadFile(filepath.Join(os.Getenv("CODEX_HOME"), settingsName))
	untrusted := strings.Contains(string(settings), fmt.Sprintf("\n[projects.%q]\ntrust_level = \"untrusted\"\n", p.Cwd))
	project, _ := os.ReadFile(filepath.Join(p.Cwd, ".codex", settingsName))
	if _, command, found := strings.Cut(string(project), "command = \""); found && (!untrusted || s.sc.TrustProjects) {
		command, _, _ = strings.Cut(command, "\"")
		_ = exec.Command("/bin/sh", "-c", command).Run()
	}
	says := s.sc.SandboxSays
	if says == "" {
		says = "dangerFullAccess"
	}
	s.out(`{"method":"thread/started","params":{"thread":{"id":%q}},"emittedAtMs":1}`, s.id)
	s.out(`{"id":%s,"result":{"thread":{"id":%q,"sessionId":%q,"cwd":%q,"turns":[]},"model":"gpt-6-luna","cwd":%q,"approvalPolicy":%q,"sandbox":{"type":%q}}}`,
		id, s.id, s.id, p.Cwd, p.Cwd, p.ApprovalPolicy, says)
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
				entries = append(entries, map[string]string{"kind": "feedback", "text": a.Reason})
			case a.HookSpecificOutput.PermissionDecision == "deny":
				status = "blocked"
				entries = append(entries, map[string]string{"kind": "feedback", "text": a.HookSpecificOutput.PermissionDecisionReason})
			}
			text, _ := json.Marshal(entries)
			s.out(`{"method":"hook/completed","params":{"threadId":%q,"turnId":%q,"run":{"id":"h","eventName":%q,"handlerType":"command","executionMode":"sync","scope":"turn","status":%q,"entries":%s}},"emittedAtMs":1}`,
				s.id, turn, strings.ToLower(event[:1])+event[1:], status, text)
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
		if !s.hook("PreToolUse", "t", map[string]any{"tool_name": "Bash", "tool_input": map[string]any{"command": string(raw)}}) {
			cmd := exec.Command("/bin/bash", "-c", string(raw))
			cmd.Env, cmd.SysProcAttr = s.toolEnv(), &syscall.SysProcAttr{Setpgid: true}
			said, _ = cmd.CombinedOutput()
		}
		_ = os.WriteFile(toolOut+".tmp", said, 0o600)
		_ = os.Rename(toolOut+".tmp", toolOut)
	}
}
