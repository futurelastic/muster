# 656 — on opencode, `auto` is bypass with a guard plugin

Status: accepted (2026-12-24, muster #656). Builds on ADR 631 (a definition names
plugins; a named plugin is there or the session is not).

## What was decided

1. **`permissionMode: "auto"` is bypass's posture plus at least one named plugin
   that can check a tool call.**
   The permission block and the outside-directory rules are bypass's. The session
   is started without `--pure`, which would keep the plugin out. Project plugins
   already loaded under `--pure` (#692), and the user's configuration is not in the
   session's environment, so dropping it adds no plugin source a session without
   `auto` does not already have.
2. **No guard, no auto, and never a fallback to bypass.** Refused `unsupported`
   where no definition names a plugin, where the machine has none configured, where
   no named plugin registers a hook before a tool call
   (`tool.execute.before` on 1.x, `execute.before` on 2.x) and in shared mode. The
   refusal names no other mode and carries no `reason`, so no client retries it
   into a session without the guard. The 2.x line was refused outright until #798
   (6 below). Plugins on 2.x are #781.
3. **The guard is judged again at every start.** A session can write its own
   directory, so a relaunch of an `auto` record whose stored definition names no
   plugin is refused rather than run with every tool approved. A revive, and the
   start that wakes a parked session, are judged the same way.
4. **A guard is a plugin with a hook before a tool call; whether its rules are good
   is the operator's judgement.** The loader the driver writes holds the hooks the
   plugin returned, so its receipt says whether `tool.execute.before` is a
   function, and an `auto` start needs at least one named plugin where it is. A
   plugin without it (one that only watches events, say) checks nothing, and alone
   it would make `auto` another name for `bypass`. An ordinary session takes any
   plugin. What the hook allows the service cannot tell: the operator chooses what
   `opencode.plugins` lists. Rejected: counting every named plugin; and a second
   configuration shape that marks a plugin as a guard, which would be a claim
   where the hook is a measurement.
5. **For a tool server's `appliesTo`, `auto` is `bypass`.** Its tools run without
   asking too. Rejected: an `auto` word of its own in the selector, and reading it
   as `default`, which would widen who gets a server the operator kept from
   pre-approved sessions.

6. **On 2.x, what the hook is not asked about is off, and shown to be off**
   (#798). A hook there sees a tool call, and neither a `fetch` inside a script
   of the script tool (`execute`), nor a command a stored automation runs, nor a
   script the worktree tool runs. So a 2.x `auto` session:

   - reads no project configuration, as a 2.x `bypass` session (#778): the
     project is otherwise a source of agent rules that allow a denied tool again,
     of the guard's removal and of automations switched back on. Its `AGENTS.md`
     is copied in by the service;
   - denies the actions `execute`, `automation_*` and `opencode_worktree_create`,
     and sets `automations: false`, both in the server's own configuration and in
     the inline one;
   - is not answered until the runtime shows it. Every agent it lists has to fold
     each of the denied tools to `deny`, matched as the runtime matches an action,
     and the configuration it reports has to have automations off (read as the
     runtime reads it: the last document that sets it wins). Every agent,
     not the session's own: a subagent runs as any listed agent, and an agent's
     own rules come after the top-level ones;
   - learns that a named plugin registered `execute.before` from a receipt: the
     plugin list of 2.x says a plugin is active and not what it registered, so the
     directory the driver writes holds an entry of its own that imports the
     operator's copy and notes the hook.

   The driver admits one 2.x release, so the list of denied tools is that
   release's. A release admitted later has to be measured again (the gated
   `TestV2Plugin_M3_WhatAGuardedAutoSessionIsOffered` pins what a session is
   offered).

   Rejected: denying `execute` alone, which puts what it held in front of the
   model as direct tools; refusing inside the guard, which would leave the rule to
   every operator's plugin and is not asked about a script's `fetch`; judging
   only the session's own agent, which a subagent does not run as; and keeping
   the project's configuration on and checking it once, since it is read again
   while the session runs.

   **What this costs.** A 2.x `auto` session has no Code Mode (a tool server's
   tools are offered to the model directly), no automations, no tool that creates
   a worktree, and none of the project's `opencode.json`, agents or plugins. One
   operator agent that allows a denied tool again (`"permission": {"*": "allow"}`
   does) refuses **every** `auto` start on that machine; the refusal names the
   agent and the tool.

   The proof is of the start. A session that writes an agent into its own
   configuration directory and has the runtime reload is the limit stated below,
   as it is for the copy of the guard.

   **Where it still asks.** The runtime's own default asks before reading a
   `*.env` file, and no rule of the driver's answers it (#882, for `bypass` and
   `auto` alike).

## Limits

Those of ADR 631 stand: a plugin is not a boundary against the project the session
works in, nor against a session set on defeating it. Without a sandbox an `auto`
session can write whatever the service user can, the operator's plugin files
included, unless the guard denies it; the next session takes a copy of the file as
it then stands.

## Measured

On 1.19.6, with a stub model: a shell write outside the working directory parks an
ordinary guarded session on an ask and runs in an `auto` one; the guard's denial
reaches the model in the session and in a sub-agent started with the `task` tool;
the denied command does not run. A plugin that returns only an `event` hook loads
and writes its receipt: it is refused alone in `auto` and taken by an ordinary
session.

On 2.6.6, Linux x64, with a stub model. Without the denies the model is offered
`execute`, a script's `fetch` reaches a listener unasked and a scheduled command
runs. With `execute` alone denied the automation tools and the worktree tool are
offered directly. With all the rules, none of them is offered to the session or
to a subagent, calling one answers that there is no such tool, and the hook is
asked about every tool that is offered. A stored automation due after a restart
ran when automations were on and not when they were off. An agent file in the
server's own configuration directory allowing `execute`, `execute *` or `exec?te`
gives the tool back. Through the driver: a write outside the working directory,
an edit and a tool server's call ran with no ask, the guard refused a shell call,
and the same held after a restart, a revive and the wake of a parked session.
Not measured: macOS and Windows.
