# Latency metrics — `GET /v1/metrics`

The service times every HTTP route and its own internal loops, per caller, and
reports the last hour and the last day. It replaces reading `took=` out of audit
lines, which covered only a few content routes (muster #555).

## What is measured

| kind | what | name |
|---|---|---|
| `route` | one request, from the moment the route is entered (before authentication) to the handler returning | the route **pattern**, e.g. `GET /v1/machines/{machine}/sessions/{id}/record` |
| `stream` | a response that stays open for as long as the caller listens (`/v1/events`, `/v1/sessions/watch`) — read as a lifetime, not a latency | the pattern |
| `loop` | work the service does on its own, or one call it makes on a route's behalf | see below |

Every route registered by `NewMux` is timed because the clock is started where a
route is registered (`internal/service/metrics.go`), not inside each handler; a test
fails if a registered route has no row after being requested.

The key is `(kind, name, principal)`. `principal` is the name of the principal the
request authenticated as; a request refused before one is resolved is filed under
`-`. The number of keys is capped (1024); past that, samples are counted under the
name `_other`.

Loops recorded today:

| name | what it times |
|---|---|
| `driver.list <machine>` | one driver's answer to a session listing, local or a peer's |
| `record.resolve` | finding which driver owns the session a record read names |
| `record.driver-read <runtime>` | that driver reading the record (a relayed read: the peer's whole answer) |
| `service.reconcile` | how long the start-up reconcile window stayed open |
| `tmux.enumerate` | one pane enumeration (list of panes plus their screens) |
| `tmux.capture-chunk` | one batched screen capture inside it |
| `opencode.list` | the opencode driver's listing |
| `opencode.engine <METHOD> <path>` | one call to an engine's own HTTP API (ids and query left out of the name) |
| `opencode.memory-sweep`, `opencode.orphan-sweep`, `opencode.idle-sweep` | one pass of each background sweep |
| `opencode.bus-open` | opening one runtime's event bus connection (time to the answer; errors are the failed opens). Filed per runtime: the principal is the session the runtime serves |
| `opencode.bus-close` | one event bus connection's life, from open to end, per runtime in the same way |

A new loop is one line: `defer telemetry.Loop("name")()` (package
`internal/telemetry`).

## Reading it

`GET /v1/metrics` needs the `read` grant. JSON by default; `?format=prometheus`
(or `Accept: text/plain`) gives Prometheus text.

```json
{
  "at": "…", "since": "…", "machine": "…",
  "rows": [
    { "kind": "route", "name": "GET …/record", "principal": "…",
      "1h":  { "count": 0, "errors": 0, "p50Ms": 0, "p95Ms": 0, "maxMs": 0, "meanMs": 0 },
      "24h": { "count": 0, "errors": 0, "p50Ms": 0, "p95Ms": 0, "maxMs": 0, "meanMs": 0 } }
  ],
  "process": { "goroutines": 0, "heapBytes": 0, "sysBytes": 0, "gcPauseTotalMs": 0, "startedAt": "…" },
  "engines": { "processes": 0, "rssBytes": 0 }
}
```

- Rows come slowest first (24 h p95).
- `errors` counts 5xx answers and handlers that panicked; a 4xx is not a failure.
- `since` is when recording began. **Every figure resets on a restart**, so a
  "24 h" window younger than a day says so here.
- `p50`/`p95` are read from a log-spaced histogram (√2 per bin from 1 ms): the
  value is the upper edge of the bin holding the quantile, so it is at most about
  41 % above the truth and never above `maxMs`. `maxMs`, `count` and `meanMs` are exact.
- `engines` is the sum of the per-session resident memory the drivers already
  measure (#535), read from the list snapshot. It is absent when no session has a
  process of its own to measure.
- Memory is bounded: 5-minute buckets for 24 h, allocated only for slots that saw a sample.

## The record read (#555 ask 3)

`record.resolve` and `record.driver-read` split a record read into its two parts,
so the 0.6 s average can be attributed to routing or to the driver's own read. A
cheaper "changed since" check has to live in the driver that owns the record
(it knows what changed), so it belongs with the opencode record work rather than
in the service; the numbers above are what it should be sized against.
