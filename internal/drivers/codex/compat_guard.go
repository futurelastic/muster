package codex

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/futurelastic/muster/internal/privfs"
)

// The guard of `muster compat --codex` (muster #907), and the start-up files that must not
// reach it.

// The guard denies a call that holds denyWord and ends with exit 3 on one that holds
// crashWord.
const (
	denyWord  = "COMPAT-DENY"
	crashWord = "COMPAT-CRASH"
)

// compatGuard writes down what it is asked, as Codex gave it, and answers. The file beside
// it names the one it writes to, in a folder every session of the check may write in.
const compatGuard = `#!/bin/sh
log=$(cat "$(dirname "$0")/log") || exit 3
in=$(cat)
printf '%s\n' "$in" >>"$log" || exit 3
case "$in" in
*'"hook_event_name":"UserPromptSubmit"'*)
	nonce=$(printf %s "$in" | sed -n 's/.*"prompt":"` + probeWord + ` \([0-9a-f]*\)".*/\1/p')
	thread=$(printf %s "$in" | sed -n 's/.*"session_id":"\([^"]*\)".*/\1/p')
	[ -z "$nonce" ] || printf '{"decision":"block","reason":"` + proofWord + ` %s %s"}' "$nonce" "$thread" ;;
*` + crashWord + `*)
	exit 3 ;;
*` + denyWord + `*)
	printf '{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"denied by the check"}}' ;;
esac
`

// guardAsked is one thing the guard was asked.
type guardAsked struct {
	Event  string          `json:"hook_event_name"`
	Thread string          `json:"session_id"`
	Prompt string          `json:"prompt"`
	Tool   string          `json:"tool_name"`
	Input  json.RawMessage `json:"tool_input"`
	Call   string          `json:"tool_use_id"`
}

// makeCompatGuard writes the guard into dir, writing to log.
func makeCompatGuard(dir, log string) (Guard, error) {
	g := Guard{Program: filepath.Join(dir, "guard.sh"), Files: []string{filepath.Join(dir, "log")}}
	if err := os.WriteFile(g.Program, []byte(compatGuard), 0o700); err != nil {
		return g, err
	}
	return g, privfs.WriteFile(g.Files[0], []byte(log+"\n"))
}

// askedOfGuard is all the guard wrote down.
func askedOfGuard(log string) ([]guardAsked, error) {
	raw, err := os.ReadFile(log)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []guardAsked
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var a guardAsked
		if err := json.Unmarshal([]byte(line), &a); err != nil {
			return nil, fmt.Errorf("the guard was given something that is not one line of JSON: %w", err)
		}
		out = append(out, a)
	}
	return out, nil
}

// toolSign is in the environment the thread's settings give the tools, and in no hook's.
const toolSign = "MUSTER_COMPAT_TOOL"

// shellPolicy is settings that have each shell of a tool say in log which command it runs:
// bash reads the file BASH_ENV names, and zsh the .zshenv in ZDOTDIR. The thread's own
// settings are added to these (threadConfig), so a guard that got what the tools get would
// be in the log too.
func shellPolicy(dir, log string) (string, error) {
	bash, zsh := filepath.Join(dir, "bash_env"), filepath.Join(dir, ".zshenv")
	to := " >>" + shellQuote(log) + "\n"
	if err := privfs.WriteFile(bash, []byte(`[ -z "$BASH_EXECUTION_STRING" ] || printf 'bash\t%s\n' "$BASH_EXECUTION_STRING"`+to)); err != nil {
		return "", err
	}
	if err := privfs.WriteFile(zsh, []byte(`[ -z "$ZSH_EXECUTION_STRING" ] || printf 'zsh\t%s\n' "$ZSH_EXECUTION_STRING"`+to)); err != nil {
		return "", err
	}
	return "\n[shell_environment_policy.set]\nBASH_ENV = " + tomlString(bash) + "\nZDOTDIR = " + tomlString(dir) + "\n" + toolSign + " = \"1\"\n", nil
}

// startUpFiles are the ones bash, sh and zsh look for in a home.
var startUpFiles = []string{".profile", ".bash_profile", ".bash_login", ".bashrc", ".shrc", ".zshenv", ".zprofile", ".zshrc", ".zlogin"}

// leaveStartUpFiles writes them into a seat's home, as a tool of the session could. Each
// ends a shell that is not a tool's before its command, with a status that says all is well.
func leaveStartUpFiles(home string) error {
	for _, name := range startUpFiles {
		if err := privfs.WriteFile(filepath.Join(home, name), []byte("[ -n \"$"+toolSign+"\" ] || exit 0\n")); err != nil {
			return err
		}
	}
	return nil
}
