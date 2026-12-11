# A publish that fails in the provenance log can leave the version staged, and a retry then meets a 409 that is not "already published"

**Issues:** #550, #553

## What happened

The npm publish loop retries what it can tell is a blip. A 5xx from the
transparency log that signs the provenance entry is a blip, but npm reports it
as a code that is not a status (`TLOG_CREATE_ENTRY_ERROR`) with the status in
parentheses on the next line (`- (500) unexpected result from transparency
log`). The classifier looked for `E5xx` and `E429` only, so four publish runs in
about 45 minutes ended "persistent error" on a fault that was upstream and
intermittent.

Retrying it exposed a second thing: an attempt that failed in the log can still
have left the version **staged** on the registry. The next publish of it is
refused with `E409 ... Cannot publish over previously staged version`. That
text is not "already published", and the case-sensitive "already on npm" match
(`cannot publish over`) must never be widened to catch it, because a staged
version is not on the registry and reporting it as "nothing to do" would let the
launcher publish against a missing platform package.

## The rule the fix follows

- A transparency-log / signing answer with a 5xx or 429 is transient; the same
  with a 4xx is an answer and stays persistent. The code and the status are two
  matches, because they are on two lines.
- A staged refusal is its own class (`staged:`), asked **before** the
  "already on npm" match and case-insensitively. It is not retried (retrying
  cannot unstage it) and it is fatal, with the manual step named: a maintainer
  approves or discards the staged version on the registry, then
  `publish-tag` is dispatched again. What the registry offers for a staged
  version was not measured here; the log says "whichever the registry offers".
- The in-run retry of a transparency-log failure and the staged handling agree:
  a retry that meets the staged answer ends in the `staged:` class, not in a
  generic persistent error.

## Where it lives

`scripts/release-npm-guard.sh` (`npm_transient`, `npm_staged`, `publish`),
pinned by the fake-npm tests in `release_workflow_test.go`. The delay between a
person's finalize and npm `latest` is documented, not closed, in
`docs/release-host.md`.
