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
# HOW LONG IT WAITS (#865)
#
# The wait for a runner is what made this job the longest in a run: a branch
# push used to sit here until the provider gave up on the macOS job (~15 min),
# then handed back a neutral warning that bought nothing. A branch push now
# waits GRACE_WAIT (3 min) for a runner to TAKE the job:
#
#   a runner takes it   -> the real result is read, however long it runs (RUN_WAIT)
#   no runner by then   -> today's neutral warning, 3 minutes in
#
# Trunk is not shortened. It waits RUN_WAIT and, if the job never ran, starts it
# again rather than let a release go out without a macOS result: a green `CI`
# run on trunk is what release-auto.yml cuts a candidate from, so a neutral here
# would be a release with no macOS result at all.
#
# FEWER JOBS FOR THE FEW MACS (#865)
#
# ci-macos.yml cancels the older run of a branch when a newer push arrives
# (concurrency, cancel-in-progress). Such a run is `cancelled`, which would read
# as a defect; it is not one, so a cancellation that has a NEWER run on the same
# branch is neutral here. A job a runner took and then cancelled (a timeout) has
# no newer run and stays a failure.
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
#   GRACE_WAIT seconds a branch waits for a runner        (default 180)
#   TRUNK      the trunk branch name                      (default main)
#   REF        the ref the run is on (github.ref_name); trunk when it is TRUNK
#   ATTEMPTS   tries before a trunk push gives up  (default 2: run, then start again)
#   POLL       seconds between reads                      (default 20)
#   GH_TOKEN   for `gh`
set -eu

: "${REPO:?REPO is required}"
: "${SHA:?SHA is required}"
: "${EVENT:?EVENT is required}"
WORKFLOW="${WORKFLOW:-ci-macos.yml}"
FIND_WAIT="${FIND_WAIT:-180}"
RUN_WAIT="${RUN_WAIT:-1800}"
GRACE_WAIT="${GRACE_WAIT:-180}"
TRUNK="${TRUNK:-main}"
REF="${REF:-}"
ATTEMPTS="${ATTEMPTS:-2}"
POLL="${POLL:-20}"

# Trunk keeps the full wait. Everything else — a session branch, a pull request,
# a ship batch — gets the 3-minute grace. A release is cut from trunk, so this
# is exactly "on trunk and before a release" (#865).
on_trunk=false
if [ "$EVENT" = push ] && { [ "$REF" = "$TRUNK" ] || [ "$REF" = master ]; }; then
	on_trunk=true
fi
if [ "$on_trunk" = true ]; then
	ACQUIRE_WAIT="$RUN_WAIT"
else
	ACQUIRE_WAIT="$GRACE_WAIT"
fi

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

# find_run <event> -> sets RUN_ID; returns 1 if no run appears within FIND_WAIT.
# The newest run at this sha wins, so a re-run of the whole macOS workflow is the
# one read. A trunk push that never started one is searched for by its
# workflow_dispatch after the script starts it again.
find_run() {
	find_deadline=$(($(now) + FIND_WAIT))
	RUN_ID=
	while :; do
		if listing="$(gh api "repos/$REPO/actions/workflows/$WORKFLOW/runs?head_sha=$SHA&event=$1&per_page=20" 2>/dev/null)"; then
			RUN_ID="$(printf '%s' "$listing" | jq -r '[.workflow_runs[]] | sort_by(.created_at) | last | .id // empty' 2>/dev/null || true)"
		fi
		[ -z "$RUN_ID" ] || return 0
		if [ "$(now)" -ge "$find_deadline" ]; then
			return 1
		fi
		sleep "$POLL"
	done
}

