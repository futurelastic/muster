# ADR 567 — a service in the desktop context with no session server fails doctor and is not updated blind

Status: accepted (muster #567). Builds on #336 (the server-context guard), #545 (a
named session server) and #480 (the Background domain and the login item).

## Context

The guard (#336) refuses a create that would start the session server from any
launchd context but `Background`. Before #545 that rarely bit a service in the
desktop (`gui/<uid>`) domain: the sessions lived on the multiplexer's default
server, which already ran, and a create into a running server starts nothing.
#545 moved the sessions to a server of their own. After an update that server does
not exist; the first create must start it; and a service in `gui/<uid>` is refused.
Sessions already running keep working, so the outage showed only when something
needed a new session, and `doctor` reported a warning at most.

The unit sat in `gui/<uid>` on the affected machine because its plist had lost
`LimitLoadToSessionType=Background` in a later rewrite. Without that key launchd
refuses `launchctl bootstrap user/<uid>` with `5: Input/output error` from any
shell (it is not a remote-shell limit: with the key put back, `service restore`
moved the unit on the first try over a remote shell).

## Decision

- **The guard stays.** Neither the override nor a rollback is the fix.
- **`doctor` row `service.domain` fails** when the unit is loaded in `gui/<uid>`
  only and the named server does not answer (`list-sessions -L <name>`, with the
  binary and name from the environment, else from the installed unit). Any other gui
  state stays a warn; a probe that cannot tell stays a warn.
- **`doctor` row `service.unit` fails** when the installed unit lacks
  `LimitLoadToSessionType=Background`, and `service status` has the same `limit`
  row. A refused `bootstrap user/<uid>` names the missing key as the cause.
- **`service restore` puts that key back**, and nothing else in the unit, before it
  loads. It is the recovery command, and the cause is the one thing that stops it
  from working; `install` writes the whole unit afresh, key included, and says
  nothing new.
- **`install` moves the copy or refuses before it writes anything.** A copy that
  would end the sessions when it stops was refused at the load, after the installed
  binary had been replaced: the copy's own restart (its `KeepAlive`) then ran the new
  build in the desktop context. It is now a read-only step ahead of the first write,
  exit 3. `install` runs its `doctor` with `service.domain` skipped: it is the repair.
- The create refusal names `muster service restore` and the two doctor rows.

## Rejected

- Refusing a move from a shell outside the desktop session. First written from a
  reading of the incident (the bootstrap failed over a remote shell); the cause turned
  out to be the missing key, and the refusal would have blocked a path that works.

## Not covered

An updater that installs the new binary without going through `service install`,
and does not restart the unit, leaves the version that runs and the version on disk
different. Anything that later restarts a unit still in `gui/<uid>` then runs the
new build there. `doctor` now fails for that state; preventing it belongs to that
updater.
