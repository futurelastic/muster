# ADR: every input is recorded with a hash of its text, and the record can be read back

**Issue:** #330
**Status:** decided — on the issue's plan; the open choices below were not ruled by the owner and are recorded for review

## Context

A client wants to prove later that a prompt in a session was typed by a person
and not sent by another agent through `POST …/input` — for example, a tool that
accepts a typed approval as consent for an irreversible act. Three things were
true: the engine's transcript marks every user turn the same way; the label
convention in the text is controlled by the sender; and the service's mutation
audit line (actor, route, target, outcome) is a log line — no text hash, nothing
durable, nothing a client can query.

Two earlier rulings already did half the work. The service stamps and labels
senders itself (#158, #257), and whether a call is "a person's own message" is a
grant (`human-relay`), never a header. What was missing is a durable, queryable
record of that finding.

## Decision

1. **One record per input that reaches a driver**: principal, machine, session,
   time, sha256 and length of the text as sent, the `humanRelay` finding, the
   requested route, direction (`local`, `relayed-out`, `relayed-in`) and outcome.
   The text is never stored. A request refused for its own shape reached nobody
   and leaves nothing; a driver failure after the attempt is recorded as `error`,
   because the text may have arrived.
2. **Append-only JSON lines, not history.go's document.** `/input` is hot and a
   record is immutable once final, so rewriting a whole document per call would
   be the wrong shape. The log is `input-audit.jsonl` in the state directory,
   owner-only, indexed in memory and folded in order when read. No state
   directory: in memory, and the read says `durable: false`.
   **One record costs the same whatever the size of the log (#752).** Every
   input waits on the store's lock, and a rewrite under it took a few hundred
   milliseconds near the cap. So nothing done for one call rewrites the file:
   - A later line with a record's id completes it; a `{"drop":id}` line removes
     it (a replayed create, decision 7).
   - Records that retention or the cap drop leave memory at once, so no read
     returns them; their lines stay until a compaction.
   - A compaction (an atomic rewrite) runs on the first begin or query an hour
     after the last one, and sooner once the lines it would remove number at
     least 1000 and at least as many as the records it keeps. So while
     compactions succeed the file holds at most about twice the live records
     plus that floor, and an expired record leaves the disk within about an hour
     of use instead of at once.
   - A failed compaction waits for the next batch or hour, so while they keep
     failing the file has no such bound.
   - A closed log is different, as nothing is being written to it: a write that
     could not be cut off closes it, and so does a failed reopen after a
     compaction. The next begin or query compacts at once, then at most once a
     minute while the log stays closed. A compaction replaces the file, so it
     cannot bury a fragment; if its rename fails, it opens the old file again
     only if that was open when it began (#331). The rewrite that stands in for a
     drop line which cannot be written (decision 7) waits the same way (#782).
     After close nothing rewrites the file: the next process may have it open,
     and would go on writing to the file that was replaced.
   - A log with replaced or removed lines at start is compacted by the first
     begin or query. Records that have only expired do not count, as retention is
     not yet known at load: in a log with no such lines they wait for that run's
     next batch or hour.
   - The cap is applied while the log is read, when the running store applied it,
     so a restart reads the records that were read before it. A create's id comes
     from its key and can be taken again once the first record has expired or
     been capped away; on load a line with a held id and a different time
     replaces that record as a new one, at the end.
   - A compaction still holds the lock for a time that grows with the log. It is
     paid once per batch or hour, not per call.
   - The format only gained the drop line, so an older log loads unchanged. A
     version that predates it ignores the line and reads the dropped record back.
3. **Two phases.** A `pending` line is synced before the driver is asked to
   deliver; a final line follows. A proof that nobody sent a text must not have a
   hole exactly at the delivery, which a record written only afterwards would
   have if the process died in between. A pending record found after a restart
   reads `unknown`.
4. **The read says what it covers.** `coveredFrom` is the later of when
   recording began, the retention cut, the record cap's cut and any failed write.
   A window starting earlier than it cannot prove absence. A failed write never
   fails the input (the same stance as the history store).
   The log also never costs availability: a partial final line (a crash or a
   short write) is trimmed at load, `coveredFrom` moves to that moment, and a
   failed write is cut back out of the file; a newline-terminated line that does
   not parse still refuses to start (#331).
5. **Both ends of a peer relay record.** The machine the call entered knows the
   authenticated principal; the owner knows the peer and its assertion, which it
   repeats only from a configured peer. The read is machine-local, with no
   fan-out: a verifier asks the machine the call entered.
6. **Retention** is 14 days by default (`inputAuditRetentionDays`), capped at
   100000 records.
7. **A create's initial prompt is recorded too (#743).** A create that carries a
   `prompt` takes the same two phases as an `input`, completed with the new
   session's id and the initial prompt's delivery. A session has no id before the
   create, so the key's first create is recorded under an id derived from the
   request's `Idempotency-Key` and every later one under a fresh id. The record
   follows the delivery, not the key: every create writes its own pending record
   before the driver runs, and it is dropped only when the driver says it
   replayed the key and handed nothing over. A create's proof is judged with
   `verb: "create"` and targets the `Idempotency-Key`, before the driver answers,
   so a valid proof sent with what turns out to be a replay is spent. The drop
   line is not synced, like every other line that settles a call: if the machine
   (not just the service) dies before the next synced append, the dropped record
   is read back as `unknown` with no session, which is how a create that died in
   the driver reads. If the line cannot be written at all, the file is rewritten
   without the record; while the log stays closed that rewrite waits (decision
   2), and after close there is none. If no rewrite happens before the process
   ends, the dropped record is again read back as `unknown` with no session
   (#782). Only an exact retry of the key's first create (same text and header)
   that itself delivers, while the key has not been seen to have a session, may
   take that first decision in place of "this proof's id is spent"; it rests on
   memory the service does not keep across a restart. The create side lives in
   `internal/service/createaudit.go`.
8. **The outcome is what became of the prompt (#751).** A create answers before
   its prompt is delivered, so the driver reports the outcome later, under an id
   the service gave it with the create: the id of the call's own record
   (`driver.PromptOutcomes`). Session events were not used: they are keyed on the
   session and name no call. A report replaces `pending`, `error` or `unknown`,
   never a settled outcome, and never touches the session. So `refused` must be
   true when said: on `opencode`, once a post has begun only the post reports how
   it ended, since a create can be answered first by the session being ended. Nothing new is kept
   across a restart: a record still pending reads `unknown`.
9. **A record is linked after the fact only when the driver names its call
   (#751).** A create that failed or timed out after possible delivery keeps its
   record with no session id, because a replay says which session the key has and
   not whose text reached it; completing an earlier record from that alone
   recorded sessions as proven that a proofless create had delivered, and a false
   `proof` is worse than a missing session id. The driver now keeps, with the
   key, the delivery id of the call whose prompt it handed over, and returns it on
   a replay. That record, if it has no session and its prompt is not known to
   be refused, gets this one. A replay made while the prompt is in flight can
   therefore link a record that reads `refused` afterwards; waiting for a settled
   prompt would leave the usual retry unlinked. Matching by text hash or session name was rejected as unsafe.
   An adopted session (§10) was handed no prompt, so no call is named for it.
10. **A relayed create is recorded on both ends (#751).** The entry machine claims
    and settles its own record as for any create. The owner says on the answer
    whether the call was a replay and, to the peer that made it, which of that
    peer's records delivered: response headers, since they are facts about the
    call. The delivery id travels in a header that signs itself, so an older peer
    ignores it. With an older owner nothing says whether a call was a replay, and
    the entry machine adds a session only to a key's first record there, read from
    the log so that a restart changes nothing; no
    capability check refuses the create, because an audit detail must not fail
    one. `Fleet-Human-Relay` now crosses on a create as on a send. It was for
    the record only; since #951 the owner's finding, a valid proof included, also
    decides delivery of the prompt, so a person's own create may begin with `/`.
    The finding delivery goes by is the one the record holds, and for an exact
    retry the one it takes if the retry delivers. Not covered: the entry machine
    of a relayed create learns no outcome later than the answer, as for an
    `input`; ask the owner.

## Choices the issue left open, taken here

- **The read grant is `read`.** The issue asks for it and §5 says reads are one
  grant. A dedicated `audit` grant is the narrower option and is cheap to add
  later (it would need a config migration for every reader); not taken because
  nothing yet shows a reader that should see sessions but not who messaged them.
- **A relayed call is recorded on the relaying machine as well**, not only on
  the owner — otherwise the original principal is held only by a machine the
  verifier may not be able to reach.
- **The session is recorded under the id the caller addressed.** A name or
  conversation id that resolves to a session is not rewritten, so a query uses
  the id the sender used.

## Not covered

The log is as trustworthy as the machine's filesystem: a principal with write
access to the state directory can edit it. It proves what this service accepted,
not what the engine did with it, and a person who relays another agent's text
through a `human-relay` principal is, by that grant's own definition, a person.
