package fleet_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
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

// #1048: a restored Go build cache holds test results too. Every `go test` a
// CI workflow runs — directly, through a script, or through a matrix command —
// must either compile only (`-c`), list (`-list`), or pass a positive
// `-count`, so a cached result can never be replayed as a run.
//
// gate.sh's test-running commands also keep the -race rule (#880); only its
// listing command is exempt from both.
func TestGateNeverReplaysATestResult(t *testing.T) {
	paths := []string{
		".github/workflows/ci.yml",
		".github/workflows/ci-macos.yml",
		".github/workflows/ci-cache.yml",
	}
	total := 0
	for _, path := range paths {
		wf := parseWorkflow(t, path)
		for _, id := range wf.order {
			job := wf.jobs[id]
			cmds, err := scanJobCommands(job, ".", map[string]bool{})
			if err != nil {
				t.Errorf("%s:%s: %v", path, id, err)
				continue
			}
			for _, c := range cmds {
				total++
				if !cmdHasNoReplay(c) {
					t.Errorf("%s:%s runs %q without a positive -count=..., -list or -c: a cached test result may be replayed", path, id, c.text)
				}
			}
		}
	}
	if total == 0 {
		t.Fatal("the CI workflows run no go test command at all; the scanner read nothing")
	}

	sh, err := os.ReadFile("scripts/gate.sh")
	if err != nil {
		t.Fatal(err)
	}
	gateCmds := scanCommands("scripts/gate.sh", string(sh))
	if len(gateCmds) == 0 {
		t.Fatal("scripts/gate.sh runs no test command")
	}
	for _, c := range gateCmds {
		if isListingOrCompile(c) {
			continue
		}
		if !hasExactArg(c, "-race") || !hasExactArg(c, "-count=1") {
			t.Errorf("gate.sh runs %q without -race and -count=1", c.text)
		}
	}
}

// ---- #1048: the workflow reader, the command scanner and the key rules ----
//
// The workflows are read with a small indentation-based YAML subset. It is
// enough for the shape these files use (job maps, step lists, inline and block
// strings, matrix include lists) and avoids pulling a YAML dependency into a
// stdlib-only module. A parse that finds no job fails the test that asks for
// one, so the reader cannot quietly see nothing.

type wfWorkflow struct {
	name  string
	raw   string
	jobs  map[string]*wfJob
	order []string
}

type wfJob struct {
	id     string
	runsOn string
	steps  []*wfStep
	matrix map[string][]string
	legs   []*wfLeg
}

type wfStep struct {
	name string
	uses string
	run  string
	with map[string]string
}

type wfLeg struct {
	label   string
	runner  string
	command string
	windows bool
}

var (
	scriptRefRe    = regexp.MustCompile(`(?:\./)?(scripts/[A-Za-z0-9._/-]+\.(?:sh|ps1))\b`)
	psGoTestRe     = regexp.MustCompile(`'go'\s+@\(([^)]*)\)`)
	ciCachePartRe  = regexp.MustCompile(`(?:^|\s)(?:\./)?scripts/ci-cache-part\.sh\s+(\$\{\{[^}]*\}\}|\S+)`)
	shellLeadWords = map[string]bool{
		"if": true, "!": true, "then": true, "elif": true, "else": true,
		"do": true, "while": true, "until": true, "{": true, "(": true,
		"time": true, "sudo": true, "env": true, "exec": true,
	}
)

func parseWorkflow(t *testing.T, path string) *wfWorkflow {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	wf := parseWorkflowText(string(b))
	if len(wf.order) == 0 {
		t.Fatalf("%s: the workflow reader found no job", path)
	}
	return wf
}

func parseWorkflowText(raw string) *wfWorkflow {
	wf := &wfWorkflow{raw: raw, jobs: map[string]*wfJob{}}
	lines := strings.Split(raw, "\n")
	for _, l := range lines {
		if lineIndent(l) == 0 && strings.HasPrefix(strings.TrimSpace(l), "name:") {
			wf.name = yamlQuiet(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(l), "name:")))
			break
		}
	}
	jobsIdx := -1
	for i, l := range lines {
		if lineIndent(l) == 0 && strings.TrimSpace(stripShellComment(l)) == "jobs:" {
			jobsIdx = i
			break
		}
	}
	if jobsIdx < 0 {
		return wf
	}
	jobIndent := -1
	for _, l := range lines[jobsIdx+1:] {
		if strings.TrimSpace(l) == "" || strings.HasPrefix(strings.TrimSpace(l), "#") {
			continue
		}
		jobIndent = lineIndent(l)
		break
	}
	if jobIndent <= 0 {
		return wf
	}
	for i := jobsIdx + 1; i < len(lines); {
		trim := strings.TrimSpace(lines[i])
		if trim == "" || strings.HasPrefix(trim, "#") {
			i++
			continue
		}
		if lineIndent(lines[i]) <= 0 {
			break // a top-level key after jobs
		}
		if lineIndent(lines[i]) != jobIndent || !strings.HasSuffix(trim, ":") {
			i++
			continue
		}
		id := strings.TrimSpace(strings.TrimSuffix(trim, ":"))
		n := i + 1
		for n < len(lines) {
			nt := strings.TrimSpace(lines[n])
			if nt == "" || strings.HasPrefix(nt, "#") {
				n++
				continue
			}
			if lineIndent(lines[n]) <= jobIndent {
				break
			}
			n++
		}
		job := parseJob(lines, i, n, jobIndent)
		wf.jobs[id] = job
		wf.order = append(wf.order, id)
		i = n
	}
	return wf
}

