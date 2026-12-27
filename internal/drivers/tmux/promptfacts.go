package tmux

// Prompts the agent raised, read from the runtime's hooks (muster #663,
// docs/adr/663): this driver's half.
//
// A session is started with hooks that keep what the runtime says it is about
// to ask, in a directory of the session's own, beside the ones that deliver a
// waiting message (nextturn.go). A read whose screen shows a dialog fills it in
// from the event that matches it; internal/promptevent holds the matching. The
// screen alone still decides that a dialog is open.
//
// # A sandboxed session gets none
//
// A tool call inside a sandbox runs with the same write grants as the hook it
// started beside. A hook there could keep nothing that the confined agent could
// not also write, so it could change the words a person approves. Such a session
// is started without these hooks, its directory of events is outside the part it
// may write, and its prompts are read from the screen as before.

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/logtext"
	"github.com/futurelastic/muster/internal/promptevent"
)

// promptHookArg is the subcommand of the service's binary the hooks run.
const promptHookArg = "prompt-hook"

// maxMatchedPrompts bounds how many runs this driver remembers a matched event of.
const maxMatchedPrompts = 1024

// promptClearEvents are the hooks that drop an event once it is over. The one
// that keeps it is PermissionRequest.
var promptClearEvents = []string{
	promptevent.EventPostToolUse, promptevent.EventPostToolFailure,
	promptevent.EventUserPromptSubmit, promptevent.EventStop, promptevent.EventSubagentStop,
}

// promptHooks are the hooks that keep a session's open prompts in dir. Whatever
// happens they write nothing and exit 0: a hook's output can decide a
// permission request or be read by the model, and this one must do neither.
func promptHooks(exe, dir string) []sessionHook {
	run := fmt.Sprintf("%s %s --dir %s >/dev/null 2>&1; exit 0", shQuote(exe), promptHookArg, shQuote(dir))
	hooks := []sessionHook{{event: promptevent.EventPermissionRequest, command: run}}
	// With nothing open there is nothing to drop, and these run often enough
	// that the binary is not started to find that out.
	clear := fmt.Sprintf(`test -n "$(ls -A %s 2>/dev/null)" || exit 0; %s`, shQuote(dir), run)
	for _, event := range promptClearEvents {
		hooks = append(hooks, sessionHook{event: event, command: clear})
	}
	return hooks
}

// foldPromptFacts fills in the prompt of one session's read from its hooks'
// events. It only ever adds to what the screen showed, and leaves st as it is
// when nothing matches. It may run the multiplexer, so d.mu must not be held.
//
// An event that matched is removed once the session is read with its composer
// back: that dialog is over, whether or not a hook said so (Escape says
// nothing). Also when nothing was taken from it because another one matched too.
func (d *Driver) foldPromptFacts(ctx context.Context, rows []paneRow, r paneRow, st *fleet.SessionState) {
	root := d.nextTurnRoot()
	if root == "" || r.dead {
		return
	}
	key := fmt.Sprintf("%s/%d", r.paneID, r.created.Unix())
	if st.Prompt == nil {
		// Only a composer that was read says the dialog is gone; a capture that
		// failed or a screen not understood says nothing.
		if st.Status == fleet.StatusIdle || st.WaitingOn == fleet.WaitingUnsentInput {
			d.retirePrompts(key)
		}
		return
	}
	for _, id := range d.sessionDirsFor(ctx, rows, onlySession(r.session))[r.paneID].hooked {
		spool := promptevent.Spool{Dir: filepath.Join(root, id, promptevent.DirName)}
		events, err := spool.Open()
		if err != nil {
			log.Printf("tmux: a prompt is read from the screen alone: its events could not be listed: %s (#663)",
				logtext.Text(err.Error(), logErrorMax))
		}
		filled, matched, ok := promptevent.Apply(st.Prompt, events)
		if len(matched) == 0 {
			continue
		}
		for _, e := range matched {
			d.notePromptMatched(key, filepath.Join(spool.Dir, e.File))
		}
		if ok {
			st.Prompt = filled
		}
		return
	}
}

func (d *Driver) notePromptMatched(key, path string) {
	d.promptMu.Lock()
	defer d.promptMu.Unlock()
	if d.promptMatched == nil || len(d.promptMatched) >= maxMatchedPrompts {
		d.promptMatched = map[string][]string{}
	}
	if !slices.Contains(d.promptMatched[key], path) {
		d.promptMatched[key] = append(d.promptMatched[key], path)
	}
}

func (d *Driver) retirePrompts(key string) {
	d.promptMu.Lock()
	paths := d.promptMatched[key]
	delete(d.promptMatched, key)
	d.promptMu.Unlock()
	for _, p := range paths {
		_ = os.Remove(p)
	}
}
