#!/bin/sh
# The `CI` run's answer about the macOS job that lives in ci-macos.yml (#568).
#
# WHY IT EXISTS
#
# The macOS plist job used to be a job of the `CI` workflow. When the hosting
# provider has no macOS arm64 capacity the job is never acquired by a runner:
# it sits queued, then is cancelled with the annotation "The job was not
# acquired by Runner of type hosted even after multiple attempts". A cancelled
# job ends the whole run `failure` even though build, vet and test passed, and
# a ship gate that wants the branch's own run green at its head then refuses the
# branch for a queue, exactly as it would for a defect.
#
# So the macOS job moved to its own workflow (ci-macos.yml), which the ship gate
# sets aside (ship-ignore-workflows in .github/project.yml). What keeps a REAL
# plist failure red is this script: a Linux job in `CI` runs it, finds that
# workflow's run at this sha, waits for it, and reads its jobs:
#
#   every job succeeded or skipped            -> pass
#   a job ran and did not succeed             -> FAIL  (the run goes red)
#   the run has no jobs, or never appears     -> FAIL  (a workflow that does not start is not a pass)
#   a job NEVER GOT A RUNNER                  -> neutral: a warning, exit 0
#
# "Never got a runner" is the exact signature of the capacity failure and
# nothing broader: the job was cancelled (or is still queued when this script
# gives up waiting), it has no steps, and it names no runner. A job that ran
# even one step and then failed, timed out or was cancelled is a failure.
#
# Driven by a fake `gh` in ci_macos_verdict_test.go, the way the release guards
# are, so the classification is tested without a runner.
#
# Environment:
#   REPO       owner/name                                           (required)
#   SHA        the commit under test: the pull request's head, else the pushed sha (required)
#   EVENT      the event that triggered both workflows: push | pull_request (required)
#   WORKFLOW   file name of the macOS workflow       (default ci-macos.yml)
#   FIND_WAIT  seconds to wait for that run to appear     (default 180)
#   RUN_WAIT   seconds to wait for it to finish           (default 1800)
#   POLL       seconds between reads                      (default 20)
#   GH_TOKEN   for `gh`
set -eu

: "${REPO:?REPO is required}"
: "${SHA:?SHA is required}"
: "${EVENT:?EVENT is required}"
WORKFLOW="${WORKFLOW:-ci-macos.yml}"
FIND_WAIT="${FIND_WAIT:-180}"
RUN_WAIT="${RUN_WAIT:-1800}"
POLL="${POLL:-20}"

now() { date +%s; }

# Reads the jobs of one run (the jobs API's JSON) on stdin; prints
# "<pass|neutral|fail>\t<one line saying why>".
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

# 1. Find the run. Both workflows fire on the same push, so it exists within seconds;
#    the wait is for GitHub's own lag. The newest run at this sha wins, so a re-run
#    of the whole macOS workflow is the one read.
find_deadline=$(($(now) + FIND_WAIT))
run_id=
while :; do
	if listing="$(gh api "repos/$REPO/actions/workflows/$WORKFLOW/runs?head_sha=$SHA&event=$EVENT&per_page=20" 2>/dev/null)"; then
		run_id="$(printf '%s' "$listing" | jq -r '[.workflow_runs[]] | sort_by(.created_at) | last | .id // empty' 2>/dev/null || true)"
	fi
	[ -z "$run_id" ] || break
	if [ "$(now)" -ge "$find_deadline" ]; then
		echo "::error title=macOS plist::No run of $WORKFLOW at $SHA after ${FIND_WAIT}s. A workflow that did not start is not a pass; push again or run it by hand."
		exit 1
	fi
	sleep "$POLL"
done
echo "Reading $WORKFLOW run $run_id at $SHA."

# 2. Wait for it to finish, then read its jobs. When the wait runs out the jobs are
#    read as they stand: a job still queued with no runner is the capacity case, a
#    job still running is not.
run_deadline=$(($(now) + RUN_WAIT))
while :; do
	status=
	if run="$(gh api "repos/$REPO/actions/runs/$run_id" 2>/dev/null)"; then
		status="$(printf '%s' "$run" | jq -r '.status // empty' 2>/dev/null || true)"
	fi
	if [ "$status" = completed ] || [ "$(now)" -ge "$run_deadline" ]; then
		if jobs="$(gh api "repos/$REPO/actions/runs/$run_id/jobs?per_page=100" 2>/dev/null)"; then
			break
		fi
		if [ "$(now)" -ge "$run_deadline" ]; then
			echo "::error title=macOS plist::Could not read the jobs of run $run_id."
			exit 1
		fi
	fi
	sleep "$POLL"
done

url="https://github.com/$REPO/actions/runs/$run_id"
verdict="$(printf '%s' "$jobs" | classify)"
kind="${verdict%%	*}"
why="${verdict#*	}"
case "$kind" in
pass)
	echo "macOS plist: $why ($url)."
	;;
neutral)
	echo "::warning title=macOS plist not run::$why ($url). This is a queue on the hosting provider, not a plist result: the lint did not run, so nothing here says it passed."
	{
		echo "macOS plist lint **did not run**: $why — [the run]($url). Treated as neutral (#568); re-run that workflow when a runner is free."
	} >>"${GITHUB_STEP_SUMMARY:-/dev/null}"
	;;
*)
	echo "::error title=macOS plist::$why ($url)"
	exit 1
	;;
esac
