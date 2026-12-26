package kit

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSanitizerRenamesMachinesAndSecrets(t *testing.T) {
	s := NewSanitizer([]string{"zulu", "alpha"}, "https://10.0.0.1", "/home/op")
	if got := s.Str("alpha and zulu"); got != "machine-a and machine-b" {
		t.Fatalf("machine rename = %q", got)
	}
	if got := s.Str("see https://10.0.0.1 under /home/op"); !strings.Contains(got, "<redacted>") ||
		strings.Contains(got, "10.0.0.1") || strings.Contains(got, "/home/op") {
		t.Fatalf("secret not scrubbed: %q", got)
	}
	var nilSan *Sanitizer
	if got := nilSan.Str("unchanged"); got != "unchanged" {
		t.Fatalf("nil sanitizer changed input: %q", got)
	}
}

func TestSubUsageUnknownIsNil(t *testing.T) {
	if SubUsage(Usage{}, Usage{Input: new(int64(5))}) != nil {
		t.Fatal("an unknown reading should give a nil delta, not zero")
	}
	d := SubUsage(Usage{Input: new(int64(3)), Output: new(int64(2))}, Usage{Input: new(int64(10)), Output: new(int64(4))})
	if d == nil || *d.Input != 7 || *d.Output != 2 || d.CacheRead != nil {
		t.Fatalf("delta = %+v", d)
	}
}

func TestCoverageNeedsTheWholeLifecycle(t *testing.T) {
	cases := []CaseReport{
		{ID: "L1", Entry: "a", Machine: "a", Runtime: "r", Kind: string(KindPass)},
		{ID: "L2", Entry: "a", Machine: "a", Runtime: "r", Kind: string(KindPass)},
		{ID: "L3", Entry: "a", Machine: "a", Runtime: "r", Kind: string(KindPass)},
		{ID: "L8", Entry: "a", Machine: "a", Runtime: "r", Kind: string(KindPass)},
		{ID: "L1", Entry: "a", Machine: "b", Runtime: "r", Kind: string(KindPass)},
		{ID: "L2", Entry: "a", Machine: "b", Runtime: "r", Kind: string(KindSkip)},
	}
	cov := Coverage(cases)
	if !cov["a/a/r"] {
		t.Fatalf("full lifecycle not covered: %v", cov)
	}
	if cov["a/b/r"] {
		t.Fatalf("a skipped L2 must not count as covered: %v", cov)
	}
}

func TestReportScrubsListenerAddress(t *testing.T) {
	const addr = "10.0.0.7:9000"
	r := &Report{Schema: 1, RunID: "r", Tier: "smoke"}
	// A configured address and a run-resolved one must both be scrubbed from
	// the Markdown a run may attach to a public issue.
	r.Secrets = []string{addr}
	r.AddSecret("10.0.0.7") // the resolved host, a prefix of the address
	r.AddSecret("")         // empty must not accumulate
	r.AddCase(CaseReport{ID: "S6", Kind: string(KindFail),
		Reason: "no hit from 10.0.0.7:9000 to 10.0.0.7"})
	dir := t.TempDir()
	if err := r.Save(dir); err != nil {
		t.Fatalf("Save: %v", err)
	}
	md, err := os.ReadFile(filepath.Join(dir, "report.md"))
	if err != nil {
		t.Fatalf("read md: %v", err)
	}
	got := string(md)
	if strings.Contains(got, "10.0.0.7") {
		t.Fatalf("report.md leaks a listener address:\n%s", got)
	}
	if !strings.Contains(got, "<redacted>") {
		t.Fatalf("report.md did not show a redaction:\n%s", got)
	}
	if len(r.Secrets) != 2 {
		t.Fatalf("AddSecret kept an empty value: %v", r.Secrets)
	}
}

func TestReportCountsAndExit(t *testing.T) {
	r := &Report{}
	r.AddCase(CaseReport{ID: "L1", Kind: string(KindPass)})
	r.AddCase(CaseReport{ID: "L2", Kind: string(KindFail)})
	if r.Counts[string(KindPass)] != 1 || r.Counts[string(KindFail)] != 1 {
		t.Fatalf("counts = %v", r.Counts)
	}
	if !r.ExitNonZero() {
		t.Fatalf("a fail did not make the run exit non-zero")
	}
	green := &Report{}
	green.AddCase(CaseReport{ID: "L1", Kind: string(KindPass)})
	green.AddCase(CaseReport{ID: "L2", Kind: string(KindXFail), Issue: 613})
	if green.ExitNonZero() {
		t.Fatalf("a pass/xfail run should exit zero")
	}
	stale := &Report{}
	stale.AddCase(CaseReport{ID: "L1", Kind: string(KindXPass), Issue: 613})
	if !stale.ExitNonZero() {
		t.Fatalf("an xpass must exit non-zero")
	}
}

