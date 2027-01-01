package fleet_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// The macOS plist job lives in ci-macos.yml; the `CI` run reads its result
// through scripts/ci-macos-verdict.sh (#568). These tests drive that script with
// a fake `gh` that replays the API's JSON, call by call: the run lookup, then
// one run read and one jobs read per poll.
//
// #865 added a stranded runner's own answer: a branch push waits GRACE_WAIT for
// a runner and then hands back the neutral warning, while trunk waits the full
// time and starts the job again if it never ran — but ends NEUTRAL too, because a
// red `main` stops every landing. The refusal lives at the release
// (.github/workflows/release-auto.yml, scripts/release-macos-guard.sh), tested in
// release_macos_test.go. A re-run is waited past by its run_attempt, and a trunk
// dispatch that ran at a tip moved past the commit is a missing result, not an
// error (#865).

const verdictRuns = `{"workflow_runs":[{"id":100,"created_at":"2026-12-11T10:00:00Z"},{"id":101,"created_at":"2026-12-11T11:00:00Z"}]}`

func verdictRun(status string) string {
	return `0|{"id":101,"status":"` + status + `"}`
}

// verdictRunConclusion is for a run whose cancel reason matters: cancelled with
// a runner is a real failure, cancelled with a newer run is a superseded push.
func verdictRunConclusion(status, conclusion string) string {
	return `0|{"id":101,"status":"` + status + `","conclusion":"` + conclusion + `"}`
}

// verdictRunAttempt is a run read that names its attempt, so a test can replay
// the stale read a `gh run rerun` leaves behind: the same run id still reports
// the old attempt after the re-run is requested (#865).
func verdictRunAttempt(status, conclusion string, attempt int) string {
	return `0|{"id":101,"status":"` + status + `","conclusion":"` + conclusion + `","run_attempt":` + strconv.Itoa(attempt) + `}`
}

// The branch listing the superseded check reads. noNewerRun holds only this run,
// so a cancellation stays a failure; aNewerRun adds one created after it (a quick
// second push to the same branch, which ci-macos.yml's concurrency cancelled).
const (
	noNewerRun = `{"workflow_runs":[{"id":101,"created_at":"2026-12-11T11:00:00Z"}]}`
	aNewerRun  = `{"workflow_runs":[{"id":101,"created_at":"2026-12-11T11:00:00Z"},{"id":102,"created_at":"2026-12-11T11:05:00Z"}]}`
)

// mergeEnv overlays the caller's NAME=value pairs on the base set by name, so a
// test's own RUN_WAIT replaces the default rather than being shadowed by it.
func mergeEnv(base, override []string) []string {
	kv := map[string]string{}
	var order []string
	for _, e := range append(append([]string{}, base...), override...) {
		name, _, _ := strings.Cut(e, "=")
		if _, ok := kv[name]; !ok {
			order = append(order, name)
		}
		kv[name] = e
	}
	out := make([]string, 0, len(order))
	for _, n := range order {
		out = append(out, kv[n])
	}
	return out
}

func runVerdict(t *testing.T, dir string, env ...string) (string, int) {
	t.Helper()
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq is not installed; the CI runner has it")
	}
	script, err := filepath.Abs("scripts/ci-macos-verdict.sh")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", script)
	base := []string{"PATH=" + dir + ":" + os.Getenv("PATH"), "REPO=owner/repo", "SHA=abc", "EVENT=push",
		"POLL=0", "FIND_WAIT=0", "RUN_WAIT=0", "GRACE_WAIT=0", "GITHUB_STEP_SUMMARY=" + filepath.Join(dir, "summary")}
	cmd.Env = append(os.Environ(), mergeEnv(base, env)...)
	out, err := cmd.CombinedOutput()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return string(out), code
}

func jobsJSON(job string) string { return `0|{"total_count":1,"jobs":[` + job + `]}` }

