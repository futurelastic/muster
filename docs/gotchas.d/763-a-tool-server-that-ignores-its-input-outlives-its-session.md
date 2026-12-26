# A tool server that ignores its closed input outlives its session, and the sweep cannot name it

**Issue:** #763

## What happened

An opencode 2.6.6 session was stopped. Its engine's process group was ended, and
the stray sweep then looked for what the session had started by matching a scoped
directory against a process's command line or its environment. A tool server
that ignored its closed input survived both: it was not in the engine's group, its
command line named no session path, and its environment was not readable or did
not carry the scoped `TMPDIR`. Nothing else named it, so it ran on past the
session it belonged to.

## What was measured, and what was not

- The sweep's two facts — a path inside the scoped directory on the command
  line, and a readable `TMPDIR` inside it — are both things a tool server can lack
  or hide, so neither is proof the process is not a stray.
- A tool server started with no environment at all (`env -i`) is the clean shape
  of the unreadable case: nothing but its parent link names it, on any machine.
  That shape is what the fix's tests build.
- **Not measured here:** that 2.6.6's tool servers are descendants of the engine
  on macOS with system protection on, and that macOS still shows parent and start
  time for a protected binary whose environment it hides. The gated test
  (`TestV2Wire_AToolServerThatIgnoresItsInputDoesNotOutliveItsSession`) is where
  that would be seen; a runner that shows all environments reports "hidden
  environment: not measured" rather than a pass. A real Mac with protection on is
  still needed to close it.

## The rule going forward

- With the sweep on, a server's teardown reads the process table **once, before
  the server's own group is stopped**, and keeps the server's descendants by
  parent pid — each as its pid, start time and scoped directory name. The parent
  link is read while the engine still lives, because after the group stop it is
  gone.
- Every listed process is signalled **by its own pid, never by a group**, and only
  after that pid is read again and its **pid, start time and owning user** still
  match; a reused pid, a zombie, another user's process and the service's own
  process and ancestors are never signalled. A process that merely shares a group
  with a listed one is never listed.
- Only a listed process is ever a root of the walk, never the engine's own pid:
  its group has already been stopped, so the pid may by then name another process
  of the same user, whose children must not be listed.
- The server is verified before the read and again after it; a list built from a
  server that has already gone is discarded.
- What it cannot reach: a tool server whose engine is **already dead** — no parent
  link remains and nothing else safely names it, and covering that means persisting
  pid, start time and boot identity while the engine lives, which is out of scope
  here and belongs in a follow-up — and one the engine itself starts **after the
  list is read**: it is a child of no listed process, so if it also hides its
  environment nothing names it. That window is the short interval between the table
  read and the group stop, about three seconds.