func parseJob(lines []string, start, end, base int) *wfJob {
	j := &wfJob{
		id:     strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(lines[start]), ":")),
		matrix: map[string][]string{},
	}
	fieldIndent := -1
	for i := start + 1; i < end; i++ {
		tl := strings.TrimSpace(lines[i])
		if tl == "" || strings.HasPrefix(tl, "#") {
			continue
		}
		fieldIndent = lineIndent(lines[i])
		break
	}
	if fieldIndent <= base {
		return j
	}
	for i := start + 1; i < end; {
		l := lines[i]
		trim := strings.TrimSpace(l)
		if trim == "" || strings.HasPrefix(trim, "#") || lineIndent(l) != fieldIndent {
			i++
			continue
		}
		key, val, ok := splitYAMLField(trim)
		if !ok {
			i++
			continue
		}
		switch key {
		case "runs-on":
			j.runsOn = val
			i++
		case "steps", "strategy":
			n := i + 1
			for n < end {
				nt := strings.TrimSpace(lines[n])
				if nt == "" || strings.HasPrefix(nt, "#") {
					n++
					continue
				}
				if lineIndent(lines[n]) <= fieldIndent {
					break
				}
				n++
			}
			if key == "steps" {
				j.steps = parseSteps(lines, i, n, fieldIndent)
			} else {
				parseStrategy(lines, i, n, fieldIndent, j)
			}
			i = n
		default:
			i++
		}
	}
	return j
}

func parseSteps(lines []string, start, end, stepsIndent int) []*wfStep {
	itemIndent := -1
	for i := start + 1; i < end; i++ {
		tl := strings.TrimSpace(lines[i])
		if tl == "" || strings.HasPrefix(tl, "#") {
			continue
		}
		if lineIndent(lines[i]) > stepsIndent {
			itemIndent = lineIndent(lines[i])
		}
		break
	}
	if itemIndent < 0 {
		return nil
	}
	var steps []*wfStep
	for i := start + 1; i < end; {
		tl := strings.TrimSpace(lines[i])
		if tl == "" || strings.HasPrefix(tl, "#") {
			i++
			continue
		}
		if lineIndent(lines[i]) != itemIndent || !strings.HasPrefix(tl, "-") {
			i++
			continue
		}
		n := i + 1
		for n < end {
			nt := strings.TrimSpace(lines[n])
			if nt == "" || strings.HasPrefix(nt, "#") {
				n++
				continue
			}
			if lineIndent(lines[n]) <= itemIndent {
				break
			}
			n++
		}
		steps = append(steps, parseStep(lines, i, n, itemIndent))
		i = n
	}
	return steps
}

func parseStep(lines []string, start, end, itemIndent int) *wfStep {
	st := &wfStep{with: map[string]string{}}
	first := lines[start]
	if idx := strings.Index(first, "-"); idx >= 0 {
		first = first[:idx] + " " + first[idx+1:]
	}
	src := append([]string{first}, lines[start+1:end]...)
	fieldIndent := itemIndent + 2
	for i := 0; i < len(src); {
		l := src[i]
		tl := strings.TrimSpace(l)
		if tl == "" || strings.HasPrefix(tl, "#") || lineIndent(l) != fieldIndent {
			i++
			continue
		}
		key, val, ok := splitYAMLField(tl)
		if !ok {
			i++
			continue
		}
		if val == "|" || val == "|-" || val == ">" {
			val, i = readBlockScalar(src, i, fieldIndent)
		} else {
			i++
		}
		switch key {
		case "name":
			st.name = yamlQuiet(val)
		case "uses":
			st.uses = yamlQuiet(val)
		case "run":
			st.run = val
		case "with":
			n := i
			childIndent := -1
			for n < len(src) {
				ct := strings.TrimSpace(src[n])
				if ct == "" || strings.HasPrefix(ct, "#") {
					n++
					continue
				}
				ind := lineIndent(src[n])
				if ind <= fieldIndent {
					break
				}
				if childIndent < 0 {
					childIndent = ind
				}
				if ind != childIndent {
					n++
					continue
				}
				k, v, ok := splitYAMLField(ct)
				if !ok {
					n++
					continue
				}
				if v == "|" || v == "|-" || v == ">" {
					v, n = readBlockScalar(src, n, childIndent)
				} else {
					n++
				}
				st.with[k] = yamlQuiet(v)
			}
			i = n
		}
	}
	return st
}

func parseStrategy(lines []string, start, end, strategyIndent int, job *wfJob) {
	matrixIdx := -1
	for i := start + 1; i < end; i++ {
		if lineIndent(lines[i]) <= strategyIndent {
			continue
		}
		if strings.HasPrefix(strings.TrimSpace(lines[i]), "matrix:") {
			matrixIdx = i
			break
		}
	}
	if matrixIdx < 0 {
		return
	}
	matrixIndent := lineIndent(lines[matrixIdx])
	matrixEnd := end
	for i := matrixIdx + 1; i < end; i++ {
		tl := strings.TrimSpace(lines[i])
		if tl == "" || strings.HasPrefix(tl, "#") {
			continue
		}
		if lineIndent(lines[i]) <= matrixIndent {
			matrixEnd = i
			break
		}
	}
	childIndent := -1
	for i := matrixIdx + 1; i < matrixEnd; i++ {
		tl := strings.TrimSpace(lines[i])
		if tl == "" || strings.HasPrefix(tl, "#") {
			continue
		}
		childIndent = lineIndent(lines[i])
		break
	}
	if childIndent < 0 {
		return
	}
	for i := matrixIdx + 1; i < matrixEnd; {
		l := lines[i]
		tl := strings.TrimSpace(l)
		if tl == "" || strings.HasPrefix(tl, "#") || lineIndent(l) != childIndent {
			i++
			continue
		}
		key, val, ok := splitYAMLField(tl)
		if !ok {
			i++
			continue
		}
		if key == "include" {
			job.legs = parseLegs(lines, i, matrixEnd, childIndent)
			n := i + 1
			for n < matrixEnd {
				nt := strings.TrimSpace(lines[n])
				if nt == "" || strings.HasPrefix(nt, "#") {
					n++
					continue
				}
				if lineIndent(lines[n]) <= childIndent {
					break
				}
				n++
			}
			i = n
			continue
		}
		job.matrix[key] = parseInlineList(val)
		i++
	}
}

