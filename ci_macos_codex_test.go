package fleet_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// The macOS job's Codex steps (muster #984): scripts/ci-macos-codex-needed.sh says
// whether a change needs them, and scripts/ci-macos-codex.sh runs the driver's tests
// in several processes at once.

// codexRepo is a module with the shape the script asks about, a copy of the script in
// it, a `main` with all of it and a session branch checked out.
type codexRepo struct {
	t   *testing.T
	dir string
}

func newCodexRepo(t *testing.T) *codexRepo {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the script runs on the hosted Mac")
	}
	for _, p := range []string{"git", "go", "sh"} {
		if _, err := exec.LookPath(p); err != nil {
			t.Skip(p + " is not installed; the CI runner has it")
		}
	}
	script, err := os.ReadFile("scripts/ci-macos-codex-needed.sh")
	if err != nil {
		t.Fatal(err)
	}
	r := &codexRepo{t: t, dir: t.TempDir()}
	for name, content := range map[string]string{
		"scripts/ci-macos-codex-needed.sh":  string(script),
		"go.mod":                            "module example.test/m\n\ngo 1.22\n",
		"types.go":                          "package m\n",
		"types_test.go":                     "package m\n",
		"README.md":                         "read me\n",
		"internal/drivers/codex/x.go":       "package codex\n\nimport (\n\t_ \"example.test/m\"\n\t_ \"example.test/m/internal/dep\"\n\t_ \"example.test/m/internal/sandbox\"\n)\n",
		"internal/drivers/codex/x_test.go":  "package codex\n\nimport _ \"example.test/m/internal/testonly\"\n",
		"internal/drivers/codex/testdata/f": "data\n",
		"internal/sandbox/s.go":             "package sandbox\n",
		"internal/dep/d.go":                 "package dep\n\nimport _ \"embed\"\n\n//go:embed shipped/list.txt\nvar list string\n",
		"internal/dep/d_test.go":            "package dep\n",
		"internal/dep/other.go":             "//go:build linux\n\npackage dep\n",
		"internal/dep/notes.md":             "notes\n",
		"internal/dep/shipped/list.txt":     "one\n",
		"internal/dep/testdata/g":           "data\n",
		"internal/testonly/t.go":            "package testonly\n",
		"internal/other/o.go":               "package other\n",
		"cmd/muster/main.go":                "package main\n\nfunc main() {}\n",
		"cmd/muster/codex.go":               "package main\n",
		".github/workflows/ci-macos.yml":    "name: CI macOS\n",
		".github/workflows/ci.yml":          "name: CI\n",
	} {
		r.write(name, content)
	}
	r.git("init", "-q", "-b", "main")
	r.commit("trunk")
	r.git("update-ref", "refs/remotes/origin/main", "HEAD")
	r.git("checkout", "-q", "-b", "feat/x")
	return r
}

func (r *codexRepo) write(name, content string) {
	r.t.Helper()
	path := filepath.Join(r.dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		r.t.Fatal(err)
	}
}

