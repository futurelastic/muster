package fleet_test

import (
	"bytes"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// The macOS job's step groups (muster #1050): scripts/ci-macos-needed.sh says
// which groups a change needs, and the workflow asks before each group's steps.
// A group is a set of packages and the steps that build or test them.

var macOSGroups = []string{"keeper", "records", "handover", "accounts", "opencode", "codex"}

var macOSGroupPackages = map[string][]string{
	"keeper":   {"./internal/keeper", "./internal/filelock", "./internal/state"},
	"records":  {"./internal/drivers/tmux"},
	"handover": {"./internal/nextturn"},
	"accounts": {"./internal/accountfolder", "./internal/trustseed", "./internal/drivers/tmux", "./e2e/live/internal/kit"},
	"opencode": {"./internal/drivers/opencode", "./e2e/live/internal/acpprobe", "./internal/sandbox"},
	"codex":    {"./internal/drivers/codex", "./internal/sandbox"},
}

var macOSGroupPrimary = map[string]string{
	"keeper":   "./internal/keeper",
	"records":  "./internal/drivers/tmux",
	"handover": "./internal/nextturn",
	"accounts": "./internal/accountfolder",
	"opencode": "./internal/drivers/opencode",
	"codex":    "./internal/drivers/codex",
}

// macOSRepo is a module with the shape the script asks about, a copy of the
// script in it, a `main` with all of it and a session branch checked out.
type macOSRepo struct {
	t   *testing.T
	dir string
}

func newMacOSRepo(t *testing.T) *macOSRepo {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the script runs on the hosted Mac")
	}
	for _, p := range []string{"git", "go", "sh"} {
		if _, err := exec.LookPath(p); err != nil {
			t.Skip(p + " is not installed; the CI runner has it")
		}
	}
	script, err := os.ReadFile("scripts/ci-macos-needed.sh")
	if err != nil {
		t.Fatal(err)
	}
	r := &macOSRepo{t: t, dir: t.TempDir()}
	files := map[string]string{
		"scripts/ci-macos-needed.sh":       string(script),
		"scripts/ci-macos-codex.sh":        "#!/bin/sh\n",
		"scripts/fetch-opencode.sh":        "#!/bin/sh\n",
		"scripts/opencode-releases.sha256": "digest\n",
		"scripts/codex-package.sh":         "#!/bin/sh\n",
		"scripts/ci-codex-compat.sh":       "#!/bin/sh\n",
		"scripts/smoke.sh":                 "#!/bin/sh\n",
		"go.mod":                           "module example.test/m\n\ngo 1.22\n",
		"go.sum":                           "example.com/initial v0.0.0 h1:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=\n",
		"types.go":                         "package m\n",
		"types_test.go":                    "package m\n",
		"README.md":                        "read me\n",
		"docs/guide.md":                    "guide\n",
		"internal/other/o.go":              "package other\n",
		"cmd/muster/main.go":               "package main\n\nfunc main() {}\n",
		"cmd/muster/codex.go":              "package main\n",
		"cmd/muster/compat.go":             "package main\n",
		".github/workflows/ci-macos.yml":   "name: CI macOS\n",
		".github/workflows/ci.yml":         "name: CI\n",
		"testdata/global.txt":              "global\n",
	}
	for _, packages := range macOSGroupPackages {
		for _, pkg := range packages {
			dir := strings.TrimPrefix(pkg, "./")
			key := dir + "/base.go"
			if _, ok := files[key]; !ok {
				files[key] = "package " + path.Base(dir) + "\n"
			}
		}
	}
	for _, group := range macOSGroups {
		dir := strings.TrimPrefix(macOSGroupPrimary[group], "./")
		dep := "dep" + group
		testonly := "testonly" + group
		files[dir+"/base.go"] = "package " + path.Base(dir) + "\n\nimport _ \"example.test/m/internal/" + dep + "\"\n"
		files[dir+"/base_test.go"] = "package " + path.Base(dir) + "\n\nimport _ \"example.test/m/internal/" + testonly + "\"\n"
		files[dir+"/testdata/f"] = "data\n"
		files["internal/"+dep+"/dep.go"] = "package " + dep + "\n\nimport _ \"embed\"\n\n//go:embed shipped/list.txt\nvar list string\n"
		files["internal/"+dep+"/other.go"] = "//go:build linux\n\npackage " + dep + "\n"
		files["internal/"+dep+"/notes.md"] = "notes\n"
		files["internal/"+dep+"/shipped/list.txt"] = "one\n"
		files["internal/"+dep+"/testdata/g"] = "data\n"
		files["internal/"+testonly+"/t.go"] = "package " + testonly + "\n"
	}
	for name, content := range files {
		r.write(name, content)
	}
	r.git("init", "-q", "-b", "main")
	r.commit("trunk")
	r.git("update-ref", "refs/remotes/origin/main", "HEAD")
	r.git("checkout", "-q", "-b", "feat/x")
	return r
}