func parseLegs(lines []string, start, end, includeIndent int) []*wfLeg {
	itemIndent := -1
	for i := start + 1; i < end; i++ {
		tl := strings.TrimSpace(lines[i])
		if tl == "" || strings.HasPrefix(tl, "#") {
			continue
		}
		if lineIndent(lines[i]) > includeIndent {
			itemIndent = lineIndent(lines[i])
		}
		break
	}
	if itemIndent < 0 {
		return nil
	}
	var legs []*wfLeg
	for i := start + 1; i < end; {
		tl := strings.TrimSpace(lines[i])
		if tl == "" || strings.HasPrefix(tl, "#") {
			i++
			continue
		}
		if lineIndent(lines[i]) != itemIndent || !strings.HasPrefix(tl, "-") {
			i++
			continue
		}
		n := i + 1
		for n < end {
			nt := strings.TrimSpace(lines[n])
			if nt == "" || strings.HasPrefix(nt, "#") {
				n++
				continue
			}
			if lineIndent(lines[n]) <= itemIndent {
				break
			}
			n++
		}
		first := lines[i]
		if idx := strings.Index(first, "-"); idx >= 0 {
			first = first[:idx] + " " + first[idx+1:]
		}
		src := append([]string{first}, lines[i+1:n]...)
		fields := parseSimpleFields(src, itemIndent+2)
		legs = append(legs, &wfLeg{
			label:   yamlQuiet(fields["label"]),
			runner:  yamlQuiet(fields["runner"]),
			command: fields["command"],
			windows: yamlQuiet(fields["windows"]) == "true",
		})
		i = n
	}
	return legs
}

func parseSimpleFields(src []string, fieldIndent int) map[string]string {
	out := map[string]string{}
	for i := 0; i < len(src); {
		l := src[i]
		tl := strings.TrimSpace(l)
		if tl == "" || strings.HasPrefix(tl, "#") || lineIndent(l) != fieldIndent {
			i++
			continue
		}
		key, val, ok := splitYAMLField(tl)
		if !ok {
			i++
			continue
		}
		if val == "|" || val == "|-" || val == ">" {
			val, i = readBlockScalar(src, i, fieldIndent)
		} else {
			i++
		}
		out[key] = val
	}
	return out
}

func readBlockScalar(src []string, start, fieldIndent int) (string, int) {
	n := start + 1
	blockIndent := -1
	var body []string
	for n < len(src) {
		bt := strings.TrimSpace(src[n])
		if bt == "" {
			n++
			continue
		}
		ind := lineIndent(src[n])
		if ind <= fieldIndent {
			break
		}
		if blockIndent < 0 {
			blockIndent = ind
		}
		body = append(body, strings.TrimPrefix(src[n], strings.Repeat(" ", blockIndent)))
		n++
	}
	return strings.Join(body, "\n"), n
}

func parseInlineList(v string) []string {
	v = strings.TrimSpace(v)
	if !strings.HasPrefix(v, "[") || !strings.HasSuffix(v, "]") {
		return nil
	}
	v = strings.TrimSpace(v[1 : len(v)-1])
	if v == "" {
		return nil
	}
	items := strings.Split(v, ",")
	out := make([]string, 0, len(items))
	for _, item := range items {
		out = append(out, yamlQuiet(strings.TrimSpace(item)))
	}
	return out
}

func splitYAMLField(s string) (string, string, bool) {
	for i := 0; i < len(s); i++ {
		if s[i] == ':' && (i+1 == len(s) || s[i+1] == ' ') {
			return strings.TrimSpace(s[:i]), strings.TrimSpace(s[i+1:]), true
		}
	}
	return "", "", false
}

func yamlQuiet(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		return s[1 : len(s)-1]
	}
	return s
}

func lineIndent(s string) int {
	n := 0
	for n < len(s) && s[n] == ' ' {
		n++
	}
	return n
}

// ---- shell and PowerShell command scanning ----

type goTestCmd struct {
	where string
	text  string
	args  []string
}

// shellLines returns one logical line at a time: block comments and whole-line
// comments dropped, PowerShell's Say/echo skipped, and backslash continuations
// joined.
func shellLines(script string) []string {
	var out []string
	pending := ""
	inBlock := false
	for _, rawLine := range strings.Split(script, "\n") {
		line := strings.TrimSpace(rawLine)
		if inBlock {
			if strings.Contains(line, "#>") {
				inBlock = false
			}
			continue
		}
		if strings.HasPrefix(line, "<#") {
			inBlock = true
			continue
		}
		if pending == "" {
			if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "echo ") || line == "echo" || strings.HasPrefix(line, "Say ") {
				continue
			}
		}
		if strings.HasSuffix(line, "\\") {
			pending += strings.TrimSuffix(line, "\\") + " "
			continue
		}
		if pending != "" {
			line = pending + line
			pending = ""
		}
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "echo ") || strings.HasPrefix(line, "Say ") {
			continue
		}
		out = append(out, line)
	}
	if strings.TrimSpace(pending) != "" {
		out = append(out, pending)
	}
	return out
}

func stripShellComment(s string) string {
	inS, inD := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\\' && !inS && i+1 < len(s):
			i++
		case c == '\'' && !inD:
			inS = !inS
		case c == '"' && !inS:
			inD = !inD
		case c == '#' && !inS && !inD && (i == 0 || s[i-1] == ' ' || s[i-1] == '\t'):
			return s[:i]
		}
	}
	return s
}

