# A listed platform package can still be skipped by the install, so the install step checks it landed

**Issue:** #516 (follow-up to #407)

## What happened

A candidate release run published all seven packages, then failed its Windows
arm64 install check with "installed but `muster --version` did not name the
tag". The step's own log showed the cause, which none of the three guesses in
the issue was:

1. `npm view` listed the launcher, then the arm64 platform package, at the exact
   version (the #407 wait, working as designed).
2. Two seconds later `npm install -g <launcher>@<version>` exited 0 with
   `added 1 package`: the launcher only.
3. `muster --version` printed that the platform package "is not installed", and
   `npm ls -g` showed it as `UNMET OPTIONAL DEPENDENCY`.

So the version number was never wrong and no other `muster` ran. The platform
package is an optional dependency, npm drops an optional dependency it cannot
fetch without failing the install, and the install's read of the registry is not
the read `npm view` made a moment before. A listing is necessary, not
sufficient.

## The rule the fix follows

- After the install, ask whether the platform package landed **where the
  launcher looks for it** (resolve it from the launcher's directory, as the
  launcher does), before running the binary.
- If it did not, that is the same registry lag as `ETARGET`, one step later:
  uninstall the launcher (installing over it would not look again) and wait
  through the same deadline. The budget is not widened; a package that never
  becomes installable still fails when it runs out.
- A launcher that installs with its platform package but does not name the tag
  is still a real failure that ends the step at once.
- Print which `muster` the shell resolved before the version check, so a wrong
  version can be told from a wrong binary on PATH.

## Where it lives

The `install-windows` job of `release-npm.yml`; its shape is pinned by
`release_workflow_test.go`. The step is PowerShell on Windows runners and cannot
be run on a Unix machine; the node resolve it relies on was checked against a
real directory (found and missing).
