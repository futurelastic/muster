# 449 — a listing reads a pane only when the multiplexer says it moved

## Context

Every listing read every pane's screen: one invocation carrying a capture per
pane, then a classification of each. On a host holding about seventy sessions,
most idle for hours and some for days, that kept the service at between a third
and a half of a core, and under load one listing took 16.6 s. The cost of a pass
grew with the size of the fleet, not with what it was doing.

The ask was a back-off ladder: read a session less often the longer it stays
quiet (1 s, 5 s, 30 s), back to 1 s on the first change or on input, with the
steps configurable and a default that keeps an attended session's
waiting-for-input detection as fast as before. It also named sessions left
`unknown` ("needs re-creation") as ones to stop reading.

Two things in the code decided the shape of the answer.

- There is no per-session capture timer to back off. A listing is one pass over
  the whole fleet by design: observation memory, stall verdicts and identity
  reconciliation all read the whole set, and the event stream's pacing already
  rejects "re-read only some panes" as a second path through them, free to drift.
  The ~1 s cadence is the stream's relisting plus the HTTP callers.
- The multiplexer already reports when a pane produced output, in the listing
  every pass makes anyway: the window's last-activity second, and the pane's size,
  cursor and scrollback depth. A ladder has to guess when a quiet pane woke up.
  This does not.

## Decision

A listing stays whole — the same rows, the same classification, the same
observation memory — and changes only where one input comes from. For each pane,
the screen is **served from the last capture** when all of these hold, and read
otherwise:

- the activity fingerprint is the one the last capture was taken under;
- the pane's last output is older than the idle bound, and that capture is
  younger than the ceiling;
- the pane is alive and past its start-up window, and nothing was sent to it since.

The fingerprint's activity field has one-second granularity, so a capture is
trusted only when the pane's last output was strictly earlier than the second of
the listing that took it: output after that listing has a later second, so it
moves the fingerprint. Detection of a quiet pane waking is therefore the next
listing — the same speed as before, which no ladder step could promise.

Bounds, because the signal is the multiplexer's and not this service's:

- **A ceiling** (default 30 s) on how old a reused screen may be, spread per pane
  between half of it and all of it so a fleet cached in one pass is not read again
  in one pass.
- **A self-check.** A read forced by the ceiling that finds the screen different
  although the fingerprint held means the signal missed output on this host. It is
  counted (`capture.reuse_missed`), logged once, and reuse is off until restart.
  Amended by [ADR 472](472-a-suspected-capture-miss-is-judged-by-the-next-listing.md): the
  verdict waits for the next listing, and one pane costs one pane, not the host.
- **No reuse** for a dead or starting pane, one listed without the fingerprint
  fields, or after any input this driver sent to it (one wrapper around the
  runner, because input goes out from more than twenty places).

Only `List` reads through the cache. Every verb that acts on a screen — a send, a
response, a discard, a key — captures fresh.

Configuration is `FLEET_CAPTURE_IDLE_AFTER` (default 2 s, 2 m before the
amendment of #877) and
`FLEET_CAPTURE_IDLE_MAX` (default 30 s); `0` or `off` on either reads every pane
every pass. The library default is off, so a driver built for a test behaves as it
always did; the composition root turns it on.

## What the ask asked for that this does not do

- **A ladder.** Rejected for the reason above: it adds up to its top step to the
  time a woken session is noticed, for no saving the exact signal does not give.
- **Stopping reads of `unknown` / needs-re-creation sessions.** That class belongs
  to the opencode runtime, which has no pane and never captured a screen. Its
  listing already says "listed, not running: nothing to read" for such a session
  and makes no request for it; a test now pins that. The multiplexer driver has no
  such class — a pane whose read failed is read again on the next pass, which is
  right, since an absent screen is not a session that needs re-creating.

## Consequences

- An idle session costs no read between two passes, so the service's cost follows
  the active share of the fleet. The pass's other work (the pane listing, the
  process table, conversation records) is unchanged and is the next cost to look
  at.
- A host whose multiplexer does not report the fingerprint reads every pane every
  pass, as before.
- Callers that want only the rows (`enumerate`) still read and discard every
  screen. They run at startup, on reattach, and per request, not on a cycle, so
  they were left alone. Changed by the amendment below: several of them do run on
  a cycle.
