#!/bin/sh
# Which groups of the macOS job this change has to run (muster #1050, #984).
# Each group is a set of packages, and the steps of a group are about half of
# the job's time.
#
#   scripts/ci-macos-needed.sh
#
# Prints one line per group to stdout, `<group>=run` or `<group>=skip`; the
# workflow appends them to $GITHUB_OUTPUT. Reasons go to stderr, and the groups
# left out are written to the job summary. It reads what GitHub Actions sets
# (GITHUB_EVENT_NAME, GITHUB_REF, GITHUB_STEP_SUMMARY, GITHUB_OUTPUT is for the
# caller) and from the workflow DEFAULT_BRANCH and, for a pull request,
# PR_BASE_SHA.
#
# Only a session branch and a fork's pull request can be skipped. The default
# branch, `ship-batch/**` and a dispatched run always run every group, and
# whatever cannot be decided is `run`. A run that skipped any group is no macOS
# result for a release (scripts/release-macos-guard.sh).
#
# What the change is compared with is the commit where it left the default branch (for a
# pull request, its base), not the previous push: a branch that changed a group once
# keeps running that group. So the checkout needs the history.
set -u

# -P: go list answers with the folder it was started in, which must be what `pwd -P` says.
cd -P "$(dirname "$0")/.." || { for g in keeper records handover accounts opencode codex; do echo "$g=run"; done; exit 0; }

groups="keeper records handover accounts opencode codex"

run_all() {
	echo "$1" >&2
	for g in $groups; do
		echo "$g=run"
	done
	exit 0
}

