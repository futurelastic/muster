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
| `tmux.enumerate` | one pane pass: the pane listing plus the screens read for it, if any |
| `tmux.pass` | the same passes again, filed by who asked for them (the principal is the reason, see below) |
| `tmux.capture-chunk` | one batched screen capture inside it |
| `opencode.list` | the opencode driver's listing |
| `opencode.engine <METHOD> <path>` | one call to an engine's own HTTP API (ids and query left out of the name) |
| `opencode.memory-sweep`, `opencode.orphan-sweep`, `opencode.idle-sweep` | one pass of each background sweep |
| `opencode.bus-open` | opening one runtime's event bus connection (time to the answer; errors are the failed opens). Filed per runtime: the principal is the session the runtime serves |
| `opencode.bus-close` | one event bus connection's life, from open to end, per runtime in the same way |

A new loop is one line: `defer telemetry.Loop("name")()` (package
`internal/telemetry`).

## Listing passes, by reason (#730)

Every pane pass is recorded twice: under `tmux.enumerate` (principal `-`), and
under `tmux.pass` with the **reason** as the principal. The `tmux.pass` rows add
up to the `tmux.enumerate` row, in passes (`count`) and in panes (`panes`).

`panes` is how many pane screens the passes read from the multiplexer in the
window. A pass that only needed the listing adds 0 (#727); a pass about one
session adds at most 1, whether it is a listing by id, a state read (#729), or
delivering input to it, polling a new session for readiness, a key, a dialog
answer, a discard or a composer read (#767); and a screen served from the capture
cache (#449) is not counted. A verb's own capture of one pane outside a pass is
not a pass and is not counted here.

A record or turns read asks the multiplexer for the one session's row first, and
that targeted listing is its pass, with no pane (#688). It lists every session
only when the targeted read did not find it.

On the `stream` row, `panes` over `count` is about the number of sessions that
printed since the stream's previous pass, plus a slow share of quiet ones read
again at the age ceiling (muster #877). It does not rise with the number of event
subscribers, who share one subscription.

The set of reasons is closed:

| reason | whose passes |
|---|---|
| `list` | a session listing |
| `state` | one session's state read |
| `stream` | the event stream: attaching, and every listing it diffs |
| `hold` | the loop that delivers held messages |
| `closer` | the auto-closer |
| `sweep` | the service's own listing for sessions that ended unobserved: once at start-up, when an event stream reports a session gone, and about once a minute to keep each session's last state (#993), for a runtime nothing else has just listed. It was counted under `list` before #769 |
| `probe` | finding which driver, or which process, is a session's. A holder probe that finds the session asks about that one session and reads no screen, so it is no pane pass: this row counts only the probes that missed (answered by a state read) and the process identity checks |
| `record` | reading a session's conversation record (turns, record, media) |
| `send` | delivering input, and every read made for that delivery |
| `verb` | another action on a session: respond, key, discard, composer read, interrupt, close, rename, title sync, switch, remote control |
| `lane` | the delivery-module lanes |
| `create` | creating a session |
| `reconcile` | the start-up reconcile |
| `relaunch` | a paced relaunch run (muster #714): the listing that starts it, and every read, close and create it makes |
| `resume` | a usage-limit resume run |
| `account` | looking for the account-changed dialog every 15 seconds, on a machine set to `accountChanged: "continue"` (muster #735), and answering it |
| `other` | a reason this list does not have |

The outermost caller names the pass: a state read made by the hold loop is `hold`,
not `state`. A reason does not cross to a peer: a relayed read is counted on the
peer under the peer's own reason for it.

A single session read — `GET /v1/machines/{m}/sessions/{id}`, whether the address
is the id, the current name, or an earlier name — is filed under `state`, not
`list` (muster #876): a read addressed by a name costs the same one pass as a read
by id, and a comparison against an older window must expect the `list` row to fall
by what these reads used to add to it.

A pass about one session reads no other pane, so it also leaves another session
that has died where it is: its last screen has not been read (#729). That session
is noticed at the next listing of the whole fleet, and the exit time recorded for
it is the moment of that listing, not of its death. An event subscriber lists the
fleet repeatedly, and so does any client that asks for all sessions; with neither,
and only one-session reads, the recorded time can be much later than the death.

## Reading it

`GET /v1/metrics` needs the `read` grant. JSON by default; `?format=prometheus`
(or `Accept: text/plain`) gives Prometheus text.

```json
{
  "at": "…", "since": "…", "machine": "…",
  "rows": [
    { "kind": "route", "name": "GET …/record", "principal": "…",
      "1h":  { "count": 0, "errors": 0, "p50Ms": 0, "p95Ms": 0, "maxMs": 0, "meanMs": 0 },
      "24h": { "count": 0, "errors": 0, "p50Ms": 0, "p95Ms": 0, "maxMs": 0, "meanMs": 0 } },
    { "kind": "loop", "name": "tmux.pass", "principal": "stream",
      "1h":  { "count": 0, "p50Ms": 0, "p95Ms": 0, "maxMs": 0, "meanMs": 0, "panes": 0 },
      "24h": { "count": 0, "p50Ms": 0, "p95Ms": 0, "maxMs": 0, "meanMs": 0, "panes": 0 } }
  ],
  "process": { "goroutines": 0, "heapBytes": 0, "sysBytes": 0, "gcPauseTotalMs": 0, "startedAt": "…" },
  "engines": { "processes": 0, "rssBytes": 0 }
}
```

- Rows come slowest first (24 h p95).
- `errors` counts 5xx answers and handlers that panicked (a 4xx is not a failure), and
  for the pane passes, the passes whose listing failed.
- `panes` is present only on the rows that count screens. In Prometheus text it is
  `muster_work_panes`, with the same labels as `muster_work_count`.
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
