#!/bin/sh
# The Codex runtime on macOS (muster #906): what the Linux jobs cannot show. The macOS
# workflow runs each part as a step; run by hand, it answers the same on an Intel Mac,
# which no job has.
#
#   scripts/ci-macos-codex.sh label    the label a session's processes carry
#   scripts/ci-macos-codex.sh driver   sign-in, sessions and the doctor's rows, with a
#                                      stand-in server
#   scripts/ci-macos-codex.sh pinned   the pinned server itself, downloaded and checked
#                                      against its published digest; nobody is signed in.
#                                      `muster compat --codex` must pass on it
#
# A skipped test fails the part, and so does one that is not there: a proof that went
# away with a rename or a build tag must not leave the step green.
set -eu

cd "$(dirname "$0")/.."
work="$(mktemp -d)"
export MUSTER_SANDBOX_REQUIRE=1
# The processes `driver` runs beside the compat one. The hosted Mac has three cores.
others=3

# judge <exit code> <test>...: reads $work/log. The run passed, no test was skipped and
# each named one passed.
judge() {
	code="$1"
	shift
	grep -v '^=== \| audit: ' "$work/log" || true
	[ "$code" = 0 ] || exit "$code"
	if grep -F -- '--- SKIP' "$work/log"; then
		echo "a test was skipped; every one must run here" >&2
		exit 1
	fi
	for name in "$@"; do
		if ! grep -qF -- "--- PASS: $name (" "$work/log"; then
			echo "$name did not run" >&2
			exit 1
		fi
	done
}

# passed <package> <pattern> <test>...: the tests of the pattern pass, none is skipped,
# and each named one is among them.
passed() {
	package="$1"
	pattern="$2"
	shift 2
	code=0
	go test "$package" -run "$pattern" -count=1 -v -timeout 15m >"$work/log" 2>&1 || code=$?
	judge "$code" "$@"
}

# side_by_side <package> <pattern> <test>...: what `passed` proves, in several processes
# at once (muster #984). These tests mostly wait, on real processes and on their own
# deadlines, so one process leaves the machine idle.
#
# Processes, not t.Parallel: tests set variables of the environment and count in package
# variables, and a process shares neither. Each `go test` links a binary of its own, so
# a test that looks for what it left running finds no other process's. One folder is
# shared: on macOS a compat run works under /private/tmp, and a test counts the folders
# there before and after. So every Compat_ and Candidate_ test is in the first process,
# and a test that runs RunCompat must be named like them.
#
# -parallel: the compat tests' own subtests wait too, and the default is one per CPU.
side_by_side() {
	package="$1"
	pattern="$2"
	shift 2
	go test "$package" -list "$pattern" >"$work/list" 2>&1 || {
		cat "$work/list"
		exit 1
	}
	names="$(grep '^Test' "$work/list" || true)"
	if [ -z "$names" ]; then
		echo "no test matches $pattern" >&2
		exit 1
	fi
	printf '%s\n' "$names" | grep -E '^Test(Compat|Candidate)_' >"$work/names.0" || true
	printf '%s\n' "$names" | grep -vE '^Test(Compat|Candidate)_' |
		awk -v n="$others" -v dir="$work" '{ print > (dir "/names." (NR - 1) % n + 1) }'
	pids=
	logs=
	for list in "$work"/names.*; do
		[ -s "$list" ] || continue
		log="$work/log.${list##*.}"
		logs="$logs $log"
		go test "$package" -run "^($(paste -sd '|' "$list"))\$" -count=1 -v -parallel 8 -timeout 15m >"$log" 2>&1 &
		pids="$pids $!"
	done
	code=0
	for pid in $pids; do
		wait "$pid" || code=$?
	done
	# shellcheck disable=SC2086 # one word for each log; mktemp's folder has no space
	cat $logs >"$work/log"
	# Every test that is listed ran, whichever process had it.
	for name in $names; do
		set -- "$@" "$name"
	done
	judge "$code" "$@"
}

case "${1:-}" in
label)
	passed ./internal/sandbox '^(TestCheckLabel|TestEndLabelled_|TestLabel_|TestNewLabel|TestProfile_)' \
		TestCheckLabel \
		TestEndLabelled_AZombieNotSeenBeforeIsNotClear \
		TestEndLabelled_AnUnrelatedZombie \
		TestEndLabelled_AnExitingProcess \
		TestEndLabelled_TheQuestionComesFirst \
		TestEndLabelled_ACutListIsNotClear \
		TestEndLabelled_TheListLosesNoProcess \
		TestEndLabelled_ChainsThatForkAndLeave \
		TestEndLabelled_AProcessWhoseMainThreadEnded \
		TestEndLabelled_TouchesNoOther \
		TestLabel_CannotBeLeft \
		TestLabel_AnUnrelatedProcessThatEnds \
		TestProfile_WithoutASessionIsUnchanged \
		TestProfile_DeniesSignalOutsideAndAllowsAChildInside
	;;
