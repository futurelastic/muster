#!/usr/bin/env bash
# Whether release-auto.yml may cut or finalize a release from a commit: a
# `CI macOS` run at that commit whose job really ran, in full, and succeeded
# (#865, #984).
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
# result, never a failure (#865). Driven by a fake `gh` in release_macos_test.go,
# the way the other release guards are.
#
# REPO names the repository (owner/name). WORKFLOW is the macOS workflow file
# (default ci-macos.yml). TRUNK is the ref a start-again dispatches on (default main).
set -uo pipefail

sha="${1:?usage: $0 <sha>}"
: "${REPO:?REPO must name the repository}"
WORKFLOW="${WORKFLOW:-ci-macos.yml}"
TRUNK="${TRUNK:-main}"

# The definition of "really ran and succeeded" — the verdict script's classify()
# with two additions: a job that has not finished is `running` (a missing result),
# not `bad` (#865); and a job that was skipped, or left a Codex step out, is
# `partial` — a session branch's run that did not need them (#984,
# scripts/ci-macos-codex-needed.sh), which must not count here.
classify() {
	jq -r '
	  def unacquired: (.steps | length) == 0 and ((.runner_name // "") == "");
	  def left_out: any(.steps[]?; (.name | startswith("the codex runtime")) and .conclusion == "skipped");
	  def kind:
	    if .status == "completed" then
	      if .conclusion == "skipped" then "partial"
	      elif .conclusion == "success" or .conclusion == "neutral" then
	        if left_out then "partial" else "ok" end
	      elif .conclusion == "cancelled" and unacquired then "unacquired"
	      else "bad" end
	    else "running" end;
	  def names(k): [.jobs[] | select(kind == k) | "\(.name) (\(.status)/\(.conclusion // "-"))"] | join(", ");
	  if (.jobs | length) == 0 then "fail\tthe macOS workflow run has no jobs"
	  elif ([.jobs[] | select(kind == "bad")] | length) > 0 then "fail\tdid not succeed: \(names("bad"))"
	  elif ([.jobs[] | select(kind == "running")] | length) > 0 then "running\thas not finished: \(names("running"))"
	  elif ([.jobs[] | select(kind == "unacquired")] | length) > 0 then "unacquired\tnever got a macOS runner: \(names("unacquired"))"
	  elif ([.jobs[] | select(kind == "partial")] | length) > 0 then "partial\tleft steps out: \(names("partial"))"
	  else "pass\tevery macOS job ran in full and succeeded" end'
}

if ! runs="$(gh api "repos/$REPO/actions/workflows/$WORKFLOW/runs?head_sha=$sha&per_page=50" 2>/dev/null)"; then
	echo "::error::could not read the $WORKFLOW runs at $sha." >&2
	exit 1
fi
ids="$(printf '%s' "$runs" | jq -r '.workflow_runs | sort_by(.created_at) | reverse | .[].id' 2>/dev/null)"

result=""
result_run=""
result_why=""
for id in $ids; do
	jobs="$(gh api "repos/$REPO/actions/runs/$id/jobs?per_page=100" 2>/dev/null)" || continue
	verdict="$(printf '%s' "$jobs" | classify)"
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
elif [ "$result" = unacquired ]; then
	gh run rerun "$result_run" >/dev/null 2>&1 || true
	echo "::warning title=macOS plist not run::the $WORKFLOW job at $sha never got a runner ($result_why); started run $result_run again. Not cutting a release without a macOS result (#865); the daily run or a run by hand picks it up." >&2
elif [ "$result" = partial ]; then
	# Starting that run again would leave the same steps out; a dispatched run has all.
	gh workflow run "$WORKFLOW" --ref "$TRUNK" >/dev/null 2>&1 || true
	echo "::warning title=macOS checks left out::run $result_run at $sha $result_why; dispatched a full one at $TRUNK. Not cutting a release without a full macOS result (#984)." >&2
else
	gh workflow run "$WORKFLOW" --ref "$TRUNK" >/dev/null 2>&1 || true
	echo "::warning title=macOS plist not run::no $WORKFLOW run at $sha; dispatched one at $TRUNK. Not cutting a release without a macOS result (#865); the daily run or a run by hand picks it up." >&2
fi
echo missing