default="${DEFAULT_BRANCH:-main}"
case "${GITHUB_EVENT_NAME:-}" in
push)
	case "${GITHUB_REF:-}" in
	"refs/heads/$default" | refs/heads/main | refs/heads/master | refs/heads/ship-batch/*)
		run_all "${GITHUB_REF} runs every step"
		;;
	refs/heads/*) from="origin/$default" ;;
	*) run_all "${GITHUB_REF:-no ref} is no session branch" ;;
	esac
	;;
pull_request) from="${PR_BASE_SHA:-}" ;;
*) run_all "a ${GITHUB_EVENT_NAME:-local} run runs every step" ;;
esac

base="$(git merge-base "$from" HEAD 2>/dev/null)" || run_all "where the change left '$from' is not known"
# --no-renames: a file that moved counts where it was, too.
changed="$(git -c core.quotePath=false diff --name-only --no-renames "$base" HEAD)" ||
	run_all "the changed files could not be read"

# inside <absolute path>: relative to the module, "." for the module's own folder.
inside() {
	case "$1" in
	"$root") echo . ;;
	"$root"/*) echo "${1#"$root"/}" ;;
	*) return 1 ;;
	esac
}

listed() { # <newline list> <line>
	case "$1" in
	*"
$2
"*) return 0 ;;
	*) return 1 ;;
	esac
}

word_listed() { # <space list> <word>
	for item in $1; do
		[ "$item" = "$2" ] && return 0
	done
	return 1
}

group_packages() {
	case "$1" in
	keeper) echo "./internal/keeper ./internal/filelock ./internal/state" ;;
	records) echo "./internal/drivers/tmux" ;;
	handover) echo "./internal/nextturn" ;;
	accounts) echo "./internal/accountfolder ./internal/trustseed ./internal/drivers/tmux ./e2e/live/internal/kit" ;;
	opencode) echo "./internal/drivers/opencode ./e2e/live/internal/acpprobe ./internal/sandbox" ;;
	codex) echo "./internal/drivers/codex ./internal/sandbox" ;;
	esac
}

group_own_dirs() {
	case "$1" in
	keeper) echo "internal/keeper internal/filelock internal/state" ;;
	records) echo "internal/drivers/tmux" ;;
	handover) echo "internal/nextturn" ;;
	accounts) echo "internal/accountfolder internal/trustseed internal/drivers/tmux e2e/live/internal/kit" ;;
	opencode) echo "internal/drivers/opencode e2e/live/internal/acpprobe internal/sandbox" ;;
	codex) echo "internal/drivers/codex internal/sandbox" ;;
	esac
}

group_extra() { # <group> <file>
	case "$1" in
	opencode)
		case "$2" in
		scripts/fetch-opencode.sh | scripts/opencode-releases.sha256) return 0 ;;
		esac
		;;
	codex)
		case "$2" in
		scripts/*codex* | cmd/muster/*codex* | cmd/muster/*compat*) return 0 ;;
		esac
		;;
	esac
	return 1
}

count=0
while IFS= read -r file; do
	[ -n "$file" ] || continue
	count=$((count + 1))
	case "$file" in
	go.mod | go.sum | .github/workflows/ci-macos.yml | scripts/ci-macos-needed.sh | testdata/*)
		run_all "$file changed"
		;;
	esac
done <<EOF
$changed
EOF

root="$(pwd -P)"
out=""
skipped=""
skipped_names=""

for group in $groups; do
	decision=skip
	reason=""
	built="$(GOOS=darwin GOARCH=arm64 go list -deps -test -f '{{if .Module}}{{if .Module.Main}}{{$d := .Dir}}dir {{$d}}
{{range .EmbedFiles}}file {{$d}}/{{.}}
{{end}}{{range .TestEmbedFiles}}file {{$d}}/{{.}}
{{end}}{{range .XTestEmbedFiles}}file {{$d}}/{{.}}
{{end}}{{end}}{{end}}' $(group_packages "$group") 2>/dev/null)" ||
		{ decision=run; reason="go list failed"; }
	if [ "$decision" = skip ] && [ -z "$built" ]; then
		decision=run
		reason="go list named no package"
	fi

	g_dirs='
'
	g_files='
'
	if [ "$decision" = skip ]; then
		while read -r kind path; do
			[ -n "$kind" ] || continue
			rel="$(inside "$path")" || { decision=run; reason="go list named $path, outside $root"; break; }
			case "$kind" in
			dir) g_dirs="$g_dirs$rel
" ;;
			file) g_files="$g_files$rel
" ;;
			esac
		done <<EOF
$built
EOF
	fi
	if [ "$decision" = skip ]; then
		for dir in $(group_own_dirs "$group"); do
			listed "$g_dirs" "$dir" || { decision=run; reason="go list did not name $dir"; break; }
		done
	fi

	if [ "$decision" = skip ]; then
		while IFS= read -r file; do
			[ -n "$file" ] || continue
			if group_extra "$group" "$file"; then
				decision=run
				reason="$file changed"
				break
			fi
			if listed "$g_files" "$file"; then
				decision=run
				reason="$file is embedded in a package the $group steps test"
				break
			fi
			dir=.
			case "$file" in */*) dir="${file%/*}" ;; esac
			case "$file" in
			*_test.go)
				if word_listed "$(group_own_dirs "$group")" "$dir"; then
					decision=run
					reason="$file changed"
					break
				fi
				;;
			*.go | *.s | *.c | *.h | *.syso)
				if listed "$g_dirs" "$dir"; then
					decision=run
					reason="$file is built into a package the $group steps test"
					break
				fi
				;;
			esac
			case "$file" in
			*/testdata/*)
				if listed "$g_dirs" "${file%%/testdata/*}"; then
					decision=run
					reason="$file is test data of a package the $group steps test"
					break
				fi
				;;
			esac
		done <<EOF
$changed
EOF
	fi

	if [ "$decision" = skip ]; then
		echo "the $group steps are left out: none of the $count changed files is one they are built or run from" >&2
		skipped="$skipped $group"
		if [ -z "$skipped_names" ]; then
			skipped_names="\`$group\`"
		else
			skipped_names="$skipped_names, \`$group\`"
		fi
	else
		echo "the $group steps run: $reason" >&2
	fi
	out="$out$group=$decision
"
done

if [ -n "$skipped" ] && [ -n "${GITHUB_STEP_SUMMARY:-}" ]; then
	{
		echo "### Some macOS steps were left out"
		echo "Left out: $skipped_names."
		echo "None of the $count changed files is something one of these groups is built or run from."
		echo "\`$default\` and \`ship-batch/**\` run every group. This run is no macOS result for a release."
	} >>"$GITHUB_STEP_SUMMARY"
fi

printf '%s' "$out"