// extractSubstitutions returns the line with each `$(...)` replaced by a
// placeholder and the inner texts separately, so the outer command keeps its
// flags after the substitution while the inner command is scanned as one too.
func extractSubstitutions(s string) (string, []string) {
	var outer strings.Builder
	var inner []string
	inS, inD := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\\' && !inS && i+1 < len(s) {
			outer.WriteByte(c)
			i++
			outer.WriteByte(s[i])
			continue
		}
		if c == '\'' && !inD {
			inS = !inS
			outer.WriteByte(c)
			continue
		}
		if c == '"' && !inS {
			inD = !inD
			outer.WriteByte(c)
			continue
		}
		if c == '$' && i+1 < len(s) && s[i+1] == '(' && !inS {
			j := i + 2
			depth := 1
			var sub strings.Builder
			subS, subD := false, false
			for j < len(s) && depth > 0 {
				ch := s[j]
				if ch == '\\' && !subS && j+1 < len(s) {
					sub.WriteByte(ch)
					j++
					sub.WriteByte(s[j])
					j++
					continue
				}
				if ch == '\'' && !subD {
					subS = !subS
					sub.WriteByte(ch)
					j++
					continue
				}
				if ch == '"' && !subS {
					subD = !subD
					sub.WriteByte(ch)
					j++
					continue
				}
				if !subS && !subD {
					if ch == '(' {
						depth++
						sub.WriteByte(ch)
						j++
						continue
					}
					if ch == ')' {
						depth--
						if depth == 0 {
							j++
							break
						}
						sub.WriteByte(ch)
						j++
						continue
					}
				}
				sub.WriteByte(ch)
				j++
			}
			inner = append(inner, sub.String())
			outer.WriteString(" __subst__ ")
			i = j - 1
			continue
		}
		outer.WriteByte(c)
	}
	return outer.String(), inner
}

func splitCommands(line string) []string {
	line = stripShellComment(line)
	var out []string
	var cur strings.Builder
	inS, inD := false, false
	flush := func() {
		if s := strings.TrimSpace(cur.String()); s != "" {
			out = append(out, s)
		}
		cur.Reset()
	}
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case c == '\\' && !inS && i+1 < len(line):
			cur.WriteByte(c)
			i++
			cur.WriteByte(line[i])
			continue
		case c == '\'' && !inD:
			inS = !inS
			cur.WriteByte(c)
			continue
		case c == '"' && !inS:
			inD = !inD
			cur.WriteByte(c)
			continue
		}
		if !inS && !inD {
			if c == ';' {
				flush()
				continue
			}
			if c == '&' && i+1 < len(line) && line[i+1] == '&' {
				flush()
				i++
				continue
			}
			if c == '|' && i+1 < len(line) && line[i+1] == '|' {
				flush()
				i++
				continue
			}
			if c == '|' {
				flush()
				continue
			}
			if c == '&' && (i == 0 || line[i-1] != '>') {
				flush()
				continue
			}
		}
		cur.WriteByte(c)
	}
	flush()
	return out
}

func shellTokens(s string) []string {
	var out []string
	var cur strings.Builder
	inS, inD, has := false, false, false
	flush := func() {
		if has {
			out = append(out, cur.String())
			cur.Reset()
			has = false
		}
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\\' && !inS && i+1 < len(s):
			i++
			cur.WriteByte(s[i])
			has = true
		case c == '\'' && !inD:
			inS = !inS
			has = true
		case c == '"' && !inS:
			inD = !inD
			has = true
		case (c == ' ' || c == '\t') && !inS && !inD:
			flush()
		default:
			cur.WriteByte(c)
			has = true
		}
	}
	flush()
	return out
}

func isEnvAssign(t string) bool {
	i := strings.IndexByte(t, '=')
	if i <= 0 {
		return false
	}
	for k := 0; k < i; k++ {
		c := t[k]
		ok := c == '_' || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (k > 0 && c >= '0' && c <= '9')
		if !ok {
			return false
		}
	}
	return true
}

func normalizeCommand(cmd string) []string {
	toks := shellTokens(cmd)
	for len(toks) > 0 {
		t := toks[0]
		if shellLeadWords[t] || strings.HasPrefix(t, "#") || isEnvAssign(t) {
			toks = toks[1:]
			continue
		}
		if strings.HasPrefix(t, "(") && len(t) > 1 {
			toks[0] = strings.TrimLeft(t, "(")
			continue
		}
		break
	}
	return toks
}

func splitPSArgs(s string) []string {
	var out []string
	var cur strings.Builder
	inS, inD, has := false, false, false
	flush := func() {
		if has {
			out = append(out, strings.TrimSpace(cur.String()))
			cur.Reset()
			has = false
		}
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\'' && !inD:
			inS = !inS
			has = true
		case c == '"' && !inS:
			inD = !inD
			has = true
		case c == ',' && !inS && !inD:
			flush()
		case (c == ' ' || c == '\t') && !inS && !inD:
			if cur.Len() > 0 {
				cur.WriteByte(c)
			}
		default:
			cur.WriteByte(c)
			has = true
		}
	}
	flush()
	return out
}

func scanCommands(where, text string) []goTestCmd {
	var out []goTestCmd
	var scanLine func(line string)
	scanLine = func(line string) {
		for _, m := range psGoTestRe.FindAllStringSubmatch(line, -1) {
			args := splitPSArgs(m[1])
			if len(args) > 0 && args[0] == "test" {
				out = append(out, goTestCmd{where: where, text: line, args: args[1:]})
			}
		}
		outer, inner := extractSubstitutions(line)
		for _, seg := range splitCommands(outer) {
			toks := normalizeCommand(seg)
			if len(toks) >= 2 && toks[0] == "go" && toks[1] == "test" {
				out = append(out, goTestCmd{where: where, text: seg, args: toks[2:]})
			}
		}
		for _, sub := range inner {
			scanLine(sub)
		}
	}
	for _, line := range shellLines(text) {
		scanLine(line)
	}
	return out
}

func cmdHasNoReplay(c goTestCmd) bool {
	for i := 0; i < len(c.args); i++ {
		a := c.args[i]
		switch {
		case a == "-list" || a == "--list" || strings.HasPrefix(a, "-list=") || strings.HasPrefix(a, "--list="):
			return true
		case a == "-c":
			return true
		case strings.HasPrefix(a, "-count=") || strings.HasPrefix(a, "--count="):
			if positiveInt(a[strings.IndexByte(a, '=')+1:]) {
				return true
			}
		case (a == "-count" || a == "--count") && i+1 < len(c.args):
			if positiveInt(c.args[i+1]) {
				return true
			}
		}
	}
	return false
}

