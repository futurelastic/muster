#!/bin/sh
# The single declared quality gate for this repo. CI's `go` jobs run this exact
# file — not a hand-copied list of the same steps — so a local pass and a CI
# pass answer the same question by construction.
#
# WHY THIS EXISTS (#233)
#
# Before this script, a wrap session's idea of "the gate" was whatever it
# personally chose to run, and CI's `go` job was a separately maintained list
# of steps. #230 shipped green against `go build`, `go vet` and `go test -race`
# — all real checks, all passing — and still turned trunk red, because CI's
# first step, `gofmt -l .`, was never in that list. The fix (#231) was a
# whitespace-only diff; the gap it closed was that "the gate" was remembered
# twice, in two places, and the two copies had already drifted.
#
# So: one file, and CI calls it. Widening the gate later (a linter, a new
# package to build) means editing this file once; nothing else needs to
# change to stay in sync, because nothing else re-declares these steps.
#
# Order matches CI's `go` job exactly: gofmt first (cheapest, and it is the
# step that actually reached trunk broken), then build, then vet, then the
# Windows cross-compile (#303), then the -race test suite (slowest, so it
# fails last, and the same order every session's own gate run trains muscle
# memory for).
# PARTS (#880, #1049)
#
# The race run of one package, the terminal driver, takes longer than that of
# all the others, and in one job it set the length of every CI run. So the gate
# can be run a part at a time, and CI runs the parts side by side:
#
#   gate.sh                 the whole gate, as a person runs it
#   gate.sh checks          gofmt, build, vet and the cross-compiles
#   gate.sh race-tmux-1     the first part of the terminal driver's race tests
#   gate.sh race-tmux-2     the second part of the terminal driver's race tests
#   gate.sh race-rest       the race tests of every other package
#
# The terminal driver's package is one package, so its tests are divided by a
# rule instead of a list kept by hand (#1049): a test belongs to the part named
# by the cksum of its name modulo the number of tmux parts. A new test therefore
# lands in a part the day it is written.
#
# `gate.sh parts` names the parts, `gate.sh packages <part>` what a race part
# tests, and `gate.sh tests <part>` which tests a split race part runs; none of
# them runs a test. ci_gate_parts_test.go holds the parts to the whole: every
# package's tests in exactly one race part and ci.yml running every part.
set -eu

cd "$(dirname "$0")/.."

# The package whose race tests are split into parts (#880, #1049).
slow=./internal/drivers/tmux
tmux_parts="race-tmux-1 race-tmux-2"
parts="checks $tmux_parts race-rest"

# The index of a tmux part, counted from 0. Also the success check for a part
# name: an unknown one fails.
tmux_part_index() {
	_want="$1"
	_i=0
	for _p in $tmux_parts; do
		if [ "$_p" = "$_want" ]; then
			printf '%s\n' "$_i"
			return 0
		fi
		_i=$((_i + 1))
	done
	return 1
}

tmux_part_count() {
	set -- $tmux_parts
	printf '%s\n' "$#"
}

# The tests a tmux part runs: every kind a plain `go test` runs — Test, Example
# and Fuzz (#1052) — so `-run` selects them all and none falls outside every
# part. The rule is the cksum of the test name modulo the number of tmux parts,
# so every test lands in exactly one part and a new one needs no edit here.
# Options after the part name are handed to `go test` before `-list`: a race
# part lists with `-race` so the compile it pays for is the one its run reuses.
tmux_tests() {
	_idx="$(tmux_part_index "$1")" || return 1
	shift
	_count="$(tmux_part_count)"
	_listed="$(go test "$@" -list '^(Test|Example|Fuzz)' "$slow")" || return 1
	printf '%s\n' "$_listed" | grep -qE '^(Test|Example|Fuzz)' || return 1
	printf '%s\n' "$_listed" | grep -E '^(Test|Example|Fuzz)' | while IFS= read -r _name; do
		_cksum="$(printf '%s' "$_name" | cksum | cut -d' ' -f1)"
		if [ $((_cksum % _count)) -eq "$_idx" ]; then
			printf '%s\n' "$_name"
		fi
	done
}

# The import paths a race part tests. A list that could not be made, or is
# empty, fails: `go test` with no package tests the current directory alone,
# which would read as a green run of almost nothing.
race_packages() {
	every="$(go list ./...)" || return 1
	alone="$(go list "$slow")" || return 1
	case "$1" in
	race-tmux-*)
		tmux_part_index "$1" >/dev/null || return 1
		printf '%s\n' "$alone"
		;;
	race-rest) printf '%s\n' "$every" | grep -vxF "$alone" ;;
	*) return 1 ;;
	esac
}

