# 796: removing an account deletes what the machine stores, and only when nothing is bound to it

## Context

A machine can hold several accounts of one person (ADR 790), and a session is bound to one for its
life (ADR 795). Deleting an account's files by hand breaks the sessions that still run on them, and
only the service knows which those are.

## Decision

`DELETE /v1/runtimes/{runtime}/accounts/{id}`. The rules a caller sees are in
[spec/api-http.md](../spec/api-http.md), *The accounts of a runtime*.

- **Delete, never revoke.** No sign-out runs, on either runtime: the same account keeps working on
  other machines. This replaces the `account/logout` that ADR 901 named for a removed seat.
- **Refuse while bound, and move nothing.** The answer lists the sessions; the caller closes them.
- **What binds while the remove runs is kept out**, not looked for afterwards: a create reserves
  its account, a sign-in, add and sign-out share one slot with the remove, and a paced relaunch is
  held off while a session it closed is not yet started again.
- **The record before the files.** The default is written first, so a folder made later under the
  same name is never the default again by leftover.
- **The sign-in file first, then the folder.** The folder is renamed out of the list before it is
  deleted; what a stopped remove leaves is swept at the next start.
- **"No default" is a stored choice.** A create that names no account is refused until one is
  named. Nothing picks one, not even when a single account is left. The Codex runtime keeps its
  rule that the first account signed in on a machine with none is the default.
- **The machine's own sign-in is removable only where it is a file.** Its folder is the runtime's
  own and stays.

Rejected: removing with sessions bound (they lose their sign-in mid-work); moving them to another
account (nothing moves a running session); signing out as part of removing (it revokes the account
on every machine that shares the login).

## Limits

- A session this service did not start is not seen and does not block.
- The system's own credential store (macOS) is neither read nor changed. A sign-in held there
  outlives the folder.
- Not run against a real signed-in account, and not on macOS. The tests use real folders, links,
  files and state, a stand-in multiplexer and a stand-in Codex server.
