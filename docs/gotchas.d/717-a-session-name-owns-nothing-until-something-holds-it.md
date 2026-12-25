# A session name owns nothing until something holds it

The multiplexer takes a name only at `new-session`. Before that, two creates can
resolve one name, so anything done "by name" could act on another session's
(#717). A create now holds its resolved name until it returns (`claimName`).

A per-session directory no longer goes by the name at all (#755, its own entry
here).

Holding a name had a cost worth remembering: a second create with the same
idempotency key stopped being refused as a duplicate and was numbered instead.
The key has to be held as well (`holdKey`), and anything else that relied on the
multiplexer refusing a duplicate name has the same exposure.