const (
	jobSucceeded = `{"name":"muster service plist (macOS)","status":"completed","conclusion":"success","runner_name":"GitHub Actions 5","steps":[{"name":"Set up job"},{"name":"Build"}]}`
	// The measured capacity failure: cancelled, no runner, no steps.
	jobNotAcquired = `{"name":"muster service plist (macOS)","status":"completed","conclusion":"cancelled","runner_name":"","steps":[]}`
	jobStillQueued = `{"name":"muster service plist (macOS)","status":"queued","conclusion":null,"runner_name":"","steps":[]}`
	jobPlistBroken = `{"name":"muster service plist (macOS)","status":"completed","conclusion":"failure","runner_name":"GitHub Actions 5","steps":[{"name":"Set up job"},{"name":"plutil -lint"}]}`
	jobTimedOut    = `{"name":"muster service plist (macOS)","status":"completed","conclusion":"cancelled","runner_name":"GitHub Actions 5","steps":[{"name":"Set up job"}]}`
	jobNoRunnerBad = `{"name":"muster service plist (macOS)","status":"completed","conclusion":"failure","runner_name":"","steps":[]}`
	jobRunning     = `{"name":"muster service plist (macOS)","status":"in_progress","conclusion":null,"runner_name":"GitHub Actions 5","steps":[{"name":"Set up job"}]}`
)

func TestMacOSVerdictOutcomes(t *testing.T) {
	cases := []struct {
		name       string
		run        string // the run's status
		conclusion string // the run's conclusion
		job        string
		runWait    string
		wantCode   int
		wantOut    string
	}{
		{"a job that succeeded passes", "completed", "success", jobSucceeded, "0", 0, "every macOS job succeeded"},
		// The done-when: a run whose only non-success job was never acquired does not fail the gate.
		{"a job never acquired is a warning, not a failure", "completed", "cancelled", jobNotAcquired, "0", 0, "::warning title=macOS plist not run::never got a macOS runner"},
		{"a job still queued when the wait ends is the same case", "queued", "", jobStillQueued, "0", 0, "::warning title=macOS plist not run::"},
		// The other half of the done-when: a real plist failure still fails.
		{"a broken plist fails", "completed", "failure", jobPlistBroken, "0", 1, "::error title=macOS plist::did not succeed"},
		{"a job that ran and was cancelled (a timeout) fails", "completed", "cancelled", jobTimedOut, "0", 1, "did not succeed"},
		{"a failure with no steps is not the capacity signature", "completed", "failure", jobNoRunnerBad, "0", 1, "did not succeed"},
		{"a job still running when the wait ends fails", "in_progress", "", jobRunning, "0", 1, "did not succeed"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			fakeTool(t, dir, "gh", "0|"+verdictRuns, verdictRunConclusion(c.run, c.conclusion), jobsJSON(c.job), "0|"+noNewerRun)
			out, code := runVerdict(t, dir, "RUN_WAIT="+c.runWait)
			if code != c.wantCode || !strings.Contains(out, c.wantOut) {
				t.Fatalf("exit %d, want %d, output must contain %q:\n%s", code, c.wantCode, c.wantOut, out)
			}
			if !strings.Contains(out, "run 101") {
				t.Errorf("the newest run (101) must be the one read:\n%s", out)
			}
		})
	}
}

func TestMacOSVerdictWaitsForTheRunToFinish(t *testing.T) {
	dir := t.TempDir()
	// Run lookup, then in_progress, then completed (+ jobs): it polls rather than judging the first read.
	fakeTool(t, dir, "gh", "0|"+verdictRuns, verdictRun("in_progress"), verdictRun("completed"), jobsJSON(jobSucceeded))
	out, code := runVerdict(t, dir, "RUN_WAIT=60", "GRACE_WAIT=60")
	if code != 0 || !strings.Contains(out, "every macOS job succeeded") || calls(t, dir, "gh") != 4 {
		t.Fatalf("exit %d, %d gh calls:\n%s", code, calls(t, dir, "gh"), out)
	}
}

// #865: a branch push waits GRACE_WAIT for a runner and then hands back today's
// neutral warning. The wait that used to run to the provider's ~15-minute
// give-up is bounded here; RUN_WAIT is left large on purpose, so only the grace
// can be what ends it.
func TestMacOSVerdictGivesUpOnABranchAfterTheGrace(t *testing.T) {
	dir := t.TempDir()
	fakeTool(t, dir, "gh", "0|"+verdictRuns, verdictRun("queued"), jobsJSON(jobStillQueued))
	out, code := runVerdict(t, dir, "RUN_WAIT=1800", "GRACE_WAIT=0")
	if code != 0 || !strings.Contains(out, "::warning title=macOS plist not run::") {
		t.Fatalf("a branch with no runner is neutral after the grace; exit %d:\n%s", code, out)
	}
	if !strings.Contains(out, "run 101") {
		t.Errorf("the run must have been read:\n%s", out)
	}
}

