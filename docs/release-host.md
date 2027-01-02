# The release host

Every final release is published to npm (`release-npm.yml`, unchanged) **and** to the company release host, a
download service machines install and update from. The host carries finals only: no candidate (`-rc.N`), and the
four unix builds only (macOS arm64 and x86_64, Linux x86_64 and arm64). Windows stays on its own track.

This page is for the person who maintains the release. For installing muster from the host, see
[Install from the release host](install.md#from-the-release-host).

## What a machine does

```sh
curl -fsSL <host>/muster/install.sh | sh                  # the newest final
curl -fsSL <host>/muster/install.sh | sh -s -- 0.4.0      # an exact version
```

`install.sh` is the one in [`.github/downloads/`](../.github/downloads/install.sh), with the host's address stamped
in at publish time. It downloads the build for the machine, checks it against the version's `SHA256SUMS`, checks the
binary names the release it was asked for, and then runs the **new binary's** `muster service install`. That command
is the install: it copies itself to `~/.local/bin/muster`, creates what is missing, restarts the user service when
the binary or the unit changed, runs `muster doctor` under the unit's environment and waits for `/v1/health`. A
machine that has muster keeps its address, machine id, tokens and state, and every `FLEET_*` and `LANG` / `LC_*`
variable an operator added to the unit (on macOS, its `PATH` too; a `FLEET_*` key this release no longer reads is
dropped instead, see `install.md`); it gets a new binary under the same unit. A
machine that serves federation peers keeps its network address the same way: an address the unit already lists is
kept with no flag (`--serves-peers` is only for introducing one, see `install.md`).

An app that requires muster sets `INSTALL_MIN=<X.Y.Z>`: a muster already at that version or later is left as it is
(exit 0, nothing read or changed), and an older or absent one is installed as usual; see
[`install.md`](install.md#from-the-release-host).

A machine that runs muster under a unit of its own (a label an operator made) is taken over once, so that an update
does not write a second muster beside it: set `MUSTER_ADOPT` to that unit's launchd label, systemd unit name or file
for the first run (`MUSTER_ADOPT=<label> sh install.sh`), which passes it to `muster service install --adopt`. The
old unit's address and variables move into the standard unit and the old unit is stopped and put away. Every later
run is an ordinary update; leaving the variable set does no harm. The rollback never passes it, and the previous
binary cannot put such a machine back (it refuses a network address): a failure after the take-over ends in the
installer's "could not put the previous version back" line, and the old unit's file is in `~/.local/state/muster/adopted/`.
Without `MUSTER_ADOPT`, such a machine's update is refused before anything changes (`muster service install` names the
unit it found and `--adopt <label>`). That refusal exits 3, not 1, and the installer does not run the rollback on it:
there is nothing to put back, and a previous binary older than the check would write the second muster the check
exists to prevent. It prints that the machine was not changed and the previous version was not replaced, and exits 1,
so a caller still sees that the version it asked for is not the one running. The update then waits for
`MUSTER_ADOPT`; set it for the first update on such a machine.

If the new version does not come up healthy, the copy of the previous binary the installer kept runs its own
`service install`, which puts it back; the installer exits 1 either way so a caller never mistakes the failed
version for the running one. The one failure it does not put back from is a refusal that changed nothing (status 3
from `service install`, above): the previous version is still the one installed. A host that wants a token gets it
from `DL_TOKEN`, sent as a header through curl's stdin, never as an argument. `DL_URL` points the installer at another
host.

## How a final gets there

```
a person tags a final ──► the tag push ──────────────┐
release-auto.yml (on main)                           │
  a final tagged this run ─┐                         ├─► publish-downloads.yml, AT the tag:
  publish-tag = a final ───┼─► dispatch-downloads ───┘     build ─► artifact store ─► publish ─► the host
  daily catch-up ──────────┘   (gh workflow run            hosted      publish runner,
                                --ref <tag>)                           environment `release`
```

- **Why a run at the tag.** The host accepts a publish only from a run whose ref is `refs/tags/vX.Y.Z` and
  whose workflow is `<repo>/<workflow file>@<that ref>`. `release-auto.yml` runs on `main`, and a reusable workflow
  it called would run with `main`'s ref, so it cannot publish itself. Something has to start `publish-downloads.yml`
  at the tag, and there are two such starts: the push of the tag itself, and a dispatch (a `workflow_dispatch`
  started with `GITHUB_TOKEN` is the one event allowed to start another run).
- **A final a person tags publishes by itself.** `release.final` is `human`: the colab CLI's finalize command pushes
  the tag with the person's own credentials, and the push starts `publish-downloads.yml` at that tag within seconds
  (its `on.push.tags`, a pattern that matches `vX.Y.Z` and no `-rc.N`). A tag-push run has no inputs, so it reads
  its tag from the ref's name. It is off until `PUBLISH_ORIGIN` is set: with the variable unset the run is skipped,
  not red. `latest.json` on the host shows the new version without anyone dispatching anything.
- **npm does not follow that push (#550).** The finalize push starts `publish-downloads.yml` and nothing for npm, so a
  final a person tags reaches npm `latest` only through `release-auto.yml`'s `publish-tag` dispatch or its daily
  catch-up (03:17 UTC), and until then `latest` still names the previous final: up to about a day. This is left as it
  is, on purpose. npm's trusted publisher matches the workflow that **starts** the run, which has to be
  `release-auto.yml` (#263), so the only way to close the gap is a tag-push trigger on that file; every job in it is
  gated on the event that started it, and a push trigger would need all of them re-gated, with nothing to run that
  against before a real final. To have a final on npm now, run
  `gh workflow run release-auto.yml -f publish-tag=vX.Y.Z` after finalizing.
- **Why no double run.** A tag pushed with `GITHUB_TOKEN` starts no workflow, so a final that `release-auto.yml`
  itself tags is published by its dispatch alone. Whatever else repeats (a dispatch for a tag the push already
  published) is answered "already published" by the host, and the `publish-downloads-<tag>` concurrency group runs
  one at a time.
- **The three `release-auto.yml` paths are the safety net**, the same three as npm: the run that tags it,
  `publish-tag`, and the daily catch-up. A tag push can be missed (the workflow was off, the host was down, the run
  failed), and the catch-up asks what the **host** answered, not npm: the newest final that main reaches with no
  successful, non-dry-run publish run, of either kind, is dispatched, and the host answers "already published" to a
  repeat. `scripts/release-downloads-guard.sh` holds those decisions and `release_downloads_test.go` runs it against
  a real origin and a fake `gh`.
- **A final cut before this workflow existed is never published.** The file has to be in the tag's tree. The first
  final after the change merged is the first one on the host.
- **Two jobs, so the key is held by one.** `build` runs on a hosted runner with the artifact-store secrets and
  nothing that can sign: it builds the tag with `scripts/build-release.sh`, `publish.mjs stage` keeps exactly the
  four unix binaries and writes their `SHA256SUMS`, records the SHA-256 of every staged file in a job output, and
  uploads the files to the artifact store (`#315`). `publish` runs on the publish runner in the `release`
  environment, with `id-token: write`: it downloads the files from the store, verifies every one against that job
  output (a changed, missing or extra file stops it), re-checks every file against `SHA256SUMS`, signs them and
  uploads (`publish.mjs publish`: begin, parts at the offsets the host reports, complete). The signing key is a
  secret of that environment and of nothing else.
- **A repeat is harmless.** A complete version answers "already published", which is success; an upload that died
  is resumed from the bytes the host already holds.

## Setup, once

None of these values is written in the repository.

1. **Repository variables:** `PUBLISH_ORIGIN` (the host's exact address, no trailing slash: it is also the OIDC
   token's audience), `PUBLISH_RUNNER` (the publish runner's labels as a JSON array), and optionally `PUBLISH_SLUG`
   (default `muster`). With `PUBLISH_ORIGIN` unset, `release-auto.yml` dispatches nothing.
2. **The `release` environment** (Settings, Environments), with any protection rules the maintainer wants.
3. **The artifact-store secrets:** `CI_ARTIFACTS_ENDPOINT`, `CI_ARTIFACTS_BUCKET`, `CI_ARTIFACTS_ACCESS_KEY`,
   `CI_ARTIFACTS_SECRET_KEY` and `CI_ARTIFACTS_REGION`, as repository secrets. The build and publish jobs use an
   artifact store instead of GitHub Actions artifacts (`#315`); the actions mask the endpoint before calling it.
4. **The signing key.** One command makes it and stores it without ever printing the seed; the public key goes to
   stderr:

   ```sh
   node .github/downloads/publish.mjs keygen | gh secret set PUBLISH_SIGNING_KEY --env release --repo <owner>/muster
   ```

   Rotating means running it again, then binding the new public key (below); signatures made with the old key stop
   working at once, also for uploads already open.
5. **The binding, by a host admin, once.** `PUT /api/v1/admin/items/<slug>/repo` with the repository's name and
   numeric ids (`gh api repos/<owner>/muster --jq '{id, owner: .owner.id}'`), `workflow` =
   `.github/workflows/publish-downloads.yml`, `environment` = `release`, and the public key from step 4. The ids bind,
   so a renamed or re-created repository cannot take the item over.

## Proving it without a new final

Actions, Publish downloads, Run workflow, from any branch, with `tag` = an existing final and **dry run** ticked. It
builds that tag, stages and signs it with the real key, prints the key's public half, and stops before any call to
the host. That proves the runner, the environment and the key; only a real final proves the host.

## Failure modes already met

- **`REF_NOT_FINAL_TAG` / `WORKFLOW_NOT_ALLOWED`:** the run was not at the tag. The workflow's first step refuses
  that before building; a dispatch with `--ref <branch>` is only ever a dry run.
- **`VERSION_NOT_NEWER`:** the host already has a higher version than this tag. A publish never goes backwards.
- **`REQUIRES_UNMET`, `KIND_CHANGED`:** the manifest (`.github/downloads/manifest.json`) disagrees with the host's
  catalog. The message names the item.
