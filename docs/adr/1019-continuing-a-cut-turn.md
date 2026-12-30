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
  order reconstructs the turn. `next` and `pending` are absent from a
  continuation.
- The default page is unchanged: no `rest`, `offset`, or continuation is
  needed to read turns as before. A peer or relay that does not know `rest`
  omits it and refuses a request carrying it, so an old path never silently
  answers from the start.
- Each runtime's cursor binds the conversation and the place in its record to
  a digest of the whole turn's text. A record rewritten so that place no longer
  holds the same text is `409` (`ErrAmbiguousTarget`), as is a cursor of
  another conversation; a malformed cursor or an offset inside a character is
  `400`. The digest is the first 16 bytes of SHA-256 in hex.
  - terminal: the record line offset, text offset and digest of the joined
    text blocks;
  - opencode: session id and start time, message id, offset and digest; the
    message is re-read by id;
  - codex and ACP: the journal mark (sequence, index, stamp), offset and
    digest; the entry is re-read from the journal. ACP's frame collector keeps
    the whole agent message rather than stopping just past one page, or the
    rest could not be read.
- The service validates the query before reaching a driver, audits the read as
  a content read with `from=rest`, and never logs the cursor or text. The
  existing `send` grant and `startedAt` corroboration are unchanged.

## Consequences

A client can read an arbitrarily long agent answer in bounded chunks, and a
turn that changes between chunks is refused rather than stitched from two
different texts. Memory in the ACP reader is bounded by the open message
itself, as the runtime has already written it; a turn still in flight stays
held as before. Reason it is allowed, and what it can expose, remains ADR 258.