func positiveInt(s string) bool {
	n, err := strconv.Atoi(strings.Trim(s, `"'`))
	return err == nil && n > 0
}

func isListingOrCompile(c goTestCmd) bool {
	return cmdHasFlag(c, "-list") || cmdHasFlag(c, "--list") || cmdHasFlag(c, "-c")
}

func cmdHasFlag(c goTestCmd, flag string) bool {
	for _, a := range c.args {
		if a == flag || strings.HasPrefix(a, flag+"=") {
			return true
		}
	}
	return false
}

func hasExactArg(c goTestCmd, want string) bool {
	for _, a := range c.args {
		if a == want {
			return true
		}
	}
	return false
}

func scriptRefs(text string) []string {
	var out []string
	seen := map[string]bool{}
	for _, line := range shellLines(text) {
		line = stripShellComment(line)
		for _, m := range scriptRefRe.FindAllStringSubmatch(line, -1) {
			if !seen[m[1]] {
				seen[m[1]] = true
				out = append(out, m[1])
			}
		}
	}
	return out
}

func scanTextCommands(where, text, dir string, seen map[string]bool) ([]goTestCmd, error) {
	var out []goTestCmd
	var follow func(w, t string) error
	follow = func(w, t string) error {
		out = append(out, scanCommands(w, t)...)
		for _, ref := range scriptRefs(t) {
			if seen[ref] {
				continue
			}
			seen[ref] = true
			b, err := os.ReadFile(filepath.Join(dir, ref))
			if err != nil {
				return fmt.Errorf("%s names %s: %w", w, ref, err)
			}
			if err := follow(ref, string(b)); err != nil {
				return err
			}
		}
		return nil
	}
	if err := follow(where, text); err != nil {
		return out, err
	}
	return out, nil
}

func scanJobCommands(job *wfJob, dir string, seen map[string]bool) ([]goTestCmd, error) {
	var out []goTestCmd
	for _, st := range job.steps {
		if st.run == "" {
			continue
		}
		cmds, err := scanTextCommands(job.id, st.run, dir, seen)
		out = append(out, cmds...)
		if err != nil {
			return out, err
		}
	}
	for _, leg := range job.legs {
		if leg.command == "" {
			continue
		}
		cmds, err := scanTextCommands(job.id, leg.command, dir, seen)
		out = append(out, cmds...)
		if err != nil {
			return out, err
		}
	}
	return out, nil
}

func cmdPackages(c goTestCmd) []string {
	var out []string
	seen := map[string]bool{}
	for _, a := range c.args {
		a = strings.Trim(a, `"'`)
		if !strings.HasPrefix(a, "./internal/") && !strings.HasPrefix(a, "./e2e/") {
			continue
		}
		if strings.ContainsAny(a, "$*\\") || seen[a] {
			continue
		}
		seen[a] = true
		out = append(out, a)
	}
	return out
}

// ---- cache key and fill validation (#1048) ----

type cacheRules struct {
	parts     []string
	normalize func(label string) string
}

func isSetupGo(st *wfStep) bool {
	return strings.HasPrefix(st.uses, "actions/setup-go")
}

func cacheDisabled(st *wfStep) bool {
	return yamlQuiet(st.with["cache"]) == "false"
}

func hasKeyFiles(st *wfStep) bool {
	var hasGoMod, hasPart bool
	for _, line := range strings.Split(st.with["cache-dependency-path"], "\n") {
		switch strings.TrimSpace(line) {
		case "go.mod":
			hasGoMod = true
		case ".gocache-part":
			hasPart = true
		}
	}
	return hasGoMod && hasPart
}

func stampArg(st *wfStep) (string, bool) {
	m := ciCachePartRe.FindStringSubmatch(st.run)
	if m == nil {
		return "", false
	}
	return strings.TrimSpace(m[1]), true
}

func normalizedLabel(r cacheRules, label string) string {
	if r.normalize == nil {
		return label
	}
	return r.normalize(label)
}

func validateCachedJobs(ci, mac, cache *wfWorkflow, r cacheRules) []string {
	return validateCachedJobsWith(ci, mac, cache, r)
}

