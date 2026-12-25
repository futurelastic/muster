package fleet_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The macOS plist job lives in ci-macos.yml; the `CI` run reads its result
// through scripts/ci-macos-verdict.sh (#568). These tests drive that script with
// a fake `gh` that replays the API's JSON, call by call: the run lookup, then
// one run read and one jobs read per poll.

const verdictRuns = `{"workflow_runs":[{"id":100,"created_at":"2026-12-11T10:00:00Z"},{"id":101,"created_at":"2026-12-11T11:00:00Z"}]}`

func verdictRun(status string) string {
	return `0|{"id":101,"status":"` + status + `"}`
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
	cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "REPO=owner/repo", "SHA=abc", "EVENT=push",
		"POLL=0", "FIND_WAIT=0", "RUN_WAIT=0", "GITHUB_STEP_SUMMARY="+filepath.Join(dir, "summary"))
	cmd.Env = append(cmd.Env, env...)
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
		name     string
		run, job string
		runWait  string
		wantCode int
		wantOut  string
	}{
		{"a job that succeeded passes", "completed", jobSucceeded, "0", 0, "every macOS job succeeded"},
		// The done-when: a run whose only non-success job was never acquired does not fail the gate.
		{"a job never acquired is a warning, not a failure", "completed", jobNotAcquired, "0", 0, "::warning title=macOS plist not run::never got a macOS runner"},
		{"a job still queued when the wait ends is the same case", "queued", jobStillQueued, "0", 0, "::warning title=macOS plist not run::"},
		// The other half of the done-when: a real plist failure still fails.
		{"a broken plist fails", "completed", jobPlistBroken, "0", 1, "::error title=macOS plist::did not succeed"},
		{"a job that ran and was cancelled (a timeout) fails", "completed", jobTimedOut, "0", 1, "did not succeed"},
		{"a failure with no steps is not the capacity signature", "completed", jobNoRunnerBad, "0", 1, "did not succeed"},
		{"a job still running when the wait ends fails", "in_progress", jobRunning, "0", 1, "did not succeed"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			fakeTool(t, dir, "gh", "0|"+verdictRuns, verdictRun(c.run), jobsJSON(c.job))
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
	out, code := runVerdict(t, dir, "RUN_WAIT=60")
	if code != 0 || !strings.Contains(out, "every macOS job succeeded") || calls(t, dir, "gh") != 4 {
		t.Fatalf("exit %d, %d gh calls:\n%s", code, calls(t, dir, "gh"), out)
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
	if strings.Contains(ci, "macos-latest") {
		t.Error("ci.yml must not hold a macOS job: a runner that never comes would turn the whole run red (#568)")
	}
	if !strings.Contains(ci, "./scripts/ci-macos-verdict.sh") || !strings.Contains(ci, "name: muster service plist\n") {
		t.Error("ci.yml's plist job must run the verdict script")
	}
	if !strings.Contains(mac, "name: CI macOS\n") || !strings.Contains(mac, "runs-on: macos-latest") || !strings.Contains(mac, "e2e-service.sh lint") || !strings.Contains(mac, "CloneDirectory|CopyTree") {
		t.Error("ci-macos.yml must hold the plist lint and the clonefileat tests")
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
	if !strings.Contains(project, `ship-ignore-workflows: ["CI macOS"]`) {
		t.Error(`project.yml must set "CI macOS" aside for the ship gate; its own run can be cancelled by a queue`)
	}
}