func (r *macOSRepo) write(name, content string) {
	r.t.Helper()
	path := filepath.Join(r.dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		r.t.Fatal(err)
	}
}

func (r *macOSRepo) git(args ...string) string {
	r.t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.test",
		"-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null"}, args...)...)
	cmd.Dir = r.dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (r *macOSRepo) commit(message string) {
	r.t.Helper()
	r.git("add", "-A")
	r.git("commit", "-q", "--allow-empty", "-m", message)
}

// change appends a comment to a fixture file and commits it, keeping shell and
// Go syntax valid so the next script run can read the tree.
func (r *macOSRepo) change(file string) {
	r.t.Helper()
	old, err := os.ReadFile(filepath.Join(r.dir, file))
	if err != nil {
		r.t.Fatal(err)
	}
	add := "\nchanged\n"
	switch {
	case file == "go.sum":
		add = "\nexample.com/changed v0.0.0 h1:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=\n"
	case file == "go.mod", strings.HasSuffix(file, ".go"):
		add = "\n// changed\n"
	case strings.HasSuffix(file, ".sh"), strings.HasSuffix(file, ".yml"):
		add = "\n# changed\n"
	}
	r.write(file, string(old)+add)
	r.commit(file)
}

// needed runs the script as a push of the session branch, with env on top of that.
func (r *macOSRepo) needed(env ...string) (answer map[string]string, raw, why, summary string) {
	r.t.Helper()
	sum := filepath.Join(r.t.TempDir(), "summary")
	cmd := exec.Command("sh", "scripts/ci-macos-needed.sh")
	cmd.Dir = r.dir
	cmd.Env = append(append(os.Environ(), "GITHUB_EVENT_NAME=push", "GITHUB_REF=refs/heads/feat/x",
		"DEFAULT_BRANCH=main", "PR_BASE_SHA=", "GITHUB_STEP_SUMMARY="+sum, "GOWORK=off", "GOFLAGS="), env...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		r.t.Fatalf("%v\n%s", err, errb.String())
	}
	raw = out.String()
	answer = make(map[string]string, len(macOSGroups))
	for _, line := range strings.Split(strings.TrimRight(raw, "\n"), "\n") {
		group, value, ok := strings.Cut(line, "=")
		if !ok || (value != "run" && value != "skip") {
			r.t.Fatalf("stdout line %q is neither <group>=run nor <group>=skip\n%s", line, errb.String())
		}
		if _, dup := answer[group]; dup {
			r.t.Fatalf("stdout repeats %q:\n%s", group, raw)
		}
		answer[group] = value
	}
	if len(answer) != len(macOSGroups) {
		r.t.Fatalf("stdout answered %d groups, want %d:\n%s\n%s", len(answer), len(macOSGroups), raw, errb.String())
	}
	for _, group := range macOSGroups {
		if _, ok := answer[group]; !ok {
			r.t.Fatalf("stdout does not answer %q:\n%s", group, raw)
		}
	}
	rawSummary, _ := os.ReadFile(sum)
	return answer, raw, errb.String(), string(rawSummary)
}

func wantedRuns(run ...string) map[string]string {
	m := make(map[string]string, len(macOSGroups))
	for _, group := range macOSGroups {
		m[group] = "skip"
	}
	for _, group := range run {
		m[group] = "run"
	}
	return m
}

