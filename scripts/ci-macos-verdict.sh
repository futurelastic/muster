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
#   a job ran and did not succeed             -> FAIL  (the run goes red, trunk too)
#   a job NEVER GOT A RUNNER                  -> neutral: a warning, exit 0
#   no run at all for a branch                -> FAIL  (a workflow that does not start is not a pass)
#   no run at all for a dispatched trunk push -> neutral: the dispatch ran at trunk's tip (#865)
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
# Trunk is not shortened: it waits RUN_WAIT and, if the job never ran, starts it
# again once. But a hosted Mac that never came is the provider's queue, not a
# result, so trunk ends NEUTRAL with the same warning — a red `main` would stop
# every landing, and this issue exists to make landings faster. What refuses a
# release with no macOS result is release-auto.yml (scripts/release-macos-guard.sh),
# the one place a release is cut. A job that ran and failed is still red here.
#
# A RE-RUN IS NOT VISIBLE AT ONCE (#865). `gh run rerun` keeps the old
# `run_attempt` until the new one is queued, and the run still reads `completed`
# with the old result. wait_run remembers the attempt it is waiting past, so the
# start-again is not spent reading the first result a second time — but only once
# the rerun was ACCEPTED: a refused rerun dispatches a `workflow_dispatch`
# instead, and that is the run looked for next. A new attempt that never shows,
# like a moved-tip dispatch, is a missing result: on trunk it ends neutral with
# the warning, never red. And a dispatch (`gh workflow run --ref main`) runs at
# the TIP of trunk, which may have moved past $SHA: no run for THIS commit is a
# missing result, not an error.
#
# THE GATE JOB (#1051)
#
# ci-macos.yml has a `gate` job ahead of the macOS job on a push to trunk: it
# skips the macOS job when a complete run already passed on the same tree. This
# script judges the macOS job by name (mac_jobs in scripts/ci-macos-complete.jq),
# so a failed or skipped gate never makes `CI` red and a skipped macOS job still
# passes. While the gate runs, the run is in_progress and the macOS job is not
# listed yet; once a branch's grace has passed, wait_run reads the jobs and only
# gives up when the macOS job is queued with no runner. No listed macOS job on a
# completed run is a missing result, not a pass.
#
# FEWER JOBS FOR THE FEW MACS (#865)
#
# ci-macos.yml cancels the older pending run of a branch when a newer push
# arrives (concurrency, cancel-in-progress). Trunk's group carries the commit sha
# so two quick landings do not cancel each other. Such a branch run is
# `cancelled`, which would read as a defect; it is not one, so a cancellation
# that has a NEWER run on the same branch is neutral here. A job a runner took
# and then cancelled (a timeout) has no newer run and stays a failure.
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
#   ATTEMPTS   tries before a trunk push stops starting it again (default 2: run, then start again)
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
script_dir="$(dirname "$0")"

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

# Reads the jobs of one run (the jobs API's JSON) on stdin and the run's status
# as $1; prints "<pass|neutral|fail>\t<one line saying why>". Only the macOS job
# counts (mac_jobs), so the gate job (#1051) cannot make the run red.
classify() {
	jq -L "$script_dir" -r --arg rstatus "${1:-}" '
	  include "ci-macos-complete";
	  def kind:
	    if .status == "completed" then
	      if .conclusion == "success" or .conclusion == "skipped" or .conclusion == "neutral" then "ok"
	      elif .conclusion == "cancelled" and unacquired then "unacquired"
	      else "bad" end
	    elif (.status == "queued" or .status == "waiting" or .status == "pending") and unacquired then "unacquired"
	    else "bad" end;
	  def names(k): [mac_jobs | select(kind == k) | "\(.name) (\(.status)/\(.conclusion // "-"))"] | join(", ");
	  if (.jobs | length) == 0 then "fail\tthe macOS workflow run has no jobs"
	  elif ([mac_jobs] | length) == 0 then
	    if $rstatus == "completed" then "fail\tthe macOS workflow run has no macOS job"
	    else "neutral\tthe macOS job has not started yet" end
	  elif ([mac_jobs | select(kind == "bad")] | length) > 0 then "fail\tdid not succeed: \(names("bad"))"
	  elif ([mac_jobs | select(kind == "unacquired")] | length) > 0 then "neutral\tnever got a macOS runner: \(names("unacquired"))"
	  else "pass\tevery macOS job succeeded or was skipped" end'
}