func validateCachedJobsWith(ci, mac, cache *wfWorkflow, r cacheRules) []string {
	var errs []string
	add := func(format string, a ...any) { errs = append(errs, fmt.Sprintf(format, a...)) }

	if cache.name != "CI cache" {
		add("ci-cache.yml: workflow name is %q, want %q", cache.name, "CI cache")
	}
	fill := cache.jobs["fill"]
	if fill == nil {
		add("ci-cache.yml: no fill job")
		return errs
	}
	legs := map[string]*wfLeg{}
	for _, leg := range fill.legs {
		if leg.label == "" || leg.runner == "" || leg.command == "" {
			add("ci-cache.yml: a fill leg has an empty label, runner or command")
			continue
		}
		if _, dup := legs[leg.label]; dup {
			add("ci-cache.yml: two fill legs share label %q", leg.label)
		}
		legs[leg.label] = leg
		if got := normalizedLabel(r, leg.label); got != leg.label {
			add("ci-cache.yml: fill leg label %q is not in normalized form (%q); its stamp would not match what the source job writes", leg.label, got)
		}
		switch leg.runner {
		case "ubuntu-latest", "windows-latest", "sandbox":
		default:
			add("ci-cache.yml: fill leg %q runs on unknown runner %q", leg.label, leg.runner)
		}
	}
	if len(fill.legs) == 0 {
		add("ci-cache.yml: fill job has no matrix include legs")
	}
	if !strings.Contains(fill.runsOn, "matrix.runner") {
		add("ci-cache.yml: fill job runs-on %q does not select matrix.runner", fill.runsOn)
	}
	hasSandbox := false
	for _, leg := range fill.legs {
		if leg.runner == "sandbox" {
			hasSandbox = true
		}
	}
	if hasSandbox && !strings.Contains(fill.runsOn, "vars.MUSTER_LINUX_SANDBOX_RUNNER") {
		add("ci-cache.yml: a sandbox fill leg exists but runs-on %q does not use vars.MUSTER_LINUX_SANDBOX_RUNNER", fill.runsOn)
	}
	{
		setupCount, stampCount := 0, 0
		stamped := false
		for _, st := range fill.steps {
			if arg, ok := stampArg(st); ok {
				stampCount++
				if !strings.Contains(arg, "matrix.label") {
					add("ci-cache.yml fill: cache stamp writes %q, want the leg label from matrix.label", arg)
				}
				stamped = true
				continue
			}
			if !isSetupGo(st) {
				continue
			}
			setupCount++
			if !hasKeyFiles(st) {
				add("ci-cache.yml fill: setup-go is not keyed on go.mod and .gocache-part")
			}
			if !stamped {
				add("ci-cache.yml fill: setup-go has no cache stamp before it")
			}
		}
		if setupCount == 0 {
			add("ci-cache.yml fill: no setup-go step")
		}
		if stampCount == 0 {
			add("ci-cache.yml fill: no cache stamp step")
		}
	}

	type jobCheck struct {
		path  string
		id    string
		job   *wfJob
		label string
	}
	var checks []jobCheck
	owners := map[string]string{}
	process := func(wf *wfWorkflow, path string, needsLeg bool) {
		for _, id := range wf.order {
			job := wf.jobs[id]
			hasSetup := false
			for _, st := range job.steps {
				if isSetupGo(st) {
					hasSetup = true
					break
				}
			}
			if !hasSetup {
				continue
			}
			parts := job.matrix["part"]
			matrixJob := len(parts) > 0
			var labels []string
			if matrixJob {
				if !slices.Equal(parts, r.parts) {
					add("%s: %s runs matrix parts %v, but the gate has parts %v", path, id, parts, r.parts)
				}
				for _, p := range parts {
					labels = append(labels, normalizedLabel(r, p))
				}
			} else {
				labels = []string{normalizedLabel(r, id)}
			}
			uniq := map[string]bool{}
			var labelsUniq []string
			for _, l := range labels {
				if !uniq[l] {
					uniq[l] = true
					labelsUniq = append(labelsUniq, l)
				}
			}
			labels = labelsUniq

			keyedAny := false
			stampCount := 0
			stamped := false
			for _, st := range job.steps {
				if arg, ok := stampArg(st); ok {
					stampCount++
					stamped = true
					if matrixJob {
						if !strings.Contains(arg, "matrix.part") {
							add("%s:%s: cache stamp writes %q, want matrix.part", path, id, arg)
						}
					} else if arg != id {
						add("%s:%s: cache stamp writes %q, want the job id %q", path, id, arg, id)
					}
					continue
				}
				if !isSetupGo(st) {
					continue
				}
				if cacheDisabled(st) {
					continue
				}
				keyedAny = true
				if !hasKeyFiles(st) {
					add("%s:%s: setup-go is not keyed on go.mod and .gocache-part", path, id)
				}
				if !stamped {
					add("%s:%s: setup-go has no cache stamp before it", path, id)
				}
			}
			if !keyedAny {
				continue
			}
			if stampCount == 0 {
				add("%s:%s: no cache stamp step", path, id)
			} else if stampCount > 1 {
				add("%s:%s: %d cache stamp steps; the key must be stamped once", path, id, stampCount)
			}
			for _, label := range labels {
				owner := path + ":" + id
				if prev, ok := owners[label]; ok && prev != owner {
					add("%s and %s share cache label %q; one cache cannot hold two jobs' compiles", prev, owner, label)
				} else {
					owners[label] = owner
				}
				if needsLeg {
					checks = append(checks, jobCheck{path: path, id: id, job: job, label: label})
				}
			}
		}
	}
	process(ci, "ci.yml", true)
	process(mac, "ci-macos.yml", false)

	for _, ck := range checks {
		leg := legs[ck.label]
		if leg == nil {
			add("%s:%s has no leg in ci-cache.yml filling cache label %q", ck.path, ck.id, ck.label)
			continue
		}
		if leg.runner == "sandbox" {
			if !strings.Contains(ck.job.runsOn, "vars.MUSTER_LINUX_SANDBOX_RUNNER") {
				add("%s:%s runs on %q, but its fill leg %q runs on sandbox (vars.MUSTER_LINUX_SANDBOX_RUNNER)", ck.path, ck.id, ck.job.runsOn, ck.label)
			}
		} else if ck.job.runsOn != leg.runner {
			add("%s:%s runs on %q, but its fill leg %q runs on %q", ck.path, ck.id, ck.job.runsOn, ck.label, leg.runner)
		}
		srcCmds, err := scanJobCommands(ck.job, ".", map[string]bool{})
		if err != nil {
			add("%s:%s: %v", ck.path, ck.id, err)
			continue
		}
		legCmds, err := scanTextCommands(ck.label, leg.command, ".", map[string]bool{})
		if err != nil {
			add("ci-cache.yml: fill leg %q: %v", ck.label, err)
			continue
		}
		legPkgs := map[string]bool{}
		for _, c := range legCmds {
			for _, p := range cmdPackages(c) {
				legPkgs[p] = true
			}
		}
		for _, c := range srcCmds {
			for _, p := range cmdPackages(c) {
				if !legPkgs[p] {
					add("%s:%s tests %s, but fill leg %q does not compile package %s", ck.path, ck.id, p, ck.label, p)
				}
			}
		}
	}
	return errs
}

