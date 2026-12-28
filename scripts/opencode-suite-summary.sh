#!/bin/sh
# What a run of the gated opencode suite says about itself (muster #753),
# for .github/workflows/opencode-macos.yml.
#
#   opencode-suite-summary.sh counts <file>
#       <file> holds the output of `go test -json`. Writes the pass, fail and
#       skip counts, every failed test and every skip with its reason to stdout
#       and to $GITHUB_STEP_SUMMARY (the job log is readable where the summary
#       page is not), and the output of each failed test to stderr. A count is one per test and per subtest. Exits 1 when
#       anything failed or did not finish, or when no test passed: an empty run
#       is not a pass.
#
#   opencode-suite-summary.sh acquired <job name>
#       Reads the jobs of this workflow run (the jobs API's JSON) on stdin. When
#       the named job never got a runner, says the suite was NOT RUN, so that a
#       queue at the hosting provider is not read as a failure of the code. The
#       signature is the one scripts/ci-macos-verdict.sh uses: cancelled, no
#       step, no runner. Exits 0, or 2 when the jobs cannot be read.
set -eu

summary="${GITHUB_STEP_SUMMARY:-}"

# publish <text>: to the job log, and to the job summary when there is one.
publish() {
	printf '%s\n' "$1"
	if [ -n "$summary" ]; then
		printf '%s\n' "$1" >>"$summary"
	fi
}

counts() {
	if [ ! -s "$1" ]; then
		publish "## Gated opencode suite

**The suite did not run:** there is no test output. See the step that failed."
		exit 1
	fi
	# Lines that are not JSON (a build error on stderr) are skipped here; the
	# package they belong to still reports `fail`.
	report="$(jq -R 'fromjson? | select(type == "object")' "$1" | jq -s '
	  # One record per test: its last result and everything it printed.
	  (reduce (.[] | select(.Test != null)) as $e ({};
	    ($e.Package + " " + $e.Test) as $k
	    | .[$k] //= {pkg: $e.Package, test: $e.Test, result: "unfinished", out: []}
	    | if $e.Action == "output" then .[$k].out += [$e.Output]
	      elif ($e.Action == "pass" or $e.Action == "fail" or $e.Action == "skip") then .[$k].result = $e.Action
	      else . end)) as $tests
	  | [$tests[]] as $all
	  # The reason of a skip is the last message the test logged, with the lines
	  # that continue it.
	  | def reason:
	      [.out[] | select(startswith("=== ") or test("^\\s*--- ") | not)] as $lines
	      | ([$lines | to_entries[] | select(.value | test("^\\s*[^ :]+\\.go:[0-9]+: ")) | .key] | last) as $at
	      | if $at == null then "(no reason given)"
	        else $lines[$at:] | map(sub("^\\s+"; "") | sub("\\s+$"; "")) | join(" ")
	          | sub("^[^ :]+\\.go:[0-9]+: "; "") end;
	  {
	    pass: ([$all[] | select(.result == "pass")] | length),
	    fail: [$all[] | select(.result == "fail")],
	    skip: [$all[] | select(.result == "skip") | {pkg, test, why: reason}],
	    unfinished: [$all[] | select(.result == "unfinished")],
	    packages: (reduce $all[] as $t ({}; .[$t.pkg][$t.result] += 1)),
	    # A package that failed with no failed test of its own: a build error, a
	    # panic or the time limit.
	    broken: ([.[] | select(.Test == null and .Action == "fail" and .Package != null) | .Package]
	             - [$all[] | select(.result == "fail") | .pkg] | unique)
	  }')"

	publish "$(printf '%s' "$report" | jq -r '
		  def row: "`\(.pkg)` \(.test)";
		  "## Gated opencode suite",
		  "",
		  "**passed \(.pass) · failed \(.fail | length) · skipped \(.skip | length)**\(if (.unfinished | length) > 0 then " · did not finish \(.unfinished | length)" else "" end)",
		  "",
		  "| package | passed | failed | skipped |",
		  "|---|---|---|---|",
		  (.packages | to_entries[] | "| `\(.key)` | \(.value.pass // 0) | \(.value.fail // 0) | \(.value.skip // 0) |"),
		  (if (.broken | length) > 0 then "", "### Packages that failed outside any test", (.broken[] | "- `\(.)`") else empty end),
		  (if (.fail | length) > 0 then "", "### Failed", (.fail[] | "- \(row)") else empty end),
		  (if (.unfinished | length) > 0 then "", "### Did not finish", (.unfinished[] | "- \(row)") else empty end),
		  (if (.skip | length) > 0 then "", "### Skipped, each with its reason", (.skip[] | "- \(row): \(.why)") else empty end)')"

	printf '%s' "$report" | jq -r '(.fail + .unfinished)[] | "==== \(.pkg) \(.test)\n\(.out | join(""))"' >&2
	# What a broken package printed outside its tests (a panic, a build error).
	printf '%s' "$report" | jq -r '.broken[]' | while IFS= read -r pkg; do
		echo "==== $pkg" >&2
		jq -Rr --arg pkg "$pkg" 'fromjson? | select(type == "object")
		  | select((.Package == $pkg and .Test == null) or ((.ImportPath // "") | startswith($pkg)))
		  | .Output // empty' "$1" >&2
	done

	printf '%s' "$report" | jq -e '.pass > 0 and (.fail + .unfinished + .broken | length) == 0' >/dev/null
}

acquired() {
	state="$(jq -r --arg name "$1" '
	  [.jobs[] | select(.name == $name)] as $jobs
	  | if ($jobs | length) == 0 then "absent"
	    elif $jobs[0].conclusion == "cancelled" and ($jobs[0].steps | length) == 0 and (($jobs[0].runner_name // "") == "") then "unacquired"
	    else "ran" end')" || exit 2
	case "$state" in
	ran) echo "\"$1\" got a runner; its own steps say what happened." ;;
	unacquired)
		echo "::warning title=opencode suite not run::\"$1\" never got a macOS runner. This is a queue on the hosting provider, not a test result: nothing here says the suite passed."
		publish "## Gated opencode suite

**Not run:** \"$1\" never got a macOS runner. Start the workflow again."
		;;
	*)
		echo "::error title=opencode suite::no job named \"$1\" in this run" >&2
		exit 2
		;;
	esac
}

case "${1:-}" in
counts) counts "${2:?counts needs the go test -json file}" ;;
acquired) acquired "${2:?acquired needs the job name}" ;;
*)
	echo "usage: opencode-suite-summary.sh counts <file> | acquired <job name>" >&2
	exit 2
	;;
esac
