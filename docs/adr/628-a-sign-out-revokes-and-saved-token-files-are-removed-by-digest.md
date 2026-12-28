# 628 — a sign-out revokes, and saved token files are removed by digest

Status: **accepted, built** (muster #628).

## Context

A person with only a client could not sign the terminal runtime out, or remove a
token file from a machine: both needed a shell there, and a client that runs the
runtime's program itself lands in the wrong context (#617). The runtime's own
sign-out revokes the login at the provider, so every machine it was issued to
loses it. Since #792 a machine can hold several accounts.

## Decision

**One sign-out route.** `DELETE …/{provider}/subscription` was already the
sign-out. A second `…/subscription/login` route for the same irreversible act
would drift from it. Confirmation and account are query parameters, as `force`
is: a DELETE body is dropped by some clients and proxies.

**A driver says that its sign-out revokes** (`driver.CredentialRevoker`). Other
drivers' sign-out and their clients are unchanged.

**The call never picks an account.** With several held, it names one or is
refused.

**"Signed out" is proved, never assumed.** The runtime must read nobody signed
in and a throwaway run must then be refused. Anything that could not be read or
run is an unknown outcome. Whether the provider confirmed the revocation is a
separate field.

**Sessions are not moved, closed, or a reason to refuse.** Revoking a leaked
login must not wait for them. Refusing while sessions are bound belongs to
removing an account (#796).

**Saved files are named by digest, on a route of their own.**
`…/credentials/saved/{digest}` overlaps `…/credentials/{provider}/api-key` with
neither pattern more specific, which the router refuses at start. They are not
rows of the credentials view: that view means "a session can use this", and is
read far more often than files should be opened.

**The service looks only where its own configuration leads**, the declared token
files and what lies beside them. A file there is taken for a token by its
content, not its name.

## Not taken

- **The stores of account-switching programs.** Their places and formats are
  theirs and change, none could be verified here, and removing an entry from
  another program's store can leave that program broken.
- **A stored record of saved credentials.** The files are read on each call, so
  nothing has to be kept in step with them.

## Open

The runtime's real sign-out of a signed-in account was not run while building
this, since it cannot be undone. What it prints on success was measured on an
empty configuration folder (2.1.358); what it does to a signed-in folder's other
files, and what it prints when the provider does not confirm, need a run on an
account that may be lost.
