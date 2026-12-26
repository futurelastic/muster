# 631 — an agent definition names tool servers and plugins, and carries commands

Status: accepted (the owner's ruling on #631: **pick by name**, 2026-12-20). Extends the
portable agent definition of #509; the ruling of #466 (only the operator adds a tool
server) stands.

## What was decided

1. **A definition names; it never defines.** Tool servers and plugins are configured by
   the machine's operator (`opencode.mcp`, `opencode.plugins`). A definition lists names,
   and a name that cannot be honoured refuses the start. Rejected: a create carrying full
   server definitions, which would let a caller who may only start sessions make the
   machine launch a process.
2. **Commands are an instruction file**, not the runtime's own `command` configuration.
   Measured on 1.19.6, a configured command's template runs a shell substitution even
   where `bash` is denied, reads an `@path` even where reading is denied, expands
   `{env:…}` and `{file:…}`, and is replaced by a project command of the same name. This
   service also has no call to the command route.
3. **A plugin is copied into the session's directory at each start.** On the 1.x line it is
   loaded through a loader the driver writes: the loader writes a receipt with that start's
   nonce, and a start with no receipt is refused, because the runtime itself does not say that
   a plugin failed to load. On the 2.x line there is no loader and no receipt: the copy is one
   directory per plugin, and the start is held until the runtime lists every named plugin
   `active` (docs/adr/575). Rejected: granting the sandbox the operator's file (under the Linux
   sandbox the runtime also opens the file's parent directory and is refused, so no plugin would
   load); listing the operator's file in the configuration (a failed load is silent).
4. **Refuse rather than degrade.** A part a runtime does not declare
   (`agentSpecParts`) is refused by the service, the peer relay and the driver. **No
   refusal of a definition that names a plugin carries the `agent-spec-unsupported`
   reason or advises leaving something out**, whichever part was refused: the documented
   answer to that reason is to start by agent name, which would run the session without
   its guard. This overrides the plan, which asked for the reason on an undeclared part.
   For the same reason a relay asks the peer what it translates on every create that
   names a plugin, instead of trusting a cached answer.
5. **A definition that uses a part is stored as `definition-parts.json`**, so a build that
   predates the parts finds no definition and refuses the relaunch.

## Limits that were accepted

- A guard plugin is not a boundary against the project the session works in (#692), nor
  against a session set on defeating it: its own directory holds the copy, the loader and
  the stored definition, and a session with a shell holds its server credential (#514).
- Naming a plugin needs no grant beyond `create` (ruled at review): the operator chooses
  which plugins exist, and a caller can already leave one out. So the operator must not
  list a plugin that approves permission requests by itself.
- The 2.x runtime line takes a plugin of its own shape, one directory per plugin, and the start is
  refused unless the runtime lists every named plugin `active` by its directory (docs/adr/575, #781).

## A note for the next test

On 1.19.6 the first request a new session sends to the model is the title generator's: it
carries the user's words and none of the instructions. A test that looks for instruction
text must wait for the request that holds it, not for the first one that holds the prompt.
