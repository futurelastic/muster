package kit

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Report is the machine-readable account of a run. It lives in the operator's
// report directory and is never committed: it names real machines and paths.
// The Markdown beside it is sanitised and may be attached to a public issue.
type Report struct {
	Schema     int             `json:"schema"`
	RunID      string          `json:"runId"`
	StartedAt  string          `json:"startedAt"`
	FinishedAt string          `json:"finishedAt"`
	Tier       string          `json:"tier"`
	Entry      string          `json:"entry"`
	Machines   []MachineReport `json:"machines"`
	Runtimes   []RuntimeReport `json:"runtimes"`
	Models     []ModelReport   `json:"models"`
	Preflight  []Finding       `json:"preflight"`
	Cases      []CaseReport    `json:"cases"`
	Sessions   []SessionReport `json:"sessions,omitempty"`
	Swept      SweptReport     `json:"swept"`
	Fixtures   []FixtureReport `json:"fixtures"`
	Counts     map[string]int  `json:"counts"`
	Complete   bool            `json:"complete"`

	// Secrets are strings the sanitised Markdown must never carry: the entry
	// URL, ssh destinations, home and scratch bases. They are not serialised
	// (report.json stays on the machine) and are only used to scrub report.md.
	Secrets []string `json:"-"`
}

// AddSecret records one more string the sanitised Markdown must never carry.
// The configured strings come from Config.SensitiveStrings; this is for what
// only a run can know, such as a listener address resolved to an IP. An empty
// string is ignored so a caller need not guard every optional value.
func (r *Report) AddSecret(s string) {
	if r != nil && s != "" {
		r.Secrets = append(r.Secrets, s)
	}
}

// MachineReport names one machine and what it reported about itself.
type MachineReport struct {
	ID      string `json:"id"`
	Status  string `json:"status"`
	Version string `json:"version,omitempty"`
	Role    string `json:"role,omitempty"`
}