# The neutral answer, said the same way wherever it comes from: a warning for the
# run, a line in the step summary. $1 is why, $2 is the run's url (may be empty).
neutral_result() {
	echo "::warning title=macOS plist not run::$1${2:+ ($2)}. This is a queue on the hosting provider, not a plist result: the lint did not run, so nothing here says it passed."
	if [ -n "${2:-}" ]; then
		echo "macOS plist lint **did not run**: $1 — [the run]($2). Treated as neutral (#568); release-auto.yml refuses a release without a macOS result (#865)."
	else
		echo "macOS plist lint **did not run**: $1. Treated as neutral (#568); release-auto.yml refuses a release without a macOS result (#865)."
	fi >>"${GITHUB_STEP_SUMMARY:-/dev/null}"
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

# wait_run -> sets RUN_STATUS, RUN_CONCLUSION, RUN_ATTEMPT, RUN_HEAD_BRANCH and
# JOBS. A job a runner has taken (in_progress) switches the deadline from
# ACQUIRE_WAIT to RUN_WAIT, so a started job is waited out. When the acquisition
# deadline passes with the job still queued the jobs are read as they stand: an
# unacquired job is the capacity case. A run that was re-run is not judged until
# its run_attempt grows past the one we waited on (the old attempt still reads
# `completed`). Returns 1 when the jobs could not be read by the deadline.
wait_run() {
	run_deadline=$(($(now) + RUN_WAIT))
	acquire_deadline=$(($(now) + ACQUIRE_WAIT))
	while :; do
		RUN_STATUS=
		RUN_CONCLUSION=
		RUN_ATTEMPT=
		RUN_HEAD_BRANCH=
		if run="$(gh api "repos/$REPO/actions/runs/$RUN_ID" 2>/dev/null)"; then
			RUN_STATUS="$(printf '%s' "$run" | jq -r '.status // empty' 2>/dev/null || true)"
			RUN_CONCLUSION="$(printf '%s' "$run" | jq -r '.conclusion // empty' 2>/dev/null || true)"
			RUN_ATTEMPT="$(printf '%s' "$run" | jq -r '.run_attempt // empty' 2>/dev/null || true)"
			RUN_HEAD_BRANCH="$(printf '%s' "$run" | jq -r '.head_branch // empty' 2>/dev/null || true)"
		fi
		# Still the attempt we already read before the re-run: there is no new
		# result to judge yet (#865), only the old one the rerun is replacing.
		if [ -n "$RUN_ATTEMPT" ] && [ "$RUN_ID" = "$rerun_id" ] && [ "$RUN_ATTEMPT" -lt "$rerun_attempt" ]; then
			if [ "$(now)" -ge "$run_deadline" ]; then
				return 1
			fi
			sleep "$POLL"
			continue
		fi
		if [ "$RUN_STATUS" = completed ]; then
			if JOBS="$(gh api "repos/$REPO/actions/runs/$RUN_ID/jobs?per_page=100" 2>/dev/null)"; then
				return 0
			fi
			if [ "$(now)" -ge "$run_deadline" ]; then
				return 1
			fi
			sleep "$POLL"
			continue
		fi
		if [ "$RUN_STATUS" = in_progress ]; then
			# The gate job (#1051) can leave the run in_progress while the macOS
			# job waits for a runner. Past the grace, the jobs are read once: a
			# macOS job queued with no runner is the capacity case (today's
			# neutral). Anything else keeps waiting up to RUN_WAIT.
			if [ "$(now)" -ge "$acquire_deadline" ] && [ "$(now)" -lt "$run_deadline" ]; then
				if JOBS="$(gh api "repos/$REPO/actions/runs/$RUN_ID/jobs?per_page=100" 2>/dev/null)" &&
					printf '%s' "$JOBS" | jq -e -L "$script_dir" 'include "ci-macos-complete";
					  [mac_jobs | select((.status == "queued" or .status == "waiting" or .status == "pending") and unacquired)] | length > 0' >/dev/null 2>&1; then
					return 0
				fi
			fi
			if [ "$(now)" -ge "$run_deadline" ]; then
				if JOBS="$(gh api "repos/$REPO/actions/runs/$RUN_ID/jobs?per_page=100" 2>/dev/null)"; then
					return 0
				fi
				return 1
			fi
			sleep "$POLL"
			continue
		fi
		# queued, waiting or no status yet: the acquisition deadline.
		if [ "$(now)" -ge "$acquire_deadline" ]; then
			if JOBS="$(gh api "repos/$REPO/actions/runs/$RUN_ID/jobs?per_page=100" 2>/dev/null)"; then
				return 0
			fi
			if [ "$(now)" -ge "$run_deadline" ]; then
				return 1
			fi
		fi
		sleep "$POLL"
	done
}

# This run was cancelled because ci-macos.yml's concurrency started a newer run
# for the same branch (a quick second push). That says nothing about the code,
# unlike a job a runner took and then cancelled (a real timeout). Only ever
# asked on a branch: trunk's concurrency group carries the commit sha, so a later
# push is a different group and does not cancel this run (#865).
superseded() {
	[ "$RUN_CONCLUSION" = cancelled ] || return 1
	[ -n "$RUN_ID" ] || return 1
	gh api "repos/$REPO/actions/workflows/$WORKFLOW/runs?branch=${RUN_HEAD_BRANCH:-$REF}&event=$EVENT&per_page=50" 2>/dev/null |
		jq -e --argjson id "$RUN_ID" '[.workflow_runs[] | select(.id > $id)] | length > 0' >/dev/null 2>&1
}

# Start the macOS job again rather than lose this commit's result. A run that
# never got a runner is re-run in place; a run that never started, or whose
# re-run was REFUSED, is dispatched. A re-run is not visible until run_attempt
# grows, so remember which attempt we are waiting past — but only once the
# re-run was ACCEPTED: setting it before that left the loop waiting for a second
# attempt that would never come, and the run went red (#865). A dispatch runs a
# `workflow_dispatch`, so that is what the caller looks for next. Best effort:
# the caller re-reads.
start_again() {
	if [ -n "$RUN_ID" ] && gh run rerun "$RUN_ID" >/dev/null 2>&1; then
		rerun_id="$RUN_ID"
		rerun_attempt=$((${RUN_ATTEMPT:-1} + 1))
		search_event="$EVENT"
		return 0
	fi
	rerun_id=
	rerun_attempt=0
	gh workflow run "$WORKFLOW" --ref "${REF:-$TRUNK}" >/dev/null 2>&1 || true
	search_event=workflow_dispatch
}

RUN_ATTEMPT=1
rerun_id=
rerun_attempt=0

attempt=1
search_event="$EVENT"
kind=
why=
url=
while :; do
	if ! find_run "$search_event"; then
		if [ "$on_trunk" = true ] && [ "$attempt" -lt "$ATTEMPTS" ]; then
		echo "No run of $WORKFLOW at $SHA yet; starting it again (#865)."
		start_again
		attempt=$((attempt + 1))
		continue
		fi
		if [ "$on_trunk" = true ]; then
			# The start-again dispatched this workflow at the tip of trunk, which
			# may have moved past $SHA: no run for THIS commit is a missing result,
			# not an error (#865). Keep it neutral, and let the release gate refuse.
			kind=neutral
			why="no $WORKFLOW run for this commit (a dispatch runs at the tip of $TRUNK, which may have moved past it)"
			url=
			break
		fi
		echo "::error title=macOS plist::No run of $WORKFLOW at $SHA after ${FIND_WAIT}s. A workflow that did not start is not a pass; push again or run it by hand."
		exit 1
	fi
	echo "Reading $WORKFLOW run $RUN_ID at $SHA."

	# Wait for it to finish, then read its jobs. When the wait runs out the jobs are
	# read as they stand: a job still queued with no runner is the capacity case, a
	# job still running is not.
	if ! wait_run; then
		if [ "$on_trunk" = true ]; then
			# A started job's new attempt may never show, or the jobs API kept
			# failing: that is a missing result, not a defect — trunk stays
			# neutral with the warning like any other miss (#865), and the
			# release gate is what refuses a release without a result.
			kind=neutral
			why="run $RUN_ID was not readable, or its new attempt never showed, within ${RUN_WAIT}s"
			url=
			break
		fi
		echo "::error title=macOS plist::Could not read the jobs of run $RUN_ID."
		exit 1
	fi

	url="https://github.com/$REPO/actions/runs/$RUN_ID"
	verdict="$(printf '%s' "$JOBS" | classify "$RUN_STATUS")"
	kind="${verdict%%	*}"
	why="${verdict#*	}"

	# A branch run a quick second push superseded is not a verdict on the code.
	if [ "$kind" = fail ] && [ "$on_trunk" = false ] && superseded; then
		kind=neutral
		why="superseded by a newer push to ${RUN_HEAD_BRANCH:-$REF}: $why"
	fi

	# Trunk: a neutral means no macOS result yet. Start it again once, then end
	# neutral with the warning — a missing Mac must not turn `main` red (#865).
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
	# A missing hosted Mac is the provider's queue, not a result. The release gate
	# (release-auto.yml, scripts/release-macos-guard.sh) is what refuses a release
	# without a macOS result; this gate stays green so landings keep moving (#865).
	neutral_result "$why" "${url:-}"
	;;
*)
	echo "::error title=macOS plist::$why ($url)"
	exit 1
	;;
esac
