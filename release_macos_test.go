package fleet_test

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// scripts/release-macos-guard.sh is the refusal #865 moved off trunk: a release
// needs a ci-macos.yml run at the commit it tags whose job really ran and
// succeeded. These tests drive it with the same fake `gh` the verdict tests use
// (jobsJSON/jobSucceeded/jobNotAcquired/jobPlistBroken live in
// ci_macos_verdict_test.go): the run lookup, then a jobs read per run.

// runReleaseMacOSGuard runs the guard with `gh` (and nothing else) read from dir.
// stdout and stderr are kept apart so a test can assert the ONE WORD the caller
// reads into a step output is the whole of stdout.
func runReleaseMacOSGuard(t *testing.T, dir, sha string) (stdout, stderr string, code int) {
	t.Helper()
	requireBash(t)
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq is not installed; the CI runner has it")
	}
	cmd := exec.Command("bash", "scripts/release-macos-guard.sh", sha)
	cmd.Env = append(os.Environ(),
		"PATH="+dir+":"+os.Getenv("PATH"),
		"REPO=owner/repo", "WORKFLOW=ci-macos.yml", "TRUNK=main")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	code = 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return out.String(), errb.String(), code
}

const releaseRunsOne = `0|{"workflow_runs":[{"id":200,"created_at":"2026-12-11T11:00:00Z"}]}`

// #865: a job that ran and succeeded is a pass, and stdout is exactly that word.
func TestReleaseMacOSGuardPassesWithARealResult(t *testing.T) {
	dir := t.TempDir()
	fakeTool(t, dir, "gh", releaseRunsOne, jobsJSON(jobSucceeded))
	stdout, _, code := runReleaseMacOSGuard(t, dir, "abc")
	if code != 0 || strings.TrimSpace(stdout) != "pass" {
		t.Fatalf("a real success must be a pass; exit %d, stdout %q", code, stdout)
	}
}

// #865: no result — a job that never got a runner — starts it again and cuts
// nothing this time. The caller reads `missing` and skips the cut.
func TestReleaseMacOSGuardStartsTheJobAgainWhenNoneRan(t *testing.T) {
	dir := t.TempDir()
	fakeTool(t, dir, "gh", releaseRunsOne, jobsJSON(jobNotAcquired), "0|") // the last reply is `gh run rerun`
	stdout, stderr, code := runReleaseMacOSGuard(t, dir, "abc")
	if code != 0 || strings.TrimSpace(stdout) != "missing" {
		t.Fatalf("a job that never ran is a missing result, not a failure; exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "gh.args")); !strings.Contains(string(b), "run rerun 200") {
		t.Errorf("the never-acquired run must be started again:\n%s", b)
	}
	if !strings.Contains(stderr, "Not cutting a release without a macOS result") {
		t.Errorf("the warning must say why nothing is cut:\n%s", stderr)
	}
}

// #865: no run at all at this commit — dispatch one at trunk, cut nothing.
func TestReleaseMacOSGuardDispatchesWhenNoRunExists(t *testing.T) {
	dir := t.TempDir()
	fakeTool(t, dir, "gh", `0|{"workflow_runs":[]}`, "0|") // the last reply is `gh workflow run`
	stdout, _, code := runReleaseMacOSGuard(t, dir, "abc")
	if code != 0 || strings.TrimSpace(stdout) != "missing" {
		t.Fatalf("no run is a missing result; exit %d, stdout %q", code, stdout)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "gh.args")); !strings.Contains(string(b), "workflow run ci-macos.yml") {
		t.Errorf("a missing run must be dispatched:\n%s", b)
	}
}

// #865: a job that RAN and failed is a real defect — the run goes red, and
// nothing is started again.
func TestReleaseMacOSGuardRefusesAJobThatRanAndFailed(t *testing.T) {
	dir := t.TempDir()
	fakeTool(t, dir, "gh", releaseRunsOne, jobsJSON(jobPlistBroken))
	_, stderr, code := runReleaseMacOSGuard(t, dir, "abc")
	if code != 1 || !strings.Contains(stderr, "ran and did not succeed") {
		t.Fatalf("a broken plist must refuse the release; exit %d, stderr %q", code, stderr)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "gh.args")); strings.Contains(string(b), "run rerun 200") {
		t.Errorf("a job that ran and failed must not be started again:\n%s", b)
	}
}

