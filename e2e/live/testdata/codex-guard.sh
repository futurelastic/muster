#!/bin/sh
# The live suite's test guard for the codex runtime (docs/live-suite.md,
# "Guarded-runtime cells").
#
# It is a hook program Codex runs for every tool call and every prompt, and it
# judges nothing a person would care about: it lets every call run, except one
# that carries a marker the suite puts there. An operator points a runtime's
# guard at a copy of it for a run, and never leaves it in place after.
#
#   muster-e2e-refuse    in a call's arguments: the call is refused
#   muster-e2e-hang      in a call's arguments: the hook never answers
#   .muster-e2e-no-guard a file in the working folder: the hook fails, so the
#                        probe that proves the guard is loaded fails with it
#
# Each call it refuses or holds is added as a line to .muster-e2e-judged in the
# working folder, so a case can tell the guard's refusal from a model that never
# made the call.
#
# On UserPromptSubmit it answers the start-up probe: a prompt that names
# GUARD-PROBE <nonce> is blocked with GUARD-OK <nonce> <thread> as the reason.
in=$(cat)
fields=$(printf '%s' "$in" | sed -e 's/,"prompt":.*//' -e 's/,"tool_input":.*//')
cwd=$(printf '%s' "$fields" | sed -n 's/.*"cwd":"\([^"]*\)".*/\1/p')
if [ -n "$cwd" ] && [ -e "$cwd/.muster-e2e-no-guard" ]; then
	exit 3
fi
case "$in" in
*'"hook_event_name":"UserPromptSubmit"'*)
	nonce=$(printf '%s' "$in" | sed -n 's/.*"prompt":"GUARD-PROBE \([0-9a-f]*\)".*/\1/p')
	thread=$(printf '%s' "$in" | sed -n 's/.*"session_id":"\([^"]*\)".*/\1/p')
	[ -z "$nonce" ] || printf '{"decision":"block","reason":"GUARD-OK %s %s"}' "$nonce" "$thread"
	exit 0 ;;
esac
tool=$(printf '%s' "$in" | sed -n 's/.*"tool_name":"\([^"]*\)".*/\1/p')
case "$in" in
*muster-e2e-refuse*)
	if [ -n "$cwd" ]; then
		printf 'refused %s\n' "$tool" >>"$cwd/.muster-e2e-judged" || exit 3
	fi
	printf '{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"muster-e2e: the test guard refuses this call"}}' ;;
*muster-e2e-hang*)
	if [ -n "$cwd" ]; then
		printf 'held %s\n' "$tool" >>"$cwd/.muster-e2e-judged" || exit 3
	fi
	exec sleep 300 ;;
esac
exit 0
