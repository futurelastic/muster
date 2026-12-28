# 795: a session is bound to one account and keeps it

## Context

A machine can hold several accounts of one person (ADR 790) and lists them, with a chosen default
(ADR 792). Nothing put a session on one except a `CLAUDE_CONFIG_DIR` in the create's environment,
which nothing recorded past the session's life, and a `sessionEnv` token overrode it.

## Decision

A create may name an account with `account`; one that names none starts on the chosen default. The
session, its resume, its relaunch and its closed record keep it. The rules are in
[spec/api-http.md](../spec/api-http.md) §3.3.

- **The driver decides the binding, the history store keeps it.** Only the driver knows which
  default applied. The history store already survives a restart, a rename and a close; the driver's
  own resume and create records are swept after half an hour.
- **Refuse, never substitute.** An unknown account, a default that is gone and a peer too old to
  carry the field all refuse the create. Saying which other account was used would come after the
  session was already running on it.
- **A bound session is handed nothing else.** `sessionEnv` entries naming a token or the
  configuration folder are withheld, and the agent is started through `env -u`, because the login
  shell and the service's own environment can export a token the staged file cannot remove.
- **A conversation that ran on no account stays on none**, so a default chosen later does not move
  work that is already under way.
- **An account at its limit is still used.** The service does not choose accounts.
- **`create` is enough.** Naming picks among one person's accounts that the machine already holds.
- **The relay asks the peer each time**, not from a cached answer: a peer moved back to an older
  build would drop the field.

## Alternatives rejected

- **Keep the binding only on the multiplexer session.** It ends with the session, which is when a
  resume needs it.
- **Put it on the launch recipe.** The recipe holds what the request asked for and is built before
  the driver runs.
- **Treat a gone default as the machine's own sign-in**, as the list did. A create would start on an
  account nobody chose.

## Limits

- The shared `settings.json` is linked into every account folder, so a token or `apiKeyHelper`
  written there applies to all of them.
- A variable that switches the runtime to another provider is not treated as a credential here.
- The terminal runtime and `codex` bind a named account; the others refuse the field. `codex`
  does it by the seat it takes, one of the account named or of the default (muster #921, ADR 901
  § 1). Its sessions always run on an account, so each reports one.
- What a conversation ran on is kept as long as closed records are; after that a resume is treated
  as a new create.
