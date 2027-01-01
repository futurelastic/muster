package fleet_test

import (
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
)

// muster #880: CI runs scripts/gate.sh a part at a time, side by side. The parts
// are only as good as their sum: a package in no race part would go untested
// with every job green. These hold the parts to the whole gate.
//
// muster #1049: the terminal driver's package is one package whose race tests
// run in more than one part. Which test is in which part follows from a rule in
// gate.sh, not a hand-kept list, and TestGateTmuxPartsCoverEveryTestOnce holds
// that split to every test the package has.

func gateScript(t *testing.T, args ...string) (string, error) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("gate.sh is the gate of the Unix jobs; Windows has its own")
	}
	out, err := exec.Command("sh", append([]string{"scripts/gate.sh"}, args...)...).Output()
	return strings.TrimSpace(string(out)), err
}

type gateTestsResult struct {
	out string
	err error
}

var (
	gateTestsMu    sync.Mutex
	gateTestsCache = map[string]gateTestsResult{}
)

// partTests asks gate.sh which tests a test-split part runs, once per part so
// listing the package is not repeated for every guard below.
func partTests(t *testing.T, part string) (string, error) {
	t.Helper()
	gateTestsMu.Lock()
	defer gateTestsMu.Unlock()
	if r, ok := gateTestsCache[part]; ok {
		return r.out, r.err
	}
	out, err := gateScript(t, "tests", part)
	gateTestsCache[part] = gateTestsResult{out, err}
	return out, err
}

func TestGateRacePartsCoverEveryPackageOnce(t *testing.T) {
	parts, err := gateScript(t, "parts")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string][]string{}
	for _, part := range strings.Fields(parts) {
		if !strings.HasPrefix(part, "race-") {
			continue
		}
		out, err := gateScript(t, "packages", part)
		if err != nil || out == "" {
			t.Fatalf("part %s lists no package: %q %v", part, out, err)
		}
		for _, p := range strings.Fields(out) {
			seen[p] = append(seen[p], part)
		}
	}
	every, err := exec.Command("go", "list", "./...").Output()
	if err != nil {
		t.Fatal(err)
	}
	everyPackages := strings.Fields(string(every))
	for _, p := range everyPackages {
		ps := seen[p]
		if len(ps) == 0 {
			t.Errorf("%s is in no race part, so CI would not test it", p)
			continue
		}
		if len(ps) == 1 {
			continue
		}
		// A package may be named by more than one race part only when each of
		// those parts runs a subset of its tests (#1049). The test guard below
		// proves those subsets cover every test exactly once.
		for _, part := range ps {
			if out, err := partTests(t, part); err != nil || out == "" {
				t.Errorf("%s is in more than one race part (%v), but %s does not split its tests", p, ps, part)
			}
		}
	}
	if len(seen) != len(everyPackages) {
		t.Errorf("the race parts name %d packages, the module has %d", len(seen), len(everyPackages))
	}
}

// The names a plain `go test` runs: Test, Example and Fuzz (#1052). A filter
// that names only Test would miss an Example or Fuzz function that gate.sh's
// split leaves in no part.
func packageTestNames(t *testing.T, pkg string) []string {
	t.Helper()
	out, err := exec.Command("go", "test", "-list", "^(Test|Example|Fuzz)", pkg).CombinedOutput()
	if err != nil {
		t.Fatalf("go test -list %s: %v\n%s", pkg, err, out)
	}
	var names []string
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "Test") || strings.HasPrefix(line, "Example") || strings.HasPrefix(line, "Fuzz") {
			names = append(names, line)
		}
	}
	if len(names) == 0 {
		t.Fatalf("go test -list %s named no tests", pkg)
	}
	return names
}

func TestGateTmuxPartsCoverEveryTestOnce(t *testing.T) {
	parts, err := gateScript(t, "parts")
	if err != nil {
		t.Fatal(err)
	}
	all := packageTestNames(t, "./internal/drivers/tmux")
	seen := map[string]string{}
	splitParts := 0
	for _, part := range strings.Fields(parts) {
		out, err := partTests(t, part)
		if err != nil {
			continue
		}
		splitParts++
		if out == "" {
			t.Fatalf("part %s lists no test", part)
		}
		for _, name := range strings.Fields(out) {
			if other, twice := seen[name]; twice {
				t.Errorf("%s is in %s and in %s", name, other, part)
			}
			seen[name] = part
		}
	}
	if splitParts < 2 {
		t.Errorf("the terminal driver's tests run in %d split part(s), want at least 2", splitParts)
	}
	for _, name := range all {
		if seen[name] == "" {
			t.Errorf("%s is in no tmux part, so CI would not test it", name)
		}
	}
	if len(seen) != len(all) {
		t.Errorf("the tmux parts name %d tests, the package has %d", len(seen), len(all))
	}
}

func TestCIRunsEveryGatePart(t *testing.T) {
	parts, err := gateScript(t, "parts")
	if err != nil {
		t.Fatal(err)
	}
	yml, err := os.ReadFile(".github/workflows/ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	want := "part: [" + strings.Join(strings.Fields(parts), ", ") + "]"
	if !strings.Contains(string(yml), want) {
		t.Errorf("ci.yml does not run the gate's parts: want the matrix %q", want)
	}
	if !strings.Contains(string(yml), "run: ./scripts/gate.sh ${{ matrix.part }}") {
		t.Error("ci.yml's gate job does not hand its part to scripts/gate.sh")
	}
	if _, err := gateScript(t, "no-such-part"); err == nil {
		t.Error("gate.sh accepted a part it does not have, so a misspelt one would pass having run nothing")
	}
}

// A restored build cache holds test results too: a race run that may repeat
// one has not run the test.
func TestGateNeverReplaysATestResult(t *testing.T) {
	sh, err := os.ReadFile("scripts/gate.sh")
	if err != nil {
		t.Fatal(err)
	}
	var runs []string
	for _, line := range strings.Split(string(sh), "\n") {
		if l := strings.TrimSpace(line); strings.HasPrefix(l, "go test ") {
			runs = append(runs, l)
		}
	}
	if len(runs) == 0 {
		t.Fatal("scripts/gate.sh runs no test")
	}
	for _, l := range runs {
		f := strings.Fields(l)
		if !slices.Contains(f, "-race") || !slices.Contains(f, "-count=1") {
			t.Errorf("gate.sh runs %q without -race and -count=1", l)
		}
	}
}
