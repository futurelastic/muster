# ADR: the record is read backward with a `before` cursor and a `prev` cursor

**Issue:** #529
**Status:** decided — it supersedes one line of [`441-a-sessions-full-record-is-read-under-its-own-grant.md`](441-a-sessions-full-record-is-read-under-its-own-grant.md) ("There is no backward paging, as in `turns`") and nothing else: the grant, the content audit, the operator switch and the refusals of 441 apply to a backward read unchanged
**Extends:** ADR 441 (the route), ADR 442 and 443 (what each runtime emits), ADR 444 (the cursor model)

## Context

ADR 441 gave the record route one direction. Without `since` it returns the most recent
`limit` entries (at most 100), and the cursor `next` only moves forward. A client that opens a
long session therefore sees its newest page and whatever follows; it cannot offer "load
earlier", and nothing on the client's side can work around it, because the cursor is opaque
and a page cannot be asked for by position.

Four questions followed:

1. Is the older-page cursor a `before=` parameter fed by a `prev` that every page carries, or
   a different shape?
2. What does "before" mean for the terminal runtime, whose page is a merge of the
   conversation file and its sub-task files?
3. How does a client learn that it has reached the start, and how does it learn that a peer
   cannot page backward?
4. What happens to a tool call and its result when a page boundary falls between them?

## Decision

### `before=<prev>`, and `prev` and `hasOlder` on the page

A page read without `since`, and a page read with `before`, carries two new keys:

- `hasOlder`: whether the record holds entries before this page. **False is exact** — nothing
  lies behind the page, so the client can say that earlier entries are gone rather than
  guessing. True means the reader found a reason to look further; the page it leads to can
  still be empty, and then says false. The key is written even when false (a pointer on the
  Go type), so a page without the key is distinguishable from a page that says false.
- `prev`: an opaque cursor, present exactly when `hasOlder` is true. Pass it as `before` to
  read the `limit` entries before this page.

`before` and `since` are mutually exclusive (`400`). A page read with `since` carries
neither key: it continues forward and says nothing of what lies behind. A page read with
`before` has `next: ""` — a backward read does not move the forward cursor, and the client
keeps the `next` of the page it follows the record forward from.

The `prev` cursor is its own: a `next` is `400` as `before`, a `prev` is `400` as `since`, and a
cursor of another conversation or session is `409`, as a forward one is. The request is
authorized, audited and refused exactly as a forward read is; nothing about `before` changes
who may read what.

A `before` read of the newest page is not a different cursor model from ADR 444's: that
ADR's cursor is a position to resume forward from, and an event carries one. This one names a
place to read backward from. The two never meet — an event's cursor is passed as `since`.

### The terminal runtime: the place is the entry's key

A forward cursor holds a position in each source file. That cannot be the whole of a
backward cursor, because a sub-task file that was never read has no position, and a file the
newest page had no reason to name must still be found when its time comes. So the place a
backward read starts from is the **key of the oldest entry on the page before it**: the entry's
time, its source (the conversation file sorts before every sub-task, sub-tasks by id) and its
position in that source. That is the order the page's merge already used to break a tie
between sources, and the sources are now always merged in that order, so "the entries before
the key" is one set whichever side of a page boundary a read starts from: no entry is read
twice or skipped, including entries of one instant in different files.

One position is carried besides the key, where in the **conversation** file to look, because
that is the file that grows large: a backward read scans a window back from that place, widening
only as far as it needs, and the cost of page N does not grow with N. Sub-task files are read
whole (they are small) and filtered by the key. A read opens the sub-tasks newest first until the
ones left cannot hold an entry the page would take (their file time is older than the page's
oldest entry), and at most 256.

### A tool call and its result are one message

A call is sent with its result as one `tool` message (ADR 442). A page boundary can fall
between the two lines. A result whose call is before the page is now served as the completed
call (it was dropped from a newest page before, which lost the pair): it takes one place on the
page, at the result's position. The older page then drops that call, which it can see has a
result at or after its cut: a client replaces a held tool message by id, so a `running`
copy arriving later would undo the completed one. A call with no result anywhere is read as
`running` on whichever page holds it, as it is on a newest page.

### `opencode`: the place is a message and a count

The runtime pages its message list backward itself, so the cursor is a message id and
the number of that message's entries that lie before the place (a message of several parts
is several entries, and a page may end inside one). The window widens until it holds the
message and a page's worth of entries before it. A message the record no longer holds, or
holds with fewer entries than the cursor counted, is a `409`. The count of a message still
being written can shift when a running call finishes with more entries; a backward read is
exact for finished messages, which is every message but the last.

### A peer that predates this does not answer with the newest page again

A peer built before this change ignores `before` and answers the newest page. Handed on
as it is, a client would show the same entries twice and believe it had read further back.
The relay driver tells such a peer by the key it never writes: a page answering `before`
without `hasOlder` is `unsupported` ("older build"). No new capability flag is needed:
`hasOlder` on a newest page is how a client learns that this machine pages backward at all,
and a client that does not find it does not offer the control. Reading forward from such a
peer is unchanged.

## Alternatives rejected

**A `before` cursor that is only a position per source, like `since`.** Rejected, for the
reason above: it cannot find a sub-task the newest page never named, and reading it from the
newest page's time would need the same key.

**Numbering the entries** and paging by index. Rejected: an entry's index is not stable in a
record that is still being written (a running call becomes several entries; the terminal
runtime merges files by time), and a client would build assumptions on a number the service
cannot keep.

**A capability flag in `capabilities`** for backward paging. Rejected: the page already says
it, per read, and a flag would be a second statement that can disagree with the first.

**Dropping a call whose result is after the page boundary only when the call is the page's
first entry.** Rejected: a result's call can be anywhere before it, and the rule is one line.

## Consequences

- A client reads a long session's record from its newest page back to its first still-held
  entry: `GET …/record`, then `GET …/record?before=<prev>` until `hasOlder` is false.
- `hasOlder` true can still lead to an empty page (a window of lines the reader leaves out); the
  next page says false. A client treats an empty page with `hasOlder: false` as the start.
- A newest page of the terminal runtime can now hold one message more than before when its
  first entry is a result whose call lies before it; the page is still at most `limit` entries.
- Reads behind the newest page see the record as it is now: an entry written between two
  pages shows on a forward read, not a backward one.
- The normative layer is amended to match: `session-abstraction.md` §2.16 (`hasOlder`,
  `prev`, the `before` query), `api-http.md` §3.2, and
  `docs/api.md`.
