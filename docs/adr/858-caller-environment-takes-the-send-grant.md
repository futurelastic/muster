# Caller environment takes the send grant (muster #858)

## Context

A create's `env` was accepted from a caller holding `create` without `send`. The
other fields that give a new session more than a plain create does (`trustCwd`,
`consents`, the wider permission modes, `mcpConfig`, `settings`) need both, and
the environment a process is started with can do as much as any of them.

## Decision

The owner ruled: **a create that carries `env` needs `send` as well as
`create`.**

- The grant is by field. Any non-empty `env` takes `send`, whatever it names; an
  absent, `null` or empty one takes nothing more.
- `revive` is the other route that hands a new process a caller's environment,
  so it takes `send` too. `env` is required there, so every revive needs both.
  The values are not kept, so a revive's values are whatever its caller says:
  with `create` alone it could give a waiting session an environment nobody who
  may send had chosen.
- The paced relaunch already needed `create` and `send`.
- The grant a field needs is fixed in the code, not in configuration.

## Rejected

- **Refuse only a list of harmful variables.** Such a list is never complete.
- **Leave it and say so in the docs.**

## Consequences

- A client that passed `env`, or revived sessions, with `create` alone is now
  refused `401`. It needs `send`, or must stop passing `env`.
- A relayed call is judged as every send-gated field is: by the machine that owns
  the session, against the grants it gives the relaying machine. The entering
  machine checks only the route's own grant and `relay`, so what a caller gets
  through a peer is bounded by what that peer gives the relaying machine, not by
  the caller's own `send` here. This decision does not change that.
- A machine with no principal table is unaffected.