// #865: ci-macos.yml's concurrency cancels the older run of a branch on a quick
// second push. That cancellation carries a runner, so without the newer-run
// check it would read as a defect; it is neutral.
func TestMacOSVerdictNeutralisesASupersededBranchCancellation(t *testing.T) {
	dir := t.TempDir()
	fakeTool(t, dir, "gh", "0|"+verdictRuns, verdictRunConclusion("completed", "cancelled"), jobsJSON(jobTimedOut), "0|"+aNewerRun)
	out, code := runVerdict(t, dir)
	if code != 0 || !strings.Contains(out, "superseded by a newer push") {
		t.Fatalf("a superseded branch run must be neutral; exit %d:\n%s", code, out)
	}
}

// #865: a cancellation with NO newer run is a real timeout and still fails.
func TestMacOSVerdictFailsARealCancellationOnABranch(t *testing.T) {
	dir := t.TempDir()
	fakeTool(t, dir, "gh", "0|"+verdictRuns, verdictRunConclusion("completed", "cancelled"), jobsJSON(jobTimedOut), "0|"+noNewerRun)
	out, code := runVerdict(t, dir)
	if code != 1 || !strings.Contains(out, "did not succeed") {
		t.Fatalf("a timeout with no newer run must fail; exit %d:\n%s", code, out)
	}
}

// #865: on trunk a job that never got a runner is started again, and the second
// run's real result is the one that counts.
func TestMacOSVerdictStartsATrunkJobAgainWhenItNeverRan(t *testing.T) {
	dir := t.TempDir()
	fakeTool(t, dir, "gh",
		"0|"+verdictRuns,
		verdictRunAttempt("completed", "cancelled", 1),
		jobsJSON(jobNotAcquired),
		"0|", // gh run rerun
		"0|"+verdictRuns,
		verdictRunAttempt("completed", "success", 2),
		jobsJSON(jobSucceeded),
	)
	out, code := runVerdict(t, dir, "REF=main", "TRUNK=main")
	if code != 0 || !strings.Contains(out, "starting it again") || !strings.Contains(out, "every macOS job succeeded") {
		t.Fatalf("trunk must start the job again and read the second result; exit %d:\n%s", code, out)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "gh.args")); !strings.Contains(string(b), "run rerun 101") {
		t.Errorf("the cancelled run must be started again:\n%s", b)
	}
}

// #865: after `gh run rerun` the same run id reads `completed` with the OLD
// attempt until the new one is queued. The loop must wait past that read, not
// spend the second try on the first result twice.
func TestMacOSVerdictWaitsPastTheOldAttemptAfterARerun(t *testing.T) {
	dir := t.TempDir()
	// find_run, then attempt 1 (never ran) and its jobs, the re-run, then find_run
	// again, then a STALE read still on attempt 1, then the new attempt.
	fakeTool(t, dir, "gh",
		"0|"+verdictRuns,
		verdictRunAttempt("completed", "cancelled", 1),
		jobsJSON(jobNotAcquired),
		"0|",
		"0|"+verdictRuns,
		verdictRunAttempt("completed", "cancelled", 1),
		verdictRunAttempt("completed", "success", 2),
		jobsJSON(jobSucceeded),
	)
	out, code := runVerdict(t, dir, "REF=main", "TRUNK=main", "RUN_WAIT=30")
	if code != 0 || !strings.Contains(out, "every macOS job succeeded") {
		t.Fatalf("a stale attempt read must be waited past; exit %d:\n%s", code, out)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "gh.args")); !strings.Contains(string(b), "run rerun 101") {
		t.Errorf("the run must have been started again:\n%s", b)
	}
}

