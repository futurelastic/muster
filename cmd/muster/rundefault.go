package main

// `muster run-default` (muster #985): a program outside the service starts a
// command on the terminal runtime's default account. The command replaces this
// process, so its streams, signals, process id and exit status are its own.

import (
	"fmt"
	"io"
	"slices"
)

// The exit status of a run that did not start the command, as env and nohup
// answer it. Once the command runs, the status is the command's own.
const (
	runRefused    = 125
	runNotStarted = 126
	runNotFound   = 127
)

// runRunDefault handles `muster run-default [--state-dir=DIR] -- <command> [<argument>...]`.
func runRunDefault(args []string, getenv func(string) string, stdout, stderr io.Writer) (handled bool, code int) {
	if len(args) == 0 || args[0] != "run-default" {
		return false, 0
	}
	// Only what comes before `--` is ours: the command's own flags, its --help
	// among them, are never read here.
	own, command := args[1:], []string(nil)
	separated := false
	if i := slices.Index(own, "--"); i >= 0 {
		own, command, separated = own[:i], own[i+1:], true
	}
	p, done, err := parseVerb("run-default", own, stdout)
	if done {
		return true, 0
	}
	if err == nil {
		switch {
		case !separated:
			err = badUsage("run-default", "put -- before the command")
		case len(p.pos) > 0:
			err = badUsage("run-default", "unexpected argument %q before --", p.pos[0])
		case len(command) == 0 || command[0] == "":
			err = badUsage("run-default", "name a command after --")
		}
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return true, 2
	}
	dir, err := keyStateDir(p.StateDir, getenv)
	if err != nil {
		fmt.Fprintf(stderr, "muster run-default: %v\n", err)
		return true, runRefused
	}
	code, reason := execOnDefault(dir, command)
	fmt.Fprintf(stderr, "muster run-default: %s\n", reason)
	return true, code
}
