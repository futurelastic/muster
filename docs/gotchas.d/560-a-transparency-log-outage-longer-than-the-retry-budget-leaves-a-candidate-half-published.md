# A transparency-log outage longer than the retry budget fails every candidate, and a red trunk lane mints another one

**Issues:** #550, #560

## What happened

#550 made a 5xx/429 from the transparency log (the signing service behind
provenance) retryable inside one publish run. For a short flap that is the
whole fix. An outage longer than the retry budget is a different event: every
attempt ends with the log still down, so the guard ran out its bounded retries
on the first package and reported a generic "persistent error". The release
lane went red.

That red was not merely noise. Candidates are cut from every green trunk head,
so a red lane kept the next candidate from being cut and, on the runs that did
cut, every candidate died the same way. Each failure also left the version
**half-published**: the platform packages before the failing one were on npm;
the failing package and the launcher after it were not. Resolving a version is
then a re-dispatch of `publish-tag`, which skips what is already on npm — but
nobody knew that from the failure, and the red lane discouraged the re-dispatch
that would have finished it.

Retrying harder is not the gap. The gap is that an upstream outage was reported
with the same severity as a fault in the release, and nothing named the
half-published version or the way to finish it.

## The rule the fix follows

- A transparency-log 5xx/429 that outlasts the retry budget is its own outcome,
  `provenance log unavailable`, and its own exit code (3). It is not a generic
  persistent error.
- The severity belongs to the caller, because the same outage means different
  things for a candidate and a final:
  - **A candidate** is reported once with a warning and the trunk lane stays
    green. A red lane during the outage only blocks the next cut and mints
    nothing a user can install. Nothing is installed to prove it: the registry
    has no new version.
  - **A final** stays red. A final is the `latest` release, not a candidate,
    and a silent gap in `latest` is not acceptable.
- The publish stops at the package that is not published. It never publishes
  the launcher over a missing platform package; that invariant predates this
  and is unchanged.
- The version is resumable, not lost: the warning names
  `release-auto.yml` with `publish-tag=<tag>`, and the packages already on npm
  are skipped. A package the failed attempt left **staged** is not cleared by
  that re-dispatch — #553 still fails it closed until a maintainer approves or
  discards the staged version on the registry. This fix does not reverse #553.
- Nothing is ever published without provenance. The outage does not fall back
  to a publish without a signature.

## What this does not change

- **#553's staged rule.** A transparency-log failure can leave the version
  staged, and a staged version stays fatal with the manual step named. The
  re-dispatch finishes a version only when the missing packages are genuinely
  absent, not staged.
- **`existing-tag`'s newest-final rule (#263).** It still reconciles only the
  newest *final* npm lacks. A half-published candidate is not picked up
  automatically; the named re-dispatch is the finish. Changing `existing-tag` to
  move candidates was out of scope and would be a second, untested mover.
- **The release host.** `dispatch-downloads` is independent of npm on purpose
  (`release-auto.yml`), so an npm provenance outage neither blocks the host nor
  is fixed by it.

## The decision not to auto-refresh

The issue asked for a re-dispatch to be arranged once the log is back. It is
named in the warning and the job summary rather than scheduled automatically.
An automatic candidate refresh would need a workflow-dispatch token and a new
scheduled candidate path, and release-auto.yml's existing reconciliation
(`existing-tag`, #263) deliberately only ever moves the NEWEST *final* — a
candidate refresh would be a second, untested mover on a channel a person did
not name. The one-command re-dispatch is the safe finish; if outages become
frequent enough to want the automation, that is its own Issue.

## Where it lives

`scripts/release-npm-guard.sh` (`npm_provenance_outage`, `publish` — exit 3),
pinned by the fake-npm tests in `release_workflow_test.go`; the candidate/final
split and the install skip are in `.github/workflows/release-npm.yml`
(`Publish (platform packages first, launcher last)`, its `provenance_outage`
job output, and the `install-windows` job guard). The #550 classifier stays the
same: a log 4xx is still an answer and still fatal.
