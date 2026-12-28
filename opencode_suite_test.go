package fleet_test

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// The gated opencode suite on a hosted Mac (.github/workflows/opencode-macos.yml,
// muster #753). The workflow cannot be run before it is on trunk, so what it
// decides lives in two scripts that are driven here: scripts/fetch-opencode.sh
// refuses an archive before unpacking it, and scripts/opencode-suite-summary.sh
// counts a run and tells "never got a runner" from a failure.

func needTools(t *testing.T, tools ...string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the scripts run on macOS and Linux runners")
	}
	for _, tool := range tools {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed; the CI runner has it", tool)
		}
	}
}

func runScript(t *testing.T, script, stdin string, env []string, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	cmd := exec.Command("sh", append([]string{script}, args...)...)
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdin = strings.NewReader(stdin)
	var out, errOut strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err := cmd.Run()
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return out.String(), errOut.String(), code
}

func TestFetchOpencodeChecksTheDigestBeforeItUnpacks(t *testing.T) {
	needTools(t, "curl", "unzip")
	releases := t.TempDir()
	archive := filepath.Join(releases, "v9.9.9", "opencode-darwin-arm64.zip")
	if err := os.MkdirAll(filepath.Dir(archive), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(archive)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w, err := zw.Create("opencode")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("#!/bin/sh\n")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(b)
	good := hex.EncodeToString(sum[:])

	for _, tc := range []struct {
		name, list, want string
		ok               bool
	}{
		{"the recorded digest", good + "  v9.9.9/opencode-darwin-arm64.zip\n", "unpacked", true},
		{"another digest", strings.Repeat("0", 64) + "  v9.9.9/opencode-darwin-arm64.zip\n", "digest mismatch", false},
		{"no line for the archive", good + "  v1.0.0/opencode-darwin-arm64.zip\n", "no digest for", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			list := filepath.Join(t.TempDir(), "digests")
			if err := os.WriteFile(list, []byte("# comment\n"+tc.list), 0o644); err != nil {
				t.Fatal(err)
			}
			into := filepath.Join(t.TempDir(), "runtime")
			out, errOut, code := runScript(t, "scripts/fetch-opencode.sh", "",
				[]string{"OPENCODE_DIGESTS=" + list, "OPENCODE_RELEASES_URL=file://" + releases, "OPENCODE_ASSET="},
				"v9.9.9", into)
			if (code == 0) != tc.ok || !strings.Contains(out+errOut, tc.want) {
				t.Fatalf("exit %d, want ok=%v and %q\n%s%s", code, tc.ok, tc.want, out, errOut)
			}
			_, err := os.Stat(into)
			if unpacked := err == nil; unpacked != tc.ok {
				t.Errorf("the folder exists: %v, want %v", unpacked, tc.ok)
			}
		})
	}
}

// The counts are read from a real `go test -json` run, so that the script is
// held to what the toolchain prints and not to a picture of it.
func TestOpencodeSuiteCounts(t *testing.T) {
	needTools(t, "jq")
	goTool, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go is not on PATH")
	}

	run := func(t *testing.T, source string) (summary, stderr string, code int) {
		t.Helper()
		dir := t.TempDir()
		for name, body := range map[string]string{
			"go.mod":    "module probe\n\ngo 1.22\n",
			"p_test.go": "package p\n\nimport \"testing\"\n\n" + source,
		} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		cmd := exec.Command(goTool, "test", "-json", "-count=1", "./...")
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=")
		out, _ := cmd.Output() // a failing test is one of the cases
		log := filepath.Join(dir, "suite.json")
		if err := os.WriteFile(log, out, 0o644); err != nil {
			t.Fatal(err)
		}
		into := filepath.Join(dir, "summary.md")
		printed, errOut, code := runScript(t, "scripts/opencode-suite-summary.sh", "",
			[]string{"GITHUB_STEP_SUMMARY=" + into}, "counts", log)
		b, err := os.ReadFile(into)
		if err != nil {
			t.Fatalf("no summary: %v\n%s", err, errOut)
		}
		if printed != string(b) {
			t.Errorf("the job log and the summary differ:\n%q\n%q", printed, b)
		}
		return string(b), errOut, code
	}

	wantAll := func(t *testing.T, got string, want ...string) {
		t.Helper()
		for _, w := range want {
			if !strings.Contains(got, w) {
				t.Errorf("lacks %q:\n%s", w, got)
			}
		}
	}

	t.Run("passes and skips, each skip with its reason", func(t *testing.T) {
		summary, _, code := run(t, `
func TestOK(t *testing.T) { t.Run("sub", func(t *testing.T) {}) }
func TestSkips(t *testing.T) { t.Log("an earlier line"); t.Skip("no 1.x binary") }
func TestSubSkips(t *testing.T) {
	t.Run("a b", func(t *testing.T) { t.Skip("first half\nsecond half") })
}
`)
		if code != 0 {
			t.Errorf("exit %d, want 0", code)
		}
		wantAll(t, summary,
			"passed 3 · failed 0 · skipped 2",
			"| `probe` | 3 | 0 | 2 |",
			"- `probe` TestSkips: no 1.x binary\n",
			"- `probe` TestSubSkips/a_b: first half second half\n")
	})

	t.Run("a failure", func(t *testing.T) {
		summary, errOut, code := run(t, `
func TestOK(t *testing.T) {}
func TestBroken(t *testing.T) { t.Error("the reason it broke") }
`)
		if code == 0 {
			t.Error("exit 0 with a failed test")
		}
		wantAll(t, summary, "passed 1 · failed 1 · skipped 0", "- `probe` TestBroken")
		wantAll(t, errOut, "the reason it broke")
	})

	t.Run("a panic in one test", func(t *testing.T) {
		summary, errOut, code := run(t, `
func TestOK(t *testing.T) {}
func TestPanics(t *testing.T) { panic("boom at the end") }
`)
		if code == 0 {
			t.Error("exit 0 with a panic")
		}
		wantAll(t, summary, "TestPanics")
		wantAll(t, errOut, "boom at the end")
	})

	t.Run("a package that does not build", func(t *testing.T) {
		summary, errOut, code := run(t, `func TestNothing(t *testing.T) { undefinedThing() }`)
		if code == 0 {
			t.Error("exit 0 with a build error")
		}
		wantAll(t, summary, "passed 0", "Packages that failed outside any test")
		wantAll(t, errOut, "undefinedThing")
	})

	t.Run("only skips is not a pass", func(t *testing.T) {
		_, _, code := run(t, `func TestSkips(t *testing.T) { t.Skip("gate off") }`)
		if code == 0 {
			t.Error("exit 0 with no test passed")
		}
	})

	t.Run("no output at all", func(t *testing.T) {
		into := filepath.Join(t.TempDir(), "summary.md")
		_, _, code := runScript(t, "scripts/opencode-suite-summary.sh", "",
			[]string{"GITHUB_STEP_SUMMARY=" + into}, "counts", filepath.Join(t.TempDir(), "absent.json"))
		b, err := os.ReadFile(into)
		if code == 0 || err != nil || !strings.Contains(string(b), "did not run") {
			t.Errorf("exit %d, summary %q (%v)", code, b, err)
		}
	})
}