func (r *codexRepo) git(args ...string) string {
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

func (r *codexRepo) commit(message string) {
	r.t.Helper()
	r.git("add", "-A")
	r.git("commit", "-q", "--allow-empty", "-m", message)
}

// needed runs the script as a push of the session branch, with env on top of that.
func (r *codexRepo) needed(env ...string) (answer, why, summary string) {
	r.t.Helper()
	sum := filepath.Join(r.t.TempDir(), "summary")
	cmd := exec.Command("sh", "scripts/ci-macos-codex-needed.sh")
	cmd.Dir = r.dir
	cmd.Env = append(append(os.Environ(), "GITHUB_EVENT_NAME=push", "GITHUB_REF=refs/heads/feat/x",
		"DEFAULT_BRANCH=main", "PR_BASE_SHA=", "GITHUB_STEP_SUMMARY="+sum, "GOWORK=off", "GOFLAGS="), env...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		r.t.Fatalf("%v\n%s", err, errb.String())
	}
	raw, _ := os.ReadFile(sum)
	return out.String(), errb.String(), string(raw)
}

func (r *codexRepo) expect(want, what string, env ...string) {
	r.t.Helper()
	answer, why, _ := r.needed(env...)
	if answer != want+"\n" {
		r.t.Errorf("%s: answered %q, want %q\n%s", what, answer, want, why)
	}
}

func TestCodexStepsFollowWhatTheChangeTouches(t *testing.T) {
	r := newCodexRepo(t)
	trunk := r.git("rev-parse", "HEAD")
	for _, c := range []struct{ file, want string }{
		{"README.md", "skip"},
		{"docs/guide.md", "skip"},
		{"internal/other/o.go", "skip"},
		{"internal/dep/notes.md", "skip"},
		// Another package's tests are not built into the two under test.
		{"types_test.go", "skip"},
		{"internal/dep/d_test.go", "skip"},
		{"cmd/muster/main.go", "skip"},
		{".github/workflows/ci.yml", "skip"},
		{"scripts/smoke.sh", "skip"},

		{"internal/drivers/codex/x.go", "run"},
		{"internal/drivers/codex/x_test.go", "run"},
		{"internal/drivers/codex/testdata/f", "run"},
		{"internal/sandbox/s.go", "run"},
		{"types.go", "run"},
		{"internal/dep/d.go", "run"},
		// A file of another system is in the folder all the same.
		{"internal/dep/other.go", "run"},
		{"internal/dep/shipped/list.txt", "run"},
		{"internal/dep/testdata/g", "run"},
		// Only the tests import it.
		{"internal/testonly/t.go", "run"},
		{"go.mod", "run"},
		{"cmd/muster/codex.go", "run"},
		{"cmd/muster/compat.go", "run"},
		{"scripts/ci-codex-compat.sh", "run"},
		{"scripts/codex-package.sh", "run"},
		{"scripts/ci-macos-codex.sh", "run"},
		{".github/workflows/ci-macos.yml", "run"},
	} {
		r.git("reset", "-q", "--hard", trunk)
		old, _ := os.ReadFile(filepath.Join(r.dir, c.file))
		r.write(c.file, string(old)+"\n// changed\n")
		r.commit(c.file)
		r.expect(c.want, c.file)
	}
}

// A file that is gone, or has moved out, counts where it was.
func TestCodexStepsSeeADeletedAndAMovedFile(t *testing.T) {
	r := newCodexRepo(t)
	trunk := r.git("rev-parse", "HEAD")
	r.git("rm", "-q", "internal/dep/other.go")
	r.commit("deleted")
	r.expect("run", "a deleted file")
	r.git("reset", "-q", "--hard", trunk)
	if err := os.MkdirAll(filepath.Join(r.dir, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	r.git("mv", "internal/dep/other.go", "docs/other.txt")
	r.commit("moved")
	r.expect("run", "a file moved out")
}

// The comparison is with where the branch left the default branch, not with the
// previous push, and not with what the default branch did since.
func TestCodexStepsCompareWithTheDefaultBranch(t *testing.T) {
	r := newCodexRepo(t)
	r.write("internal/sandbox/s.go", "package sandbox\n\n// changed\n")
	r.commit("first push")
	r.write("README.md", "changed\n")
	r.commit("second push")
	r.expect("run", "a branch whose earlier push changed the sandbox")

	r.git("checkout", "-q", "main")
	r.write("internal/drivers/codex/x_test.go", "package codex\n\nimport _ \"example.test/m/internal/testonly\"\n\n// trunk\n")
	r.commit("trunk moved")
	r.git("update-ref", "refs/remotes/origin/main", "HEAD")
	r.git("checkout", "-q", "-b", "docs/y", "HEAD~1")
	r.write("docs/y.md", "y\n")
	r.commit("docs")
	r.expect("skip", "a branch behind a trunk that changed the driver", "GITHUB_REF=refs/heads/docs/y")
	// The same once it has merged trunk in.
	r.git("merge", "-q", "--no-edit", "main")
	r.expect("skip", "a branch that merged that trunk", "GITHUB_REF=refs/heads/docs/y")
}

func TestCodexStepsOfAPullRequest(t *testing.T) {
	r := newCodexRepo(t)
	base := r.git("rev-parse", "HEAD")
	r.write("docs/y.md", "y\n")
	r.commit("docs")
	r.expect("skip", "a pull request of documentation", "GITHUB_EVENT_NAME=pull_request",
		"GITHUB_REF=refs/pull/1/merge", "PR_BASE_SHA="+base)
	r.expect("run", "a pull request with no base", "GITHUB_EVENT_NAME=pull_request",
		"GITHUB_REF=refs/pull/1/merge")
}

// Trunk and ship batches run everything, and so does whatever cannot be decided. A
// skip says so in the job summary.
func TestCodexStepsRunWhereItCannotBeSkipped(t *testing.T) {
	r := newCodexRepo(t)
	r.write("docs/y.md", "y\n")
	r.commit("docs")
	answer, _, summary := r.needed()
	if answer != "skip\n" || !strings.Contains(summary, "Codex steps were left out") || !strings.Contains(summary, "no macOS result for a release") {
		t.Fatalf("answered %q with the summary %q", answer, summary)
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
		answer, _, summary := r.needed(env...)
		if answer != "run\n" || summary != "" {
			t.Errorf("%s: answered %q with the summary %q, want run", what, answer, summary)
		}
	}
	// go list cannot answer: the change may be anything.
	r.write("internal/sandbox/s.go", "package sandbox\n\nimport _ \"example.test/m/internal/gone\"\n")
	r.commit("an import of a package that is not there")
	r.git("update-ref", "refs/remotes/origin/main", "HEAD")
	r.write("docs/z.md", "z\n")
	r.commit("docs")
	r.expect("run", "a module go list cannot read")
}

// The workflow asks before each of the three steps, with the history that needs, and
// names them as the release guard knows them.
func TestCodexStepsWiring(t *testing.T) {
	b, err := os.ReadFile(".github/workflows/ci-macos.yml")
	if err != nil {
		t.Fatal(err)
	}
	workflow := string(b)
	for _, want := range []string{"fetch-depth: 0", "id: codex",
		`echo "answer=$(./scripts/ci-macos-codex-needed.sh)" >>"$GITHUB_OUTPUT"`,
		"DEFAULT_BRANCH: ${{ github.event.repository.default_branch }}",
		"PR_BASE_SHA: ${{ github.event.pull_request.base.sha }}"} {
		if !strings.Contains(workflow, want) {
			t.Errorf("ci-macos.yml lacks %q", want)
		}
	}
	var parts []string
	for _, step := range strings.Split(workflow, "\n      - ")[1:] {
		_, after, ok := strings.Cut(step, "run: ./scripts/ci-macos-codex.sh ")
		if !ok {
			continue
		}
		parts = append(parts, strings.Fields(after)[0])
		if !strings.HasPrefix(step, "name: the codex runtime") {
			t.Errorf("the release guard would not know this step:\n%s", step)
		}
		if !strings.Contains(step, "if: steps.codex.outputs.answer != 'skip'\n") {
			t.Errorf("this step does not ask:\n%s", step)
		}
	}
	if !slices.Equal(parts, []string{"label", "driver", "pinned"}) {
		t.Errorf("the workflow runs the parts %v", parts)
	}
	guard, err := os.ReadFile("scripts/release-macos-guard.sh")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(guard), `startswith("the codex runtime")`) {
		t.Error("release-macos-guard.sh no longer looks for the Codex steps")
	}
}

// runDriverPart runs `ci-macos-codex.sh driver` with a fake `go`, which lists every test
// the script names and two it does not, and passes whatever a -run asks for. behave is
// shell run for each name, before it is printed. It returns what each `go test -run`
// was asked for.
func runDriverPart(t *testing.T, behave string) (out string, runs [][]string, listed []string, code int) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the script runs on the hosted Mac")
	}
	script, err := os.ReadFile("scripts/ci-macos-codex.sh")
	if err != nil {
		t.Fatal(err)
	}
	listed = regexp.MustCompile(`(?m)^\t\t(Test\w+)`).FindAllString(string(script), -1)
	for i := range listed {
		listed[i] = strings.TrimSpace(listed[i])
	}
	listed = slices.DeleteFunc(listed, func(n string) bool {
		return strings.HasPrefix(n, "TestCheckCodex") || strings.HasPrefix(n, "TestEndLabelled") || strings.HasPrefix(n, "TestLabel_") || n == "TestCheckLabel"
	})
	listed = append(listed, "TestCompat_OneMoreThanIsNamed", "TestSend_OneMoreThanIsNamed")

	dir := t.TempDir()
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.WriteFile(filepath.Join(dir, "listed"), []byte(strings.Join(listed, "\n")+"\nok  \tx\t0.1s\n"), 0o644))
	fake := `#!/bin/sh
dir="` + dir + `"
package="$2"
case "$3" in
-list) cat "$dir/listed"; exit 0 ;;
esac
if [ "$package" = ./cmd/muster ]; then
	for n in TestCheckCodexRuntime TestCheckCodexGuardAndSandbox TestCheckCodexSeats; do echo "--- PASS: $n (0.00s)"; done
	exit 0
fi
names="$(printf '%s' "$4" | sed 's/^^(//; s/)\$$//' | tr '|' ' ')"
echo "$names" >>"$dir/runs"
code=0
for n in $names; do
	` + behave + `
	echo "--- PASS: $n (0.00s)"
done
exit $code
`
	must(os.WriteFile(filepath.Join(dir, "go"), []byte(fake), 0o755))
	cmd := exec.Command("sh", "scripts/ci-macos-codex.sh", "driver")
	cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "TMPDIR="+t.TempDir())
	raw, err := cmd.CombinedOutput()
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else {
		must(err)
	}
	said, _ := os.ReadFile(filepath.Join(dir, "runs"))
	for _, line := range strings.Split(strings.TrimSpace(string(said)), "\n") {
		runs = append(runs, strings.Fields(line))
	}
	return string(raw), runs, listed, code
}

