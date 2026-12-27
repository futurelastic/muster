# 739. What a session sent is read under the record grant

**Status:** accepted.

## Context

A session's send to another session leaves a tool call in the runtime's own
record, a hash in the input audit (ADR 330) and, when it expects an answer, a
request record (ADR 638). None of them holds the text, how the send ended, or
which message answered it. A client that shows the messages between sessions had
nothing to read.

## Decision

- **A new store, `sent`, on the machine of the sending session.** One entry per
  attempt a session made with its own credential, replies included, under the
  send's input-audit id. The request record was not extended: a send that expects
  no answer has no request, and its trimming drops answered requests first.
- **The input audit still stores no text.** It is read under `read`. The text lives
  only in `sent`, which is read under `record` and refused by
  `refuseRecordReads`; with the switch on, no text is kept.
- **Bounds:** 16 KiB of text per message, 1 MiB of text in all, 200 entries per
  session, 2000 per machine, 30 days (the request record's retention, so a late
  answer finds its entry). It is one document rewritten on each change, like the
  request and hold stores, and the text bound keeps that rewrite small: at 2000
  entries (about 1.4 MB) one save measured 11 ms, and a send saves twice.
- **Its own outcome set.** A receipt's outcome answers one call; a sent entry also
  has to say what became of a held message, so it adds `undelivered` and
  `unconfirmed`. A new receipt outcome would be refused by older peers.
- **Updates are safe in any order.** The call that made a hold, the release of the
  hold and a peer's report can finish in any order, so an outcome only moves
  forward: `delivered` replaces anything, an ending replaces `held` and
  `unconfirmed`, `held` replaces only `sending`.
- **A held message on a peer is reported, not polled.** A hold leaves no trace once
  it ends, so polling could not learn how it ended. The sender's machine names its
  entry in `Fleet-Delivery-Id`, a self-signed header an older peer ignores; the
  owner queues a report when the hold ends and hands it over with the loop that
  relays stop notices (ADR 718), which already survives a restart and a lost link.
- **Entries follow the credential, not the name.** A rename keeps them; a session
  started again under the name, or resumed with a new credential, sees none.

## Consequences

Message text between sessions now stays on disk after delivery, in the owner-only
state directory. A busy session can push other sessions' older texts out of the
shared bound, never their outcomes. A closed session's entries stay until they
expire but cannot be read, because an id can be used again. A send that a later
check of the composer completes stays `unconfirmed`.
