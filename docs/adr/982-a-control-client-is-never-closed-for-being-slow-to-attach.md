# 982. A control client is never closed for being slow to attach

**Status:** accepted (2026-12-28). Changes when the command channel of ADR 525 starts a client and when it
ends one.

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
- Stopping the service ends every client, attached or waiting, and returns once their processes are gone.

## Rejected

- **A longer attach deadline.** A server can stay stopped longer than any deadline, and then the clients
  close all the same.
- **Close only the input of a waiting client.** It is harmless to the server, but the process stays until the
  server runs again, so a stopping service would leave it behind.
- **Leave waiting clients to outlive the service.** The same, and each restart would add two.
- **Turn the channel off on 3.6a.** The distribution build reports the same version and is not affected, and
  the version says nothing about a server started by an older binary.

## Consequences

- A client that never attaches to a healthy server, and never exits, keeps its slot until the service stops.
  Reads of that slot are answered by exec.
- Stopping a service whose server is stopped takes about two seconds longer: the clients are asked to leave,
  then killed.
- On a server with no sessions no client is started. Before, one was tried with a backoff and failed.
- Not covered: the event stream's content clients are started and closed by their own rules, and were not
  measured against a stopped 3.6a server.
- Not covered: a server stopped between an answered read and the attach keeps up to two clients waiting, and a
  service stop then ends them. That is under the count that killed the server, and it does not add up over
  restarts.