// Every listed test runs exactly once, in four processes, and the compat ones, which
// share a folder on macOS, are all in one of them.
func TestCodexDriverPartRunsEveryTestOnce(t *testing.T) {
	out, runs, listed, code := runDriverPart(t, "")
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if len(runs) != 4 {
		t.Fatalf("%d processes, want 4: %v", len(runs), runs)
	}
	var ran []string
	withCompat := 0
	for _, names := range runs {
		ran = append(ran, names...)
		if slices.ContainsFunc(names, func(n string) bool {
			return strings.HasPrefix(n, "TestCompat_") || strings.HasPrefix(n, "TestCandidate_")
		}) {
			withCompat++
		}
	}
	slices.Sort(ran)
	slices.Sort(listed)
	if !slices.Equal(ran, listed) {
		t.Errorf("listed %d tests and ran %d:\n%v\n%v", len(listed), len(ran), listed, ran)
	}
	if withCompat != 1 {
		t.Errorf("compat tests are in %d processes: %v", withCompat, runs)
	}
}

func TestCodexDriverPartFails(t *testing.T) {
	for what, c := range map[string]struct{ behave, says string }{
		"a process that failed":          {`[ "$n" = TestSend_OneMoreThanIsNamed ] && code=1`, ""},
		"a skipped test":                 {`[ "$n" = TestSend_OneMoreThanIsNamed ] && { echo "--- SKIP: $n (0.00s)"; continue; }`, "a test was skipped"},
		"a listed test that did not run": {`[ "$n" = TestSend_OneMoreThanIsNamed ] && continue`, "TestSend_OneMoreThanIsNamed did not run"},
	} {
		out, _, _, code := runDriverPart(t, c.behave)
		if code == 0 || !strings.Contains(out, c.says) {
			t.Errorf("%s: exit %d\n%s", what, code, out)
		}
	}
}
