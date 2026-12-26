package codex

import (
	"path/filepath"
	"strings"

	"github.com/futurelastic/muster/internal/guardfiles"
)

// The guard (ADR 901 § 2) is the operator's program that judges every tool call of a
// session before it runs. A session without a working one is refused.
//
// Each start gives the session a copy, in a folder of its own that the session can
// read and run and not write. So the operator can replace the guard under a running
// session, and the next start takes the new one.

// Guard is the operator's guard, as the config file names it: the program Codex's
// hook runs, with no argument, and what it needs beside it.
type Guard = guardfiles.Set

const (
	guardName = "guard"
	// guardTimeout is how long one hook may take, in seconds. One that takes longer
	// has failed, and a failed hook blocks.
	guardTimeout = 30
	// probeWord opens the prompt that asks the guard to prove itself, and proofWord
	// its answer.
	probeWord = "GUARD-PROBE"
	proofWord = "GUARD-OK"
)

// CheckGuard says why the guard cannot be used, or "". The text is the end of a
// sentence for a person and names a file by its last part only.
func CheckGuard(g Guard) string {
	if g.Program == "" {
		return "no guard is configured: `codex.guard.program` must name the program that judges every tool call"
	}
	return g.Check(true)
}

// threadConfig is the `config` of every thread this driver starts. It is built here
// and nowhere else, so the guard and the probe that proves it are never sent apart:
// both are the one program, both block when it fails, and the trust Codex would
// otherwise ask a person for is given to them. A thread without it runs unguarded and
// says nothing (measured).
//
// The program gets a small environment of its own, and not the session's: a script
// language reads start-up files from the home, which the session's tools can write.
//
// home is the seat's, which the tools may write. The server's own HOME is not
// (sessionEnviron), so the tools are given it here. A server that did not follow this
// would leave its tools without a home to write in, and the guard as it is.
//
// servers are the thread's tool servers, nil for none.
func threadConfig(program, home string, servers map[string]any) map[string]any {
	hook := map[string]any{"type": "command", "command": guardCommand(program), "timeout": guardTimeout, "onFailure": "block"}
	config := map[string]any{
		"hooks": map[string]any{
			"PreToolUse":       []any{map[string]any{"matcher": ".*", "hooks": []any{hook}}},
			"UserPromptSubmit": []any{map[string]any{"hooks": []any{hook}}},
		},
		"bypass_hook_trust": true,
		// Text typed into an open terminal does not reach the hook (measured).
		"features":                 map[string]any{"unified_exec_tty": false},
		"shell_environment_policy": map[string]any{"set": map[string]any{"HOME": home}},
	}
	if servers != nil {
		config["mcp_servers"] = servers
	}
	return config
}

func guardCommand(program string) string {
	return "/usr/bin/env -i PATH=" + systemPath() + " LANG=C.UTF-8 HOME=" + shellQuote(filepath.Dir(program)) + " " + shellQuote(program)
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
