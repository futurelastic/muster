# ADR 638 — A session is answered by request number

**Status:** accepted (2026-12-23)
**Issue:** muster #638 · changes ADR 637 §2 (the routes a session may reach) ·
builds on ADR 588 (held sends) and the peer relay layer (ADR 81)

## Context

A session can list and send with its own credential (ADR 637), but it had no way
to use either from inside its runtime, and a receiver had no dependable way to
answer: the sender's label carries a name, names change, and a closed session's
name can be taken by another one.

## Decision

### 1. Three tools on a loopback MCP endpoint

`POST /v1/mcp` serves `list_sessions`, `send_message` and `reply` over streamable
HTTP, written with the standard library. A tool call is turned into the HTTP
request it stands for and served through the same mux, so there is one
implementation of the gate, the grants, the holds, the labels and both audits.
The inner request starts empty apart from the credential and the deadline, so
nothing a client puts on its MCP request can assert a person or a relayed caller.
The endpoint is loopback only (remote address, accepting address, `Host` and
`Origin`), refuses with `403`, and adds no listener. It admits a session
credential and no other.

### 2. A reply names a request, not a session

The sending machine records a request before the message goes anywhere; the
machine that owns the receiving session gives it a number, shown in the label.
The number comes from one counter per machine, kept across restarts and never
reused: a session that is resumed has a new credential but the same
conversation, so a count per credential would put an old number on a new
request. The reply route is `POST /v1/machines/{origin}/requests/{request}/input`.
The origin machine resolves the request to the sending session's **credential
record**, which follows a rename and ends with the session, so a reply can
neither be addressed nor reach a later session that took the name. The session's
routes (ADR 637 §2) grow by the MCP endpoint and by the reply route for a request
it received.

**Amended 2026-12-28 (muster #766).** A paced relaunch (muster #714) closes and
resumes every session of a runtime, which would end every open question between
them at once. So a record has one way to outlive its credential: the service's
own run moves a session's records, sent and received, to the session that
replaced it, when it closed the old one itself and a listing shows the new one
holding the same conversation. Numbers do not change. Rejected: leaving it as a
close and resume by hand (the other side would have to ask again), and moving on
every resume of a conversation (any caller that may create a session could then
take over another's open requests).

A held message that carries a number is bound to the credential record that the
number was given to, for the same reason: a name can pass to another session
while the message waits. A rename in progress never ends a held message. A
relayed request is recorded only for the peer that made the call. When a
receiving session's records are full, the sender that is adding loses its own
first.

A request is identified by sender, target and text until an attempt is confirmed,
so a retry keeps its number; the request is also part of every repeat key (holds,
the delivery ledgers), so equal words answering two requests are two messages.
No outcome deletes a record: an `unknown`, or an answer lost on the way, may have
delivered the number.

### 3. The number is in the label's fixed prefix

`[from #3: name · session · machine]`. The name has every bracket but round ones
removed, so no sender's name can close the line early or open one with a number.
Text below the first line is the sender's, and the documents and tool
descriptions say so.

The second runtime now opens a labelled message with the same line as the
terminal path (it wrote none before). It still writes no `[person: …]` line.

### 4. The request crosses a peer in a header that signs itself

The number is not in the body: a peer built before this decodes the body
strictly. It is not added to the signed assertions either: such a peer would
compute the signed text without it and refuse the request, losing the message.
`Fleet-Reply-Request` carries its own signature over the same request (ADR text
in `spec/api-http.md` §5); a peer that does not know it delivers the message
without a number. A failed signature drops the header, not the request.

## Consequences

- A request answered or not stays answerable for 30 days, up to 200 per session
  each way. Numbers grow without restarting.
- A held message without a number (a sender with no credential of its own, or
  `expectsReply: false` on a first send) is still addressed by name, as before.
- A session id over 512 bytes is refused on every send.
- Anything that parses `[from: ` must also accept `[from #`.
- A sender's display name loses square and other non-round brackets.
- The second runtime's turns now begin with the label, so a hash of a turn's text
  no longer equals the hash of the text sent, which is what the input audit
  records.
- A held send that is later delivered does not mark its request confirmed, so an
  identical later send reuses the number.
- A hop between two machines can strip the header unnoticed; the message still
  arrives, without a number, and the sender's receipt says none was given.
- MCP revisions that drop the `initialize` handshake are not served.
