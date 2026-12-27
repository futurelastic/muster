#!/bin/sh
# The Codex runtime on macOS (muster #906): what the Linux jobs cannot show. The macOS
# workflow runs each part as a step; run by hand, it answers the same on an Intel Mac,
# which no job has.
#
#   scripts/ci-macos-codex.sh label    the label a session's processes carry
#   scripts/ci-macos-codex.sh driver   sign-in, sessions and the doctor's rows, with a
#                                      stand-in server
#   scripts/ci-macos-codex.sh pinned   the pinned server itself, downloaded and checked
#                                      against its published digest; nobody is signed in
#
# A skipped test fails the part, and so does one that is not there: a proof that went
# away with a rename or a build tag must not leave the step green.
set -eu

cd "$(dirname "$0")/.."
work="$(mktemp -d)"
export MUSTER_SANDBOX_REQUIRE=1

# passed <package> <pattern> <test>...: the tests of the pattern pass, none is skipped,
# and each named one is among them.
passed() {
	package="$1"
	pattern="$2"
	shift 2
	code=0
	go test "$package" -run "$pattern" -count=1 -v -timeout 15m >"$work/log" 2>&1 || code=$?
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
		TestProfile_WithoutASessionIsUnchanged
	;;
driver)
	passed ./internal/drivers/codex '^Test(SignIn_|Session_[^O]|Create_|Close_|Restart_|Resume_|Seat_|Revive_|Rollout_|Switch_|Routes_|Send_|Respond_|Interrupt_|View_|Take_|GiveBack_|Start_|SystemProblem)' \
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
	case "$(uname -m)" in
	arm64)
		arch=aarch64
		digest=7ccbc8fe7dee6e607b6c112327a1462c794f4a494eb3ce5f8d8a2b3764c43588
		;;
	*)
		arch=x86_64
		digest=cc067ea3b7eb44755eb0f1bdfd7181189f2f9982aa189924bd3eca27cf958fff
		;;
	esac
	curl -fsSL -o "$work/package.tar.gz" \
		"https://github.com/openai/codex/releases/download/rust-v0.180.0/codex-app-server-package-$arch-apple-darwin.tar.gz"
	echo "$digest  $work/package.tar.gz" | shasum -a 256 -c -
	mkdir "$work/package"
	tar -xzf "$work/package.tar.gz" -C "$work/package"
	export MUSTER_CODEX_PACKAGE="$work/package"
	passed ./internal/drivers/codex '^(TestPinnedServer_|TestSession_OtherPreferences$)' \
		TestPinnedServer_StartsAThreadUnderTheProfile \
		TestSession_OtherPreferences
	;;
*)
	echo "usage: $0 label|driver|pinned" >&2
	exit 2
	;;
esac