func (r *macOSRepo) expect(what string, run []string, env ...string) {
	r.t.Helper()
	answer, raw, why, _ := r.needed(env...)
	want := wantedRuns(run...)
	for _, group := range macOSGroups {
		if answer[group] != want[group] {
			r.t.Errorf("%s: %s answered %q, want %q\n%s\n%s", what, group, answer[group], want[group], raw, why)
		}
	}
}

func TestMacOSNeededFollowWhatTheChangeTouches(t *testing.T) {
	r := newMacOSRepo(t)
	trunk := r.git("rev-parse", "HEAD")
	for _, c := range []struct {
		file string
		run  []string
	}{
		{"README.md", nil},
		{"docs/guide.md", nil},
		{"internal/other/o.go", nil},
		{"types.go", nil},
		{"types_test.go", nil},
		{"cmd/muster/main.go", nil},
		{".github/workflows/ci.yml", nil},
		{"scripts/smoke.sh", nil},
		{"internal/depkeeper/notes.md", nil},

		{"internal/keeper/base.go", []string{"keeper"}},
		{"internal/keeper/base_test.go", []string{"keeper"}},
		{"internal/keeper/testdata/f", []string{"keeper"}},
		{"internal/filelock/base.go", []string{"keeper"}},
		{"internal/state/base.go", []string{"keeper"}},
		{"internal/depkeeper/dep.go", []string{"keeper"}},
		{"internal/depkeeper/other.go", []string{"keeper"}},
		{"internal/depkeeper/shipped/list.txt", []string{"keeper"}},
		{"internal/depkeeper/testdata/g", []string{"keeper"}},
		{"internal/testonlykeeper/t.go", []string{"keeper"}},

		{"internal/drivers/tmux/base.go", []string{"records", "accounts"}},
		{"internal/drivers/tmux/base_test.go", []string{"records", "accounts"}},
		{"internal/drivers/tmux/testdata/f", []string{"records", "accounts"}},
		{"internal/deprecords/dep.go", []string{"records", "accounts"}},
		{"internal/deprecords/shipped/list.txt", []string{"records", "accounts"}},
		{"internal/deprecords/testdata/g", []string{"records", "accounts"}},
		{"internal/testonlyrecords/t.go", []string{"records", "accounts"}},

		{"internal/nextturn/base.go", []string{"handover"}},
		{"internal/nextturn/base_test.go", []string{"handover"}},
		{"internal/nextturn/testdata/f", []string{"handover"}},
		{"internal/dephandover/dep.go", []string{"handover"}},
		{"internal/dephandover/shipped/list.txt", []string{"handover"}},
		{"internal/dephandover/testdata/g", []string{"handover"}},
		{"internal/testonlyhandover/t.go", []string{"handover"}},

		{"internal/accountfolder/base.go", []string{"accounts"}},
		{"internal/accountfolder/base_test.go", []string{"accounts"}},
		{"internal/accountfolder/testdata/f", []string{"accounts"}},
		{"internal/trustseed/base.go", []string{"accounts"}},
		{"e2e/live/internal/kit/base.go", []string{"accounts"}},
		{"internal/depaccounts/dep.go", []string{"accounts"}},
		{"internal/depaccounts/shipped/list.txt", []string{"accounts"}},
		{"internal/depaccounts/testdata/g", []string{"accounts"}},
		{"internal/testonlyaccounts/t.go", []string{"accounts"}},

		{"internal/drivers/opencode/base.go", []string{"opencode"}},
		{"internal/drivers/opencode/base_test.go", []string{"opencode"}},
		{"internal/drivers/opencode/testdata/f", []string{"opencode"}},
		{"e2e/live/internal/acpprobe/base.go", []string{"opencode"}},
		{"internal/sandbox/base.go", []string{"codex", "opencode"}},
		{"internal/depopencode/dep.go", []string{"opencode"}},
		{"internal/depopencode/shipped/list.txt", []string{"opencode"}},
		{"internal/depopencode/testdata/g", []string{"opencode"}},
		{"internal/testonlyopencode/t.go", []string{"opencode"}},
		{"scripts/fetch-opencode.sh", []string{"opencode"}},
		{"scripts/opencode-releases.sha256", []string{"opencode"}},

		{"internal/drivers/codex/base.go", []string{"codex"}},
		{"internal/drivers/codex/base_test.go", []string{"codex"}},
		{"internal/drivers/codex/testdata/f", []string{"codex"}},
		{"internal/depcodex/dep.go", []string{"codex"}},
		{"internal/depcodex/shipped/list.txt", []string{"codex"}},
		{"internal/depcodex/testdata/g", []string{"codex"}},
		{"internal/testonlycodex/t.go", []string{"codex"}},
		{"cmd/muster/codex.go", []string{"codex"}},
		{"cmd/muster/compat.go", []string{"codex"}},
		{"scripts/ci-codex-compat.sh", []string{"codex"}},
		{"scripts/codex-package.sh", []string{"codex"}},
		{"scripts/ci-macos-codex.sh", []string{"codex"}},

		{"go.mod", macOSGroups},
		{"go.sum", macOSGroups},
		{".github/workflows/ci-macos.yml", macOSGroups},
		{"scripts/ci-macos-needed.sh", macOSGroups},
		{"testdata/global.txt", macOSGroups},
	} {
		r.git("reset", "-q", "--hard", trunk)
		r.change(c.file)
		r.expect(c.file, c.run)
	}
}

