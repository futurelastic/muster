#!/bin/sh
# fakeclaude-signin.sh — a stand-in for the agent CLI's sign-in surface, for the
# live sign-in tests (muster #617). It answers only the three things the driver
# reads: `auth login`, `auth status --json` and the throwaway `-p` proof run, and
# `auth logout` for the revoking sign-out (muster #628).
#
# State lives under $FIXTURE_ROOT/$FIXTURE_CONTEXT. Both are injected into the
# sessions' environment by the test, so a run OUTSIDE the service (no
# FIXTURE_CONTEXT) reads a different context and is signed out — the shape the
# Keychain/login-context split has on a real machine.
#
# muster #794: a configuration folder of its own (CLAUDE_CONFIG_DIR) is a
# sign-in of its own. A successful login writes the sign-in file and a state
# file naming the address in $root/next-address into that folder, and status and
# the proof read them back. While $root/hold-proof exists the proof run waits.
#
# The fixture never opens a browser and never turns bracketed paste on. Every
# run of `auth logout` writes a tripwire file, so a sign-in test can assert it
# never exists. It then signs out its own context or folder, and no other. While
# $root/logout-unconfirmed exists it warns that the revocation was not confirmed;
# while $root/logout-noop exists it says it is done and changes nothing.

set -u

root="${FIXTURE_ROOT:?the fixture needs FIXTURE_ROOT}"
ctx="${FIXTURE_CONTEXT:-default}"
d="$root/$ctx"
mkdir -p "$d" 2>/dev/null || true

# A token or key in the environment carries a login of its own, exactly as the
# measured CLI reports it.
if [ -n "${ANTHROPIC_API_KEY:-}" ] || [ -n "${ANTHROPIC_AUTH_TOKEN:-}" ] || [ -n "${CLAUDE_CODE_OAUTH_TOKEN:-}" ]; then
	shadowed=1
else
	shadowed=0
fi

folder="${CLAUDE_CONFIG_DIR:-}"
signed_in() {
	if [ -n "$folder" ]; then [ -f "$folder/.fixture-address" ]; else [ -f "$d/signed-in" ]; fi
}
address() {
	if [ -n "$folder" ]; then cat "$folder/.fixture-address"; else printf 'person@example.invalid'; fi
}

case "${1:-}" in
auth)
	case "${2:-}" in
	login)
		# A per-run address, so two attempts never print the same one.
		printf 'Open https://claude.ai/oauth/authorize?code=true&client=%s&nonce=%s\n' \
			"$ctx" "$$-$(date +%s 2>/dev/null || echo 0)"
		printf 'Paste the code: '
		IFS= read -r code || exit 1
		: > "$d/got-code"
		case "$code" in
		again*)
			# muster #617: a code the page marked as needing another try asks
			# again, so the attempt stays pending across two PUTs.
			printf '\nThat code was not accepted; ask again.\nPaste the code: '
			IFS= read -r code || exit 1
			;;
		esac
		if [ "$code" = "ABCD-1234#WXYZ-5678" ]; then
			printf '\nSigned in.\n'
			if [ -z "$folder" ]; then
				: > "$d/signed-in"
				exit 0
			fi
			umask 077
			who="$(cat "$root/next-address" 2>/dev/null || printf 'second@example.invalid')"
			printf '%s' "$who" > "$folder/.fixture-address"
			printf '{"signIn":"%s"}\n' "$$" > "$folder/.credentials.json"
			printf '{"oauthAccount":{"emailAddress":"%s","subscriptionType":"max"}}\n' "$who" > "$folder/.claude.json"
			exit 0
		fi
		printf '\nThat code was not accepted.\n'
		exit 1
		;;
	status)
		if [ "$shadowed" = 1 ]; then
			printf '{"loggedIn":true,"authMethod":"oauth_token","apiProvider":"firstParty"}\n'
			exit 0
		fi
		if signed_in; then
			printf '{"loggedIn":true,"authMethod":"claude.ai","apiProvider":"firstParty","email":"%s","subscriptionType":"max"}\n' "$(address)"
			exit 0
		fi
		printf '{"loggedIn":false,"authMethod":"","apiProvider":""}\n'
		exit 1
		;;
	logout)
		# If the sign-in lane ever runs it, the tripwire says so.
		: > "$root/tripwire"
		if [ -f "$root/logout-unconfirmed" ]; then
			printf 'Logged out on this computer, but the revocation was not confirmed.\n' >&2
		fi
		if [ ! -f "$root/logout-noop" ]; then
			if [ -n "$folder" ]; then
				command rm -f "$folder/.fixture-address" "$folder/.credentials.json"
			else
				command rm -f "$d/signed-in"
			fi
		fi
		printf 'Successfully logged out from your Anthropic account.\n'
		exit 0
		;;
	*)
		exit 2
		;;
	esac
	;;
-p)
	: > "$d/proof-ran"
	while [ -f "$root/hold-proof" ]; do sleep 0.1; done
	if [ "${FIXTURE_PROOF:-}" = "fail" ]; then
		printf 'I could not answer.\n'
		exit 1
	fi
	if [ "$shadowed" = 0 ] && signed_in; then
		printf 'ok\n'
		exit 0
	fi
	printf 'You are not signed in.\n'
	exit 1
	;;
*)
	exit 2
	;;
esac