// #865: a refused `gh run rerun` must not leave the loop waiting for a second
// attempt of the old run — that ended with "Could not read the jobs of run N",
// exit 1, and turned trunk red. It dispatches a fresh run instead, looks for the
// workflow_dispatch run, and — that run not appearing — ends neutral, not red.
func TestMacOSVerdictDispatchesWhenTheRerunIsRefused(t *testing.T) {
	dir := t.TempDir()
	fakeTool(t, dir, "gh",
		"0|"+verdictRuns,
		verdictRunAttempt("completed", "cancelled", 1),
		jobsJSON(jobNotAcquired),
		"1|", // gh run rerun — REFUSED
		"0|", // gh workflow run — the dispatch that replaces it
		`0|{"workflow_runs":[]}`,
	)
	out, code := runVerdict(t, dir, "REF=main", "TRUNK=main")
	if code != 0 {
		t.Fatalf("a refused rerun that dispatches must end neutral, not red; exit %d:\n%s", code, out)
	}
	if !strings.Contains(out, "::warning title=macOS plist not run::") {
		t.Fatalf("trunk must warn about the missing macOS result:\n%s", out)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "gh.args"))
	if !strings.Contains(string(b), "run rerun 101") {
		t.Errorf("the never-acquired run must be tried first:\n%s", b)
	}
	if !strings.Contains(string(b), "workflow run ci-macos.yml") {
		t.Errorf("a refused rerun must fall through to a dispatch:\n%s", b)
	}
	if strings.Contains(out, "Could not read the jobs") {
		t.Errorf("a refused rerun must not end in the unreadable-run error:\n%s", out)
	}
}

// #865: a re-run whose new attempt never shows is a missing result, not a red
// run: on trunk it ends neutral with the warning, like any other miss.
func TestMacOSVerdictEndsNeutralWhenTheNewAttemptNeverShows(t *testing.T) {
	dir := t.TempDir()
	fakeTool(t, dir, "gh",
		"0|"+verdictRuns,
		verdictRunAttempt("completed", "cancelled", 1),
		jobsJSON(jobNotAcquired),
		"0|", // gh run rerun — accepted
		"0|"+verdictRuns,
		verdictRunAttempt("completed", "cancelled", 1), // never grows past attempt 1
	)
	out, code := runVerdict(t, dir, "REF=main", "TRUNK=main", "RUN_WAIT=0")
	if code != 0 {
		t.Fatalf("a new attempt that never shows must end neutral on trunk, not red; exit %d:\n%s", code, out)
	}
	if !strings.Contains(out, "::warning title=macOS plist not run::") {
		t.Fatalf("trunk must warn about the missing macOS result:\n%s", out)
	}
	if strings.Contains(out, "Could not read the jobs") {
		t.Errorf("a new attempt that never shows must not print the hard error:\n%s", out)
	}
}

// #865: a trunk push whose macOS workflow never started is dispatched and read.
func TestMacOSVerdictDispatchesAMissingTrunkRun(t *testing.T) {
	dir := t.TempDir()
	fakeTool(t, dir, "gh",
		`0|{"workflow_runs":[]}`,
		"0|", // gh workflow run
		"0|"+verdictRuns,
		verdictRunConclusion("completed", "success"),
		jobsJSON(jobSucceeded),
	)
	out, code := runVerdict(t, dir, "REF=main", "TRUNK=main")
	if code != 0 || !strings.Contains(out, "every macOS job succeeded") {
		t.Fatalf("a dispatched trunk run must be read; exit %d:\n%s", code, out)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "gh.args")); !strings.Contains(string(b), "workflow run ci-macos.yml") {
		t.Errorf("the missing run must be dispatched:\n%s", b)
	}
}

// #865: a dispatch runs at the TIP of trunk (`gh workflow run --ref main`), which
// may have moved past this commit. No run for THIS sha is a missing result — a
// warning, not an error — so the verdict ends neutral.
func TestMacOSVerdictEndsNeutralWhenATrunkDispatchMovedPastTheCommit(t *testing.T) {
	dir := t.TempDir()
	// find_run finds nothing at this sha, the start-again dispatches at trunk's tip,
	// and the search for a run of THAT dispatch finds nothing at this sha either.
	fakeTool(t, dir, "gh",
		`0|{"workflow_runs":[]}`,
		"0|",
		`0|{"workflow_runs":[]}`,
	)
	out, code := runVerdict(t, dir, "REF=main", "TRUNK=main")
	if code != 0 || !strings.Contains(out, "::warning title=macOS plist not run::no ci-macos.yml run for this commit") {
		t.Fatalf("a dispatch at a moved tip is a missing result, not an error; exit %d:\n%s", code, out)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "gh.args")); !strings.Contains(string(b), "workflow run ci-macos.yml") {
		t.Errorf("the missing run must still have been dispatched:\n%s", b)
	}
}