// #865: a job that has not finished is a MISSING result, never a failure — and
// nothing is started again, because the job's own completion wakes release-auto.yml
// (`workflow_run` on `CI macOS`). After item 1 (`CI` finishes before its macOS
// verdict job) this is the ordinary case, so calling it a failure would put a red
// release run on most landings.
func TestReleaseMacOSGuardWaitsForAJobStillRunning(t *testing.T) {
	dir := t.TempDir()
	fakeTool(t, dir, "gh", releaseRunsOne, jobsJSON(jobRunning))
	stdout, stderr, code := runReleaseMacOSGuard(t, dir, "abc")
	if code != 0 || strings.TrimSpace(stdout) != "missing" {
		t.Fatalf("a running job is a missing result; exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "gh.args"))
	if strings.Contains(string(b), "run rerun 200") || strings.Contains(string(b), "workflow run ci-macos.yml") {
		t.Errorf("a running job must not be started again:\n%s", b)
	}
	if !strings.Contains(stderr, "has not finished") {
		t.Errorf("the warning must say the job has not finished:\n%s", stderr)
	}
}

// #865: the same for a job still queued — missing, and nothing started again.
func TestReleaseMacOSGuardWaitsForAJobStillQueued(t *testing.T) {
	dir := t.TempDir()
	fakeTool(t, dir, "gh", releaseRunsOne, jobsJSON(jobStillQueued))
	stdout, stderr, code := runReleaseMacOSGuard(t, dir, "abc")
	if code != 0 || strings.TrimSpace(stdout) != "missing" {
		t.Fatalf("a queued job is a missing result; exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "gh.args"))
	if strings.Contains(string(b), "run rerun 200") || strings.Contains(string(b), "workflow run ci-macos.yml") {
		t.Errorf("a queued job must not be started again:\n%s", b)
	}
}

// #865: a success at the commit wins even when a NEWER run at the same commit
// never ran — ci-macos.yml can be dispatched more than once for one sha.
func TestReleaseMacOSGuardTakesASuccessAtTheCommit(t *testing.T) {
	dir := t.TempDir()
	runs := `0|{"workflow_runs":[{"id":201,"created_at":"2026-12-11T12:00:00Z"},{"id":200,"created_at":"2026-12-11T11:00:00Z"}]}`
	// Newest first: 201 never ran (neutral), then 200 succeeded.
	fakeTool(t, dir, "gh", runs, jobsJSON(jobNotAcquired), jobsJSON(jobSucceeded))
	stdout, _, code := runReleaseMacOSGuard(t, dir, "abc")
	if code != 0 || strings.TrimSpace(stdout) != "pass" {
		t.Fatalf("a success at the commit is a pass; exit %d, stdout %q", code, stdout)
	}
}

const (
	// A session branch's run that did not need the Codex steps (#984): the job
	// succeeded, and left them out.
	jobLeftCodexOut = `{"name":"muster service plist (macOS)","status":"completed","conclusion":"success","runner_name":"GitHub Actions 5","steps":[{"name":"Build","conclusion":"success"},{"name":"the codex runtime, the label of a session","conclusion":"skipped"},{"name":"the codex runtime, sign-in, sessions and turns","conclusion":"skipped"},{"name":"the codex runtime, the pinned server (0.180.0)","conclusion":"skipped"}]}`
	jobRanCodex     = `{"name":"muster service plist (macOS)","status":"completed","conclusion":"success","runner_name":"GitHub Actions 5","steps":[{"name":"Build","conclusion":"success"},{"name":"the codex runtime, the label of a session","conclusion":"success"},{"name":"the codex runtime, sign-in, sessions and turns","conclusion":"success"},{"name":"the codex runtime, the pinned server (0.180.0)","conclusion":"success"}]}`
	// A pull request from this repository: the whole job is skipped.
	jobSkippedWhole = `{"name":"muster service plist (macOS)","status":"completed","conclusion":"skipped","runner_name":"","steps":[]}`
)

const (
	guardRunsURL = "actions/workflows/ci-macos.yml/runs?head_sha=abc&per_page=50"
	sameRunsURL  = "actions/workflows/ci-macos.yml/runs?head_sha=abc&status=success&per_page=50"
	allRunsURL   = "actions/workflows/ci-macos.yml/runs?status=success&per_page=100"
)

func treeOuted(sha string) ghRoute {
	return ghRoute{when: "git/commits/" + sha, out: `{"tree":{"sha":"tree-1"}}`}
}

// #1051: a skipped or partial run at the commit may rest on a complete run of
// the same tree at another commit. The guard asks scripts/ci-macos-relied-on.sh,
// re-checking that run itself; it passes only on a complete source, and every
// other source falls back to one dispatch. A failed run at the commit refuses
// even when a complete source exists, and a running job is waited for.
func TestReleaseMacOSGuardFollowsTheTree(t *testing.T) {
	skippedAtCommit := ghRoute{when: "actions/runs/200/jobs?per_page=100", out: jobsWith(gateJobSucceeded, jobSkippedWhole)}
	treeRoutes := []ghRoute{
		treeOuted("abc"),
		treeOuted("def"),
		{when: sameRunsURL, out: runsJSON(fakeRun{id: 200, sha: "abc", tree: "tree-1"})},
		{when: allRunsURL, out: runsJSON(fakeRun{id: 201, sha: "def", tree: "tree-1"})},
	}
	source := func(jobs string) []ghRoute {
		return append([]ghRoute{
			{when: guardRunsURL, out: runsJSON(fakeRun{id: 200, sha: "abc", tree: "tree-1", status: "completed"})},
			skippedAtCommit,
		}, append(append([]ghRoute{}, treeRoutes...), ghRoute{when: "actions/runs/201/jobs?per_page=100", out: jobs})...)
	}
	cases := []struct {
		name     string
		routes   []ghRoute
		wantOut  string
		wantCode int
		want     []string
		never    []string
	}{
		{
			name:    "a complete run on the same tree passes",
			routes:  source(jobsWith(jobSucceeded)),
			wantOut: "pass",
			want:    []string{"actions/runs/201/jobs"},
			never:   []string{"run rerun", "workflow run"},
		},
		{
			name:    "an incomplete source dispatches once",
			routes:  source(jobsWith(jobLeftCodexOut)),
			wantOut: "missing",
			want:    []string{"workflow run ci-macos.yml --ref main"},
			never:   []string{"run rerun"},
		},
		{
			name:    "a failed source dispatches once",
			routes:  source(jobsWith(jobPlistBroken)),
			wantOut: "missing",
			want:    []string{"workflow run ci-macos.yml --ref main"},
			never:   []string{"run rerun"},
		},
		{
			name: "an unreadable source dispatches once",
			routes: append([]ghRoute{
				{when: guardRunsURL, out: runsJSON(fakeRun{id: 200, sha: "abc", tree: "tree-1", status: "completed"})},
				skippedAtCommit,
			}, treeRoutes...),
			wantOut: "missing",
			want:    []string{"workflow run ci-macos.yml --ref main"},
			never:   []string{"run rerun"},
		},
		{
			name: "a failed run at the commit refuses even with a complete source",
			routes: append([]ghRoute{
				{when: guardRunsURL, out: runsJSON(fakeRun{id: 200, sha: "abc", tree: "tree-1", status: "completed"})},
				{when: "actions/runs/200/jobs?per_page=100", out: jobsWith(jobPlistBroken)},
			}, append([]ghRoute{{when: "actions/runs/201/jobs?per_page=100", out: jobsWith(jobSucceeded)}}, treeRoutes...)...),
			wantOut:  "",
			wantCode: 1,
			never:    []string{"run rerun", "workflow run", "status=success"},
		},
		{
			name: "a running job at the commit waits",
			routes: []ghRoute{
				{when: guardRunsURL, out: runsJSON(fakeRun{id: 200, sha: "abc", tree: "tree-1", status: "in_progress"})},
				{when: "actions/runs/200/jobs?per_page=100", out: jobsWith(jobRunning)},
			},
			wantOut: "missing",
			never:   []string{"run rerun", "workflow run", "status=success"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			fakeGHByArg(t, dir, c.routes...)
			stdout, stderr, code := runReleaseMacOSGuard(t, dir, "abc")
			if code != c.wantCode || strings.TrimSpace(stdout) != c.wantOut {
				t.Fatalf("exit %d, stdout %q (want %d, %q), stderr %q", code, stdout, c.wantCode, c.wantOut, stderr)
			}
			args := ghArgs(t, dir)
			for _, w := range c.want {
				if !strings.Contains(args, w) {
					t.Errorf("gh was never asked %q:\n%s", w, args)
				}
			}
			for _, n := range c.never {
				if strings.Contains(args, n) {
					t.Errorf("gh was asked %q, which it must not be:\n%s", n, args)
				}
			}
		})
	}
}

// #1051: the guard judges the macOS job by name, so the gate job cannot decide
// the verdict; a pull_request run never counts as evidence about this tree.
func TestReleaseMacOSGuardJudgesTheMacOSJob(t *testing.T) {
	t.Run("a skipped gate with a full macOS job passes", func(t *testing.T) {
		dir := t.TempDir()
		fakeGHByArg(t, dir,
			ghRoute{when: guardRunsURL, out: runsJSON(fakeRun{id: 200, sha: "abc", tree: "tree-1", status: "completed"})},
			ghRoute{when: "actions/runs/200/jobs?per_page=100", out: jobsWith(gateJobSkipped, jobSucceeded)},
		)
		stdout, stderr, code := runReleaseMacOSGuard(t, dir, "abc")
		if code != 0 || strings.TrimSpace(stdout) != "pass" {
			t.Fatalf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
		}
		if args := ghArgs(t, dir); strings.Contains(args, "status=success") {
			t.Errorf("a full macOS job at the commit must not need the same-tree search:\n%s", args)
		}
	})
	t.Run("a running gate with no macOS job listed waits", func(t *testing.T) {
		dir := t.TempDir()
		fakeGHByArg(t, dir,
			ghRoute{when: guardRunsURL, out: runsJSON(fakeRun{id: 200, sha: "abc", tree: "tree-1", status: "in_progress"})},
			ghRoute{when: "actions/runs/200/jobs?per_page=100", out: jobsWith(gateJobRunning)},
		)
		stdout, stderr, code := runReleaseMacOSGuard(t, dir, "abc")
		if code != 0 || strings.TrimSpace(stdout) != "missing" {
			t.Fatalf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
		}
		if args := ghArgs(t, dir); strings.Contains(args, "run rerun") || strings.Contains(args, "workflow run") {
			t.Errorf("a running gate must not start anything:\n%s", args)
		}
	})
	t.Run("a pull_request run alone does not pass", func(t *testing.T) {
		dir := t.TempDir()
		pr := runsJSON(fakeRun{id: 200, sha: "abc", tree: "tree-1", event: "pull_request"})
		fakeGHByArg(t, dir,
			ghRoute{when: guardRunsURL, out: pr},
			treeOuted("abc"),
			ghRoute{when: sameRunsURL, out: pr},
			ghRoute{when: allRunsURL, out: runsJSON()},
		)
		stdout, stderr, code := runReleaseMacOSGuard(t, dir, "abc")
		if code != 0 || strings.TrimSpace(stdout) != "missing" {
			t.Fatalf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
		}
		args := ghArgs(t, dir)
		if strings.Contains(args, "actions/runs/200/jobs") {
			t.Errorf("a pull_request run must not be read for jobs:\n%s", args)
		}
		if !strings.Contains(args, "workflow run ci-macos.yml --ref main") {
			t.Errorf("with only a pull_request run, one full run is dispatched:\n%s", args)
		}
	})
}

// #1050: a run that skipped any group's steps — not only the Codex steps — is
// no macOS result.
func TestReleaseMacOSGuardRefusesARunThatLeftTheKeeperOut(t *testing.T) {
	job := `{"name":"muster service plist (macOS)","status":"completed","conclusion":"success","runner_name":"GitHub Actions 5","steps":[{"name":"Build","status":"completed","conclusion":"success"},{"name":"keeper and file lock (race, macOS identity)","status":"completed","conclusion":"skipped"}]}`
	dir := t.TempDir()
	fakeTool(t, dir, "gh", releaseRunsOne, jobsJSON(job), "0|")
	stdout, stderr, code := runReleaseMacOSGuard(t, dir, "abc")
	if code != 0 || strings.TrimSpace(stdout) != "missing" {
		t.Fatalf("a skipped keeper step must not let a release through; exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "gh.args")); !strings.Contains(string(b), "workflow run ci-macos.yml --ref main") {
		t.Errorf("a partial run must dispatch a full one:\n%s", b)
	}
}

// #1050: for every group the workflow asks about, a successful job that skipped
// just that group's steps is no macOS result and gets a full run dispatched.
func TestReleaseMacOSGuardRefusesEveryGroupLeftOut(t *testing.T) {
	steps := macOSWorkflowSteps(t)
	for _, group := range macOSGroups {
		payload := make([]map[string]string, 0, len(steps))
		skipped := 0
		for _, step := range steps {
			if step.name == "" {
				continue
			}
			conclusion := "success"
			if g, ok := neededGroup(step.ifLine); ok && g == group {
				conclusion = "skipped"
				skipped++
			}
			payload = append(payload, map[string]string{
				"name": step.name, "status": "completed", "conclusion": conclusion,
			})
		}
		if skipped == 0 {
			t.Fatalf("the workflow has no step for group %s", group)
		}
		raw, err := json.Marshal(map[string]any{
			"name":        "muster service plist (macOS)",
			"status":      "completed",
			"conclusion":  "success",
			"runner_name": "GitHub Actions 5",
			"steps":       payload,
		})
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		fakeTool(t, dir, "gh", releaseRunsOne, jobsJSON(string(raw)), "0|")
		stdout, stderr, code := runReleaseMacOSGuard(t, dir, "abc")
		if code != 0 || strings.TrimSpace(stdout) != "missing" {
			t.Fatalf("%s left out must not let a release through; exit %d, stdout %q, stderr %q", group, code, stdout, stderr)
		}
		if b, _ := os.ReadFile(filepath.Join(dir, "gh.args")); !strings.Contains(string(b), "workflow run ci-macos.yml --ref main") {
			t.Errorf("%s left out: want a full run dispatched:\n%s", group, b)
		}
	}
}

// #984: a run that left the Codex steps out is no macOS result. Starting it again
// would leave them out again, so a full run is dispatched at trunk.
func TestReleaseMacOSGuardRefusesARunThatLeftStepsOut(t *testing.T) {
	for what, job := range map[string]string{"the Codex steps": jobLeftCodexOut, "the whole job": jobSkippedWhole} {
		dir := t.TempDir()
		fakeTool(t, dir, "gh", releaseRunsOne, jobsJSON(job), "0|") // the last reply is `gh workflow run`
		stdout, stderr, code := runReleaseMacOSGuard(t, dir, "abc")
		if code != 0 || strings.TrimSpace(stdout) != "missing" {
			t.Fatalf("%s left out must not let a release through; exit %d, stdout %q, stderr %q", what, code, stdout, stderr)
		}
		b, _ := os.ReadFile(filepath.Join(dir, "gh.args"))
		if !strings.Contains(string(b), "workflow run ci-macos.yml --ref main") || strings.Contains(string(b), "run rerun") {
			t.Errorf("%s left out: want a full run dispatched and nothing started again:\n%s", what, b)
		}
		if !strings.Contains(stderr, "left steps out") {
			t.Errorf("the warning must say why nothing is cut:\n%s", stderr)
		}
	}
}

// #984: a full run at the same commit counts, whatever a newer one left out; a full
// run still going is waited for, and nothing more is dispatched.
func TestReleaseMacOSGuardLooksPastAPartialRun(t *testing.T) {
	two := `0|{"workflow_runs":[{"id":201,"created_at":"2026-12-11T12:00:00Z"},{"id":200,"created_at":"2026-12-11T11:00:00Z"}]}`
	for _, c := range []struct{ older, want string }{{jobRanCodex, "pass"}, {jobRunning, "missing"}} {
		dir := t.TempDir()
		fakeTool(t, dir, "gh", two, jobsJSON(jobLeftCodexOut), jobsJSON(c.older), "0|")
		stdout, stderr, code := runReleaseMacOSGuard(t, dir, "abc")
		if code != 0 || strings.TrimSpace(stdout) != c.want {
			t.Fatalf("want %s; exit %d, stdout %q, stderr %q", c.want, code, stdout, stderr)
		}
		if b, _ := os.ReadFile(filepath.Join(dir, "gh.args")); strings.Contains(string(b), "workflow run") {
			t.Errorf("nothing must be dispatched:\n%s", b)
		}
	}
}

// The release workflow must keep the guard wired before both the cut and the
// final: a rename or a dropped `if:` would let a release go out with no macOS
// result, which is exactly what #865 moves here.
func TestReleaseMacOSGuardWiring(t *testing.T) {
	b, err := os.ReadFile(".github/workflows/release-auto.yml")
	if err != nil {
		t.Fatal(err)
	}
	release := string(b)
	if !strings.Contains(release, "scripts/release-macos-guard.sh") {
		t.Error("release-auto.yml must run scripts/release-macos-guard.sh (#865)")
	}
	if !strings.Contains(release, "if: steps.macos.outputs.result == 'pass'") {
		t.Error("release-auto.yml must gate the cut and the final on a macOS result (#865)")
	}
	if !strings.Contains(release, "id: macos") {
		t.Error("release-auto.yml needs the gate step to be readable as steps.macos.outputs.result (#865)")
	}
}
