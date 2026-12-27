#!/bin/sh
# Downloads the Codex server package this service is pinned to, for the system it runs on,
# checks it against its published digest and unpacks it into a new folder (muster #907).
#
#   scripts/codex-package.sh <folder>
#
# The release and its digests are kept here alone. The release is the driver's
# PinnedVersion; TestPackageScript_NamesThePinnedRelease holds the two together.
set -eu

release=0.180.0

folder="${1:?usage: $0 <folder>}"
case "$(uname -s) $(uname -m)" in
"Linux x86_64")
	build=x86_64-unknown-linux-musl
	digest=16c2e25259ffa3d225efabef97df62222e121c37f0c14e25e08d98d0c1ef6351
	;;
"Darwin arm64")
	build=aarch64-apple-darwin
	digest=7ccbc8fe7dee6e607b6c112327a1462c794f4a494eb3ce5f8d8a2b3764c43588
	;;
"Darwin x86_64")
	build=x86_64-apple-darwin
	digest=cc067ea3b7eb44755eb0f1bdfd7181189f2f9982aa189924bd3eca27cf958fff
	;;
*)
	echo "no digest is known for this system: $(uname -s) $(uname -m)" >&2
	exit 1
	;;
esac

mkdir "$folder"
archive="$folder.tar.gz"
curl -fsSL -o "$archive" \
	"https://github.com/openai/codex/releases/download/rust-v$release/codex-app-server-package-$build.tar.gz"
if command -v sha256sum >/dev/null; then
	echo "$digest  $archive" | sha256sum -c -
else
	echo "$digest  $archive" | shasum -a 256 -c -
fi
tar -xzf "$archive" -C "$folder"
