package fleet_test

import (
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// muster #880: CI runs scripts/gate.sh a part at a time, side by side. The parts
// are only as good as their sum: a package in no race part would go untested
// with every job green. These hold the parts to the whole gate.

func gateScript(t *testing.T, args ...string) (string, error) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("gate.sh is the gate of the Unix jobs; Windows has its own")
	}
	out, err := exec.Command("sh", append([]string{"scripts/gate.sh"}, args...)...).Output()
	return strings.TrimSpace(string(out)), err
}

func TestGateRacePartsCoverEveryPackageOnce(t *testing.T) {
	parts, err := gateScript(t, "parts")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]string{}
	for _, part := range strings.Fields(parts) {
		if !strings.HasPrefix(part, "race-") {
			continue
		}
		out, err := gateScript(t, "packages", part)
		if err != nil || out == "" {
			t.Fatalf("part %s lists no package: %q %v", part, out, err)
		}
		for _, p := range strings.Fields(out) {
			if other, twice := seen[p]; twice {
				t.Errorf("%s is in %s and in %s", p, other, part)
			}
			seen[p] = part
		}
	}
	every, err := exec.Command("go", "list", "./...").Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range strings.Fields(string(every)) {
		if seen[p] == "" {
			t.Errorf("%s is in no race part, so CI would not test it", p)
		}
	}
	if len(seen) != len(strings.Fields(string(every))) {
		t.Errorf("the race parts name %d packages, the module has %d", len(seen), len(strings.Fields(string(every))))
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