func TestReportFatalPreflightExitsNonZero(t *testing.T) {
	r := &Report{}
	r.AddCase(CaseReport{ID: "L1", Kind: string(KindSkip), Reason: "preflight failed: P1"})
	if r.ExitNonZero() {
		t.Fatalf("an all-skip run with no fatal finding should exit zero")
	}
	r.Preflight = []Finding{{Check: "P1", Fatal: true, Detail: "entry health not ok"}}
	if !r.ExitNonZero() {
		t.Fatalf("a fatal preflight finding must make the run exit non-zero")
	}
	warn := &Report{Preflight: []Finding{{Check: "P2", Warning: true, Detail: "skew"}}}
	if warn.ExitNonZero() {
		t.Fatalf("a warning finding must not make the run exit non-zero")
	}
}

func TestReportSaveSanitisesMarkdown(t *testing.T) {
	const realID = "prod-host-one"
	r := &Report{
		Schema: 1, RunID: "20261222T051234Z-abcdef", Tier: "smoke",
		Entry: realID, Machines: []MachineReport{{ID: realID, Status: "ok"}},
	}
	r.AddCase(CaseReport{ID: "L1", Entry: realID, Machine: realID, Runtime: "claude-code",
		Mode: "none", Kind: string(KindFail), Reason: "broke at /home/op/scratch"})
	dir := t.TempDir()
	if err := r.Save(dir); err != nil {
		t.Fatalf("Save: %v", err)
	}
	md, err := os.ReadFile(filepath.Join(dir, "report.md"))
	if err != nil {
		t.Fatalf("read md: %v", err)
	}
	text := string(md)
	if strings.Contains(text, realID) {
		t.Fatalf("report.md leaks the real machine id:\n%s", text)
	}
	if !strings.Contains(text, "machine-a") {
		t.Fatalf("report.md did not rename the machine:\n%s", text)
	}
	if !strings.Contains(text, "## fail") {
		t.Fatalf("report.md missing fail section:\n%s", text)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "report.json"))
	if err != nil {
		t.Fatalf("read json: %v", err)
	}
	if !strings.Contains(string(raw), realID) {
		t.Fatalf("report.json should keep the real id for the operator")
	}
}

func TestMarkdownOrdersXPassBeforeFail(t *testing.T) {
	r := &Report{RunID: "r", Tier: "smoke"}
	r.AddCase(CaseReport{ID: "A", Kind: string(KindFail)})
	r.AddCase(CaseReport{ID: "B", Kind: string(KindXPass), Issue: 9})
	md := r.Markdown(NewSanitizer(nil))
	if strings.Index(md, "xpass") > strings.Index(md, "## fail") {
		t.Fatalf("xpass should come before fail:\n%s", md)
	}
}

func TestMarkdownShowsPassNotes(t *testing.T) {
	r := &Report{RunID: "r", Tier: "smoke"}
	r.AddCase(CaseReport{ID: "L6", Entry: "machine-a", Machine: "machine-a",
		Runtime: "claude-code", Kind: string(KindPass),
		Reason: "effort switch not exercised: no value other than the current one"})
	r.AddCase(CaseReport{ID: "L1", Entry: "machine-a", Machine: "machine-a",
		Runtime: "claude-code", Kind: string(KindPass)})
	md := r.Markdown(NewSanitizer(nil))
	if !strings.Contains(md, "notes:") || !strings.Contains(md, "effort switch not exercised") {
		t.Fatalf("a pass note was not rendered:\n%s", md)
	}
	// A note must not be mistaken for a failure.
	if strings.Contains(md, "## fail (1)") {
		t.Fatalf("a pass note landed in the fail section:\n%s", md)
	}
}

func TestDisruptiveCoverageNeedsOnePass(t *testing.T) {
	r := &Report{Tier: tierDisruptive}
	r.AddCase(CaseReport{ID: "D0", Kind: string(KindPass)})
	for _, id := range []string{"D1", "D1t", "D2", "D3"} {
		r.AddCase(CaseReport{ID: id, Kind: string(KindSkip), Reason: "not configured"})
	}
	gap, ok := DisruptiveCoverageGap(r.Cases)
	if !ok {
		t.Fatalf("an all-skipped run counts as covered")
	}
	r.AddCase(gap)
	if !r.ExitNonZero() {
		t.Errorf("an all-skipped run exits zero")
	}
	if md := r.Markdown(NewSanitizer(nil)); !strings.Contains(md, "no disruptive case passed") || strings.Contains(md, "_not covered_") {
		t.Errorf("coverage section:\n%s", md)
	}
	r.AddCase(CaseReport{ID: "D3", Kind: string(KindPass)})
	if _, ok := DisruptiveCoverageGap(r.Cases); ok {
		t.Errorf("a passing D3 does not count")
	}
}