const opencodeSuiteJob = "gated opencode suite (macOS arm64)"

func TestOpencodeSuiteThatNeverGotAMac(t *testing.T) {
	needTools(t, "jq")
	job := func(conclusion, runner, steps string) string {
		return `{"jobs":[{"name":"` + opencodeSuiteJob + `","status":"completed","conclusion":"` + conclusion +
			`","runner_name":"` + runner + `","steps":[` + steps + `]}]}`
	}
	for _, tc := range []struct {
		name, jobs string
		notRun     bool
		code       int
	}{
		{"never acquired", job("cancelled", "", ""), true, 0},
		{"failed on a runner", job("failure", "GitHub Actions 5", `{"name":"Set up job"}`), false, 0},
		{"cancelled on a runner", job("cancelled", "GitHub Actions 5", `{"name":"Set up job"}`), false, 0},
		{"succeeded", job("success", "GitHub Actions 5", `{"name":"Set up job"}`), false, 0},
		{"no such job", `{"jobs":[]}`, false, 2},
		{"an unreadable answer", `not json`, false, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			into := filepath.Join(t.TempDir(), "summary.md")
			out, errOut, code := runScript(t, "scripts/opencode-suite-summary.sh", tc.jobs,
				[]string{"GITHUB_STEP_SUMMARY=" + into}, "acquired", opencodeSuiteJob)
			if code != tc.code {
				t.Fatalf("exit %d, want %d\n%s%s", code, tc.code, out, errOut)
			}
			b, _ := os.ReadFile(into)
			if got := strings.Contains(string(b), "Not run"); got != tc.notRun {
				t.Errorf("says not run: %v, want %v\n%s", got, tc.notRun, b)
			}
		})
	}
}

// What the issue asks of the workflow itself: by hand only, read-only, no secret,
// and nothing that spends money.
func TestOpencodeSuiteWorkflow(t *testing.T) {
	b, err := os.ReadFile(".github/workflows/opencode-macos.yml")
	if err != nil {
		t.Fatal(err)
	}
	workflow := strings.ReplaceAll(string(b), "\r\n", "\n")
	_, on, _ := strings.Cut(workflow, "\non:\n")
	on, _, _ = strings.Cut(on, "\npermissions:\n")
	for _, trigger := range []string{"\n  push:", "\n  pull_request", "\n  schedule:", "\n  workflow_run:"} {
		if strings.Contains("\n"+on, trigger) {
			t.Errorf("the workflow also starts on %q", strings.TrimSpace(trigger))
		}
	}
	for _, want := range []string{
		"  workflow_dispatch:\n", "permissions:\n  contents: read\n", "runs-on: macos-latest",
		"name: " + opencodeSuiteJob + "\n", `acquired "` + opencodeSuiteJob + `"`,
		"fetch-opencode.sh", `FLEET_OPENCODE_INTEGRATION: "1"`,
		"for version in v1.19.6 v2.6.6; do", "opencode-suite-summary.sh counts",
	} {
		if !strings.Contains(workflow, want) {
			t.Errorf("opencode-macos.yml lacks %q", want)
		}
	}
	for _, never := range []string{"secrets.", "SPEND", ": write"} {
		if strings.Contains(workflow, never) {
			t.Errorf("opencode-macos.yml holds %q", never)
		}
	}
	digests, err := os.ReadFile("scripts/opencode-releases.sha256")
	if err != nil {
		t.Fatal(err)
	}
	for _, version := range []string{"v1.19.6", "v2.6.6"} {
		if !strings.Contains(string(digests), "  "+version+"/opencode-darwin-arm64.zip") {
			t.Errorf("no digest recorded for %s", version)
		}
	}
}