// #865: if no runner ever comes on trunk — even after the start-again — the
// verdict ends NEUTRAL, not red. A missing Mac must not turn `main` red and stop
// every landing; the release gate is what refuses a release without a result.
func TestMacOSVerdictEndsNeutralOnTrunkAfterTwoMisses(t *testing.T) {
	dir := t.TempDir()
	fakeTool(t, dir, "gh",
		"0|"+verdictRuns,
		verdictRunAttempt("completed", "cancelled", 1),
		jobsJSON(jobNotAcquired),
		"0|", // gh run rerun
		"0|"+verdictRuns,
		verdictRunAttempt("completed", "cancelled", 2),
		jobsJSON(jobNotAcquired),
	)
	out, code := runVerdict(t, dir, "REF=main", "TRUNK=main")
	if code != 0 {
		t.Fatalf("two misses on trunk must end neutral, not red; exit %d:\n%s", code, out)
	}
	if !strings.Contains(out, "::warning title=macOS plist not run::never got a macOS runner") {
		t.Fatalf("trunk must warn about the missing macOS result:\n%s", out)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "gh.args")); !strings.Contains(string(b), "run rerun 101") {
		t.Errorf("trunk must have started the job again once:\n%s", b)
	}
}

// #865: a job that RAN and failed on trunk still turns the run red — the rework
// must not lose the real defect while making the queue neutral.
func TestMacOSVerdictFailsARealTrunkFailure(t *testing.T) {
	dir := t.TempDir()
	fakeTool(t, dir, "gh",
		"0|"+verdictRuns,
		verdictRunConclusion("completed", "failure"),
		jobsJSON(jobPlistBroken),
	)
	out, code := runVerdict(t, dir, "REF=main", "TRUNK=main")
	if code != 1 || !strings.Contains(out, "did not succeed") {
		t.Fatalf("a broken plist on trunk must fail; exit %d:\n%s", code, out)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "gh.args")); strings.Contains(string(b), "run rerun 101") {
		t.Errorf("a job that ran and failed must not be started again:\n%s", b)
	}
}

func TestMacOSVerdictFailsWhenTheWorkflowNeverStarts(t *testing.T) {
	dir := t.TempDir()
	fakeTool(t, dir, "gh", `0|{"workflow_runs":[]}`)
	out, code := runVerdict(t, dir)
	if code != 1 || !strings.Contains(out, "No run of ci-macos.yml at abc") {
		t.Fatalf("a missing run is not a pass; exit %d:\n%s", code, out)
	}

	// A run that completed with no jobs (a workflow file GitHub refused) fails too.
	dir = t.TempDir()
	fakeTool(t, dir, "gh", "0|"+verdictRuns, verdictRun("completed"), `0|{"total_count":0,"jobs":[]}`)
	out, code = runVerdict(t, dir)
	if code != 1 || !strings.Contains(out, "has no jobs") {
		t.Fatalf("a run with no jobs is not a pass; exit %d:\n%s", code, out)
	}
}

// #1051: the gate job ahead of the macOS job can leave the run in_progress
// while the macOS job waits queued. After a branch's grace the jobs are read:
// a macOS job queued with no runner is today's neutral warning, not a failure.
func TestMacOSVerdictNeutralisesAQueuedJobBehindASkippedGate(t *testing.T) {
	dir := t.TempDir()
	fakeTool(t, dir, "gh",
		"0|"+verdictRuns,
		verdictRun("in_progress"),
		"0|"+jobsWith(gateJobSkipped, jobStillQueued),
	)
	out, code := runVerdict(t, dir, "RUN_WAIT=60", "GRACE_WAIT=0")
	if code != 0 || !strings.Contains(out, "::warning title=macOS plist not run::never got a macOS runner") {
		t.Fatalf("a queued macOS job behind a skipped gate must be neutral after the grace; exit %d:\n%s", code, out)
	}
}

