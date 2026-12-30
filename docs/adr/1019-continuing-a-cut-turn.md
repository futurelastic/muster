# 1019 — A client can read the rest of a cut turn

Status: **accepted** (muster #1019).

## Context

`GET /v1/machines/{machine}/sessions/{id}/turns` cuts a turn at
`MaxTurnTextBytes` (64 KiB) and marks it `"truncated": true`. That protects one
response from an unbounded read, but the rest of the turn was unreachable: a
caller could neither read what the agent said after the cut nor tell whether
more existed. Every runtime already holds or can fetch the whole turn.

## Decision

- A cut turn keeps its existing `text` and `truncated` and gains an additive
  `"rest"` cursor. A client sends it back on the same route as `rest`, without
  `since` or `limit`. The continuation response holds exactly one turn: its
  `text` is the next chunk (at most 64 KiB, cut on a UTF-8 rune boundary),
  `offset` is the UTF-8 byte offset where that chunk starts, and `truncated`
  and a fresh `rest` are present while more follows. Concatenating chunks in
  order reconstructs the turn. A continuation is not a page: `"next"` is
  present and empty (`""`), and there is no `pending`.
- The default page is unchanged: no `rest`, `offset`, or continuation is
  needed to read turns as before. A peer or relay that predates `rest` ignores
  the query and answers its newest page. The relaying machine accepts a
  continuation answer only when it holds exactly one turn with `offset > 0`;
  anything else is `501 unsupported` (`ErrorUnsupported`), never passed off as
  the rest of the turn.
- A cursor binds the conversation and the place in its record, so a rewritten
  or replaced turn is `409` (`ErrAmbiguousTarget`), as is a cursor of another
  conversation; a malformed cursor is `400`. A continuation that cannot be
  served says to read the turns again for a fresh page.
  - terminal: the record line offset and a digest of the joined text blocks;
    its conversation is the record filename, not the session id.
  - opencode: session id and start time, message id and digest, re-read through
    the anchored message list (the same one-message-per-id choice as `since`,
    not a different single-message read).
  - codex and ACP: thread/session id, start time, the exact journal mark
    (sequence, index, stamp) and offset. No digest is needed: the journal's
    frame number and time already name the frame, and a missing or changed mark
    is refused rather than continued as another turn. ACP's frame collector
    keeps only one page past the offset on a continuation, not the whole turn.
- The service validates the query before reaching a driver, audits the read as
  a content read with `from=rest`, and never logs the cursor or text. The
  existing `send` grant and `startedAt` corroboration are unchanged.
- One limit is not lifted. On the terminal runtime a turn whose record line is
  over 1 MiB (`recordLineLimit`; the runtime's whole entry, JSON included) is not
  served at all, not even cut: the reader skips the line, so there is no turn, no
  `truncated` and no `rest`.

## Consequences

A client can read a long agent answer in bounded chunks (on the terminal
runtime, up to the record-line limit above), and a turn that changes between
chunks is refused rather than stitched from two different texts. Memory in the ACP reader is bounded by the open message
itself, as the runtime has already written it; a turn still in flight stays
held as before. Reason it is allowed, and what it can expose, remains ADR 258.