# wait_run -> sets RUN_STATUS, RUN_CONCLUSION, RUN_HEAD_BRANCH and JOBS. A job a
# runner has taken (in_progress) switches the deadline from ACQUIRE_WAIT to
# RUN_WAIT, so a started job is waited out. When the acquisition deadline passes
# with the job still queued the jobs are read as they stand: an unacquired job
# is the capacity case. Returns 1 when the jobs could not be read by the deadline.
wait_run() {
	run_deadline=$(($(now) + RUN_WAIT))
	acquire_deadline=$(($(now) + ACQUIRE_WAIT))
	while :; do
		RUN_STATUS=
		RUN_CONCLUSION=
		RUN_HEAD_BRANCH=
		if run="$(gh api "repos/$REPO/actions/runs/$RUN_ID" 2>/dev/null)"; then
			RUN_STATUS="$(printf '%s' "$run" | jq -r '.status // empty' 2>/dev/null || true)"
			RUN_CONCLUSION="$(printf '%s' "$run" | jq -r '.conclusion // empty' 2>/dev/null || true)"
			RUN_HEAD_BRANCH="$(printf '%s' "$run" | jq -r '.head_branch // empty' 2>/dev/null || true)"
		fi
		deadline="$acquire_deadline"
		[ "$RUN_STATUS" = in_progress ] && deadline="$run_deadline"
		if [ "$RUN_STATUS" = completed ] || [ "$(now)" -ge "$deadline" ]; then
			if JOBS="$(gh api "repos/$REPO/actions/runs/$RUN_ID/jobs?per_page=100" 2>/dev/null)"; then
				return 0
			fi
			if [ "$(now)" -ge "$deadline" ]; then
				return 1
			fi
		fi
		sleep "$POLL"
	done
}

# This run was cancelled because ci-macos.yml's concurrency started a newer run
# for the same branch (a quick second push). That says nothing about the code,
# unlike a job a runner took and then cancelled (a real timeout). Only ever
# asked on a branch: trunk never cancels (cancel-in-progress is off there).
superseded() {
	[ "$RUN_CONCLUSION" = cancelled ] || return 1
	[ -n "$RUN_ID" ] || return 1
	gh api "repos/$REPO/actions/workflows/$WORKFLOW/runs?branch=${RUN_HEAD_BRANCH:-$REF}&event=$EVENT&per_page=50" 2>/dev/null |
		jq -e --argjson id "$RUN_ID" '[.workflow_runs[] | select(.id > $id)] | length > 0' >/dev/null 2>&1
}

# Start the macOS job again rather than let a release go out without a result.
# A run that never got a runner is re-run in place; a run that never started is
# dispatched. Both are best effort: the caller re-reads and, if there is still
# no result, refuses.
start_again() {
	if [ -n "$RUN_ID" ]; then
		gh run rerun "$RUN_ID" >/dev/null 2>&1 && return 0
	fi
	gh workflow run "$WORKFLOW" --ref "${REF:-$TRUNK}" >/dev/null 2>&1 || true
}

attempt=1
search_event="$EVENT"
while :; do
	if ! find_run "$search_event"; then
		if [ "$on_trunk" = true ] && [ "$attempt" -lt "$ATTEMPTS" ]; then
			echo "No run of $WORKFLOW at $SHA yet; starting it again (#865)."
			start_again
			search_event=workflow_dispatch
			attempt=$((attempt + 1))
			continue
		fi
		echo "::error title=macOS plist::No run of $WORKFLOW at $SHA after ${FIND_WAIT}s. A workflow that did not start is not a pass; push again or run it by hand."
		exit 1
	fi
	echo "Reading $WORKFLOW run $RUN_ID at $SHA."

	# 2. Wait for it to finish, then read its jobs. When the wait runs out the jobs are
	#    read as they stand: a job still queued with no runner is the capacity case, a
	#    job still running is not.
	if ! wait_run; then
		echo "::error title=macOS plist::Could not read the jobs of run $RUN_ID."
		exit 1
	fi

	url="https://github.com/$REPO/actions/runs/$RUN_ID"
	verdict="$(printf '%s' "$JOBS" | classify)"
	kind="${verdict%%	*}"
	why="${verdict#*	}"

	# A branch run a quick second push superseded is not a verdict on the code.
	if [ "$kind" = fail ] && [ "$on_trunk" = false ] && superseded; then
		kind=neutral
		why="superseded by a newer push to ${RUN_HEAD_BRANCH:-$REF}: $why"
	fi

	# Trunk: a neutral means no macOS result yet. Start it again before letting a
	# release go out without one (#865).
	if [ "$kind" = neutral ] && [ "$on_trunk" = true ] && [ "$attempt" -lt "$ATTEMPTS" ]; then
		echo "Trunk: the macOS job never ran ($why); starting it again (#865)."
		start_again
		attempt=$((attempt + 1))
		continue
	fi
	break
done

case "$kind" in
pass)
	echo "macOS plist: $why ($url)."
	;;
neutral)
	# Trunk exhausted its tries: a release must not go out without a macOS result.
	if [ "$on_trunk" = true ]; then
		echo "::error title=macOS plist::No macOS result for $SHA after ${ATTEMPTS} tries: $why ($url). A release must not go without one; push again or run the workflow by hand."
		exit 1
	fi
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