// #1051: once a runner has taken the macOS job behind the gate, the verdict
// waits for the real result instead of giving up at the grace.
func TestMacOSVerdictWaitsWhenARunnerTookTheJobBehindASkippedGate(t *testing.T) {
	dir := t.TempDir()
	fakeTool(t, dir, "gh",
		"0|"+verdictRuns,
		verdictRun("in_progress"),
		"0|"+jobsWith(gateJobSkipped, jobRunning),
		verdictRunConclusion("completed", "success"),
		"0|"+jobsWith(gateJobSkipped, jobSucceeded),
	)
	out, code := runVerdict(t, dir, "RUN_WAIT=60", "GRACE_WAIT=0")
	if code != 0 || !strings.Contains(out, "every macOS job succeeded") {
		t.Fatalf("a macOS job taken by a runner must be waited out; exit %d:\n%s", code, out)
	}
}

// #1051: the verdict judges the macOS job by name. A gate that succeeded and
// skipped the macOS job on trunk is a pass; a failed gate does not make CI red
// when the macOS job itself succeeded; a completed run with no macOS job is a
// missing result, not a pass.
func TestMacOSVerdictJudgesTheMacOSJobByName(t *testing.T) {
	cases := []struct {
		name     string
		jobs     string
		wantCode int
		wantOut  string
	}{
		{"gate succeeded, macOS job skipped on trunk", jobsWith(gateJobSucceeded, jobSkippedWhole), 0, "every macOS job succeeded or was skipped"},
		{"gate failed, macOS job succeeded", jobsWith(gateJobFailed, jobSucceeded), 0, "every macOS job succeeded"},
		{"completed run with no macOS job", jobsWith(gateJobSucceeded), 1, "no macOS job"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			fakeTool(t, dir, "gh",
				"0|"+verdictRuns,
				verdictRunConclusion("completed", "success"),
				"0|"+c.jobs,
			)
			out, code := runVerdict(t, dir, "REF=main", "TRUNK=main")
			if code != c.wantCode || !strings.Contains(out, c.wantOut) {
				t.Fatalf("exit %d, want %d, output must contain %q:\n%s", code, c.wantCode, c.wantOut, out)
			}
		})
	}
}

func TestMacOSVerdictAsksTheRightQuestion(t *testing.T) {
	dir := t.TempDir()
	fakeTool(t, dir, "gh", "0|"+verdictRuns, verdictRun("completed"), jobsJSON(jobSucceeded))
	if out, code := runVerdict(t, dir, "EVENT=pull_request", "SHA=deadbeef"); code != 0 {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "gh.args"))
	for _, want := range []string{
		"api repos/owner/repo/actions/workflows/ci-macos.yml/runs?head_sha=deadbeef&event=pull_request",
		"api repos/owner/repo/actions/runs/101/jobs",
	} {
		if !strings.Contains(string(b), want) {
			t.Errorf("gh was not asked %q:\n%s", want, b)
		}
	}
}