func normalizedCacheLabel(t *testing.T, script, label string) string {
	t.Helper()
	dir := t.TempDir()
	cmd := exec.Command("sh", script, label)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ci-cache-part.sh %s: %v\n%s", label, err, out)
	}
	b, err := os.ReadFile(filepath.Join(dir, ".gocache-part"))
	if err != nil {
		t.Fatal(err)
	}
	fields := strings.Fields(string(b))
	if len(fields) != 2 {
		t.Fatalf(".gocache-part = %q, want '<label> <date>'", string(b))
	}
	if _, err := time.Parse("2006-01-02", fields[1]); err != nil {
		t.Fatalf(".gocache-part date %q is not YYYY-MM-DD: %v", fields[1], err)
	}
	return fields[0]
}

func TestCachedGoStepsAreKeyedAndFilled(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("scripts/ci-cache-part.sh is run under sh; the Unix jobs are keyed here")
	}
	ci := parseWorkflow(t, ".github/workflows/ci.yml")
	mac := parseWorkflow(t, ".github/workflows/ci-macos.yml")
	cache := parseWorkflow(t, ".github/workflows/ci-cache.yml")
	parts, err := gateScript(t, "parts")
	if err != nil {
		t.Fatal(err)
	}
	script, err := filepath.Abs("scripts/ci-cache-part.sh")
	if err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat("scripts/ci-cache-part.sh")
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode()&0o111 == 0 {
		t.Error("scripts/ci-cache-part.sh is not executable; CI runs ./scripts/ci-cache-part.sh")
	}
	cached := map[string]string{}
	rules := cacheRules{
		parts: strings.Fields(parts),
		normalize: func(label string) string {
			if v, ok := cached[label]; ok {
				return v
			}
			v := normalizedCacheLabel(t, script, label)
			cached[label] = v
			return v
		},
	}
	for _, msg := range validateCachedJobsWith(ci, mac, cache, rules) {
		t.Error(msg)
	}
	project, err := os.ReadFile(".github/project.yml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(project), `ship-ignore-workflows: ["CI macOS", "CI cache"]`) {
		t.Error(`project.yml must set "CI cache" aside for the ship gate; it verifies nothing (#1048)`)
	}
}

// ---- #1048 guard tests over synthetic inputs ----

func TestGoTestCommandScanner(t *testing.T) {
	mustPass := []string{
		`go test -count=1 ./internal/foo`,
		`go test -race -count=1 ./internal/foo`,
		`go test -count=50 ./internal/foo`,
		`go test "$@" -list '^Test' ./internal/foo`,
		`go test -c -o /tmp/x ./internal/drivers/opencode`,
		`Run 'go' @('test', '-c', '-o', $fake, './internal/drivers/opencode')`,
		`FLEET_TMUX_INTEGRATION=1 go test ./internal/foo -count=1`,
		"go test -race -count=1 \\\n  ./internal/foo",
		`if ! go test -race -count=1 -run '^$' ./internal/procgroup >/dev/null 2>&1; then`,
		`_listed="$(go test "$@" -list '^Test' "$slow")" || return 1`,
		`go test -count 1 ./internal/foo`,
	}
	for _, line := range mustPass {
		cmds := scanCommands("case", line)
		if len(cmds) == 0 {
			t.Errorf("scanner found no go test in %q", line)
			continue
		}
		for _, c := range cmds {
			if !cmdHasNoReplay(c) {
				t.Errorf("cmdHasNoReplay(%q) = false, want true", line)
			}
		}
	}

	mustFail := []string{
		`go test ./internal/foo`,
		`go test -race ./internal/foo`,
		`go test -count=0 ./internal/foo`,
		`go test --count=-1 ./internal/foo`,
		`FLEET_TMUX_INTEGRATION=1 go test ./internal/foo -race`,
		`Run 'go' @('test', '-o', 'x', './internal/drivers/opencode')`,
	}
	for _, line := range mustFail {
		cmds := scanCommands("case", line)
		if len(cmds) == 0 {
			t.Errorf("scanner found no go test in %q", line)
			continue
		}
		for _, c := range cmds {
			if cmdHasNoReplay(c) {
				t.Errorf("cmdHasNoReplay(%q) = true, want false", line)
			}
		}
	}

	silent := []string{
		`# go test ./internal/foo`,
		`echo "go test ./internal/foo"`,
		`Say 'go test -c ./internal/foo'`,
		"<#\n  go test -c ./internal/foo\n  run.go(1, 2)\n#>",
	}
	for _, line := range silent {
		if cmds := scanCommands("case", line); len(cmds) != 0 {
			t.Errorf("scanner read a command from %q: %v", line, cmds)
		}
	}

	// A script name that only starts with `.sh` is not a script reference:
	// `scripts/opencode-releases.sha256` is a checksum file.
	if refs := scriptRefs(`scripts/fetch-opencode.sh | scripts/opencode-releases.sha256) return 0 ;;`); !slices.Equal(refs, []string{"scripts/fetch-opencode.sh"}) {
		t.Errorf("scriptRefs = %v, want only scripts/fetch-opencode.sh", refs)
	}
}

