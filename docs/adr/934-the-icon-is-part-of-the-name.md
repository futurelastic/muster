# 934 — a session's icon is part of its name, and `marker` is deprecated

**Status:** accepted (muster #934). Supersedes [165](165-applied-marker-is-a-read-only-session-field.md).
The first of two steps is built; the removal is not.

## Context

The `marker` a create sends is added to the end of the session's name, and is published a second time
as the read-only `marker` field (ADR 165). A rename changes the name and never the field, so after one
the two disagree, and a consumer cannot tell which of them is meant.

## Decision

**The name is the only home of the icon.** A caller puts it at the end of `name`, and a consumer reads
it there. The service keeps it last when it has to number a taken name: `alpha-2💬`, not `alpha💬-2`.

Three things are deprecated and leave in a later version:

| Deprecated | Use instead |
|---|---|
| `marker` on a create | the icon at the end of `name` |
| `marker` on a session | the icon at the end of `name` |
| `markers` in a rule's `appliesTo` | `agents` or `runtimes` |

**Nothing changes in behaviour in this step.** A `marker` sent is still applied, still published and
still matched by rules. The OpenAPI document and the documents mark the three, and `muster doctor`
names each rule in the config that still names a marker (`config.markers`).

## Why two steps

A rule that names a marker is a limit on sessions: a sandbox, a credential, a variable. Remove the
field while one exists and the sessions it was written for no longer get that limit. So the operator
is told first, and the field leaves only after.

Rejected: keeping both, which leaves the disagreement after a rename; and removing the field at once,
which drops those limits with no warning.

## Consequences

- **A rule moves before its callers do.** `markers` matches the `marker` a create sends and nothing in
  the name. A caller that starts putting the icon in `name` and stops sending `marker` falls outside
  every rule that names it, at once and without waiting for the removal.
- **A session created that way has no `marker` field.** A consumer that groups by the field moves to
  the name before its callers move.
- **Reading the icon from the name is a suffix test**, which ADR 165 avoided because it is ambiguous
  where an icon is made of the same characters as names are (#90, #96). An icon that is a symbol or an
  emoji is not ambiguous. A fact that must survive a rename belongs in `labels`.
