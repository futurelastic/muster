# 982. A control client is never closed for being slow to attach

**Status:** accepted (2026-12-28). Changes when the command channel of ADR 525 starts a client and when it
ends one. Amended by muster #1001: the event stream starts one client at a time (last section).

## Context

On multiplexer 3.6a a stopped server could die as it was resumed, taking every session with it. The command
channel caused it: a freshly started control client had five seconds to attach, a stopped server never
answers, so the client was closed and another started, for as long as calls kept arriving.

3.6a sends a notification to a control client that has sent its flags and not yet finished identifying, and
crashes on it. 3.7 does not, and neither does a distribution build of 3.6a that carries the same fix. A
resumed server meets this when its queue holds several control clients that were closed while it was stopped:
each one that is lost notifies the rest, some of them half read.

Measured on 3.6a built from the release tarball, on a private server: control clients started while it was
stopped, each with a command queued, then `SIGCONT`.

| clients | server died |
|---|---|
| 9 left waiting | 0 of 10 |
| 9 with only their input closed, the process left running | 0 of 10 |
| 3 killed | 0 of 10 |
| 4, 5, 6 or 9 killed | 10 of 10 at each count |
| 2 attached before the stop and 2 waiting, all four ended | 0 of 60 |

## Decision

- A client is started only after the server has just answered a read. A service that starts beside a stopped
  server therefore starts none.
- A client that has not attached is left waiting, with no limit. It keeps its slot, so a slot holds at most
  one client. Five seconds now only counts it (`cmdchannel.attach_late`).
- Stopping the service ends every client of the command channel, attached or waiting, and returns once their
  processes are gone. The event stream does not end a waiting client (below).

## Rejected

- **A longer attach deadline.** A server can stay stopped longer than any deadline, and then the clients
  close all the same.
- **Close only the input of a waiting client.** The process stays until the server runs again, so a stopping
  service would leave it behind. (This said it was harmless to the server. It is not, when a second client is
  waiting: see the last section.)
- **Leave waiting clients to outlive the service.** The same, and each restart would add two.
- **Turn the channel off on 3.6a.** The distribution build reports the same version and is not affected, and
  the version says nothing about a server started by an older binary.

## Consequences

- A client that never attaches to a healthy server, and never exits, keeps its slot until the service stops.
  Reads of that slot are answered by exec.
- Stopping a service whose server is stopped takes about two seconds longer: the clients are asked to leave,
  then killed.
- On a server with no sessions no client is started. Before, one was tried with a backoff and failed.
- The event stream (muster #990) starts its clients only after a listing that answered. Closing a stream
  closes every client's input, and kills after two seconds only a client that has attached. One still
  waiting is left, a service stop included, and leaves by itself once the server runs. A client left this way
  does not add up: a stream opened on a stopped server starts none, and at most one stream client is waiting
  at a time (muster #1001).
- Not covered: a server stopped between an answered read and the attach keeps up to two clients waiting, and a
  service stop then ends them. That is under the count that killed the server, and it does not add up over
  restarts.

## The event stream, measured (muster #990)

3.6a from the release tarball, a private server, the real subscribe and close. Measured before the change:

| order | clients at the close | server and all sessions lost |
|---|---|---|
| stopped between the listing and the attach | 7 waiting | 10 of 10 |
| the same | 4 waiting | 5 of 5 |
| the same | 3 waiting | 4 of 10 |
| the same, stream left open until after the resume | 7 waiting | 0 of 10 |
| stopped while the stream is open | 7 and 17 attached | 0 of 10 at each |

So an attached client may be killed and a waiting one may not. Three waiting clients were enough here in some
runs, though three killed lost nothing in the first table: fewer than four is not a safe count. The command
channel can still hold two waiting clients at a service stop (see above), and two alone were not measured.

Without the change `TestStoppedServerSurvivesAStreamClose` lost the server in 10 of 10 runs of the first order
on 3.6a, in none of the second, and in none of either on 3.7c.

## A client that leaves by itself (muster #1001)

The change above still lost a server now and then with no client killed. It was captured on hosted runners, with
3.6a from the release tarball, core dumps on, and the first order run again and again: the server died in 29 of
2,030 runs ([run 52389239170](https://github.com/futurelastic/muster/actions/runs/52389239170)). All 29 dumps
show the same stack:

```
#0  control_write (c=..., fmt="%%client-detached %s") at control.c:414
#1  control_notify_client_detached (cc=...) at control-notify.c:181
#2  notify_callback (...) at notify.c:144
```

The client written to had sent its flags and nothing more (`control_state` null). The server's own log shows the
one that left: a client of the stream, which had been waiting with its input closed. On resume it attached, read
the end of its input and left, while the sixth was still half identified. So a closed input is a delayed kill:
harmless with one waiting client, not with several. This is the same defect of 3.6a as above, and 3.7 tests for
`control_state` before it writes.

**Decision.** An event stream starts a control client only after the one before it has been answered or is gone,
across every stream of the service. A stopped server then holds at most one waiting stream client, so no sibling
is half identified when it leaves, whether a closed stream or the service's own exit closed its input. A client
not answered within five seconds (or the driver's deadline, if shorter) is left, and no other is started: the
sessions without one are attached by a later listing (`stream.attach_held` counts it).

While one stream client is unanswered, no other stream client is closed or killed; they are closed once it is
answered or gone. One at a time was not enough alone: with two attached and one waiting, closing the stream
killed the two, and on resume the server read them as gone while the third was half identified. That lost the
server in 2 of 7,100 runs, both in this order, with the same stack
([run 52392683289](https://github.com/futurelastic/muster/actions/runs/52392683289)). The held clients cannot
pile up, because no stream client is started meanwhile.

**Measured with both rules,** same runners and build, no server lost and no dump: 11,500 runs, 10,360 of them
of the order stopped after two attaches and the rest of all three orders, some with sixteen sessions
([run 52398713980](https://github.com/futurelastic/muster/actions/runs/52398713980)).

**Rejected.**

- **Keep the input open until the server answers.** It covers a closed stream and not a stopping service, whose
  exit closes every pipe.
- **Kill the waiting clients.** Known to lose the server (first table).

**Consequences.**

- A subscription attaches its sessions one after another, each a few milliseconds.
- A client that never attaches and never exits holds back every later stream client, and every close of an
  earlier one, until the service stops. A stream still follows every session by listing them, only later.
- A service that stops in the few milliseconds between two attaches, on a stopped server, closes its attached
  clients' inputs by exiting, and the server can still meet the defect (2 in 3,500 such runs).
- The command channel keeps its own two clients and shares neither rule. A server stopped between an answered
  read and their attach, with a stream client waiting too, can hold three; and a command client it gives up on
  is killed whether or not a stream client is waiting. Neither is measured.
- Another program's control client that leaves while one of the service's is half identified can still meet the
  defect on 3.6a.

`TestStoppedServerSurvivesAStreamClose` runs three orders ten times each, on 3.6a and 3.7c in CI: stopped before
the first attach, after two of them, and after all.
