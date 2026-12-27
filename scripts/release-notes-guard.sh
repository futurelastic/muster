#!/usr/bin/env bash
# Whether docs/release-notes.md has been filed by version up to the newest final
# (#879).
#
# A new entry waits under "Next version (unreleased)". When a final is tagged, the
# person who tagged it moves the entries the final carries under that version's
# heading: the release job writes no commit, so it cannot. It was a step to
# remember, and twelve finals went by without it. release-auto.yml runs this
# before it cuts a candidate, so the file is never more than one final behind.
#
#   release-notes-guard.sh
#       Run inside a clone with full history and tags.
#       Exits 0  no entry under "Next version" is in the newest final's own copy of
#                the file.
#       Exits 1  one or more are; they are named.
#       Exits 2  it cannot tell (a shallow clone, tags not fetched, git failing).
#
# "Newest final" is the highest vX.Y.Z tag reachable from HEAD; a candidate
# (-rc.N) is not one. An entry is known by its bold title, so a title reworded
# after its release is read as a new entry. Driven by release_notes_test.go.
set -uo pipefail

FILE=docs/release-notes.md

cannot() {
	echo "::error::release-notes-guard: $*" >&2
	exit 2
}

# The bold title of every entry on stdin, one per line; with `next`, only the
# entries under "Next version". A title may wrap, so the entry is joined first.
titles() {
	awk -v only="$1" '
		function flush(   part) {
			if (entry == "") return
			if (split(entry, part, /\*\*/) >= 3) print part[2]; else print entry
			entry = ""
		}
		/^## / { flush(); innext = ($0 ~ /^## Next version/); next }
		/^- / { flush(); if (only == "all" || innext) entry = $0; next }
		entry != "" { line = $0; sub(/^[ \t]+/, "", line); if (line != "") entry = entry " " line }
		END { flush() }
	'
}

top="$(git rev-parse --show-toplevel)" || cannot "not inside a git clone"
cd "$top" || cannot "cannot enter $top"
[ -f "$FILE" ] || cannot "$FILE is missing"

shallow="$(git rev-parse --is-shallow-repository)" || cannot "cannot ask git whether this clone is shallow"
[ "$shallow" = "false" ] || cannot "this clone is shallow, so it cannot see which finals are behind HEAD"

tags="$(git tag --list 'v*' --merged HEAD --sort=-v:refname)" || cannot "cannot list the tags reachable from HEAD"
final="$(printf '%s\n' "$tags" | grep -m1 -E '^v[0-9]+\.[0-9]+\.[0-9]+$' || true)"
if [ -z "$final" ]; then
	# A version heading says a final exists: none in sight means the tags were not fetched.
	if grep -qE '^## v[0-9]' "$FILE"; then
		cannot "$FILE names released versions, but no final tag is reachable from HEAD (were tags fetched?)"
	fi
	echo "release-notes-guard: no final yet."
	exit 0
fi

listed="$(git ls-tree --name-only "$final" -- "$FILE")" || cannot "cannot read the tree of $final"
if [ -z "$listed" ]; then
	echo "release-notes-guard: $final has no $FILE."
	exit 0
fi
copy="$(git show "$final:$FILE")" || cannot "cannot read $FILE at $final"

released="$(printf '%s\n' "$copy" | titles all)" || cannot "cannot read the entries of $final"
waiting="$(titles next <"$FILE")" || cannot "cannot read the entries of $FILE"

pending=""
if [ -n "$released" ] && [ -n "$waiting" ]; then
	rc=0
	pending="$(printf '%s\n' "$waiting" | grep -Fx -f <(printf '%s\n' "$released"))" || rc=$?
	[ "$rc" -le 1 ] || cannot "cannot compare the entries"
fi

if [ -z "$pending" ]; then
	echo "release-notes-guard: filed up to $final."
	exit 0
fi

echo "::error::$FILE still has entries under \"Next version (unreleased)\" that $final already carries." >&2
echo "Move them under a \"## $final\" heading in a commit on trunk; the file's first paragraph says how:" >&2
printf '%s\n' "$pending" | sed 's/^/  - /' >&2
exit 1
