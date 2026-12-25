# ADR: a relayed call is judged by what the peer grants the relaying machine

**Issue:** #860
**Status:** decided (ruled by the owner, 2026-12-25)

## Context

A service forwards a call aimed at another machine. Two sets of grants could be
consulted: what the machine the caller talked to (the entry machine) gives the
caller, and what the machine that performs the call (the peer) gives the
relaying machine.

The specification first said a proxy presents the original caller's authority,
never its own. That was literal while the whole fleet shared one token. Per-peer
credentials changed the mechanism (session-abstraction.md §6 and Appendix A,
F27), and §6, §14 D6 and `docs/api.md` followed, but §13 and the paragraphs
resting on it kept the older sentence. Read alone, it says a caller cannot do
through a peer what it may not do on the machine it called. That is not so.

## Decision

**A relayed call stays as it is.**

- For a change to a session, the entry machine checks the caller's `relay` grant
  and no other grant of the caller's.
- The peer judges the call by the grants it gives the relaying machine, which
  authenticates there as itself.
- The original caller travels as an assertion for the audit trail. Naming a
  caller grants nothing.
- Some findings about the caller travel beside the name, such as that it holds
  `remote-control` or that it relays a person's own message. The peer honours
  each on the terms its own section of the specification gives, and none stands
  in for a verb grant.
- Where the relaying machine holds no credential of its own on the peer (one
  shared token), it forwards the caller's, and the peer judges that.

A relayed **read** is not changed by this: it needs no `relay`, and the entry
machine checks the read's own grant (ADR 81, and the later rulings for the
reads that take `send` or `record`).

**Why:** it is what §6, §14 D6 and `docs/api.md` already said, and it keeps a
hardened host that is still a full-featured client.

## Rejected

- **The entry machine also requires the route's own grant, and `send` for the
  fields that need it.** A caller allowed to change other machines but not this
  one could then no longer be expressed.

## Consequences

- **`relay` is as strong as the most any peer grants the relaying machine.** A
  caller holding `relay` alone can create with every field on a peer that gives
  the relaying machine `create` and `send`. For some fields the relaying service
  first asks the peer whether it supports them, which also takes `read` there.
- An operator narrows that on the peer, by what it grants the relaying machine.
  That narrows every caller relayed through that machine alike, because the peer
  does not choose grants by the asserted name. On the entry machine the choice
  is who holds `relay`.