func TestCacheKeyRulesOnSyntheticWorkflows(t *testing.T) {
	const guardCI = `name: CI
jobs:
  go:
    runs-on: ubuntu-latest
    strategy:
      fail-fast: false
      matrix:
        part: [checks]
    steps:
      - uses: actions/checkout@v4
      - name: Name this part's Go cache
        run: ./scripts/ci-cache-part.sh ${{ matrix.part }}
      - uses: actions/setup-go@v5
        with:
          go-version-file: go.mod
          cache-dependency-path: |
            go.mod
            .gocache-part
      - name: test
        run: go test -count=1 ./internal/foo
`
	const guardMAC = `name: CI macOS
jobs:
  service-macos:
    runs-on: macos-latest
    steps:
      - uses: actions/checkout@v4
      - name: Name this job's Go cache
        run: ./scripts/ci-cache-part.sh service-macos
      - uses: actions/setup-go@v5
        with:
          go-version-file: go.mod
          cache-dependency-path: |
            go.mod
            .gocache-part
      - name: test
        run: go test -count=1 ./internal/foo
`
	const guardCache = `name: CI cache
jobs:
  fill:
    runs-on: ${{ matrix.runner == 'sandbox' && (vars.MUSTER_LINUX_SANDBOX_RUNNER || 'ubuntu-latest') || matrix.runner }}
    strategy:
      fail-fast: false
      matrix:
        include:
          - label: checks
            runner: ubuntu-latest
            command: go test -count=1 ./internal/foo
    steps:
      - uses: actions/checkout@v4
      - name: Stamp
        run: ./scripts/ci-cache-part.sh ${{ matrix.label }}
      - uses: actions/setup-go@v5
        with:
          go-version-file: go.mod
          cache-dependency-path: |
            go.mod
            .gocache-part
`
	normalize := func(s string) string {
		if strings.HasPrefix(s, "race-tmux-") {
			return "race-tmux"
		}
		return s
	}
	validate := func(ci, mac, cache string) []string {
		return validateCachedJobs(
			parseWorkflowText(ci),
			parseWorkflowText(mac),
			parseWorkflowText(cache),
			cacheRules{parts: []string{"checks"}, normalize: normalize},
		)
	}
	if errs := validate(guardCI, guardMAC, guardCache); len(errs) != 0 {
		t.Fatalf("the base synthetic workflows should pass, got %v", errs)
	}

	const ciStamp = "      - name: Name this part's Go cache\n        run: ./scripts/ci-cache-part.sh ${{ matrix.part }}\n"
	removeCIPartKey := func(ci string) string {
		return strings.Replace(ci, "          cache-dependency-path: |\n            go.mod\n            .gocache-part\n", "          cache-dependency-path: go.mod\n", 1)
	}
	moveStampAfterSetup := func(ci string) string {
		ci = strings.Replace(ci, ciStamp, "", 1)
		marker := "            .gocache-part\n"
		return strings.Replace(ci, marker, marker+ciStamp, 1)
	}
	const cacheLeg = "          - label: checks\n            runner: ubuntu-latest\n            command: go test -count=1 ./internal/foo\n"

	cases := []struct {
		name   string
		mutate func(ci, mac, cache string) (string, string, string)
		want   string
	}{
		{
			name: "stamp placed after setup-go",
			mutate: func(ci, mac, cache string) (string, string, string) {
				return moveStampAfterSetup(ci), mac, cache
			},
			want: "before it",
		},
		{
			name: "stamp missing entirely",
			mutate: func(ci, mac, cache string) (string, string, string) {
				return strings.Replace(ci, ciStamp, "", 1), mac, cache
			},
			want: "before it",
		},
		{
			name: "setup-go key files miss .gocache-part",
			mutate: func(ci, mac, cache string) (string, string, string) {
				return strings.Replace(ci, "            .gocache-part\n      - name: test", "      - name: test", 1), mac, cache
			},
			want: ".gocache-part",
		},
		{
			name: "setup-go key files miss go.mod",
			mutate: func(ci, mac, cache string) (string, string, string) {
				return removeCIPartKey(ci), mac, cache
			},
			want: "go.mod",
		},
		{
			name: "fill leg label is not normalized",
			mutate: func(ci, mac, cache string) (string, string, string) {
				return ci, mac, strings.Replace(cache, "- label: checks", "- label: race-tmux-1", 1)
			},
			want: "normalized form",
		},
		{
			name: "go job stamp does not write matrix.part",
			mutate: func(ci, mac, cache string) (string, string, string) {
				return strings.Replace(ci, "${{ matrix.part }}", "${{ matrix.label }}", 1), mac, cache
			},
			want: "matrix.part",
		},
		{
			name: "two jobs share a cache label",
			mutate: func(ci, mac, cache string) (string, string, string) {
				return ci + `  checks:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
      - name: Name this job's Go cache
        run: ./scripts/ci-cache-part.sh checks
      - uses: actions/setup-go@v5
        with:
          go-version-file: go.mod
          cache-dependency-path: |
            go.mod
            .gocache-part
      - name: test
        run: go test -count=1 ./internal/foo
`, mac, cache
			},
			want: "share cache label",
		},
		{
			name: "source job has no fill leg",
			mutate: func(ci, mac, cache string) (string, string, string) {
				return ci, mac, strings.Replace(cache, cacheLeg, "", 1)
			},
			want: "has no leg",
		},
		{
			name: "fill leg runs on the wrong runner",
			mutate: func(ci, mac, cache string) (string, string, string) {
				return ci, mac, strings.Replace(cache, "            runner: ubuntu-latest", "            runner: windows-latest", 1)
			},
			want: "runs on",
		},
		{
			name: "fill leg does not compile a tested package",
			mutate: func(ci, mac, cache string) (string, string, string) {
				return ci, mac, strings.Replace(cache, "command: go test -count=1 ./internal/foo", "command: go test -count=1 ./internal/bar", 1)
			},
			want: "./internal/foo",
		},
		{
			name: "fill setup-go key files miss .gocache-part",
			mutate: func(ci, mac, cache string) (string, string, string) {
				return ci, mac, strings.Replace(cache, "            .gocache-part\n", "", 1)
			},
			want: ".gocache-part",
		},
		{
			name: "fill stamp does not write matrix.label",
			mutate: func(ci, mac, cache string) (string, string, string) {
				return ci, mac, strings.Replace(cache, "./scripts/ci-cache-part.sh ${{ matrix.label }}", "./scripts/ci-cache-part.sh checks", 1)
			},
			want: "matrix.label",
		},
		{
			name: "workflow name is not CI cache",
			mutate: func(ci, mac, cache string) (string, string, string) {
				return ci, mac, strings.Replace(cache, "name: CI cache", "name: CI Cache", 1)
			},
			want: "CI cache",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ci, mac, cache := tc.mutate(guardCI, guardMAC, guardCache)
			errs := validate(ci, mac, cache)
			if len(errs) == 0 {
				t.Fatalf("want an error containing %q, got none", tc.want)
			}
			found := false
			for _, e := range errs {
				if strings.Contains(e, tc.want) {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("no error contains %q; got %v", tc.want, errs)
			}
		})
	}
}
