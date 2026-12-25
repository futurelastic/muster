# 750: messages from sessions are limited per receiving session, and the excess waits

## Context

ADR 639 gave every opencode session a messaging tool. Two sessions that answer each other can then
start one another's turns without end, and every wake is a paid turn. Its interim bound refused the
31st message in an hour per receiving session, counted in memory. That stopped a loop at a clear line,
but it threw the message away, forgot everything on a restart, and the number could not be changed on
a machine.

The issue asks for a bound that keeps the excess for the receiving session's next turn, survives a
restart and a rename, and lets a person's own message through at once.

## Decision

A machine counts messages that sessions send into a session it owns, in a rolling hour. The default is
20. The config file sets it per machine as a whole number from 1 to 1000, or `"off"`; it is read at
start, so a change needs a restart.

- **Only messages that may start a turn are counted.** A send or reply made with a session's own
  credential, local or relayed, is counted when it is accepted. A person's message is not counted. A
  `turn: "next"` message starts no turn and is not counted; a `submit: false` is not counted. A
  message relayed from a peer is counted on the machine that owns the receiving session, never twice.
- **A message over the bound is kept, not refused.** It joins the waiting queue of ADR 749, and its
  receipt is `deferred` with `limited: true` and a `holdId`. The sender is told the bound and to end
  its turn rather than retry. A runtime that cannot deliver a waiting message refuses instead, with
  the bound and the cause in the reason; so does a queue that is full. A message that cannot be kept
  never opens an occurrence.
- **A place is given back when nothing was submitted.** A refused, stalled, ended or driver-error
  send releases its place. `unknown` keeps it, because the turn may have started. A state-based hold
  is counted once when it arrives and releases if its hold ends undelivered. A person's held message
  was never counted and clears the count only when it reaches the session.
- **A person's message clears the count.** It goes at once, is not counted, and resets what sessions
  used up. A `turn: "next"` message from a person does not clear it, because it starts nothing. A
  message typed straight into the terminal does not pass the service, so it neither counts nor
  clears.
- **The occurrence is visible, once.** The count lives in the state directory (`session-turns`), one
  record per session, and is stamped on every local state read as
  `messageLimit = { perHour, reachedAt, lastAt, kept }` while an occurrence is open. One
  `session.limited` event announces that occurrence when the first message is really kept; later
  stopped messages update `lastAt` and `kept` without another event. The occurrence closes at a
  person's message, the session's close, the setting being switched off, or an hour after the last
  message it stopped.
- **The count follows the session, not the name.** It is keyed by the session's credential handle
  where there is one and by runtime+id otherwise, and is moved at a rename and a paced relaunch. A
  restart restores the open occurrence, so it does not announce it again. A session that ends takes
  its count with it; a later session that reuses the name starts clean. A session that claimed the
  same name while the old one was closing keeps its own count.
- **The setting is off when nobody is a session.** With `sessionCredentials` off, no caller is a
  session, so the bound does nothing. Switching it off also drops counts and occurrences, so a later
  switch back on starts a clean hour.

## Consequences

- A runaway pair costs the receiving session at most the bound in started turns an hour. Further
  messages wait, in order, for the next turn that session has for another reason, and then arrive.
- A message over the bound is not lost, but it is not urgent either: a session that is never prompted
  again never reads it, and it expires like any other waiting message.
- The operator can lower the bound on a busy machine or switch it off, at the cost of a restart.
- The count is a small state document, rewritten on a send. It carries audit ids and times, never
  message text.

## Risks

- **The bound caps turns a session is made to *start*, not the work a waiting message can add to a
  turn already running.** A `turn: "next"` message starts no turn by itself and is not counted, and a
  message the bound *kept* takes the same waiting path. On a runtime whose waiting message can extend
  a running turn (opencode, whose `watchForTurn` hands the spool to a turn as it sees one start), two
  sessions that are both busy could in theory feed each other through the waiting queue. The queue's
  own bounds limit how many messages wait, not how often they are added, so the bound protects started
  turns, not the work a waiting message can extend. Left as is on purpose; solving it means bounding
  waiting messages too, which this decision does not do.
