#!/bin/sh
# Whether the macOS job has to run its Codex steps for this change (muster #984). The
# three of them are about half of the job's time.
#
#   scripts/ci-macos-codex-needed.sh
#
# Prints EXACTLY ONE WORD to stdout, `run` or `skip`; the reason goes to stderr, and a
# `skip` is also written to the job summary. It reads what GitHub Actions sets
# (GITHUB_EVENT_NAME, GITHUB_REF, GITHUB_STEP_SUMMARY), and from the workflow
# DEFAULT_BRANCH and, for a pull request, PR_BASE_SHA.
#
# Only a session branch and a fork's pull request can be `skip`. The default branch,
# `ship-batch/**` and a dispatched run always run everything, and whatever cannot be
# decided is `run`. A run that skipped them is no macOS result for a release
# (scripts/release-macos-guard.sh).
#
# What the change is compared with is the commit where it left the default branch (for a
# pull request, its base), not the previous push: a branch that changed the driver once
# keeps running the steps. So the checkout needs the history.
set -u

# -P: go list answers with the folder it was started in, which must be what `pwd -P` says.
cd -P "$(dirname "$0")/.." || { echo run; exit 0; }

run() {
	echo "the Codex steps run: $1" >&2
	echo run
	exit 0
}

default="${DEFAULT_BRANCH:-main}"
case "${GITHUB_EVENT_NAME:-}" in
push)
	case "${GITHUB_REF:-}" in
	"refs/heads/$default" | refs/heads/main | refs/heads/master | refs/heads/ship-batch/*)
		run "${GITHUB_REF} runs every step"
		;;
	refs/heads/*) from="origin/$default" ;;
	*) run "${GITHUB_REF:-no ref} is no session branch" ;;
	esac
	;;
pull_request) from="${PR_BASE_SHA:-}" ;;
*) run "a ${GITHUB_EVENT_NAME:-local} run runs every step" ;;
esac

base="$(git merge-base "$from" HEAD 2>/dev/null)" || run "where the change left '$from' is not known"
# --no-renames: a file that moved counts where it was, too.
changed="$(git -c core.quotePath=false diff --name-only --no-renames "$base" HEAD)" ||
	run "the changed files could not be read"

# What the two packages the steps test are built from, as the Mac builds them: the folder
# of each package of this module, then each embedded file.
root="$(pwd -P)"
built="$(GOOS=darwin GOARCH=arm64 go list -deps -test -f '{{if .Module}}{{if .Module.Main}}{{$d := .Dir}}dir {{$d}}
{{range .EmbedFiles}}file {{$d}}/{{.}}
{{end}}{{range .TestEmbedFiles}}file {{$d}}/{{.}}
{{end}}{{range .XTestEmbedFiles}}file {{$d}}/{{.}}
{{end}}{{end}}{{end}}' ./internal/drivers/codex ./internal/sandbox)" || run "go list failed"

# inside <absolute path>: relative to the module, "." for the module's own folder.
inside() {
	case "$1" in
	"$root") echo . ;;
	"$root"/*) echo "${1#"$root"/}" ;;
	*) return 1 ;;
	esac
}

dirs="
"
files="
"
while read -r kind path; do
	[ -n "$kind" ] || continue
	rel="$(inside "$path")" || run "go list named $path, outside $root"
	case "$kind" in
	dir) dirs="$dirs$rel
" ;;
	file) files="$files$rel
" ;;
	esac
done <<EOF
$built
EOF
for dir in internal/drivers/codex internal/sandbox; do
	case "$dirs" in
	*"
$dir
"*) ;;
	*) run "go list did not name $dir" ;;
	esac
done

listed() { # <list> <line>
	case "$1" in
	*"
$2
"*) return 0 ;;
	*) return 1 ;;
	esac
}

count=0
while IFS= read -r file; do
	[ -n "$file" ] || continue
	count=$((count + 1))
	case "$file" in
	go.mod | go.sum | .github/workflows/ci-macos.yml | scripts/*codex*)
		run "$file changed"
		;;
	# cmd/muster's own Codex checks, and the `compat --codex` command the pinned part runs.
	# The whole command is built from nearly every package, so it is not asked about.
	cmd/muster/*codex* | cmd/muster/*compat*) run "$file changed" ;;
	esac
	listed "$files" "$file" && run "$file is embedded in a package the steps test"
	dir=.
	case "$file" in */*) dir="${file%/*}" ;; esac
	case "$file" in
	# Another package's tests are not built into these two.
	*_test.go)
		case "$dir" in
		internal/drivers/codex | internal/sandbox) run "$file changed" ;;
		esac
		;;
	*.go | *.s | *.c | *.h | *.syso)
		listed "$dirs" "$dir" && run "$file is built into a package the steps test"
		;;
	esac
	# A test's data: testdata/ of any package that is built in.
	case "$file" in
	testdata/*) run "$file changed" ;;
	*/testdata/*) listed "$dirs" "${file%%/testdata/*}" && run "$file is test data of a package the steps test" ;;
	esac
done <<EOF
$changed
EOF

echo "the Codex steps are left out: none of the $count changed files is one they are built or run from" >&2
if [ -n "${GITHUB_STEP_SUMMARY:-}" ]; then
	{
		echo "### The Codex steps were left out"
		echo "None of the $count files changed since \`$base\` is one they are built or run from."
		echo "\`$default\` and \`ship-batch/**\` run them. This run is no macOS result for a release."
	} >>"$GITHUB_STEP_SUMMARY"
fi
echo skip
