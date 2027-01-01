package fleet_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// scripts/ci-macos-relied-on.sh answers one question for #1051: did a complete
// `CI macOS` run already pass for this commit's tree? The gate job of
// ci-macos.yml and scripts/release-macos-guard.sh both ask it, so it prints the
// run it relies on (`<run id>\t<head sha>\t<url>`) or nothing at all, and always
// exits 0: any doubt must leave the caller running the job.
//
// The fake `gh` here answers by the argument it is given, not by call count, so
// a test states the API's answers and the script's question is checked against
// them — the order of reads is the script's own business.

// ghRoute is one answer for a fake `gh`: the first route whose `when` is a
// substring of the joined arguments answers. A call that matches no route exits
// 1, the way an API error does.
type ghRoute struct {
	when string
	out  string
	fail bool
}

func fakeGHByArg(t *testing.T, dir string, routes ...ghRoute) {
	t.Helper()
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
	var b strings.Builder
	b.WriteString("#!/bin/sh\n")
	b.WriteString("echo \"$*\" >> " + quote(filepath.Join(dir, "gh.args")) + "\n")
	b.WriteString("case \"$*\" in\n")
	for _, r := range routes {
		code := "0"
		if r.fail {
			code = "1"
		}
		b.WriteString("  *" + quote(r.when) + "*) printf '%s\\n' " + quote(r.out) + "; exit " + code + " ;;\n")
	}
	b.WriteString("  *) exit 1 ;;\nesac\n")
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(b.String()), 0o755); err != nil {
		t.Fatal(err)
	}
}

// fakeRun is one entry of a `workflow_runs` listing.
type fakeRun struct {
	id     int
	sha    string
	tree   string
	event  string
	repo   string
	status string
	at     string
	url    string
}

func runJSON(r fakeRun) string {
	if r.event == "" {
		r.event = "push"
	}
	if r.repo == "" {
		r.repo = "owner/repo"
	}
	if r.status == "" {
		r.status = "completed"
	}
	if r.at == "" {
		r.at = "2026-12-11T10:00:00Z"
	}
	if r.url == "" {
		r.url = fmt.Sprintf("https://github.com/%s/actions/runs/%d", r.repo, r.id)
	}
	b, err := json.Marshal(map[string]any{
		"id":              r.id,
		"created_at":      r.at,
		"status":          r.status,
		"head_sha":        r.sha,
		"head_commit":     map[string]any{"tree_id": r.tree},
		"event":           r.event,
		"head_repository": map[string]any{"full_name": r.repo},
		"html_url":        r.url,
	})
	if err != nil {
		panic(err)
	}
	return string(b)
}

func runsJSON(rs ...fakeRun) string {
	parts := make([]string, 0, len(rs))
	for _, r := range rs {
		parts = append(parts, runJSON(r))
	}
	return `{"workflow_runs":[` + strings.Join(parts, ",") + `]}`
}

func jobsWith(jobs ...string) string {
	return fmt.Sprintf(`{"total_count":%d,"jobs":[%s]}`, len(jobs), strings.Join(jobs, ","))
}

const (
	// The gate job #1051 adds to ci-macos.yml, in the states a run can list it.
	gateJobSkipped   = `{"name":"Already passed on this tree?","status":"completed","conclusion":"skipped","runner_name":"","steps":[]}`
	gateJobSucceeded = `{"name":"Already passed on this tree?","status":"completed","conclusion":"success","runner_name":"GitHub Actions 1","steps":[{"name":"Set up job"},{"name":"Look for a full macOS run on this tree"}]}`
	gateJobFailed    = `{"name":"Already passed on this tree?","status":"completed","conclusion":"failure","runner_name":"GitHub Actions 1","steps":[{"name":"Set up job"},{"name":"Look for a full macOS run on this tree"}]}`
	gateJobRunning   = `{"name":"Already passed on this tree?","status":"in_progress","conclusion":null,"runner_name":"GitHub Actions 1","steps":[{"name":"Set up job"}]}`
)

