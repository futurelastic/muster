#!/bin/sh
# Download one opencode release archive and unpack it, only if it is the archive
# this repository recorded (muster #753).
#
#   fetch-opencode.sh <release tag> <folder>
#
# <folder> must not exist yet. The archive is checked against its line in
# opencode-releases.sha256 BEFORE anything is unpacked: an archive with no line,
# or whose digest differs, leaves <folder> uncreated and the script fails.
#
# Environment (tests replace all three):
#   OPENCODE_ASSET         asset name              (default opencode-darwin-arm64.zip)
#   OPENCODE_DIGESTS       the digest list         (default beside this script)
#   OPENCODE_RELEASES_URL  where releases are read (default the upstream releases)
set -eu

fail() {
	echo "::error title=opencode archive::$1" >&2
	exit 1
}

[ $# -eq 2 ] || fail "usage: fetch-opencode.sh <release tag> <folder>"
version="$1"
dir="$2"
asset="${OPENCODE_ASSET:-opencode-darwin-arm64.zip}"
digests="${OPENCODE_DIGESTS:-$(dirname "$0")/opencode-releases.sha256}"
base="${OPENCODE_RELEASES_URL:-https://github.com/anomalyco/opencode/releases/download}"

[ ! -e "$dir" ] || fail "$dir already exists; the archive is unpacked into a new folder only"
want="$(awk -v name="$version/$asset" '$2 == name { print $1 }' "$digests")"
[ -n "$want" ] || fail "no digest for $version/$asset in $digests"

archive="$(mktemp)"
trap 'rm -f "${archive:?}"' EXIT
curl -fsSL -o "$archive" "$base/$version/$asset" || fail "could not download $version/$asset"
if command -v sha256sum >/dev/null 2>&1; then
	got="$(sha256sum "$archive" | cut -d' ' -f1)"
else
	got="$(shasum -a 256 "$archive" | cut -d' ' -f1)"
fi
[ "$got" = "$want" ] || fail "digest mismatch for $version/$asset: recorded $want, downloaded $got"

mkdir -p "$dir"
unzip -q "$archive" -d "$dir"
echo "unpacked $version/$asset (sha256 $got) into $dir"
