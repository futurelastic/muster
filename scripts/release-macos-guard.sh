#!/usr/bin/env bash
# Whether release-auto.yml may cut or finalize a release from a commit: a
# `CI macOS` run whose macOS job really ran, in full, and succeeded — at that
# commit, or on the same tree at another commit (#865, #984, #1051).
#
# The `CI` verdict job (scripts/ci-macos-verdict.sh) no longer goes red on trunk
# for a hosted Mac that never came — a red `main` would stop every landing, and
# #865 exists to make landings faster. The refusal belongs where a release is
# made, so release-auto.yml runs this guard before a candidate is cut and before
# a final, and does not cut when there is no macOS result.
#
#   release-macos-guard.sh <sha>
#       Prints EXACTLY ONE WORD to stdout — everything else goes to stderr, so
#       the caller can read the word straight into a step output:
#         pass     a job at <sha> ran every step and succeeded — the release may
#                  proceed
#         missing  no result YET: a job that has not finished (in_progress or
#                  still queued), a job that never got a runner, or no run at
#                  all. The release is NOT cut this time. Nothing is started
#                  again while a job is still running — its own completion wakes
#                  release-auto.yml (`workflow_run` on `CI macOS`, #865). A run
#                  that is already finished and never got a runner, or no run at
#                  all, or only runs that left steps out (#984), IS started
#                  again (the daily run or a run by hand picks it up).
#       Exits 1 (loud) when a job at <sha> ran and failed: that is a real defect,
#       not a queue, and a release must not go out either — the caller fails.
#
# The classification is ci-macos-verdict.sh's, over one commit rather than a
# waiting loop, plus a `running` kind the verdict reaches only through its wait:
# a job with no steps and no runner never ran (the capacity failure); a job that
# finished and did not succeed failed; a job that has not finished is a missing
# result, never a failure (#865). It judges the macOS job by name via
# scripts/ci-macos-complete.jq, so the workflow's gate job (#1051) is neither a
# reason to refuse nor a reason to pass; a run built by a pull_request is not
# evidence about this commit's tree and is passed over. Driven by fake `gh`s in
# release_macos_test.go and ci_macos_relied_on_test.go, the way the other
# release guards are.
#
# A skipped or partial run at the commit — main's gate skipped the macOS job
# because a complete run already passed on this tree — is satisfied by
# scripts/ci-macos-relied-on.sh, which finds and re-checks that run itself.
#
# REPO names the repository (owner/name). WORKFLOW is the macOS workflow file
# (default ci-macos.yml). TRUNK is the ref a start-again dispatches on (default main).
set -uo pipefail

sha="${1:?usage: $0 <sha>}"
: "${REPO:?REPO must name the repository}"
WORKFLOW="${WORKFLOW:-ci-macos.yml}"
TRUNK="${TRUNK:-main}"
script_dir="$(dirname "$0")"

# The definition of "really ran and succeeded" — the verdict script's classify()
# with two additions: a job that has not finished is `running` (a missing result),
# not `bad` (#865); and a job that was skipped, or left any step out, is `partial`
# — a session branch's run that did not need a group of steps (#984, #1050,
# scripts/ci-macos-needed.sh), which must not count here. The shared jq
# definitions live in scripts/ci-macos-complete.jq (#1050, #1051).
#
# $1 is the run's status from the listing: when the macOS job is not listed yet
# (the gate is still going) the run is `running` unless it already finished, in
# which case the job was never listed and the run is partial (#1051).
classify() {
	jq -L "$script_dir" -r --arg rstatus "${1:-}" '
	  include "ci-macos-complete";
	  def names(k): [mac_jobs | select(kind == k) | "\(.name) (\(.status)/\(.conclusion // "-"))"] | join(", ");
	  if (.jobs | length) == 0 then "fail\tthe macOS workflow run has no jobs"
	  elif ([mac_jobs] | length) == 0 then
	    if $rstatus == "completed" then "partial\tthe run has no macOS job"
	    else "running\tthe macOS job has not started yet" end
	  elif ([mac_jobs | select(kind == "bad")] | length) > 0 then "fail\tdid not succeed: \(names("bad"))"
	  elif ([mac_jobs | select(kind == "running")] | length) > 0 then "running\thas not finished: \(names("running"))"
	  elif ([mac_jobs | select(kind == "unacquired")] | length) > 0 then "unacquired\tnever got a macOS runner: \(names("unacquired"))"
	  elif ([mac_jobs | select(kind == "partial")] | length) > 0 then "partial\tleft steps out: \(names("partial"))"
	  else "pass\tevery macOS job ran in full and succeeded" end'
}

