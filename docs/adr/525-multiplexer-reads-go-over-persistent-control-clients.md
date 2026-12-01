# 525 — multiplexer reads go over persistent control clients, not one process each

## Context

A listing is one pass over the fleet: one `list-panes` and one batched
`capture-pane` per chunk. That is two processes, constant in the number of
sessions — but the number of passes is not. The event stream, the per-session
reads (`State`, `Turns`, `Composer`, a single-session `List`) and the lanes all
make a pass, and on a host with about thirty live sessions the service started
about 42 multiplexer client processes a second at idle. On a host that tracks
every exec, that fork load is a large share of its background work, and the host
stalled for minutes several times a day; during a stall the listing itself took
10–27 s and captures came back empty.

Cutting the number of passes was rejected as the first move: the callers are
many and some belong to consumers outside the service. The cost to remove is the
process, not the pass.

## Decision

The read commands go over a pool of two persistent control-mode clients
(`cmdchannel.go`), behind the same `d.run` seam every caller already uses. What
is routed is narrow: `list-panes`, `list-sessions`, and `capture-pane` /
`display-message` with `-p`, and only when the call is the multiplexer binary and
every sub-command is one of those. Writes (`send-keys`, `new-session`, rename,
kill, `run-shell`) stay on exec: a write is a verb someone asked for, not idle
load.

- **Framing.** A client prints each reply between `%begin` and `%end`/`%error`
  with the same `<time> <number> <flags>`; one client's commands run in order, so
  replies are matched first-in-first-out. Notifications outside a block are
  skipped. Anything else outside a block is a desync, and a desync poisons the
  client.
- **Forged block ends.** Pane text is raw inside a block, so an agent can print a
  line that looks like a block end. A block closes only on its own triple, and
  every request ends with a trailer command whose reply must be the request's
  random nonce. A block cut short leaves the remainder outside any block, which
  is a desync: the caller is answered by exec instead of being handed a
  truncated screen.
- **Exec is the fallback, and the source of "no server".** A client that is not
  attached yet, is down, or dies mid-request is answered by exec once (every
  routed command is a read, so repeating it is safe). `noServerRunning` reads a
  real process exit, so a machine with no sessions still answers from exec.
  Dialling is lazy and never waits: the call that finds no client starts one in
  the background and is answered by exec meanwhile; a failing dial backs off from
  1 s to 30 s.
- **Stalls.** The multiplexer cannot cancel a command it was given. When a
  caller's deadline passes, it gets back the replies that had arrived, and the
  ones still owed are marked abandoned and dropped when they come. A client owing
  abandoned replies is wedged and is not preferred; if every client is wedged the
  call waits inside its own slice rather than starting a process per call (a
  stall is the worst moment for a fork storm), and a client wedged for twice the
  call deadline is killed and redialled. So a stalled capture costs the panes
  whose replies were late, and the next call is not queued behind them.
- **Attach.** The client attaches the most recently used session, read-only, with
  `ignore-size,no-output` (or `-r` on a multiplexer that does not know client
  flags, tried after a failed first attach). Like the event stream's lifecycle
  client, it has no unattached form.
- **Descriptor budget.** Two clients per driver add two to the 16 content clients
  and the lifecycle client of `maxContentClients`; well inside the headroom that
  comment argues for.

Configuration: on in the composition root; `FLEET_TMUX_COMMAND_CHANNEL=off` puts
every read back on its own process. The library default is off, so a driver built
for a test never starts a client. Counters: `cmdchannel.*` (requests, dials,
poisoned, late replies, fallbacks) and `exec.mux.<command>` for the processes
that are still started, so the remaining rate can be read from the health
counters and attributed.

## Not done

- **`ps` calls** (process table, foreground, identity) are not multiplexer
  clients and stay: at most about one every five seconds. On a host whose
  measurement counts every child of the service they remain, at well under 1/s.
- **Counting the callers.** Which of the callers is the bulk of the 42/s was not
  measured here; the design moves all of them, and the `exec.mux.*` counters make
  the attribution a read instead of a guess.
- **A frozen server.** Nothing can list while the server itself answers nothing.
  The call fails within its deadline as before; what changed is that the next one
  is not stuck behind it.
