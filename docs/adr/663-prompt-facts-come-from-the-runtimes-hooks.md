# 663: what a prompt says comes from the runtime's hooks, that it is open from the screen

## Context

A prompt was read from the rows of the screen alone. A screen wraps, joins and cuts off: a long command
asking for permission showed only its end, with `questionPartial: true`, and the person approving it could
not see what it started with. The runtime knows exactly what it is asking and will tell a hook.

Ruled by the owner on 2026-12-20: read agent-raised prompts from the runtime's hook events, keep the
screen as the fallback. The model is that of muster #54: a fact with a time and a provenance, from a
source that may only add to what the screen shows.

## Measured (runtime 2.1.358, against a stand-in model)

- `PermissionRequest` fires for a tool permission and for `AskUserQuestion`, and not for a call nobody is
  asked about. It carries the tool's name and input. It carries **no id of the call and no menu labels**.
- It runs beside the dialog, not before it. `PreToolUse` runs before and delays the dialog.
- An approval or answer is followed by `PostToolUse`; its input holds the request's, and for a question the
  answers too. **A refusal or Escape is followed by no hook at all.**
- A sub-agent's request carries `agent_id`. The main turn's `Stop` runs while a background sub-agent can
  still be waiting on a permission.
- A dialog for a long command or new file is cut from the top: the screen shows the end and the ask.
- A tab inside a line is drawn as a run of spaces.

## Decision

- **The service's own hooks**, added to the one settings document a session is launched with:
  `PermissionRequest` keeps an event in a directory of the session's; `PostToolUse`,
  `PostToolUseFailure`, `UserPromptSubmit`, `Stop` and `SubagentStop` drop it. They write nothing and
  exit 0 whatever happens, because a hook's output can decide the permission.
- **`hooks` stays off the list of settings a caller may pass** outside bypass mode (#254). The service adds
  its own after that check.
- **An event is used only where the screen shows it.** Per tool, since a permission menu's labels are not
  in the event:
  - `AskUserQuestion`: the question's text and every option label, on the tab shown;
  - `Bash`: the command read as whole rows of the dialog; where the dialog is cut, its end. White space
    may be lost only where a row ends, so a command that differs by a space does not stand in;
  - `Write`, cut off only: every numbered row on screen is that line of the file, to the last line.
- **Where several open events fit the dialog and would not say the same words, none is used.** Two sub-agents
  can wait at once, and a refused request leaves its event behind. A cut dialog shows only an end that two
  commands or two files can share; two commands can differ in a space lost where a row ends; two questions can
  differ only in what their options describe. The screen cannot say which is asked, so its read stands,
  `questionPartial` included. Words too long to report still count as differing. Where they all say the
  same, the newest is taken. The same holds for two questions of one `AskUserQuestion` call.
- **The screen keeps** that a dialog is open, its kind, highlight, nonce, and the number of options.
- **Retiring.** The hooks drop events. Because Escape runs none, the driver also removes every event that
  matched a dialog, used or not, once the session is read with its composer back.
- **A sandboxed session gets no prompt hooks.** A tool call inside the box runs with the same write grants
  as a hook started there, so it could forge an event and change what a person reads before approving.
  Its prompts are read from the screen.
- **`contentSource: "hook"` and `contentAt`** on the prompt say where its words came from.
- **`muster compat` F-PROMPTHOOK** raises the three dialogs on a candidate and fails when a field is renamed
  or dropped. It warns and does not gate: the loss is the old screen read, not a wrong answer.

## Rejected

- **Matching a permission by its option labels**, as the issue first put it: the event carries none.
- **Rewriting every tool's dialog from its input** (`Edit`, a tool server's, a fetch): the dialog holds a
  diff or warnings of the runtime's own that the input does not, and replacing the rows would drop them.
  These keep the screen's read.
- **`PreToolUse`**, which has a call id: it runs for every call and holds up the dialog.
- **Loosening the match to ignore all white space:** it lets one command stand for another.
- **Taking the newest of several events that fit:** the older one can be the one on screen, so a person would
  approve from another request's words, marked as whole.
- **Hooks in a sandbox with a signed event:** the key would be readable by what it is meant to shut out.

## Consequences

- A prompt's words can change between two reads of one dialog, when the event lands after the first look.
  The `nonce` does not.
- A dialog this does not cover, or whose event does not match, reads exactly as before.
- Anything running as the same user outside a sandbox can write the events directory, as it can already
  write the settings and the runtime's own files. The match against the screen bounds what a forged event
  could change to what the screen does not show: the rows cut off, a line break, a description.
- Only events that are held can be compared. A dialog whose own event is not there (not landed yet, or an input
  over 256 KiB, which is not kept) can still be filled in from one other open request that fits what shows.
  The event has no id of the call, so nothing on screen rules this out. Not seen on the real runtime.
- A session started before this has no hooks and reads as before until it is restarted.
