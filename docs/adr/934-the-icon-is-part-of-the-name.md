# 934 — a session's icon is part of its name, and `marker` is removed

**Status:** accepted (muster #934). Supersedes [165](165-applied-marker-is-a-read-only-session-field.md).
Both steps are built: #934 marked the three deprecated, and #935 removed them.

## Context

The `marker` a create sends is added to the end of the session's name, and is published a second time
as the read-only `marker` field (ADR 165). A rename changes the name and never the field, so after one
the two disagree, and a consumer cannot tell which of them is meant.

## Decision

**The name is the only home of the icon.** A caller puts it at the end of `name`, and a consumer reads
it there. The service keeps it last when it has to number a taken name: `alpha-2💬`, not `alpha💬-2`.

Three things were deprecated in the first step and removed in the second:

| Removed (#935) | Use instead |
|---|---|
| `marker` on a create | the icon at the end of `name` |
| `marker` on a session | the icon at the end of `name` |
| `markers` in a rule's `appliesTo` | `agents` or `runtimes` |

**The first step (#934) changed no behaviour.** A `marker` sent was still applied, still published
and still matched by rules. The OpenAPI document and the documents marked the three, and `muster
doctor` named each rule in the config that still named a marker (`config.markers`).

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

## Step two: the removal (muster #935)

- **A create that sends `marker` is refused.** Any value — `""` and `null` included — answers `400
  invalid`, telling the caller to put the icon at the end of `name`. The refusal comes before the
  body digest, the driver and any peer relay, so a local and a relayed create answer the same.
  `Session` no longer carries `marker`, and the OpenAPI document drops it.
- **A configuration that names `markers` is refused when it loads.** `parseConfig` walks the JSON
  and refuses every rule that carries the key, naming each by its place in the file
  (`createPolicy[0]`, `sessionEnv[2] (NAME)`, `providerCredentials[0] (openai)`, `opencode.mcp
  "name"`, `codex.mcp "name"`); an empty list is refused too. A refused reload keeps the running
  config; `muster doctor` shows `config.load` `fail`; the `config.markers` doctor row is gone.
- **The icon is read only from the name.** Numbering stays in front of it (`Name-2🎨`). The drivers'
  marker helpers and the `MarkerEnvironment` capability are removed.
- **A session opened before the upgrade keeps its name and never widens without a word.** The
  launch recipe keeps the old JSON key as `LegacyMarker`, read as a flag and never matched; a
  relaunched session gets a recipe without it. A relaunch of a flagged or unrecorded session must
  not widen the sandbox the session was listed under (network, read/write paths, shared package
  cache), else the row is left `sandbox-lost` — before the close and once more before the create,
  which ends a closed row `failed`. A row an older build closed without that record, if it was
  sandboxed, ends `failed` `sandbox-lost`. Driver records drop their marker fields and their
  readers ignore them; the opencode, codex and acp records keep their recorded sandbox.
- **Environment, credentials and tool servers follow the current config.** No record says which
  configured variables or credential a session had. A session opened before the upgrade is matched
  at its next start by its runtime and agent only: the refusal message and the release note say to
  rewrite each rule rather than delete it, and, where unsure, scope by `runtimes` or close and
  reopen the session. `marker-environment` stays a known reason for stored rows and is no longer
  produced.
- **Peers.** A new machine never sends `marker` and drops it from an old peer's session; an old
  machine sending `marker` to a new one sees the 400. An `appliesTo` with no key a reader knows
  means scoped, not everyone, and the live suite treats any present `appliesTo` as scoped.
- **A downgrade needs the old configuration back.**
