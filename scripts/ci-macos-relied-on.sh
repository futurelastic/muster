#!/bin/sh
# scripts/ci-macos-relied-on.sh <sha> (#1051)
#
# Did a complete `CI macOS` run already pass for this commit's tree? Both the
# gate job of ci-macos.yml and scripts/release-macos-guard.sh ask this script,
# so it prints `<run id>\t<head sha>\t<url>` for the first run that qualifies,
# or nothing at all. Reasons go to stderr, and it ALWAYS exits 0: any doubt
# prints nothing, so the caller runs the macOS job.
#
# A run qualifies when:
#   - it is a push or workflow_dispatch run of the same repository (a
#     pull_request run tests a merge commit its head_sha does not describe,
#     so it never counts);
#   - its commit's tree is this commit's tree, confirmed through the commits
#     API (a branch that edited ci-macos.yml has another tree, and a push or a
#     dispatch runs the workflow and scripts of its own head commit);
#   - its macOS job is listed and every step of it ran — scripts/ci-macos-complete.jq
#     shared with the release guard (#1050, #1051): a skipped step, a skipped
#     job, a cancelled job or a failed job is not complete.
#
# Candidates are searched at this commit first (a `ship-batch/**` run main was
# moved forward to), then among successful runs created at or before $BEFORE
# whose commit has this tree. The search walks past a skipped or incomplete run
# to the run that did the work — no chains. A rerun keeps its run's first
# created_at, so a same-tree run created after $BEFORE is not seen; that is
# safe (the caller runs or dispatches one macOS job) and rare.
#
# Environment: REPO (owner/name, required), WORKFLOW (default ci-macos.yml),
# BEFORE (optional RFC3339 upper bound for the all-runs listing), GH_TOKEN.
set -u

sha="${1:-}"
: "${REPO:?REPO must name the repository}"
WORKFLOW="${WORKFLOW:-ci-macos.yml}"
BEFORE="${BEFORE:-}"
dir="$(dirname "$0")"
TAB="$(printf '\t')"

say() { printf '%s\n' "$*" >&2; }

if [ -z "$sha" ]; then
	say "no commit given"
	exit 0
fi

# 1. Our tree. Any doubt ends here.
if ! commit="$(gh api "repos/$REPO/git/commits/$sha" 2>/dev/null)"; then
	say "could not read commit $sha"
	exit 0
fi
tree="$(printf '%s' "$commit" | jq -r '.tree.sha // empty' 2>/dev/null || true)"
if [ -z "$tree" ]; then
	say "could not read the tree of $sha"
	exit 0
fi

# Candidate lines, newest first: "<id>\t<head sha>\t<url>".
candidates() {
	jq -r --arg tree "$tree" --arg repo "$REPO" '
	  [ .workflow_runs[]?
	    | select((.event // "push") == "push" or .event == "workflow_dispatch")
	    | select(.head_repository.full_name == $repo)
	    | select(.head_commit.tree_id == $tree)
	    | {id: .id, sha: .head_sha, url: .html_url, at: (.created_at // "")} ]
	  | sort_by(.at) | reverse[]
	  | [.id, .sha, .url] | @tsv' 2>/dev/null
}

seen_ids=""
tried_count=0
check_candidates() {
	while IFS="$TAB" read -r cid chead curl; do
		[ -n "$cid" ] || continue
		case " $seen_ids " in *" $cid "*) continue ;; esac
		seen_ids="$seen_ids $cid"
		tried_count=$((tried_count + 1))
		if [ -z "$chead" ]; then
			say "run $cid names no head commit"
			continue
		fi
		if ! ccommit="$(gh api "repos/$REPO/git/commits/$chead" 2>/dev/null)"; then
			say "could not read commit $chead of run $cid"
			continue
		fi
		ctree="$(printf '%s' "$ccommit" | jq -r '.tree.sha // empty' 2>/dev/null || true)"
		if [ "$ctree" != "$tree" ]; then
			say "run $cid is not on tree $tree"
			continue
		fi
		if ! cjobs="$(gh api "repos/$REPO/actions/runs/$cid/jobs?per_page=100" 2>/dev/null)"; then
			say "could not read the jobs of run $cid"
			continue
		fi
		if printf '%s' "$cjobs" | jq -e -L "$dir" 'include "ci-macos-complete"; complete' >/dev/null 2>&1; then
			printf '%s\t%s\t%s\n' "$cid" "$chead" "$curl"
			exit 0
		fi
		say "run $cid did not complete every macOS step"
	done
}

# 2. Runs at this commit first.
same_url="repos/$REPO/actions/workflows/$WORKFLOW/runs?head_sha=$sha&status=success&per_page=50"
if same_json="$(gh api "$same_url" 2>/dev/null)"; then
	same_lines="$(printf '%s' "$same_json" | candidates)"
	check_candidates <<EOF
$same_lines
EOF
else
	say "could not list successful runs at $sha"
fi

# 3. Then successful runs on the same tree, bounded by BEFORE when given.
all_url="repos/$REPO/actions/workflows/$WORKFLOW/runs?status=success&per_page=100"
if [ -n "$BEFORE" ]; then
	all_url="$all_url&created=<=$BEFORE"
fi
if all_json="$(gh api "$all_url" 2>/dev/null)"; then
	all_lines="$(printf '%s' "$all_json" | candidates)"
	check_candidates <<EOF
$all_lines
EOF
else
	say "could not list successful runs"
fi

if [ "$tried_count" -eq 0 ]; then
	say "no successful $WORKFLOW run on tree $tree"
else
	say "no complete $WORKFLOW run on tree $tree"
fi
exit 0
