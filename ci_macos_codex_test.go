package fleet_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// The macOS job's Codex steps (muster #984): scripts/ci-macos-codex.sh runs the
// driver's tests in several processes at once. Whether the group runs is
// decided by scripts/ci-macos-needed.sh (ci_macos_needed_test.go, #1050).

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
