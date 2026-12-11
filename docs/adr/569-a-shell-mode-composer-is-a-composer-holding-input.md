# ADR 569 — A composer in shell mode is a composer holding input, not a screen without one

**Status:** accepted (2026-12-12)
**Issue:** muster #569 · builds on #216, #134, #149, ruling C on #552

## Context

A finished-turn session read `unknown` with *"turn finished; no composer found in
the pane"* (or, with no spinner line on screen, *"no TUI composer found in pane;
this may be a full-screen interface…"*) and every `input` was refused with *"no
composer has been painted"*. Six sessions on one machine were in that state at
once, for hours; the refusal told the caller to wait for the session to settle,
which it never would.

Measured on a scratch multiplexer server with a real runtime (2.1.345, 80x24),
ruling out first what the report suspected: a tall final answer, a question card
as the last tool call, background shells and sub-agents with the panel below the
composer, and every pane height from 5 to 24 rows all read `found` (or `clipped`
below 8 rows, by #216). None read `absent`.

What did: **shell mode.** A leading `!` typed or *pasted* into an empty composer
switches it to shell mode. The runtime draws `!` where `❯` was, repaints both
rules in another colour and puts a shell-mode hint in the footer. `composerSpan`
walked up from the closing rule for a row opening with `❯`, met the other rule
first, and returned `composerAbsent` — the positive finding "there is no composer
here". On a finished turn that is exactly the #216 branch's evidence string; with
no spinner it is the default branch's. Both variants in the report.

A composer in this state is the worst one to call absent: text pasted into it is
**run as a shell command**, not sent as a message.

## Decision

**A prompt row opening with `!` in the first column, followed by nothing or a
space, is the prompt row of a composer** (`isShellModeRow`), under the same
requirements as any other: fenced above by a rule, closed below by a rule.

- **The row's text keeps its `!`.** `composerText` strips only the `❯` marker, so
  an empty shell-mode composer reads as holding `!`. That is the honest answer —
  the mode is itself unsent input — and it makes the existing machinery do the
  right thing without a new branch: the state is `waiting_input` /
  `unsent_input` with a `composerDigest`; `send` refuses it as it refuses any
  draft (it never reaches the paste); `discard` clears it, because the first
  `C-u` on the empty shell-mode row leaves the mode (measured; `Escape` does too).
- **A `❯` row wins.** The walk keeps climbing past a shell-mode-looking row and
  uses it only if no `❯` row is found above it in the same box, so a wrapped `❯`
  composer whose continuation row happens to open with `!` in column zero is read
  from its first row, as before. (The runtime indents continuation rows two
  spaces; this is a second line of defence, not the first.)
- **Column zero, space after.** `!important` and an indented `! x` are not shell
  rows. Menus and dialogs are read as prompts before any verb reads a composer,
  and the fence requirement is unchanged, so this opens no new way for a dialog
  to read as a composer that the `❯` marker did not already have.
- **The bottom-edge rule (#216) applies to the shell row too:** one that is the
  last row of the pane reads `clipped`.

**The refusal for a screen with no composer admits what it cannot know.** For a
session past its starting window, `noComposerReason` now says the driver cannot
tell why no composer is visible — a slow start, a full-screen interface (a
dialog, a picker, an editor) or a screen it does not recognise — and names the
recovery the #552 ruling allows: close the session and create it again with
`resume` set to its conversation id, which brings the same conversation back on a
fresh screen. It reads no screen text and clears nothing.

**A log line names the shape of what is not attributed.** When a session reads
`unknown` and its composer scan is `composerAbsent`, the service logs, once per
distinct screen, `shape=` — one letter per row (rule, `❯` row, shell row, box row,
blank, other) and the count of rows above the visible pane. No row's text, and
nothing on the API. A session parked on one screen costs one line. The next
composer-less screen that is not shell mode is then measured from the log.

## What this does not claim

The six live sessions' screens were not read (the #552 ruling: no new read of
screen text exposed to clients, and the service's own multiplexer is not reached
from a session). Shell mode reproduces both evidence strings exactly, but the one
traced case in the report was not rescued by `Escape`, which does leave shell mode,
so it may be another shape. The log line is what settles that; this ADR does not.

## Alternatives rejected

- **Treat any `!`-prefixed row between two rules as a composer, whatever its
  column.** Reads a wrapped `❯` composer's continuation as its prompt row and
  under-reports the text above it.
- **Read the footer's shell-mode hint as corroboration.** The footer is replaced
  when text is typed after the `!`, and every extra string this driver depends on
  is one more thing a runtime release can reword (#542, #548).
- **Call a shell-mode composer idle when it is empty.** `idle` means "send it
  work"; the work would be run as a command.

## Reopen when

- The shape log names a recurring composer-less shape that is not a recognised
  dialog or a full-screen interface the runtime draws on purpose.
- A runtime release draws shell mode with another marker, or indents the row.
- The input guard (#53) stops refusing text that begins with `!`: pasted into an
  empty composer it enters shell mode, so the guard and this classifier are two
  independent defences, and compat check G6 holds both against the runtime.
