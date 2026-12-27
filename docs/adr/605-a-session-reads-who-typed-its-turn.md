# 605 — A session reads who typed its current turn

Status: **accepted, built** (muster #605).

## Context

A session holds a credential of its own, and a send from a person carries a
signed proof of who typed it. A tool running in the session had no way to ask
whose turn it is. The text itself cannot say: any sender writes any line.

## Decisions

**The harmful error is naming somebody who did not send the text.** So a name
needs positive evidence: a proof that verified, and a driver that said it was
writing. Keeping an older name needs positive evidence that nothing was written.
Every other case answers nobody.

**A store of its own, not a query on the input audit.** An audit record holds a
session id and no runtime and no run, and is never moved: a new session under a
closed one's name would read the old speaker, and a rename would lose it. The
audit is evidence; this is present state, with the lifecycle of the labels.

**Counted from before the write.** The service records a send before it asks the
driver, the driver announces the first byte, and the answer ends it. A tool that
reacts to the text never reads the person before it. Sends from different senders
that overlap name nobody, in either finishing order, because the service cannot
tell which text the session took.

**A receipt answered from an earlier send is marked by the driver.** The outcome
reads as delivered although this call wrote nothing, so without the mark a
repeat would take the name back from whoever sent after it.

**Saved only while it names somebody**, before the driver writes. A stop in the
middle of another's delivery leaves no name behind, and a machine with no proofs
never writes the document.

**The session reads its own, and no other.** It is the one read a session
credential holds on a single session. Another id is refused the same way as any
route it does not hold, so the refusal says nothing about that session.

## Limits

The service sees what goes through it. Text typed at the terminal, and `keys`
with Enter, start a turn and leave the last name. A send made during a turn takes
over at once. A message kept for the next turn (`turn: "next"`) is read inside a
turn something else starts and changes no name. A send answered `unknown` can
land after a later sender's. A stranded delivery the service finishes, and a
message a driver writes once more, answer nobody even when the text was the named
person's.

The answer says who typed, not what they may do. A tool decides that itself.

## Rejected

- **Query the input audit by session id.** See above.
- **Put the person in the session's environment or a file.** It changes with
  every turn, and a file the session can write is not evidence.
- **Name the sender of the last accepted receipt, with nothing from the
  drivers.** A repeat answered from a ledger reads as accepted and wrote nothing.
- **Keep the older name while a send is in flight.** A tool reacting to the new
  text would act as the person before it.
