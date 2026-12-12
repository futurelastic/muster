# Human-proof vectors

The issuer's conformance vectors for a signed human proof: a valid proof and one
per refusal, 25 cases, each `{name, op: "humanProofVerify", input, expect}`.

They are produced by the issuer's deterministic generator (fixed throw-away test
seeds, so regenerating rewrites identical files) with **one change: the machine,
session, application and ticket-type names in the claims are neutral** (`alpha`,
`beta`, `session-1`, `viewer`, `signin-ticket`). The claims are signed, so a name
cannot be edited in a published file without re-signing; this repo is public and
names no other system, so the vectors are regenerated rather than copied. Every
check, code and boundary is the issuer's.

`humanproof_test.go` runs every file here. A vector added upstream is added the
same way; the set is not edited by hand.
