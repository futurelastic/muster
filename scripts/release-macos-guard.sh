#!/usr/bin/env bash
# Whether release-auto.yml may cut or finalize a release from a commit: a
# `CI macOS` run at that commit whose job really ran and succeeded (#865).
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
#         pass     a job at <sha> ran and succeeded — the release may proceed
#         missing  no result yet (never got a runner, still queued, or no run at
#                  all): the macOS job is started again and the release is NOT
#                  cut this time — the daily run or a run by hand picks it up
#       Exits 1 (loud) when a job at <sha> ran and failed: that is a real defect,
#       not a queue, and a release must not go out either — the caller fails.
#
# The classification is ci-macos-verdict.sh's, over one commit rather than a
# waiting loop: a job with no steps and no runner never ran (the capacity
# failure); a job that ran and did not succeed failed. Driven by a fake `gh` in
# release_macos_test.go, the way the other release guards are.
#
# REPO names the repository (owner/name). WORKFLOW is the macOS workflow file
# (default ci-macos.yml). TRUNK is the ref a start-again dispatches on (default main).
set -uo pipefail

sha="${1:?usage: $0 <sha>}"
: "${REPO:?REPO must name the repository}"
WORKFLOW="${WORKFLOW:-ci-macos.yml}"
TRUNK="${TRUNK:-main}"

# The one definition of "really ran and succeeded" — kept identical to the
# verdict script's classify(), so a commit reads the same in both places.
classify() {
	jq -r '
	  def unacquired: (.steps | length) == 0 and ((.runner_name // "") == "");
	  def kind:
	    if .status == "completed" then
	      if .conclusion == "success" or .conclusion == "skipped" or .conclusion == "neutral" then "ok"
	      elif .conclusion == "cancelled" and unacquired then "unacquired"
	      else "bad" end
	    elif (.status == "queued" or .status == "waiting" or .status == "pending") and unacquired then "unacquired"
	    else "bad" end;
	  def names(k): [.jobs[] | select(kind == k) | "\(.name) (\(.status)/\(.conclusion // "-"))"] | join(", ");
	  if (.jobs | length) == 0 then "fail\tthe macOS workflow run has no jobs"
	  elif ([.jobs[] | select(kind == "bad")] | length) > 0 then "fail\tdid not succeed: \(names("bad"))"
	  elif ([.jobs[] | select(kind == "unacquired")] | length) > 0 then "neutral\tnever got a macOS runner: \(names("unacquired"))"
	  else "pass\tevery macOS job succeeded or was skipped" end'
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
		result=fail
		[ -n "$result_run" ] || { result_run="$id"; result_why="$w"; }
	elif [ "$k" = neutral ]; then
		[ "$result" = fail ] || { result=neutral; result_run="$id"; result_why="$w"; }
	fi
done

if [ "$result" = fail ]; then
	echo "::error::a $WORKFLOW job at $sha ran and did not succeed ($result_why); a release must not go out." >&2
	exit 1
fi

if [ "$result" = neutral ]; then
	gh run rerun "$result_run" >/dev/null 2>&1 || true
	echo "::warning title=macOS plist not run::the $WORKFLOW job at $sha never got a runner ($result_why); started run $result_run again. Not cutting a release without a macOS result (#865); the daily run or a run by hand picks it up." >&2
else
	gh workflow run "$WORKFLOW" --ref "$TRUNK" >/dev/null 2>&1 || true
	echo "::warning title=macOS plist not run::no $WORKFLOW run at $sha; dispatched one at $TRUNK. Not cutting a release without a macOS result (#865); the daily run or a run by hand picks it up." >&2
fi
echo missing