// reliedFixture describes the API answers a relied-on script run sees.
type reliedFixture struct {
	tree     string
	sha      string
	same     string            // the head_sha status=success listing
	all      string            // the same-tree status=success listing
	sameFail bool              // the head_sha listing cannot be read
	allFail  bool              // the all-runs listing cannot be read
	treeFail bool              // the commit's own tree cannot be read
	commits  map[string]string // head sha -> tree; "" makes the read fail
	jobs     map[int]string    // run id -> jobs JSON; "" makes the read fail
	extra    []ghRoute
}

func (f reliedFixture) routes() []ghRoute {
	if f.tree == "" {
		f.tree = "tree-1"
	}
	if f.same == "" {
		f.same = runsJSON()
	}
	if f.all == "" {
		f.all = runsJSON()
	}
	var routes []ghRoute
	if f.treeFail {
		routes = append(routes, ghRoute{when: "git/commits/" + f.sha, fail: true})
	} else {
		routes = append(routes, ghRoute{when: "git/commits/" + f.sha, out: fmt.Sprintf(`{"tree":{"sha":%q}}`, f.tree)})
	}
	if f.sameFail {
		routes = append(routes, ghRoute{when: "actions/workflows/ci-macos.yml/runs?head_sha=" + f.sha + "&status=success&per_page=50", fail: true})
	} else {
		routes = append(routes, ghRoute{when: "actions/workflows/ci-macos.yml/runs?head_sha=" + f.sha + "&status=success&per_page=50", out: f.same})
	}
	if f.allFail {
		routes = append(routes, ghRoute{when: "actions/workflows/ci-macos.yml/runs?status=success&per_page=100", fail: true})
	} else {
		routes = append(routes, ghRoute{when: "actions/workflows/ci-macos.yml/runs?status=success&per_page=100", out: f.all})
	}
	for sha, tree := range f.commits {
		if sha == f.sha {
			continue
		}
		if tree == "" {
			routes = append(routes, ghRoute{when: "git/commits/" + sha, fail: true})
			continue
		}
		routes = append(routes, ghRoute{when: "git/commits/" + sha, out: fmt.Sprintf(`{"tree":{"sha":%q}}`, tree)})
	}
	for id, jobs := range f.jobs {
		path := fmt.Sprintf("actions/runs/%d/jobs?per_page=100", id)
		if jobs == "" {
			routes = append(routes, ghRoute{when: path, fail: true})
			continue
		}
		routes = append(routes, ghRoute{when: path, out: jobs})
	}
	return append(routes, f.extra...)
}

func runMacOSReliedOn(t *testing.T, dir, sha string, extraEnv ...string) (stdout, stderr string, code int) {
	t.Helper()
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq is not installed; the CI runner has it")
	}
	requireBash(t)
	script, err := filepath.Abs("scripts/ci-macos-relied-on.sh")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", script, sha)
	cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "REPO=owner/repo", "WORKFLOW=ci-macos.yml")
	cmd.Env = append(cmd.Env, extraEnv...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err = cmd.Run()
	code = 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return out.String(), errb.String(), code
}