if ! runs="$(gh api "repos/$REPO/actions/workflows/$WORKFLOW/runs?head_sha=$sha&per_page=50" 2>/dev/null)"; then
	echo "::error::could not read the $WORKFLOW runs at $sha." >&2
	exit 1
fi
# A pull_request run tests a merge commit its head_sha does not describe, so it
# is never evidence about this commit's tree (#1051).
ids="$(printf '%s' "$runs" | jq -r '[.workflow_runs[]? | select((.event // "push") != "pull_request")] | sort_by(.created_at) | reverse | .[].id' 2>/dev/null)"
# Newest push/dispatch run at this commit: an upper bound for the same-tree
# search, so a later daily run does not lose the source behind 100 newer ones.
BEFORE="$(printf '%s' "$runs" | jq -r '[.workflow_runs[]? | select((.event // "push") != "pull_request")] | sort_by(.created_at) | last | .created_at // empty' 2>/dev/null || true)"

result=""
result_run=""
result_why=""
for id in $ids; do
	run_status="$(printf '%s' "$runs" | jq -r --argjson id "$id" '.workflow_runs[]? | select(.id == $id) | .status // empty' 2>/dev/null || true)"
	jobs="$(gh api "repos/$REPO/actions/runs/$id/jobs?per_page=100" 2>/dev/null)" || continue
	verdict="$(printf '%s' "$jobs" | classify "$run_status")"
	k="${verdict%%	*}"
	w="${verdict#*	}"
	if [ "$k" = pass ]; then
		echo pass
		exit 0
	elif [ "$k" = fail ]; then
		# A job that ran and failed is a defect wherever it sits; the newest one
		# names the run in the message.
		result=fail
		[ -n "$result_run" ] || { result_run="$id"; result_why="$w"; }
	elif [ "$k" = running ]; then
		# A job still running is not a failure and must not be started again: its
		# own completion wakes release-auto.yml (#865).
		[ "$result" = fail ] || { result=running; result_run="$id"; result_why="$w"; }
	elif [ "$k" = unacquired ]; then
		# Only a run that is already finished and never got a runner is started
		# again — and only when nothing newer is still running (#865).
		[ "$result" = fail ] || [ "$result" = running ] || { result=unacquired; result_run="$id"; result_why="$w"; }
	elif [ "$k" = partial ]; then
		[ -n "$result" ] || { result=partial; result_run="$id"; result_why="$w"; }
	fi
done

if [ "$result" = fail ]; then
	echo "::error::a $WORKFLOW job at $sha ran and did not succeed ($result_why); a release must not go out." >&2
	exit 1
fi

if [ "$result" = running ]; then
	echo "::warning title=macOS plist not run::a $WORKFLOW job at $sha has not finished ($result_why); nothing is started again — its own completion wakes the release (#865). Not cutting a release without a macOS result yet." >&2
else
	# A skipped or partial run at this commit may rest on a complete run of the
	# same tree (the gate's answer, #1051). The script re-checks it itself.
	hit="$(REPO="$REPO" WORKFLOW="$WORKFLOW" BEFORE="${BEFORE:-}" "$script_dir/ci-macos-relied-on.sh" "$sha" 2>/dev/null || true)"
	if [ -n "$hit" ]; then
		IFS=$'\t' read -r hit_id hit_sha hit_url <<< "$hit"
		echo "a complete $WORKFLOW run for this tree already passed: run $hit_id at $hit_sha ($hit_url)." >&2
		echo pass
		exit 0
	fi
fi

# A job still running is waited for; only a finished run that needs starting
# again — or no run at all — is dispatched or re-run.
if [ "$result" = unacquired ]; then
	gh run rerun "$result_run" >/dev/null 2>&1 || true
	echo "::warning title=macOS plist not run::the $WORKFLOW job at $sha never got a runner ($result_why); started run $result_run again. Not cutting a release without a macOS result (#865); the daily run or a run by hand picks it up." >&2
elif [ "$result" = partial ]; then
	# Starting that run again would leave the same steps out; a dispatched run has all.
	gh workflow run "$WORKFLOW" --ref "$TRUNK" >/dev/null 2>&1 || true
	echo "::warning title=macOS checks left out::run $result_run at $sha $result_why; dispatched a full one at $TRUNK. Not cutting a release without a full macOS result (#984)." >&2
elif [ "$result" != running ]; then
	gh workflow run "$WORKFLOW" --ref "$TRUNK" >/dev/null 2>&1 || true
	echo "::warning title=macOS plist not run::no $WORKFLOW run at $sha; dispatched one at $TRUNK. Not cutting a release without a macOS result (#865); the daily run or a run by hand picks it up." >&2
fi
echo missing