- Proven against a real multiplexer (`TestLiveActivityFingerprintMatchesOutput`,
  opt-in with `FLEET_TMUX_INTEGRATION=1`): a quiet pane's fingerprint holds and its
  listings read nothing; the first listing after it prints reads it once and
  reports what it printed.

## Amendment (#727, #729, #767) — a pass reads only the screens somebody asked for

The listing is still whole: every pass lists every pane, and identity checks,
dead-pane handling and the drain of the old server read every row. What changed is
which panes' screens are read.

- A caller that needs only the rows runs no capture (#727). The working-directory
  lookup, process identity, the lane pass, title sync, the ended check, stream
  attach and the rest used to capture every pane and throw the screens away.
- A read of one session — a listing filtered by id, or a state read — reads that
  session's pane only (#729).
- A call that acts on one session reads that session's pane only, on every pass it
  makes (#767): delivering input, the readiness polls of a create, the stalled
  check before a send, the refusal check before a module write, a raw key and its
  confirmation reads, a dialog answer, a discard and a composer read. No verb
  reads the whole fleet's screens.

This is narrower than "re-read only some panes", which the decision above rejects.
That path would have answered for panes it had not read, from a second route
through the classifier. A narrowed read answers only for the pane it was asked
about: the other rows are not classified, no observation is recorded for them, they
are not counted as unread and a dead one is not reaped, so what the driver
remembers of them is what it was. The next full listing reads them.

The cache keeps its shape: a narrowed listing consults and refreshes the entry of
the pane it was asked about, keeps every other listed pane's entry, and settles
the pending suspects from all the rows it listed. The passes of a call that acts
on a session neither read the cache nor write it, before #767 or after.

One thing the whole-fleet read did on the way: another session's pane that could
not be captured was retried, counted and logged by whatever verb happened to be
running. A verb now meets only its own pane's failure, and spends its one recovery
pass on it; the others are counted by the next listing that reads them.

How many passes and screens each caller costs is on `GET /v1/metrics`
(`tmux.pass`, #730).

## Amendment (#768) — a server's listing speaks for its own panes only

While sessions remain on the default server a pass lists both servers in turn, and
the cache is consulted and updated once per listing. So a pane is forgotten, and a
suspect settled, only among the panes of the server that listing is of: "all the
rows it listed" above means that server's. Judged against one server's rows, every
pane of the other looked closed, and nothing was ever reused while both held
sessions. A server that lists no session has its panes forgotten at once, by any
pass, because the default server is not listed again after that answer.

## Amendment (#877) — the idle bound is a margin, and short

The event stream lists the fleet after every burst of output, and those passes
read most of the screens a machine reads: 121,944 of 140,297 in one measured
hour on a host with 59 sessions, about 17 a pass. A pane that had printed within
the idle bound was read on each of them although its fingerprint had not moved,
so what the stream read followed the sessions recently active, not the ones whose
screen changed.

The bound was never what made a reused screen current. The same-second rule
above does that: a capture is trusted only when the last output was strictly
before the second of the listing that took it, and the multiplexer moves the
activity second on every chunk of output it parses (read in its source at 3.2a,
3.4 and the development branch: one ungated call on the parse path). So the
default is now **2 s**, a margin over the one-second granularity.
`FLEET_CAPTURE_IDLE_AFTER=2m` restores the old behaviour.

Panes are now reused while their session is still being worked with, which the
two-minute bound mostly kept from happening, so three edges are closed:

- **A cut capture is not kept.** A killed or failed invocation hands back what it
  had printed; its last screen may be part of one. The pass uses it as before and
  the next one reads the pane again.
- **Only a later listing settles a suspect** ([ADR 472](472-a-suspected-capture-miss-is-judged-by-the-next-listing.md)).
  Listings overlap, and one taken before the output can reach the cache after the
  read that saw it, with the fingerprint from before.
- **A wall clock behind the capture reads the pane**, since a second the capture
  covers could come round again.

What it costs, stated: output that lands between a pass's listing and the read it
would have made is now reported by the following pass, where a pass that read the
pane anyway caught it at once. The output itself triggers that pass for a session
with a content client; one without waits for any other trigger or the backstop.
This is how a pane quiet for two minutes already behaved.

What still grows with the number of sessions is the ceiling: each quiet pane is
read once every 15 to 30 s whatever the passes do.

Subscribers never multiplied the reads: the service holds one subscription per
runtime however many are listening.