// TestMacOSReliedOn is oracle item 1 of #1051: only a complete run for this
// tree qualifies — same commit or another commit — and every doubt prints
// nothing and exits 0, so the caller runs the job.
func TestMacOSReliedOn(t *testing.T) {
	const url = "https://github.com/owner/repo/actions/runs/"
	cases := []struct {
		name string
		f    reliedFixture
		want string // exact stdout, empty means nothing
	}{
		{
			name: "same commit",
			f: reliedFixture{
				sha:  "abc",
				tree: "tree-1",
				same: runsJSON(fakeRun{id: 200, sha: "abc", tree: "tree-1"}),
				jobs: map[int]string{200: jobsWith(jobSucceeded)},
			},
			want: "200\tabc\t" + url + "200\n",
		},
		{
			name: "same tree at another commit",
			f: reliedFixture{
				sha:     "abc",
				tree:    "tree-1",
				all:     runsJSON(fakeRun{id: 201, sha: "def", tree: "tree-1"}),
				commits: map[string]string{"def": "tree-1"},
				jobs:    map[int]string{201: jobsWith(jobSucceeded)},
			},
			want: "201\tdef\t" + url + "201\n",
		},
		{
			name: "a newer skipped run with a complete older one behind it",
			f: reliedFixture{
				sha:  "abc",
				tree: "tree-1",
				all: runsJSON(
					fakeRun{id: 202, sha: "def", tree: "tree-1", at: "2026-12-11T12:00:00Z"},
					fakeRun{id: 201, sha: "ghi", tree: "tree-1", at: "2026-12-11T11:00:00Z"},
				),
				commits: map[string]string{"def": "tree-1", "ghi": "tree-1"},
				jobs: map[int]string{
					202: jobsWith(gateJobSucceeded, jobSkippedWhole),
					201: jobsWith(jobSucceeded),
				},
			},
			want: "201\tghi\t" + url + "201\n",
		},
		{
			name: "a newer incomplete run with a complete older one behind it",
			f: reliedFixture{
				sha:  "abc",
				tree: "tree-1",
				all: runsJSON(
					fakeRun{id: 202, sha: "def", tree: "tree-1", at: "2026-12-11T12:00:00Z"},
					fakeRun{id: 201, sha: "ghi", tree: "tree-1", at: "2026-12-11T11:00:00Z"},
				),
				commits: map[string]string{"def": "tree-1", "ghi": "tree-1"},
				jobs: map[int]string{
					202: jobsWith(jobLeftCodexOut),
					201: jobsWith(jobSucceeded),
				},
			},
			want: "201\tghi\t" + url + "201\n",
		},
		{
			name: "a step left out",
			f: reliedFixture{
				sha:  "abc",
				tree: "tree-1",
				same: runsJSON(fakeRun{id: 200, sha: "abc", tree: "tree-1"}),
				jobs: map[int]string{200: jobsWith(jobLeftCodexOut)},
			},
		},
		{
			name: "the macOS job skipped",
			f: reliedFixture{
				sha:  "abc",
				tree: "tree-1",
				same: runsJSON(fakeRun{id: 200, sha: "abc", tree: "tree-1"}),
				jobs: map[int]string{200: jobsWith(gateJobSucceeded, jobSkippedWhole)},
			},
		},
		{
			name: "a failed run",
			f: reliedFixture{
				sha:  "abc",
				tree: "tree-1",
				same: runsJSON(fakeRun{id: 200, sha: "abc", tree: "tree-1"}),
				jobs: map[int]string{200: jobsWith(jobPlistBroken)},
			},
		},
		{
			name: "unreadable list",
			f: reliedFixture{
				sha:      "abc",
				tree:     "tree-1",
				sameFail: true,
				allFail:  true,
			},
		},
		{
			name: "unreadable jobs",
			f: reliedFixture{
				sha:  "abc",
				tree: "tree-1",
				same: runsJSON(fakeRun{id: 200, sha: "abc", tree: "tree-1"}),
				jobs: map[int]string{200: ""},
			},
		},
		{
			name: "unreadable tree",
			f: reliedFixture{
				sha:      "abc",
				tree:     "tree-1",
				treeFail: true,
			},
		},
		{
			name: "no run",
			f:    reliedFixture{sha: "abc", tree: "tree-1"},
		},
		{
			name: "a pull_request run",
			f: reliedFixture{
				sha:  "abc",
				tree: "tree-1",
				same: runsJSON(fakeRun{id: 200, sha: "abc", tree: "tree-1", event: "pull_request"}),
				jobs: map[int]string{200: jobsWith(jobSucceeded)},
			},
		},
		{
			name: "another head repository",
			f: reliedFixture{
				sha:  "abc",
				tree: "tree-1",
				same: runsJSON(fakeRun{id: 200, sha: "abc", tree: "tree-1", repo: "fork/repo"}),
				jobs: map[int]string{200: jobsWith(jobSucceeded)},
			},
		},
		{
			name: "a listed tree the commits API contradicts",
			f: reliedFixture{
				sha:     "abc",
				tree:    "tree-1",
				all:     runsJSON(fakeRun{id: 201, sha: "def", tree: "tree-1"}),
				commits: map[string]string{"def": "tree-2"},
				jobs:    map[int]string{201: jobsWith(jobSucceeded)},
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			fakeGHByArg(t, dir, c.f.routes()...)
			stdout, stderr, code := runMacOSReliedOn(t, dir, c.f.sha)
			if code != 0 {
				t.Fatalf("the script always exits 0; exit %d, stderr %q", code, stderr)
			}
			if stdout != c.want {
				t.Fatalf("stdout = %q, want %q\nstderr: %s", stdout, c.want, stderr)
			}
			if c.want == "" {
				if strings.TrimSpace(stderr) == "" {
					t.Errorf("a reason must go to stderr when nothing qualifies")
				}
				if strings.Contains(ghArgs(t, dir), "runs/200/jobs") && c.name == "a pull_request run" {
					t.Errorf("a pull_request run must not even be read for jobs:\n%s", ghArgs(t, dir))
				}
			}
		})
	}
}