checks() {
	echo "== gofmt =="
	unformatted="$(gofmt -l .)"
	if [ -n "$unformatted" ]; then
		echo "These files are not gofmt-clean:"
		echo "$unformatted"
		exit 1
	fi

	echo "== go build =="
	go build ./...

	echo "== go vet =="
	go vet ./...

	# The live suite (e2e/live) sits behind the `live` build tag so it never runs in
	# the ordinary suite; `go vet ./...` therefore never type-checks it. Vet it here,
	# on the host only, so a broken suite fails in seconds on any machine rather
	# than on the first real live run (#642). Only the entry/host needs this: the
	# suite's own code is stdlib-only and run from one machine.
	echo "== go vet -tags live (e2e/live) =="
	go vet -tags live ./e2e/live/...

	# Windows must keep compiling (#303). The port is staged, and a Windows runner
	# is not in this job: cross-compiling is. `go vet` type-checks the test files
	# too, so a new `syscall.Kill` in a test fails here, in seconds, on any machine,
	# rather than on the first Windows run. amd64 vets; arm64 builds, because the
	# platform-specific code does not differ by architecture.
	echo "== go vet (windows/amd64) =="
	GOOS=windows GOARCH=amd64 go vet ./...

	echo "== go build (windows/arm64) =="
	GOOS=windows GOARCH=arm64 go build ./...

	# The sandbox mechanism is split by build tag (internal/sandbox: one file per
	# platform, #439), so a file the host does not compile is a file no local run
	# and no single-OS job type-checks. Vet the two platforms the host layer has an
	# implementation for, on the architecture the host job does not run: the Linux
	# job vets linux/amd64 above and the macOS job's platform is darwin, so without
	# these two lines a break in the linux/arm64 table or a darwin-only file would
	# reach trunk green.
	echo "== go vet (darwin/arm64) =="
	GOOS=darwin GOARCH=arm64 go vet ./...

	# The label of a macOS session is asked for through one assembly file per
	# architecture (internal/sandbox, #906), and no job has an Intel Mac.
	echo "== go vet (darwin/amd64) =="
	GOOS=darwin GOARCH=amd64 go vet ./...

	echo "== go vet (linux/arm64) =="
	GOOS=linux GOARCH=arm64 go vet ./...
}

# -race because this codebase runs control-mode clients, pumps and an event
# engine concurrently; a data race there would surface as an event stream
# that is subtly wrong rather than one that crashes.
#
# -count=1 because CI restores a Go build cache (#880), and that cache holds
# test results as well as compiled packages: without it a run could repeat an
# old "ok" for a test it never ran.
#
# The driver integration tests are opt-in via FLEET_TMUX_INTEGRATION and skip
# here: this gate has no multiplexer and no sessions to look at. That is
# deliberate — a green run means the unit suite passed, not that the substrate
# behaved. Other jobs in ci.yml run them.
race() {
	echo "== go test -race ($1) =="
	shift
	go test -race -count=1 "$@"
}

case "${1:-all}" in
all)
	checks
	race "every package" ./...
	echo "PASS: gofmt clean, build/vet/windows-cross/darwin+linux-vet/test -race all green."
	;;
checks)
	checks
	echo "PASS: gofmt clean, build/vet/windows-cross/darwin+linux-vet green (no tests: see the race parts)."
	;;
race-tmux-*)
	if ! pkgs="$(race_packages "$1")" || [ -z "$pkgs" ]; then
		echo "gate.sh: no package for part $1" >&2
		exit 1
	fi
	if ! tests="$(tmux_tests "$1" -race)" || [ -z "$tests" ]; then
		echo "gate.sh: no tests for part $1" >&2
		exit 1
	fi
	pattern="$(printf '%s\n' "$tests" | awk 'NR == 1 { p = $0; next } { p = p "|" $0 } END { printf "^(%s)$", p }')"
	# Import paths hold no spaces; one argument each is what is wanted.
	# shellcheck disable=SC2086
	race "$1" -run "$pattern" $pkgs
	echo "PASS: test -race green for part $1 (not the whole gate)."
	;;
race-rest)
	if ! pkgs="$(race_packages "$1")" || [ -z "$pkgs" ]; then
		echo "gate.sh: no package for part $1" >&2
		exit 1
	fi
	# Import paths hold no spaces; one argument each is what is wanted.
	# shellcheck disable=SC2086
	race "$1" $pkgs
	echo "PASS: test -race green for part $1 (not the whole gate)."
	;;
parts)
	echo "$parts"
	;;
packages)
	race_packages "${2:-}"
	;;
tests)
	if ! tmux_tests "${2:-}"; then
		echo "gate.sh: could not list tests for part '${2:-}' (test-split parts: $tmux_parts)" >&2
		exit 1
	fi
	;;
*)
	echo "gate.sh: unknown part '$1' (parts: $parts)" >&2
	exit 2
	;;
esac
