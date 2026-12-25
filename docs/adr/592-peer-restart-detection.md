# ADR: a peer restart is told by its `startedAt`, and a probed value carries its own time

**Issue:** #592
**Status:** decided

## Context

`GET /v1/machines` reports a peer's `build`, input limit and standing from the
last probe that answered. There is no periodic refresh: a probe ran on contact
only when the capabilities were unseen or older than five minutes, and a peer
that restarted inside that window was not read again, even when its failure and
recovery had both been seen. The entry's `observedAt` was stamped when the list
was read, so an old build looked freshly observed. A client checking a rollout
read "still on the old version" and could not tell that the value was old.

## Decision

- **The process identity is `startedAt` in the peer's `GET /v1/health`.** It is
  set once per process and has been served since the first release, so no new
  wire signal is needed and no released peer lacks it. It is compared as an
  opaque string, never with a local clock.
- **Three hints say when to ask, and none is proof:** a run of failed calls
  ended; the event stream to the peer reconnected; a call reached the peer more
  than 5 s after its health was last read. A changed `startedAt` re-reads health
  and capabilities whatever their age.
- **One background refresher per peer, with one way back to its top**, through a
  wait that uses up one of a fixed number of retries.
- **Each probed value carries its own time** (`build.observedAt`,
  `maxInputBytesObservedAt`). The entry's `observedAt` keeps its value and
  dates `status` only.

## Rejected

- **The event stream's `epoch`.** A service with durable state restores it
  across restarts, so in a normal deployment it does not change.
- **A reconnect or a recovery alone as proof.** A network blip looks the same,
  and a quick restart between two calls shows neither.
- **A new response header.** Both ends would need upgrading, and it would say no
  more than `startedAt`.
- **A timer per peer.** Traffic to idle and sleeping machines for ever.
- **A health read inside the list request.** The list reads the cache on purpose;
  this would add a round trip per peer.
- **Redefining the entry's `observedAt` as the probe time.** Clients use it as
  the liveness time.
- **Relying on `?verify=1`.** It is opt-in, it does not report a probe that
  failed, and it does not dial a peer marked down.
- **Going straight back to the top of the refresher when a hint arrives during a
  run.** A run can hint itself (a probe whose first call fails and whose second
  answers), and one such version made about 4,000 requests in a second from a
  single call.

## Consequences

A peer with traffic costs at most one extra small request every 5 s. A peer with
no traffic and no subscriber is not asked, so the first read after its restart
may still show the old build, with its old time; that read starts the check.