// The workflows must stay wired to the script and to each other: a rename of the
// workflow's `name:` or the dropped ignore entry would silently put the gate back
// on a queue (or take a real failure off it).
func TestMacOSVerdictWorkflowWiring(t *testing.T) {
	read := func(p string) string {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	ci, mac, project := read(".github/workflows/ci.yml"), read(".github/workflows/ci-macos.yml"), read(".github/project.yml")
	release := read(".github/workflows/release-auto.yml")
	if strings.Contains(ci, "macos-latest") {
		t.Error("ci.yml must not hold a macOS job: a runner that never comes would turn the whole run red (#568)")
	}
	if !strings.Contains(ci, "./scripts/ci-macos-verdict.sh") || !strings.Contains(ci, "name: muster service plist\n") {
		t.Error("ci.yml's plist job must run the verdict script")
	}
	// #865: the verdict needs to tell trunk from a branch, and to start the job
	// again on trunk, so ci.yml must hand it the ref and hold actions: write.
	if !strings.Contains(ci, "REF: ${{ github.ref_name }}") || !strings.Contains(ci, "TRUNK: ${{ github.event.repository.default_branch }}") {
		t.Error("ci.yml must pass REF and TRUNK to the verdict so trunk is not shortened (#865)")
	}
	if !strings.Contains(ci, "actions: write") {
		t.Error("ci.yml's plist job must hold actions: write to start the macOS job again on trunk (#865)")
	}
	// #865: the plist job keeps its dedupe gate on trunk too — a tree already read
	// is not read again. It is release-auto.yml, not `CI`, that waits for a macOS
	// result, so the lift is gone.
	if strings.Contains(ci, "tested != 'true' || github.ref_name") {
		t.Error("ci.yml's plist job must NOT lift the dedupe gate on trunk; release-auto.yml waits for the macOS result instead (#865)")
	}
	if !strings.Contains(ci, "needs.dedupe.outputs.tested != 'true'") {
		t.Error("ci.yml's plist job must still run behind the dedupe gate (#865)")
	}
	if !strings.Contains(mac, "name: CI macOS\n") || !strings.Contains(mac, "runs-on: macos-latest") || !strings.Contains(mac, "e2e-service.sh lint") || !strings.Contains(mac, "CloneDirectory|CopyTree") {
		t.Error("ci-macos.yml must hold the plist lint and the clonefileat tests")
	}
	// #865: one macOS run per branch, and a dispatch path for a trunk start-again.
	if !strings.Contains(mac, "workflow_dispatch:") {
		t.Error("ci-macos.yml must be dispatchable, for a trunk start-again (#865)")
	}
	if !strings.Contains(mac, "concurrency:") || !strings.Contains(mac, "cancel-in-progress:") {
		t.Error("ci-macos.yml must cancel the older run of a branch so fewer jobs compete for the Macs (#865)")
	}
	// #865: a group holds only ONE waiting run, so a shared trunk group would have
	// a newer landing cancel a run that is still waiting for a runner. Trunk must
	// carry the commit sha, so each landing is its own group.
	if !strings.Contains(mac, "format('-{0}', github.sha)") {
		t.Error("ci-macos.yml must give trunk a per-commit concurrency group, or a newer landing cancels a run still waiting for a runner (#865)")
	}
	// #865: the refusal to release without a macOS result lives at the release, not
	// on trunk's `CI`. release-auto.yml must run the guard and gate the cut and the
	// final on it.
	if !strings.Contains(release, "scripts/release-macos-guard.sh") || !strings.Contains(release, "steps.macos.outputs.result == 'pass'") {
		t.Error("release-auto.yml must require a macOS result before cutting a candidate or a final (#865)")
	}
	// #865: both `CI` and `CI macOS` wake a release, so trunk's fast `CI` no longer
	// leaves a candidate waiting for the daily run. `conclusion == 'success'` stops a
	// macOS run that never got a runner (cancelled/failed) from waking a release that
	// would start it again. One commit's two wakes must not cut two candidates: the
	// release-auto group serialises them, and `release cut --auto` is idempotent.
	if !strings.Contains(release, `workflows: ["CI", "CI macOS"]`) {
		t.Error("release-auto.yml must wake on both `CI` and `CI macOS`, or a candidate waits for the daily run (#865)")
	}
	if !strings.Contains(release, "github.event.workflow_run.conclusion == 'success'") {
		t.Error("release-auto.yml must keep the success-gated workflow_run, or a macOS run with no runner wakes a release that starts it again (#865)")
	}
	if !strings.Contains(release, "group: release-auto") {
		t.Error("release-auto.yml must serialise its runs, so two wakes for one commit do not cut two candidates (#865)")
	}
	if !strings.Contains(release, "release cut --auto") {
		t.Error("release-auto.yml's cut must stay `release cut --auto`, which does nothing when the head is already a candidate (#865)")
	}
	// The record file-change backend is kqueue on macOS and runs nowhere else:
	// the step must stay, with the race detector and with a skip for want of a
	// free notification instance turned into a failure (#685).
	if !strings.Contains(mac, "-race ./internal/drivers/tmux") || !strings.Contains(mac, "MUSTER_TMUX_WATCH_REQUIRE") {
		t.Error("ci-macos.yml must run the record file-change watch tests with the race detector and a skip that fails (#685)")
	}
	// A withdrawal that deletes instead of renaming loses to a take on macOS and
	// nowhere else (muster #749).
	if !strings.Contains(mac, "go test ./internal/nextturn -count=") {
		t.Error("ci-macos.yml must run the waiting-message handover tests, repeated (#749)")
	}
	if !strings.Contains(project, `ship-ignore-workflows: ["CI macOS", "CI cache"]`) {
		t.Error(`project.yml must set "CI macOS" and "CI cache" aside for the ship gate; one run can be cancelled by a queue and the other verifies nothing (#1048)`)
	}
}