func ghArgs(t *testing.T, dir string) string {
	t.Helper()
	b, _ := os.ReadFile(filepath.Join(dir, "gh.args"))
	return string(b)
}

func countGHArgs(t *testing.T, dir, substr string) int {
	t.Helper()
	return strings.Count(ghArgs(t, dir), substr)
}

// TestMacOSReliedOnWiring is oracle item 5 of #1051: the workflow's gate job
// and the macOS job's condition are wired exactly as the plan writes them, the
// gate behaves like the shared rule, and the job name is the one the jq file
// knows.
func TestMacOSReliedOnWiring(t *testing.T) {
	read := func(p string) string {
		t.Helper()
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	mac := read(".github/workflows/ci-macos.yml")
	complete := read("scripts/ci-macos-complete.jq")
	guard := read("scripts/release-macos-guard.sh")

	for _, want := range []string{
		"  gate:\n",
		"name: Already passed on this tree?\n",
		"if: ${{ github.event_name == 'push' && github.ref == format('refs/heads/{0}', github.event.repository.default_branch) }}\n",
		"continue-on-error: true\n",
		"actions: read\n",
		"contents: read\n",
		"scripts/ci-macos-relied-on.sh",
		"macos-already-passed",
		"relied_on",
	} {
		if !strings.Contains(mac, want) {
			t.Errorf("ci-macos.yml lacks the gate wiring %q (#1051)", want)
		}
	}
	if !strings.Contains(mac, "    needs: gate\n") {
		t.Error("service-macos must declare needs: gate (#1051)")
	}
	const macIf = "if: ${{ !cancelled() && (github.event_name != 'pull_request' || github.event.pull_request.head.repo.full_name != github.repository) && (github.event_name != 'push' || needs.gate.outputs.relied_on == '') }}"
	if !strings.Contains(mac, macIf) {
		t.Errorf("service-macos lacks the exact #1051 condition %q", macIf)
	}
	// The gate's own job name in the jq rule must match the workflow's name.
	const name = "muster service plist (macOS)"
	if !strings.Contains(mac, "name: "+name+"\n") {
		t.Errorf("ci-macos.yml's macOS job is not named %q", name)
	}
	if !strings.Contains(complete, `select(.name == "`+name+`")`) {
		t.Errorf("scripts/ci-macos-complete.jq does not judge the macOS job by name %q", name)
	}
	if !strings.Contains(complete, "def mac_jobs") || !strings.Contains(complete, "def complete") {
		t.Error("scripts/ci-macos-complete.jq must define mac_jobs and complete (#1051)")
	}
	if !strings.Contains(guard, "ci-macos-relied-on.sh") {
		t.Error("release-macos-guard.sh must follow a same-tree run through scripts/ci-macos-relied-on.sh (#1051)")
	}
}
