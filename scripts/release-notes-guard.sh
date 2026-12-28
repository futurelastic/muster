#!/usr/bin/env bash
# Whether the release notes have been filed by version up to the newest final
# (#879), and the filing itself.
#
# A new entry is a file of its own in docs/release-notes.d/ (#986), so that two
# branches that each add one merge without a conflict. When a final is tagged,
# the person who tagged it moves the entries the final carries under that
# version's heading in docs/release-notes.md: the release job writes no commit,
# so it cannot. It was a step to remember, and twelve finals went by without it.
# release-auto.yml runs this before it cuts a candidate, so the notes are never
# more than one final behind.
#
#   release-notes-guard.sh
#       Run inside a clone with full history and tags.
#       Exits 0  no unreleased entry is in the newest final's own copy of the
#                notes.
#       Exits 1  one or more are; they are named.
#       Exits 2  it cannot tell (a shallow clone, tags not fetched, git failing).
#   release-notes-guard.sh --file
#       Moves those entries under the newest final's heading and removes their
#       files. It changes the working tree only; commit what it leaves.
#       Exits 0 when filed or nothing was owed, 2 when it cannot.
#
# An unreleased entry is a file in the folder (README.md aside) or an entry under
# "Next version (unreleased)". "Newest final" is the highest vX.Y.Z tag
# reachable from HEAD; a candidate (-rc.N) is not one. An entry is known by its
# bold title, so a title reworded after its release is read as a new entry.
# Driven by release_notes_test.go.
set -uo pipefail

FILE=docs/release-notes.md
DIR=docs/release-notes.d

cannot() {
	echo "::error::release-notes-guard: $*" >&2
	exit 2
}

# title(entry) is the entry's bold title, or the whole entry where it has none. A
# title may wrap, so the entry's lines are joined before it is asked.
TITLE_AWK='
	function title(entry,   part) {
		if (split(entry, part, /\*\*/) >= 3) return part[2]
		return entry
	}
	function join(entry, line) {
		sub(/^[ \t]+/, "", line)
		return line == "" ? entry : entry " " line
	}
'

# The title of every entry on stdin, one per line; with `next`, only the entries
# under "Next version".
titles() {
	awk -v only="$1" "$TITLE_AWK"'
		function flush() {
			if (entry != "") print title(entry)
			entry = ""
		}
		/^## / { flush(); innext = ($0 ~ /^## Next version/); next }
		/^- / { flush(); if (only == "all" || innext) entry = $0; next }
		entry != "" { entry = join(entry, $0) }
		END { flush() }
	'
}

# The entry files in the working tree.
fragments() {
	local f
	for f in "$DIR"/*.md; do
		[ -f "$f" ] && [ "$f" != "$DIR/README.md" ] && printf '%s\n' "$f"
	done
	return 0
}

mode=check
case "$#:${1:-}" in
0:) ;;
1:--file) mode=file ;;
*) cannot "usage: release-notes-guard.sh [--file]" ;;
esac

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

carried="$(git ls-tree -r --name-only "$final" -- "$DIR")" || cannot "cannot read the tree of $final"
while IFS= read -r f; do
	case "$f" in
	"" | "$DIR/README.md") continue ;;
	*.md) ;;
	*) continue ;;
	esac
	body="$(git show "$final:$f")" || cannot "cannot read $f at $final"
	more="$(printf '%s\n' "$body" | titles all)" || cannot "cannot read the entry of $f at $final"
	released="$released
$more"
done <<<"$carried"

# Is this title one the final carries? An empty line is no title. Not a pipe:
# under pipefail a match found early would fail the writer, and read as no match.
is_released() {
	[ -n "$1" ] && grep -qFx -e "$1" <<<"$released"
}

pending="" # the titles the final carries that are still unreleased
owed=()    # the files among them

waiting="$(titles next <"$FILE")" || cannot "cannot read the entries of $FILE"
while IFS= read -r t; do
	if is_released "$t"; then pending="$pending$t"$'\n'; fi
done <<<"$waiting"

while IFS= read -r f; do
	[ -n "$f" ] || continue
	t="$(titles all <"$f")" || cannot "cannot read the entry of $f"
	if is_released "$t"; then
		pending="$pending$t"$'\n'
		owed+=("$f")
	fi
done <<<"$(fragments)"

if [ -z "$pending" ]; then
	echo "release-notes-guard: filed up to $final."
	exit 0
fi

if [ "$mode" = check ]; then
	echo "::error::$final already carries entries that are still unreleased here." >&2
	echo "File them with scripts/release-notes-guard.sh --file, and commit that on trunk:" >&2
	printf '%s' "$pending" | sed 's/^/  - /' >&2
	exit 1
fi

grep -qE '^## Next version' "$FILE" || cannot "$FILE has no \"Next version\" heading"
if grep -qFx "## $final" "$FILE"; then
	cannot "$FILE already has a \"## $final\" heading: move the rest under it by hand"
fi

# The files' entries, the one added last first, then the file's own entries the
# final carries; then the notes again with those under the new heading, which
# goes before the version before it.
newest="$(for f in ${owed[@]+"${owed[@]}"}; do
	printf '%s %s\n' "$(git log -1 --diff-filter=A --format=%ct -- "$f")" "$f"
done | sort -rn | cut -d' ' -f2-)"
entries=""
while IFS= read -r f; do
	[ -n "$f" ] || continue
	# Command substitution drops the trailing blank lines; one is put back.
	body="$(cat "$f")" || cannot "cannot read $f"
	entries="$entries$body"$'\n\n'
done <<<"$newest"

# The titles and the entries go in as inputs, not as arguments or environment,
# which have a size limit.
out="$(awk -v heading="## $final" "$TITLE_AWK"'
	function flush() {
		if (entry == "") return
		if (title(entry) in carried) moved = moved block
		else kept = kept block
		entry = block = ""
	}
	function emit() {
		flush()
		sub(/\n+$/, "", kept)
		if (kept != "") print kept
		print ""
		print heading
		print ""
		sub(/\n+$/, "", added)
		if (added != "") { print added; print "" }
		sub(/\n+$/, "", moved)
		if (moved != "") { print moved; print "" }
		done = 1
	}
	FILENAME == ARGV[1] { if ($0 != "") carried[$0] = 1; next }
	FILENAME == ARGV[2] { added = added $0 "\n"; next }
	innext && /^## / { emit(); innext = 0 }
	innext && /^- / { flush(); entry = $0; block = $0 "\n"; next }
	innext && entry != "" { entry = join(entry, $0); block = block $0 "\n"; next }
	innext { kept = kept $0 "\n"; next }
	{ print }
	/^## Next version/ && !done { innext = 1 }
	END { if (innext) emit() }
' <(printf '%s\n' "$released") <(printf '%s' "$entries") "$FILE")" || cannot "cannot rewrite $FILE"

printf '%s\n' "$out" >"$FILE" || cannot "cannot write $FILE"
if [ "${#owed[@]}" -gt 0 ]; then
	rm -f -- "${owed[@]}" || cannot "cannot remove the filed entry files"
fi
echo "release-notes-guard: filed under \"## $final\":"
printf '%s' "$pending" | sed 's/^/  - /'