// RuntimeReport names one runtime row.
type RuntimeReport struct {
	Machine string `json:"machine"`
	Runtime string `json:"runtime"`
	Status  string `json:"status,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

// ModelReport records a cell's chosen model and the rule that chose it.
type ModelReport struct {
	Machine string `json:"machine"`
	Runtime string `json:"runtime"`
	Model   string `json:"model"`
	Rule    string `json:"rule"`
}

// SessionReport indexes one session the run created, with the usage it read
// when it closed. Usage is absent when the service never reported it: unknown
// must not read as zero.
type SessionReport struct {
	ID      string `json:"id"`
	Machine string `json:"machine"`
	Runtime string `json:"runtime"`
	Usage   *Usage `json:"usage,omitempty"`
}

// CaseReport is one case's outcome.
type CaseReport struct {
	ID       string   `json:"id"`
	Entry    string   `json:"entry"`
	Machine  string   `json:"machine"`
	Runtime  string   `json:"runtime"`
	Mode     string   `json:"mode"`
	Kind     string   `json:"kind"`
	Issue    int      `json:"issue,omitempty"`
	Reason   string   `json:"reason,omitempty"`
	Attempts int      `json:"attempts"`
	Flaky    bool     `json:"flaky,omitempty"`
	Ms       int64    `json:"ms"`
	Sessions []string `json:"sessions,omitempty"`
	Usage    *Usage   `json:"usage,omitempty"`
}

// SweptReport counts teardown's work.
type SweptReport struct {
	Closed int      `json:"closed"`
	Left   int      `json:"left"` // another run's, too young to touch
	Failed []string `json:"failed,omitempty"`
}

// FixtureReport indexes one written fixture.
type FixtureReport struct {
	Machine string `json:"machine"`
	Runtime string `json:"runtime"`
	Version string `json:"version"`
	Kind    string `json:"kind"`
	File    string `json:"file"`
}

// CaseFromResult converts a runner result into a report row.
func CaseFromResult(r CaseResult) CaseReport {
	return CaseReport{
		ID:       r.CaseID,
		Entry:    string(r.Cell.Entry),
		Machine:  string(r.Cell.Target),
		Runtime:  string(r.Cell.Runtime),
		Mode:     string(r.Cell.Mode),
		Kind:     string(r.Verdict.Kind),
		Issue:    r.Verdict.Issue,
		Reason:   firstNonEmpty(r.Verdict.Reason, strings.Join(r.Reasons, "; ")),
		Attempts: r.Attempts,
		Flaky:    r.Flaky,
		Ms:       r.Ms,
	}
}

// AddCase appends a case row and recomputes the counts.
func (r *Report) AddCase(c CaseReport) {
	r.Cases = append(r.Cases, c)
	r.Counts = CountCases(r.Cases)
}

// AddSession appends a session row to the report's index.
func (r *Report) AddSession(s SessionReport) { r.Sessions = append(r.Sessions, s) }

// CountCases is the count of each kind over the rows.
func CountCases(cases []CaseReport) map[string]int {
	m := map[string]int{}
	for _, c := range cases {
		m[c.Kind]++
	}
	return m
}

// ExitNonZero reports whether the run's rows include a failure or an
// unexpectedly passing expected-failure, or whether preflight recorded a fatal
// finding. The last is how a run that stopped before any session — so has no
// fail row, only skips — still exits non-zero.
func (r *Report) ExitNonZero() bool {
	if r.Counts[string(KindFail)] > 0 {
		return true
	}
	if r.Counts[string(KindXPass)] > 0 {
		return true
	}
	for _, f := range r.Preflight {
		if f.Fatal {
			return true
		}
	}
	return false
}

// Save writes report.json (unsanitised, stays on the machine) and report.md
// (sanitised, safe to share) into dir.
func (r *Report) Save(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if r.Counts == nil {
		r.Counts = CountCases(r.Cases)
	}
	raw, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return fmt.Errorf("report: encode: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "report.json"), append(raw, '\n'), 0o644); err != nil {
		return err
	}
	san := NewSanitizer(r.machineIDs(), r.Secrets...)
	md := r.Markdown(san)
	return os.WriteFile(filepath.Join(dir, "report.md"), []byte(md), 0o644)
}

func (r *Report) machineIDs() []string {
	seen := map[string]bool{}
	var ids []string
	for _, m := range r.Machines {
		if m.ID != "" && !seen[m.ID] {
			seen[m.ID] = true
			ids = append(ids, m.ID)
		}
	}
	sort.Strings(ids)
	return ids
}

// Markdown renders the operator-safe report. Order is fixed so two reports
// diff readably: xpass, fail, quarantined, flaky, xfail, skip, then the pass
// counts per cell.
func (r *Report) Markdown(san *Sanitizer) string {
	var b strings.Builder
	s := san.Str
	fmt.Fprintf(&b, "# muster live suite run %s\n\n", s(r.RunID))
	fmt.Fprintf(&b, "- tier: **%s**\n- entry: %s\n- started: %s\n- finished: %s\n- complete: %v\n\n",
		s(r.Tier), s(r.Entry), s(r.StartedAt), s(r.FinishedAt), r.Complete)

	counts := r.Counts
	if counts == nil {
		counts = CountCases(r.Cases)
	}
	fmt.Fprintf(&b, "counts: %s\n\n", formatCountMap(counts))

	writeSection(&b, s, "xpass (stale ledger entry)", r.Cases, KindXPass)
	writeSection(&b, s, "fail", r.Cases, KindFail)
	writeSection(&b, s, "quarantined", r.Cases, KindQuarantined)
	writeFlaky(&b, s, r.Cases)
	writeSection(&b, s, "xfail (tracked)", r.Cases, KindXFail)
	writeSection(&b, s, "skip", r.Cases, KindSkip)

	fmt.Fprintf(&b, "## pass\n\n")
	byCell := map[string]int{}
	for _, c := range r.Cases {
		if c.Kind == string(KindPass) {
			byCell[s(c.Entry)+"/"+s(c.Machine)+"/"+s(c.Runtime)]++
		}
	}
	if len(byCell) == 0 {
		fmt.Fprintf(&b, "_none_\n")
	}
	for _, k := range SortedKeys(byCell) {
		fmt.Fprintf(&b, "- %s: %d\n", k, byCell[k])
	}
	// A pass can carry a reason: a switch-back that was skipped, a follow-up
	// that kept the session alive. Those lines are not failures, so they live
	// under the pass count rather than in a section of their own.
	if noted := passNotes(r.Cases); len(noted) > 0 {
		fmt.Fprintf(&b, "\nnotes:\n")
		for _, c := range noted {
			fmt.Fprintf(&b, "- %s/%s/%s — %s\n", c.ID, s(c.Machine), s(c.Runtime), s(c.Reason))
		}
	}
	writeGrid(&b, s, r.Cases)
	writeCoverage(&b, s, r.Tier, r.Cases)
	writeUsage(&b, s, r.Sessions)
	if len(r.Preflight) > 0 {
		fmt.Fprintf(&b, "\n## preflight\n\n")
		for _, f := range r.Preflight {
			sev := "note"
			if f.Fatal {
				sev = "fail"
			} else if f.Warning {
				sev = "warn"
			}
			fmt.Fprintf(&b, "- %s/%s %s %s\n", f.Check, sev, s(string(f.Machine)), s(f.Detail))
		}
	}
	if len(r.Fixtures) > 0 {
		fmt.Fprintf(&b, "\n## fixtures\n\n")
		for _, fx := range r.Fixtures {
			fmt.Fprintf(&b, "- %s/%s %s %s → %s\n", s(fx.Machine), s(fx.Runtime), fx.Version, fx.Kind, fx.File)
		}
	}
	return b.String()
}

// passNotes are the passing cases that still carry a reason, in run order.
func passNotes(cases []CaseReport) []CaseReport {
	var out []CaseReport
	for _, c := range cases {
		if c.Kind == string(KindPass) && strings.TrimSpace(c.Reason) != "" {
			out = append(out, c)
		}
	}
	return out
}

func writeSection(b *strings.Builder, san func(string) string, title string, cases []CaseReport, kind Kind) {
	var rows []CaseReport
	for _, c := range cases {
		if c.Kind == string(kind) {
			rows = append(rows, c)
		}
	}
	fmt.Fprintf(b, "## %s (%d)\n\n", title, len(rows))
	if len(rows) == 0 {
		fmt.Fprintf(b, "_none_\n\n")
		return
	}
	for _, c := range rows {
		line := fmt.Sprintf("- %s/%s/%s/%s/%s", c.ID, san(c.Machine), san(c.Runtime), c.Mode, san(c.Entry))
		if c.Issue > 0 {
			line += fmt.Sprintf(" #%d", c.Issue)
		}
		if c.Reason != "" {
			line += " — " + san(c.Reason)
		}
		fmt.Fprintf(b, "%s\n", line)
	}
	fmt.Fprintf(b, "\n")
}

func writeFlaky(b *strings.Builder, san func(string) string, cases []CaseReport) {
	n := 0
	for _, c := range cases {
		if c.Flaky {
			n++
		}
	}
	fmt.Fprintf(b, "## flaky (%d)\n\n", n)
	if n == 0 {
		fmt.Fprintf(b, "_none_\n\n")
		return
	}
	for _, c := range cases {
		if c.Flaky {
			fmt.Fprintf(b, "- %s/%s/%s passed on attempt %d — %s\n", c.ID, san(c.Machine), san(c.Runtime), c.Attempts, san(c.Reason))
		}
	}
	fmt.Fprintf(b, "\n")
}

// coverageCases are the cases a cell must really pass to count as covered.
// A run in which no cell passes all of them exercised nothing.
var coverageCases = []string{"L1", "L2", "L3", "L8"}

// Coverage reports, per `<entry>/<target>/<runtime>` cell, whether every case
// in coverageCases passed. A skip, fail, xfail or xpass does not count: the
// point is a real, green lifecycle on that cell.
func Coverage(cases []CaseReport) map[string]bool {
	byCell := map[string]map[string]string{}
	for _, c := range cases {
		cell := c.Entry + "/" + c.Machine + "/" + c.Runtime
		if byCell[cell] == nil {
			byCell[cell] = map[string]string{}
		}
		byCell[cell][c.ID] = c.Kind
	}
	out := map[string]bool{}
	for cell, kinds := range byCell {
		ok := true
		for _, id := range coverageCases {
			if kinds[id] != string(KindPass) {
				ok = false
				break
			}
		}
		out[cell] = ok
	}
	return out
}

// writeGrid renders, per entry, a machine × runtime × mode table of kind
// counts, so a reader sees at a glance where the run was thin.
func writeGrid(b *strings.Builder, san func(string) string, cases []CaseReport) {
	fmt.Fprintf(b, "## grid\n\n")
	entries := map[string]bool{}
	for _, c := range cases {
		entries[c.Entry] = true
	}
	if len(entries) == 0 {
		fmt.Fprintf(b, "_none_\n\n")
		return
	}
	const sep = "\x1f"
	for _, entry := range SortedKeys(entries) {
		fmt.Fprintf(b, "### entry %s\n\n", san(entry))
		fmt.Fprintf(b, "| machine | runtime | mode | pass | fail | skip | xfail | xpass | quar |\n")
		fmt.Fprintf(b, "|---|---|---|---|---|---|---|---|---|\n")
		rows := map[string]map[string]int{}
		for _, c := range cases {
			if c.Entry != entry {
				continue
			}
			key := c.Machine + sep + c.Runtime + sep + c.Mode
			if rows[key] == nil {
				rows[key] = map[string]int{}
			}
			rows[key][c.Kind]++
		}
		for _, key := range SortedKeys(rows) {
			parts := strings.Split(key, sep)
			n := rows[key]
			fmt.Fprintf(b, "| %s | %s | %s | %d | %d | %d | %d | %d | %d |\n",
				san(parts[0]), parts[1], parts[2],
				n[string(KindPass)], n[string(KindFail)], n[string(KindSkip)],
				n[string(KindXFail)], n[string(KindXPass)], n[string(KindQuarantined)])
		}
		fmt.Fprintf(b, "\n")
	}
}

// disruptiveCoverage are the disruptive tier's cases that show something was
// restarted and survived. D0 only compares what a restart left alone.
var disruptiveCoverage = map[string]bool{"D1": true, "D1t": true, "D2": true, "D3": true}

// DisruptiveCovered reports whether a disruptive run exercised anything: at
// least one of its cases passed. A run where every row skipped is not green.
func DisruptiveCovered(cases []CaseReport) bool {
	for _, c := range cases {
		if disruptiveCoverage[c.ID] && c.Kind == string(KindPass) {
			return true
		}
	}
	return false
}

// DisruptiveCoverageGap is the COVERAGE failure a disruptive run records when
// no case passed, so an unconfigured run is never green.
func DisruptiveCoverageGap(cases []CaseReport) (CaseReport, bool) {
	if DisruptiveCovered(cases) {
		return CaseReport{}, false
	}
	return CaseReport{ID: "COVERAGE", Kind: string(KindFail),
		Reason: "nothing was tested: no disruptive case passed"}, true
}

// writeCoverage lists each cell and whether it really passed the lifecycle.
func writeCoverage(b *strings.Builder, san func(string) string, tier string, cases []CaseReport) {
	fmt.Fprintf(b, "## coverage\n\n")
	if tier == tierDisruptive {
		if DisruptiveCovered(cases) {
			fmt.Fprintf(b, "- at least one disruptive case passed\n\n")
		} else {
			fmt.Fprintf(b, "_no disruptive case passed_\n\n")
		}
		return
	}
	cov := Coverage(cases)
	if len(cov) == 0 {
		fmt.Fprintf(b, "_none_\n\n")
		return
	}
	for _, cell := range SortedKeys(cov) {
		parts := strings.Split(cell, "/")
		label := cell
		if len(parts) == 3 {
			label = san(parts[0]) + " → " + san(parts[1]) + " " + parts[2]
		}
		if cov[cell] {
			fmt.Fprintf(b, "- %s: %s pass\n", label, strings.Join(coverageCases, " "))
		} else {
			fmt.Fprintf(b, "- %s: _not covered_\n", label)
		}
	}
	fmt.Fprintf(b, "\n")
}

// writeUsage lists each session's final usage, when the service reported one.
func writeUsage(b *strings.Builder, san func(string) string, sessions []SessionReport) {
	fmt.Fprintf(b, "## usage\n\n")
	known := 0
	for _, s := range sessions {
		if s.Usage != nil {
			known++
			cost := "?"
			if s.Usage.Cost != nil {
				cost = fmt.Sprintf("%.4f", *s.Usage.Cost)
			}
			fmt.Fprintf(b, "- %s %s/%s: input=%s output=%s cost=%s\n",
				san(s.ID), san(s.Machine), s.Runtime, FormatSum(s.Usage.Input), FormatSum(s.Usage.Output), cost)
		}
	}
	if known == 0 {
		fmt.Fprintf(b, "_none reported_\n")
	}
	fmt.Fprintf(b, "\n")
}

func formatCountMap(counts map[string]int) string {
	order := []Kind{KindPass, KindFail, KindSkip, KindXFail, KindXPass, KindQuarantined}
	parts := make([]string, 0, len(order))
	for _, k := range order {
		parts = append(parts, fmt.Sprintf("%s=%d", k, counts[string(k)]))
	}
	return strings.Join(parts, " ")
}

// Sanitizer makes a report safe for a public issue: it renames machine ids and
// removes every secret-shaped string it was told about.
type Sanitizer struct {
	machines map[string]string
	secrets  []string
}

// NewSanitizer names the machines `machine-a`, `machine-b`, … in sorted order
// and scrubs the given secrets (home, scratch bases, URLs, ssh destinations).
func NewSanitizer(machineIDs []string, secrets ...string) *Sanitizer {
	ids := append([]string(nil), machineIDs...)
	sort.Strings(ids)
	m := map[string]string{}
	for i, id := range ids {
		m[id] = fmt.Sprintf("machine-%c", 'a'+rune(i))
	}
	return &Sanitizer{machines: m, secrets: secrets}
}

// Str replaces machine ids and secrets in one string.
func (s *Sanitizer) Str(in string) string {
	if s == nil {
		return in
	}
	out := in
	for id, name := range s.machines {
		if id != "" {
			out = strings.ReplaceAll(out, id, name)
		}
	}
	for _, secret := range s.secrets {
		if secret != "" {
			out = strings.ReplaceAll(out, secret, "<redacted>")
		}
	}
	return out
}
