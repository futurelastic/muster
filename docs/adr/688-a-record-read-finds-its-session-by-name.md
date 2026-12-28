# A record read finds its session by name, and reuses a verified start time

Issue #688. A record or turns read is polled, and most polls find nothing new.

## Measured

An empty `since` read through the route, 60 sessions on one Linux machine, a
60 MB record with 20 sub-task files, 200 reads, p95 of the whole call:

| how the multiplexer is read | runtimes | before | after |
|---|---|---|---|
| command channel (the default) | 1 | 34.3 ms | 1.1 ms |
| command channel (the default) | 2 | 33.9 ms | 1.1 ms |
| one process per call | 1 | 39.3 ms | 4.1 ms |
| one process per call | 2 | 41.5 ms | 7.5 ms |

Before, the call was two listings of every session and one `ps`. The `ps` alone
was about 25 ms on that machine; a listing of 60 sessions was 2 to 7 ms. Two
runtimes means no `?runtime=`, so routing asks the multiplexer once more.

## Decision

1. Ask for the one session's row by name. List everything only when that did not
   produce it, so "no such session" and the conversation-id hint are still said
   from a full listing.
2. Use the pid of that row. Do not list a second time to learn it.
3. Run no `ps` when the conversation store holds an answer for this pane,
   established against this pid at a measured start time, and the runtime's
   per-process record still names that conversation under that start time. This
   is the rule a listing already reports the conversation by (#203). Anything
   else asks the OS, as before.

A targeted read is pinned to one server. The route otherwise retries the default
server when the service's own has no session by the name, and the row would come
back with a pane id that does not say which server it belongs to.

## Not changed

Delivery still resolves the process identity live before it writes (#116). Only
content reads take the shortcut.

## Rejected

- Cache the listing for a short time: a read could then miss a session that just
  ended or was replaced.
- Read the start time from the process filesystem: it exists on one of the
  platforms this service runs on.
- Hand routing's probe result down to the driver: it saves one round trip of
  under a millisecond on the command channel.

## Limits

The first read of a session, and every read of one whose conversation cannot be
established, still pays the `ps`. With one process per call, the figures depend
on what one process costs on the machine.