driver)
	side_by_side ./internal/drivers/codex '^Test(SignIn_|Session_[^O]|Session_OperatorToolServers|Create_|Close_|Restart_|Resume_|Seat_|Revive_|Rollout_|Switch_|Routes_|Send_|Respond_|Interrupt_|View_|Take_|GiveBack_|Start_|SystemProblem|Instructions_|RemoveAccount_|Models_|LoadModels_|Turns_|Settle_|SpeakerWrite|Compat_|Candidate_)' \
		TestCompat_StandInPasses \
		TestCompat_EveryCheckCanFail \
		TestCompat_NothingTriedIsAnError \
		TestCompat_AnotherVersion \
		TestCandidate_OnlyTheCheck \
		TestSignIn_SeatIsEmptyClosedAndServerIsGone \
		TestSignIn_ServerGetsABuiltEnvironment \
		TestSignIn_EveryOtherEndLeavesNothing \
		TestSignIn_OneThatCannotStartLeavesNothing \
		TestSignIn_AStoppedServiceLeavesNothingAndTakesNoMore \
		TestSignIn_TwoRequestsAtOnceAreOneAttempt \
		TestSignIn_NoCodeIsTakenBack \
		TestSession_TheSandboxProbe \
		TestSession_AToolIsKeptIn \
		TestSession_CreatedAndClosed \
		TestSession_AnAgentDefinition \
		TestInstructions_ReachTheModelWithoutADefinition \
		TestCreate_RefusedAndNothingIsLeft \
		TestCreate_TheIndexOfADefinition \
		TestRoutes_AnAgentDefinition \
		TestClose_StopsWhatLeftTheSeat \
		TestClose_NotShownKeepsTheSeat \
		TestClose_WhenTheKeeperDied \
		TestSend_ARunningTurnIsSteered \
		TestSend_WhileAPersonIsAskedNothingIsWritten \
		TestRespond_EachKindAndEachAnswer \
		TestRespond_AnAnswerThatIsNoneIsRefused \
		TestRespond_TheOldestFirstAndASubAgents \
		TestRespond_AChoiceNeedsTheNonce \
		TestRespond_TheTextChanges \
		TestRespond_APartialTextIsOnlyRefused \
		TestRespond_AnAnswerThatWasNotPassedOn \
		TestRespond_TwoAnswersOfOneNumber \
		TestResume_ARequestEndsWithItsServer \
		TestRespond_AnyOtherRequestIsRefusedAtOnce \
		TestInterrupt_EndsItsCommandAndNoOther \
		TestInterrupt_WithARequestPending \
		TestRestart_ARequestIsStillAsked \
		TestRestart_ARequestLostInAGap \
		TestRestart_ARunningTurnFinishes \
		TestSession_TheTokenIsInNoFile \
		TestRestart_AKeeperThatStartsLate \
		TestRestart_ASeatNotShownClearStaysKept \
		TestResume_AfterTheServerIsKilled \
		TestResume_AGateThatFailsWritesNoPrompt \
		TestResume_NothingIsSentBeforeTheGateHasPassed \
		TestResume_AServerWhoseGuardWasNotProvedIsNotUsed \
		TestResume_AToolRewroteTheHome \
		TestResume_AGrantThatLeadsElsewhere \
		TestResume_WhatIsGoneForGood \
		TestResume_ADefinitionThatIsGone \
		TestResume_AnotherConversation \
		TestResume_TheConversationChoosesNoSetting \
		TestResume_TheKeeperWasKilled \
		TestResume_OneMoreSeatInABoot \
		TestResume_AKeeperThatStartsLate \
		TestResume_ACrashDoesNotLoop \
		TestResume_ARecordThatDoesNotSay \
		TestResume_ALongCopyStopsWithItsSession \
		TestResume_TheLabelIsAskedAboutBeforeEachStart \
		TestResume_ASeatThatIsShownClearLater \
		TestClose_DuringAResume \
		TestClose_StopsTheEmptyingOfAResume \
		TestClose_ALongEmptyingEndsWithTheService \
		TestClose_SettlesASeatThatWasLeft \
		TestRestart_ASeatThatWasLeftIsEmptiedInTheBackground \
		TestRevive_NeedsTheSameNames \
		TestSeat_ALostSignInMovesToTheSameAccount \
		TestSeat_OneMoveAfterALostSignIn \
		TestSeat_AGateThatFindsNoAccountWaits \
		TestSeat_ASignInEndsTheWait \
		TestSeat_TheLimitsOfAMove \
		TestSeat_AnUnansweredQuestionMovesNothing \
		TestSeat_TheRolloutIsALink \
		TestSeat_NothingRunsWhenTheFileIsTaken \
		TestSeat_TheOldSeatIsNotGranted \
		TestSeat_TheOldSeatGoesWhenItIsClear \
		TestSeat_TheOldSeatIsKeptWithTheNewOne \
		TestRollout_Take \
		TestRollout_ACopyForItsOwnSeatComesFirst \
		TestRollout_CutShort \
		TestSwitch_GoesWithTheNextTurn \
		TestSystemProblem
	passed ./cmd/muster '^TestCheckCodex' TestCheckCodexRuntime TestCheckCodexGuardAndSandbox TestCheckCodexSeats
	;;
pinned)
	./scripts/codex-package.sh "$work/package"
	export MUSTER_CODEX_PACKAGE="$work/package"
	passed ./internal/drivers/codex '^(TestPinnedServer_|TestSession_OtherPreferences$)' \
		TestPinnedServer_StartsAThreadUnderTheProfile \
		TestSession_OtherPreferences
	./scripts/ci-codex-compat.sh "$work/package"
	;;
*)
	echo "usage: $0 label|driver|pinned" >&2
	exit 2
	;;
esac
