# A row between the options and the footer hides the whole dialog

The guard #382 added is strict on purpose: a numbered run is the dialog the
footer belongs to only when nothing but chrome stands between its last option
and the footer. Any other row there sets `footerStray`, and the parser returns
no prompt rather than answer from a list that may be transcript.

## What broke

Claude Code raises a write-permission dialog when a hook flags a file write. It
offers `1. Yes` and `2. No`, then paints one row of its own before the footer:

    ↑ 85 more lines · flagged by a hook
    Tab to amend · ctrl+x ctrl+k twice to stop background agents · Esc to cancel

The row says how much of the file preview is cut off and why the dialog was
raised. The parser did not know it, counted it as a stray row, and refused the
dialog: `state.prompt` null, status unknown, `respond` refused, and the session
held until someone answered at the terminal.

The footer was never the problem: the issue's own first guess was its wording,
which already matched.

## The rule

`isDialogOverflowNotice` reads the row as chrome, like a rule: an arrow, a
count, "more lines", and at most one reason from `dialogNoticeSuffixes`. A row
with any other reason is still stray, so a screen the classifier has not been
measured on reads as no prompt rather than as a guessed one. Check `F-DIALOG`
in `muster compat` fails when the runtime stops printing the known reason.

A narrow pane does not wrap the row. The runtime cuts it at whatever character
the width falls on and ends it in `…` (muster#825, measured on 2.1.358):

| pane columns | the row |
|---|---|
| 38 and wider | `↑ 101 more lines · flagged by a hook` |
| 36 | `↑ 102 more lines · flagged by a ho…` |
| 28 | `↑ 48 more lines · flagged …`, `↑ 219 more lines · flagged…` |
| 24 | `↑ 232 more lines · fla…` |
| 20 | `↑ 234 more lines ·…` |
| 18 | `↑ 258 more lines…` |
| 16 | `↑ 366 more lin…` |

So a row ending in `…` is the notice when what follows "more lines" begins
` · ` and a known reason, and is shorter than the whole of it. A different
reason cut before the point where it differs from a known one cannot be told
apart, and is read as the notice. A cut into "more lines" itself (16 columns)
is not read.

The same pane wraps the footer onto two rows. That needs nothing: `tab to
amend` stays on the first.

Both options are also redacted verbatim (`Yes`, `No`, exact match only) so a
corpus capture of this dialog can carry them.

A menu is named a tool permission when its footer is `Tab to amend` and its
options open with `Yes` and close with `No`. The footer is the one no other
menu paints, and an agent's own question always ends in the runtime's
free-text and chat rows. Neither test alone is enough: `Yes`/`No` under another
footer is not claimed.

## Where

`internal/drivers/tmux/classify.go` (`isDialogOverflowNotice`, `readPrompt`),
`redact.go`, corpus case `hook-flagged-write-permission`.
