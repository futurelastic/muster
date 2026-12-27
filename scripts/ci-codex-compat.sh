#!/bin/sh
# Runs `muster compat --codex` on an unpacked package, as an operator does, and fails
# unless every check of the codex runtime ran and passed (muster #907).
#
#   scripts/ci-codex-compat.sh <package folder>
#
# The exit code alone would not say that a check has gone from the report.
set -eu

package="${1:?usage: $0 <package folder>}"
cd "$(dirname "$0")/.."
work="$(mktemp -d)"
go build -o "$work/muster" ./cmd/muster
code=0
"$work/muster" compat --codex "$package" --json >"$work/report.json" || code=$?
cat "$work/report.json"
[ "$code" = 0 ] || exit "$code"
if grep -q '"only"' "$work/report.json"; then
	echo "the run was restricted to some of the checks" >&2
	exit 1
fi
for id in $(grep '^CX-' internal/compat/testdata/shipped-ids.txt); do
	if ! grep -qF "\"id\": \"$id\"" "$work/report.json"; then
		echo "$id is not in the report" >&2
		exit 1
	fi
done
