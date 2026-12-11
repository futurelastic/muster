# 563 — one event bus per runtime, owned by the driver and not by a subscription

## Context

Every opencode server publishes its events on one `GET /event` stream. A runtime
release whose HTTP layer never learns that a client dropped keeps encoding and
queueing events for that stream with no bound, so every connection the driver opens
and then drops leaves cost behind inside the runtime. The driver used to open one
connection per runtime **per subscription** and drop them all together when the
subscription ended, which it did when a consumer fell behind, when any one runtime
could not be attached within five seconds, when the service changed its filter, and
when the set of peers changed. Under load that fed itself: a slower machine, a
consumer further behind, every runtime's bus dropped and opened again, and each
runtime gaining a stream that nobody reads. A subscription's end also announced a gap
for the whole machine, and the service re-subscribed after at most half a second
because a successful subscribe reset its back-off.

A second, separate fault: a runtime pinned at full CPU accepts connections and never
answers. That is a run of timeouts, not of `5xx`, so the wedge detector of ADR 513
never saw it, and a memory limit expressed as a share of a large machine does not
reach it either.

## Decision

- **The connection belongs to the server.** A *feed* (`bus.go`) holds the one
  connection to one server's bus for as long as the server lives. A subscription
  follows a server by joining its feed, and leaves it again without touching the
  connection. The connection is dropped only when nobody has followed it for five
  minutes, when the server stops (parked, replaced, closed, its process gone) or the
  driver shuts down, or when the runtime itself ends it.
- **A consumer that falls behind loses its own stream**, with the gap announced to
  it; the other consumers and every connection go on. A runtime ending the connection
  is a gap for the streams that followed it, and the feed opens the next connection.
- **A runtime that cannot be attached does not end the subscription.** It is retried
  on its own with a back-off, and when it attaches the sessions on it are reported as
  they stand (state and record head), because what they did meanwhile was not seen. A
  subscription that follows none of its runtimes at all, with at least one unreachable,
  still fails, so the service announces the feed as down. A runtime with no event bus
  at all (a 404) fails the subscription as before.
- **Opening is rate limited, per runtime.** The wait before a connection is opened
  again doubles from half a second to thirty and starts over only after a connection
  that lasted thirty seconds. A first success does not reset it. Every open and every
  end is a line in the driver's log and a sample in `GET /v1/metrics`
  (`opencode.bus-open`, `opencode.bus-close`), per runtime.
- **The service's pump** resets its back-off only after a stream that lasted thirty
  seconds, and a change of peers restarts the peer pumps and not the local lane.
- **Timeouts are wedge evidence.** A request that waited at least three seconds and ran
  out of time without any answer adds to a run; any answer of any kind, on any path,
  ends it; three in a row over forty-five seconds on the driver's clock, with the
  process alive, replaces the server by the path of ADR 513. The cause says it was
  replaced for not answering and carries the process group's resident memory and the
  CPU `ps` reports, at that moment.

## Consequences

- Two subscriptions on one machine share one connection per runtime; a test that
  counted two connections now counts one.
- A connection stays open for up to five minutes after its last follower, and keeps
  moving the server's status cache and activity time meanwhile, as it did while
  followed.
- The late-attach report is a read per session of the runtime that was missing, once.
- There is no new field in a session's state for "its bus is not attached"; it is in
  the log and the metrics. A field is a spec change and was not asked for.

## Falsifier

A balloon in a runtime whose bus was opened once and never dropped. The count of bus
opens per runtime per minute, in the log or in the metrics, is what the next capture
reads.
