package main

import (
	"encoding/json"
	"flag"
	"io"
	"time"

	"github.com/futurelastic/muster/internal/promptevent"
)

// promptHookArg is the subcommand the agent CLI runs as a hook to keep the
// prompts it raises (muster #663). Like next-turn-hook it is not a command an
// operator types: the service writes the whole command line into the session's
// settings.
const promptHookArg = "prompt-hook"

// runPromptHook is `muster prompt-hook --dir D`. It reads one hook call on
// standard input and keeps or drops an event in D. It writes nothing and always
// answers 0: what a hook says can decide the permission it was called about, and
// an event that could not be kept only leaves the screen to be read.
func runPromptHook(args []string, stdin io.Reader) int {
	fs := flag.NewFlagSet(promptHookArg, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	dir := fs.String("dir", "", "the session's directory of open prompts")
	if err := fs.Parse(args); err != nil || *dir == "" {
		return 0
	}
	var in promptevent.HookInput
	if err := json.NewDecoder(io.LimitReader(stdin, promptevent.MaxHookInput)).Decode(&in); err != nil {
		return 0
	}
	_ = (promptevent.Spool{Dir: *dir}).Hook(in, time.Now())
	return 0
}