// A file that is gone, or has moved out, counts where it was.
func TestMacOSNeededSeeADeletedAndAMovedFile(t *testing.T) {
	r := newMacOSRepo(t)
	trunk := r.git("rev-parse", "HEAD")
	r.git("rm", "-q", "internal/depkeeper/other.go")
	r.commit("deleted")
	r.expect("a deleted file", []string{"keeper"})
	r.git("reset", "-q", "--hard", trunk)
	if err := os.MkdirAll(filepath.Join(r.dir, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	r.git("mv", "internal/depkeeper/other.go", "docs/other.txt")
	r.commit("moved")
	r.expect("a file moved out", []string{"keeper"})
}

// The comparison is with where the branch left the default branch, not with the
// previous push, and not with what the default branch did since.
func TestMacOSNeededCompareWithTheDefaultBranch(t *testing.T) {
	r := newMacOSRepo(t)
	r.write("internal/sandbox/base.go", "package sandbox\n\n// changed\n")
	r.commit("first push")
	r.write("README.md", "changed\n")
	r.commit("second push")
	r.expect("a branch whose earlier push changed the sandbox", []string{"codex", "opencode"})

	r.git("checkout", "-q", "main")
	r.write("internal/drivers/codex/base_test.go", "package codex\n\nimport _ \"example.test/m/internal/testonlycodex\"\n\n// trunk\n")
	r.commit("trunk moved")
	r.git("update-ref", "refs/remotes/origin/main", "HEAD")
	r.git("checkout", "-q", "-b", "docs/y", "HEAD~1")
	r.write("docs/y.md", "y\n")
	r.commit("docs")
	r.expect("a branch behind a trunk that changed the driver", nil, "GITHUB_REF=refs/heads/docs/y")
	// The same once it has merged trunk in.
	r.git("merge", "-q", "--no-edit", "main")
	r.expect("a branch that merged that trunk", nil, "GITHUB_REF=refs/heads/docs/y")
}

func TestMacOSNeededOfAPullRequest(t *testing.T) {
	r := newMacOSRepo(t)
	base := r.git("rev-parse", "HEAD")
	r.write("docs/y.md", "y\n")
	r.commit("docs")
	r.expect("a pull request of documentation", nil, "GITHUB_EVENT_NAME=pull_request",
		"GITHUB_REF=refs/pull/1/merge", "PR_BASE_SHA="+base)
	r.expect("a pull request with no base", macOSGroups, "GITHUB_EVENT_NAME=pull_request",
		"GITHUB_REF=refs/pull/1/merge")
}

// Trunk and ship batches run everything, and so does whatever cannot be decided.
// A skip says so in the job summary, naming the groups left out.
func TestMacOSNeededRunWhereItCannotBeSkipped(t *testing.T) {
	r := newMacOSRepo(t)
	r.write("docs/y.md", "y\n")
	r.commit("docs")
	answer, raw, why, summary := r.needed()
	for _, group := range macOSGroups {
		if answer[group] != "skip" {
			t.Fatalf("documentation only: %s answered %q, want skip\n%s", group, answer[group], raw)
		}
	}
	if !strings.Contains(summary, "Some macOS steps were left out") ||
		!strings.Contains(summary, "no macOS result for a release") {
		t.Fatalf("skip summary is missing its warning: %q", summary)
	}
	if !strings.Contains(why, "left out") {
		t.Fatalf("stderr does not explain the skipped groups: %q", why)
	}
	for _, group := range macOSGroups {
		if !strings.Contains(summary, "`"+group+"`") {
			t.Errorf("the skip summary does not name %s: %q", group, summary)
		}
		if !strings.Contains(why, group) {
			t.Errorf("stderr does not say why %s is left out: %q", group, why)
		}
	}
	for what, env := range map[string][]string{
		"main":                    {"GITHUB_REF=refs/heads/main"},
		"master":                  {"GITHUB_REF=refs/heads/master"},
		"another default branch":  {"GITHUB_REF=refs/heads/trunk", "DEFAULT_BRANCH=trunk"},
		"a ship batch":            {"GITHUB_REF=refs/heads/ship-batch/abc123"},
		"a dispatched run":        {"GITHUB_EVENT_NAME=workflow_dispatch"},
		"no event":                {"GITHUB_EVENT_NAME="},
		"a tag":                   {"GITHUB_REF=refs/tags/v1.0.0"},
		"no default branch to go": {"DEFAULT_BRANCH=gone"},
	} {
		answer, raw, _, summary := r.needed(env...)
		for _, group := range macOSGroups {
			if answer[group] != "run" {
				t.Errorf("%s: %s answered %q, want run\n%s", what, group, answer[group], raw)
			}
		}
		if summary != "" {
			t.Errorf("%s wrote a skip summary: %q", what, summary)
		}
	}
	// A summary for one skipped group names only that group.
	r.write("internal/keeper/base.go", "package keeper\n\nimport _ \"example.test/m/internal/depkeeper\"\n\n// changed\n")
	r.commit("keeper only")
	answer, _, _, summary = r.needed()
	if answer["keeper"] != "run" {
		t.Fatalf("keeper answered %q after a keeper change, want run", answer["keeper"])
	}
	if !strings.Contains(summary, "`records`") || strings.Contains(summary, "`keeper`") {
		t.Errorf("summary should name the skipped groups and not the needed one: %q", summary)
	}
}

// go list cannot answer for one group: that group runs, and the others can still skip.
func TestMacOSNeededRunTheGroupGoListCannotRead(t *testing.T) {
	r := newMacOSRepo(t)
	r.write("docs/y.md", "y\n")
	r.write("internal/keeper/base.go", "package keeper\n\nimport _ \"example.test/m/internal/gone\"\n")
	r.commit("an import of a package that is not there")
	r.expect("keeper go list cannot read the package", []string{"keeper"})
}

// neededGroup reads the workflow's exact group condition.
func neededGroup(condition string) (string, bool) {
	const prefix = "steps.needed.outputs."
	if !strings.HasPrefix(condition, prefix) || !strings.HasSuffix(condition, " != 'skip'") {
		return "", false
	}
	group := strings.TrimSuffix(strings.TrimPrefix(condition, prefix), " != 'skip'")
	if !slices.Contains(macOSGroups, group) {
		return "", false
	}
	return group, true
}

type workflowStep struct {
	name   string
	ifLine string
	body   string
}

func macOSWorkflowSteps(t *testing.T) []workflowStep {
	t.Helper()
	b, err := os.ReadFile(".github/workflows/ci-macos.yml")
	if err != nil {
		t.Fatal(err)
	}
	var steps []workflowStep
	for _, part := range strings.Split(string(b), "\n      - ")[1:] {
		step := workflowStep{body: part}
		for _, line := range strings.Split(part, "\n") {
			trimmed := strings.TrimSpace(line)
			if step.name == "" && (strings.HasPrefix(line, "name: ") || strings.HasPrefix(line, "        name: ")) {
				step.name = strings.TrimSpace(strings.TrimPrefix(trimmed, "name:"))
			}
			if step.ifLine == "" && (strings.HasPrefix(line, "if: ") || strings.HasPrefix(line, "        if: ")) {
				step.ifLine = strings.TrimSpace(strings.TrimPrefix(trimmed, "if:"))
			}
		}
		steps = append(steps, step)
	}
	return steps
}

func goTestPackages(step string) []string {
	var packages []string
	for _, line := range strings.Split(step, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") || !strings.Contains(trimmed, "go test") {
			continue
		}
		for _, field := range strings.Fields(trimmed) {
			if strings.HasPrefix(field, "./") {
				packages = append(packages, strings.TrimRight(field, `\`))
			}
		}
	}
	return packages
}

// The workflow asks before every group's steps with the exact condition, runs the
// unconditional steps without asking, and asks the script named in the plan.
func TestMacOSNeededWiring(t *testing.T) {
	b, err := os.ReadFile(".github/workflows/ci-macos.yml")
	if err != nil {
		t.Fatal(err)
	}
	workflow := string(b)
	for _, want := range []string{
		"fetch-depth: 0",
		`./scripts/ci-macos-needed.sh >>"$GITHUB_OUTPUT"`,
		"DEFAULT_BRANCH: ${{ github.event.repository.default_branch }}",
		"PR_BASE_SHA: ${{ github.event.pull_request.base.sha }}",
	} {
		if !strings.Contains(workflow, want) {
			t.Errorf("ci-macos.yml lacks %q", want)
		}
	}
	for _, gone := range []string{"scripts/ci-macos-codex-needed.sh", "id: codex", "steps.codex.outputs"} {
		if strings.Contains(workflow, gone) {
			t.Errorf("ci-macos.yml still has the old Codex-only wiring %q", gone)
		}
	}

	steps := macOSWorkflowSteps(t)
	var names []string
	neededIndex, buildIndex := -1, -1
	seen := map[string]int{}
	for i, step := range steps {
		names = append(names, step.name)
		if strings.Contains(step.body, "id: needed") {
			if step.name == "" || step.ifLine != "" {
				t.Errorf("the needed step must be named and unconditional: %+v", step)
			}
			if !strings.Contains(step.body, `./scripts/ci-macos-needed.sh >>"$GITHUB_OUTPUT"`) {
				t.Errorf("the needed step does not run the group script into GITHUB_OUTPUT:\n%s", step.body)
			}
			neededIndex = i
		}
		if step.name == "Build" {
			buildIndex = i
		}
		if step.ifLine != "" {
			group, ok := neededGroup(step.ifLine)
			if !ok {
				t.Errorf("step %q has an if that is not a group question: %q", step.name, step.ifLine)
				continue
			}
			seen[group]++
			for _, pkg := range goTestPackages(step.body) {
				if !slices.Contains(macOSGroupPackages[group], pkg) {
					t.Errorf("step %q is in group %s but runs %s outside its packages", step.name, group, pkg)
				}
			}
		}
	}
	if neededIndex < 0 {
		t.Fatal("ci-macos.yml has no id: needed step")
	}
	if buildIndex < 0 || neededIndex != buildIndex+1 {
		t.Errorf("id: needed is at step %d, Build at %d; it must follow Build", neededIndex, buildIndex)
	}
	for _, group := range macOSGroups {
		if seen[group] == 0 {
			t.Errorf("no workflow step asks for group %s", group)
		}
	}
	unconditional := []string{
		"Build",
		"install --no-start, lint the plist, second install, uninstall",
		"install tmux",
		"a start with a locked state directory (launchd)",
		"the messaging tool with a real runtime",
		"the default command (replaces its process)",
	}
	for _, want := range unconditional {
		idx := slices.Index(names, want)
		if idx < 0 {
			t.Errorf("ci-macos.yml lacks the unconditional step %q", want)
			continue
		}
		if steps[idx].ifLine != "" {
			t.Errorf("unconditional step %q has an if: %q", want, steps[idx].ifLine)
		}
	}
	stopped := slices.Index(names, "a default server that stays stopped (socket table)")
	tmux := slices.Index(names, "install tmux")
	if stopped < 0 || tmux != stopped-1 {
		t.Errorf("install tmux is at %d and the stopped-server step at %d; install must come immediately before it", tmux, stopped)
	}

	guard, err := os.ReadFile("scripts/release-macos-guard.sh")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(guard), `include "ci-macos-complete"`) {
		t.Error("release-macos-guard.sh must include scripts/ci-macos-complete.jq (#1050)")
	}
}
