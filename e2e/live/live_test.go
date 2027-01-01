//go:build live

// The live end-to-end suite: it talks to a real, deployed muster fleet and
// creates real sessions on it. It is thin by design — the reusable, service-free
// logic lives in the sibling package `internal/kit`, which the ordinary gate
// tests. This file owns the process: the opt-in gate, the run deadline, the
// report and teardown. See docs/live-suite.md.
package live

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"testing"
	"time"

	"github.com/futurelastic/muster/e2e/live/internal/kit"
)

const (
	tierSmoke = "smoke"
	tierFull  = "full"
	// tierDisruptive restarts installed services (disruptive_test.go). It runs
	// preflight and the D cases only.
	tierDisruptive = "disruptive"

	// teardownReserve is kept back from -timeout so closing sessions has time
	// even when the cases used the whole budget.
	teardownReserve = 3 * time.Minute
	minSmokeTimeout = 15 * time.Minute
	// The full tier gained the sandbox matrix's extra sessions, so its floor
	// and default rose with it (plan #643 §5). They must stay above the
	// smoke tier's so a run that only fits smoke is told, not truncated.
	minFullTimeout      = 75 * time.Minute
	defaultSmokeTimeout = 20 * time.Minute
	defaultFullTimeout  = 90 * time.Minute

	// startTimeout is how long a new session may sit in `starting`.
	startTimeout = 90 * time.Second
	// replyTimeout is how long a sent prompt may take to produce a turn.
	replyTimeout = 120 * time.Second
	// closeWait is how long a closed session's processes may take to exit.
	closeWait = 10 * time.Second
	// switchWait is how long a session may take to report a switched
	// model/effort as applied.
	switchWait = 30 * time.Second
)

// liveHarness is built once by TestMain and driven by TestLive. TestMain is the
// only place the process is wired up; TestLive only sequences preflight, cells
// and fixtures, so `-run` cannot half-run the suite behind TestMain's back.
var liveHarness *harness

// harness is one live run: its config, its clients, the fleet it read, and the
// bookkeeping teardown needs.
type harness struct {
	ctx   context.Context
	cfg   *kit.Config
	home  string
	token string

	entry    *kit.Client
	entryID  kit.MachineID
	sessions *kit.Sessions
	runner   *kit.Runner
	report   *kit.Report

	// reserve is what -timeout keeps back for teardown.
	reserve time.Duration

	machines     map[kit.MachineID]kit.MachineItem
	machinesList *kit.Machines
	machineCfg   map[kit.MachineID]kit.MachineConfig
	runtimes     []kit.RuntimeRow
	peerRuntime  map[kit.MachineID][]kit.RuntimeRow // a peer read from its own service
	osByMachine  map[kit.MachineID]string
	whoami       *kit.Whoami
	entryGrants  kit.GrantSet
	peerGrants   map[kit.MachineID]kit.GrantSet
	models       map[string]kit.ModelChoice  // key: machine/runtime
	creds        map[string]bool             // key: machine/runtime, usable credentials
	credsKnown   map[string]bool             // key: machine/runtime, a credential list was read
	credList     map[string][]kit.Credential // key: machine/runtime, the rows themselves
	postureOK    map[string]bool             // key: machine/runtime, unattended posture enforceable
	// postureEnforceable is keyed machine/runtime/posture-name: each named
	// posture a runtime's dry run accepted. X2's unattended posture reads it;
	// postureOK stays the unattended-only view FX1 uses.
	postureEnforceable map[string]bool

	// sandboxControls is the unconfined control the confined rows compare
	// against: the N (mode none) row's verdict for one probe, keyed
	// machine/runtime/probe. A confined probe may only read as a pass when the
	// same probe passed unconfined, so a probe that never worked cannot read
	// as confinement.
	sandboxControls map[string]kit.Verdict

	// extraSecrets are strings only a run can know (resolved listener
	// addresses, a canary root). refreshSecrets folds them into the scrub list
	// beside the configured ones. It never replaces them.
	extraSecrets []string

	// crossReceiptFields and crossReceiptRT are X3's cross-runtime receipt
	// parity baseline: the top-level field names the first runtime answered
	// /input with, and which runtime set them.
	crossReceiptFields []string
	crossReceiptRT     kit.RuntimeID

	blockedMachine map[kit.MachineID]string // first reason a machine's cells are skipped
	blockedCell    map[string]string        // key: machine/runtime, first reason a cell is skipped

	targets []kit.MachineID

	fatalPreflight bool
	fatalReason    string

	opened map[string]openedSession
	dirs   []madeDir
	// canaryRoots are the run's canary roots already queued for teardown, keyed
	// by machine and path. A cell registers its own `<run id>/<nonce>` canary;
	// the `<run id>` root above it is registered once per machine so the run
	// leaves no canary directory behind (the plan's oracle 4). Keying by
	// machine too keeps a second machine's root when the two share a home path.
	canaryRoots kit.TeardownDirs
	slots       int
	dirSeq      int

	t *testing.T
}

// openedSession is one session this run created, for teardown.
type openedSession struct {
	machine kit.MachineID
	runtime kit.RuntimeID
}

// madeDir is a scratch directory this run created, for teardown removal.
type madeDir struct {
	path    string
	machine kit.MachineID
	ssh     string
}

func TestMain(m *testing.M) {
	if os.Getenv(kit.EnvLive) != "1" {
		fmt.Printf("live suite gated: set %s=1 to run it (see docs/live-suite.md)\n", kit.EnvLive)
		os.Exit(0)
	}
	flag.Parse()

	if !flagWasSet("test.count") {
		fmt.Fprintf(os.Stderr, "live suite: a cached `ok` contacts no machine; run it with -count=1:\n  %s\n", command("smoke"))
		os.Exit(1)
	}

	cfg, err := kit.LoadConfigFromOS(time.Now())
	if err != nil {
		fmt.Fprintln(os.Stderr, "live suite: "+err.Error())
		os.Exit(1)
	}
	if cfg.URL == "" {
		fmt.Fprintf(os.Stderr, "live suite: %s is required (the entry service)\n", kit.EnvURL)
		os.Exit(1)
	}

	min, def, reserve := minSmokeTimeout, defaultSmokeTimeout, teardownReserve
	switch cfg.Tier {
	case tierFull:
		min, def = minFullTimeout, defaultFullTimeout
	case tierDisruptive:
		min, def, reserve = kit.DisruptiveTimeouts(cfg.RestartWait)
	}
	timeout := testTimeout()
	switch {
	case timeout == 0:
		timeout = def
	case timeout < min:
		fmt.Fprintf(os.Stderr, "live suite: -timeout %s is below the %s floor for tier %q; run it as:\n  %s\n",
			timeout, min, cfg.Tier, command(cfg.Tier))
		os.Exit(1)
	}

	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(timeout-reserve))
	go watchInterrupt(cancel)

	h, err := newHarness(ctx, cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "live suite: "+err.Error())
		os.Exit(1)
	}
	h.reserve = reserve
	liveHarness = h

	code := m.Run()
	h.finish()
	cancel()
	if code != 0 || h.report.ExitNonZero() {
		os.Exit(1)
	}
	os.Exit(0)
}

// TestLive runs the whole suite in one function so its parts cannot be selected
// out of order by `-run`: preflight, then the cells, then the fixtures (full).
func TestLive(t *testing.T) {
	h := liveHarness
	if h == nil {
		t.Fatal("live harness not initialised; run through TestMain")
	}
	h.t = t
	h.report.StartedAt = time.Now().UTC().Format(time.RFC3339)
	h.save()

	h.preflight()
	if h.fatalPreflight {
		t.Logf("live suite: preflight failed: %s", h.fatalReason)
		h.skipEverything("preflight failed: " + h.fatalReason)
		h.save()
		return
	}
	if h.cfg.Tier == tierDisruptive {
		// Nothing runs beside a restart.
		h.runDisruptive()
		h.save()
		return
	}
	h.runCells()
	// The sandbox matrix runs after the lifecycle cells and before the
	// federation pass: it is the confined counterpart of the lifecycle
	// cells, full-tier only, and it reuses the same entry client.
	h.runSandbox()
	// The federation pass runs after the lifecycle cells and before the
	// fixtures: it creates sessions through a peer and reads a peer's event
	// stream, so it only runs in the full tier.
	h.runFederation()
	// The cross pass is full-tier only (runCross guards on the tier): it asks
	// the same thing of every runtime and pairs sessions for the messaging
	// grid, which is more model calls than the smoke budget has room for. It
	// runs after federation and before the fixtures.
	h.runCross()
	// The cells only one runtime has run after the shared ones, one at a time:
	// some of them need every free seat.
	h.runCodex()
	// The guard cells end an agent's process and hold its calls, so they too
	// run one at a time.
	h.runGuarded()
	if h.cfg.Tier == tierFull {
		h.runFixtures()
	}
	h.save()
}

func newHarness(ctx context.Context, cfg *kit.Config) (*harness, error) {
	home, _ := os.UserHomeDir()
	token, err := readToken(cfg.TokenFile, home)
	if err != nil {
		return nil, err
	}

	acp := make([]kit.RuntimeID, 0, len(cfg.ACPRuntimes))
	for _, id := range cfg.ACPRuntimes {
		acp = append(acp, kit.RuntimeID(id))
	}
	kit.DeclareACP(acp)

	ledger, err := loadLedger()
	if err != nil {
		return nil, err
	}

	client := kit.NewClient(cfg.URL, token, 0)
	h := &harness{
		ctx:                ctx,
		cfg:                cfg,
		home:               home,
		token:              token,
		entry:              client,
		sessions:           kit.NewSessions(client, cfg.RunID),
		runner:             &kit.Runner{Ledger: ledger, MaxAttempts: 3},
		report:             &kit.Report{Schema: 1, RunID: cfg.RunID, Tier: cfg.Tier},
		machines:           map[kit.MachineID]kit.MachineItem{},
		machineCfg:         map[kit.MachineID]kit.MachineConfig{},
		peerRuntime:        map[kit.MachineID][]kit.RuntimeRow{},
		osByMachine:        map[kit.MachineID]string{},
		peerGrants:         map[kit.MachineID]kit.GrantSet{},
		models:             map[string]kit.ModelChoice{},
		creds:              map[string]bool{},
		credsKnown:         map[string]bool{},
		credList:           map[string][]kit.Credential{},
		postureOK:          map[string]bool{},
		postureEnforceable: map[string]bool{},
		sandboxControls:    map[string]kit.Verdict{},

		blockedMachine: map[kit.MachineID]string{},
		blockedCell:    map[string]string{},

		opened: map[string]openedSession{},
	}
	// Zero outside the disruptive tier, which leaves the kit's default.
	h.sessions.ReconcileWait = cfg.RestartWait
	return h, nil
}

// runCells walks every cell (each targeted runtime on the entry and on each
// expected peer), running the tier's cases in order.
func (h *harness) runCells() {
	for _, cell := range h.cells() {
		if h.ctx.Err() != nil {
			h.skipCell(cell, errors.New("not run: run deadline reached"), kit.KindFail)
			continue
		}
		h.runCell(cell)
	}
}

// cells enumerates the suite's units of work: the entry as the entry service,
// and each expected peer as a target reached through it.
func (h *harness) cells() []kit.Cell {
	var out []kit.Cell
	for _, target := range h.targets {
		for _, row := range h.runtimeRows(target) {
			out = append(out, kit.Cell{Entry: h.entryID, Target: target, Runtime: row.Runtime, Mode: kit.ModeNone})
		}
	}
	return out
}

// caseOrder is the sequence a cell runs, which the plan fixes so a report is
// reproducible: L10 before L9 because L9 reuses the directory.
func (h *harness) caseOrder() []string {
	if h.cfg.Tier == tierFull {
		return []string{"L1", "L2", "L3", "L4", "L5a", "L5b", "L6", "L7", "L8", "L10", "L9"}
	}
	return []string{"L1", "L2", "L3", "L8"}
}

// fixtureCaseOrder is what the fixture pass adds in the full tier.
func (h *harness) fixtureCases() []string { return []string{"FX1"} }

// skipCell records a skip (or the deadline fail) for every lifecycle case the
// cell would have run. Fixtures are recorded separately: they are only in the
// full tier, and a cut run still gets their own row from runFixtures.
func (h *harness) skipCell(cell kit.Cell, err error, kind kit.Kind) {
	reason := reasonOf(err, kind)
	for _, id := range h.caseOrder() {
		h.record(&cellRun{cell: cell}, kit.CaseResult{
			CaseID:     id,
			Cell:       cell,
			Verdict:    kit.Verdict{Kind: kind, Reason: reason},
			SkipReason: reason,
		})
	}
}

// skipFixtures records the fixture case's skip/fail for a cell. It is a no-op
// outside the full tier: smoke never runs FX1, so it must not appear in its
// report.
func (h *harness) skipFixtures(cell kit.Cell, err error, kind kit.Kind) {
	if h.cfg.Tier != tierFull {
		return
	}
	// Every fixture row names the unattended mode: FX1 never runs under the
	// lifecycle cells' `none`, and a skip must match the case it stands in for.
	cell.Mode = kit.ModeUnattended
	reason := reasonOf(err, kind)
	for _, id := range h.fixtureCases() {
		h.record(&cellRun{cell: cell}, kit.CaseResult{
			CaseID:     id,
			Cell:       cell,
			Verdict:    kit.Verdict{Kind: kind, Reason: reason},
			SkipReason: reason,
		})
	}
}

// reasonOf is the reason a skipped or failed case carries. A Skip's Reason is
// used as given; anything else is the error text. It keeps a skip from ever
// reaching the report without a reason.
func reasonOf(err error, kind kit.Kind) string {
	if err == nil {
		return ""
	}
	if kind == kit.KindSkip {
		if s, ok := kit.Skipped(err); ok {
			return s.Reason
		}
	}
	return err.Error()
}

// skipEverything records the fatal-preflight skip for every cell's cases.
func (h *harness) skipEverything(reason string) {
	if h.cfg.Tier == tierDisruptive {
		h.skipDisruptive(reason)
		return
	}
	for _, cell := range h.cells() {
		h.skipCell(cell, kit.Skip{Reason: reason}, kit.KindSkip)
		h.skipFixtures(cell, kit.Skip{Reason: reason}, kit.KindSkip)
	}
	for _, cell := range h.federationCells() {
		h.skipFederation(cell, kit.Skip{Reason: reason}, kit.KindSkip)
	}
	// The sandbox matrix is full-tier only; skipSandbox is a no-op otherwise,
	// so smoke's report stays free of S rows.
	h.skipSandbox(reason)
	h.skipCodex(reason)
	h.skipGuarded(reason)
	// The cross pass runs only in the full tier; skipCrossPlan is a no-op
	// otherwise, so smoke's report stays free of X rows.
	for _, p := range h.crossPlans() {
		h.skipCrossPlan(p, kit.Skip{Reason: reason}, kit.KindSkip)
	}
	// X3 is fleet-wide, not a per-runtime cell, so it is skipped separately:
	// one row per runtime, and only in the full tier.
	if h.cfg.Tier == tierFull {
		for _, u := range h.newX3Units() {
			h.record(&cellRun{cell: u.cell}, kit.CaseResult{
				CaseID:     "X3",
				Cell:       u.cell,
				Verdict:    kit.Verdict{Kind: kit.KindSkip, Reason: reason},
				SkipReason: reason,
			})
		}
	}
}

// record files one case result, indexes its sessions and usage, and fails the
// Go test when the verdict is a real failure or a stale expected-failure.
func (h *harness) record(cr *cellRun, res kit.CaseResult) {
	row := kit.CaseFromResult(res)
	if cr != nil {
		row.Sessions = cr.sessionIDs()
		if u := cr.usageDelta(); u != nil {
			row.Usage = u
		}
	}
	h.report.AddCase(row)
	h.save()
	switch res.Verdict.Kind {
	case kit.KindFail, kit.KindXPass:
		if h.t != nil {
			h.t.Errorf("%s %s/%s/%s: %s", res.CaseID, res.Cell.Entry, res.Cell.Target, res.Cell.Runtime, row.Reason)
		}
	}
}

// addFinding records one preflight finding (fatal or not).
func (h *harness) addFinding(f kit.Finding) {
	h.report.Preflight = append(h.report.Preflight, f)
}

// fatalFinding records a finding that stopper-level preflight discovered. Only
// the entry's P1 and the core grants of P5 are fatal (plan rev1): the first one
// sets the run's stop reason, later ones are still reported.
func (h *harness) fatalFinding(f kit.Finding) {
	f.Fatal = true
	h.addFinding(f)
	if !h.fatalPreflight {
		h.fatalPreflight = true
		h.fatalReason = f.Check + ": " + f.Detail
	}
}

// stop files a fatal finding and stops the run.
func (h *harness) stop(check, detail string) {
	h.fatalFinding(kit.Finding{Check: check, Detail: detail})
}

// blockMachine skips every cell targeting a machine, keeping the first reason.
func (h *harness) blockMachine(id kit.MachineID, reason string) {
	if _, ok := h.blockedMachine[id]; !ok {
		h.blockedMachine[id] = reason
	}
}

func (h *harness) machineBlocked(id kit.MachineID) (string, bool) {
	r, ok := h.blockedMachine[id]
	return r, ok
}

// blockCell skips one machine/runtime cell, keeping the first reason.
func (h *harness) blockCell(machine kit.MachineID, runtime kit.RuntimeID, reason string) {
	k := key(machine, runtime)
	if _, ok := h.blockedCell[k]; !ok {
		h.blockedCell[k] = reason
	}
}

func (h *harness) cellBlocked(machine kit.MachineID, runtime kit.RuntimeID) (string, bool) {
	r, ok := h.blockedCell[key(machine, runtime)]
	return r, ok
}

// nextDir hands out a per-cell scratch subdirectory number.
func (h *harness) nextDir() int {
	h.dirSeq++
	return h.dirSeq
}

// finish is teardown and the final report. It uses its own context so a run cut
// at the deadline still cleans up. Every close it cannot confirm is a failure
// row, because a leaked session is a real cost to the next operator.
func (h *harness) finish() {
	budget := 2 * time.Minute
	if h.cfg.Tier == tierDisruptive {
		// A service may still be restarting: teardown waits for it first.
		budget = h.reserve - 30*time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	if h.cfg.Tier == tierDisruptive && len(h.opened) > 0 {
		h.awaitEntry(ctx)
	}

	var fails []string
	for id, o := range h.opened {
		if err := h.sessions.Close(ctx, o.machine, id); err != nil {
			fails = append(fails, fmt.Sprintf("close %s on %s: %v", id, o.machine, err))
		}
	}
	if sw, err := h.sessions.Sweep(ctx, h.cfg.RunID, h.cfg.SweepAge, time.Now()); err != nil {
		fails = append(fails, "sweep: "+err.Error())
	} else {
		h.report.Swept = kit.SweptReport{Closed: sw.Closed, Left: sw.Left, Failed: sw.Failed}
		fails = append(fails, sw.Failed...)
	}
	for _, d := range h.dirs {
		if err := kit.RemoveGuard(d.path, h.cfg.RunID); err != nil {
			fails = append(fails, err.Error())
			continue
		}
		host := kit.NewHost(d.machine, d.ssh)
		if err := host.RemoveAll(d.path); err != nil {
			fails = append(fails, fmt.Sprintf("remove %s: %v", d.path, err))
		}
	}
	for _, f := range fails {
		h.report.AddCase(kit.CaseReport{ID: "TEARDOWN", Entry: string(h.entryID), Kind: string(kit.KindFail), Reason: f})
	}
	if h.cfg.Tier == tierDisruptive {
		if gap, ok := kit.DisruptiveCoverageGap(h.report.Cases); ok && !h.fatalPreflight {
			h.report.AddCase(gap)
		}
	} else if !h.fatalPreflight && !h.anyCovered() {
		h.report.AddCase(kit.CaseReport{ID: "COVERAGE", Kind: string(kit.KindFail),
			Reason: "nothing was tested: no cell passed L1+L2+L3+L8"})
	}
	h.report.FinishedAt = time.Now().UTC().Format(time.RFC3339)
	h.report.Complete = true
	h.save()
}

// awaitEntry returns once the entry answers health, or ctx is spent. A close
// refused while the service reconciles is retried by the session helper.
func (h *harness) awaitEntry(ctx context.Context) {
	for ctx.Err() == nil {
		if resp, err := h.entry.Get(ctx, "/v1/health"); err == nil && resp.OK() {
			return
		}
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
		}
	}
}

func (h *harness) anyCovered() bool {
	for _, ok := range kit.Coverage(h.report.Cases) {
		if ok {
			return true
		}
	}
	return false
}

// save rewrites the report with the secrets-to-scrub list refreshed. It is
// called after every case so a killed process still leaves the run readable.
func (h *harness) save() {
	h.refreshSecrets()
	if err := h.report.Save(h.cfg.ReportDir); err != nil {
		fmt.Fprintf(os.Stderr, "live suite: report: %v\n", err)
	}
}

func (h *harness) refreshSecrets() {
	// The configured strings come from Config.SensitiveStrings, the single
	// place that knows which fields are addresses, hosts or paths; a
	// hand-rolled list here was one field short. h.extraSecrets adds what only
	// a run can know (a listener address resolved to an IP). The list is
	// rebuilt on every save because its whole contract is "nothing here may
	// reach the sanitised Markdown".
	secrets := append([]string(nil), h.cfg.SensitiveStrings()...)
	secrets = append(secrets, h.home)
	for _, s := range h.extraSecrets {
		if s != "" {
			secrets = append(secrets, s)
		}
	}
	h.report.Secrets = secrets
}

// addSecret records one more string the sanitised Markdown must never carry,
// for what only a run can know (a listener address, a canary root). It is
// idempotent and ignores an empty string, so a caller need not guard every
// optional value.
func (h *harness) addSecret(s string) {
	if s == "" {
		return
	}
	h.extraSecrets = appendUnique(h.extraSecrets, s)
}

// registerSession remembers a created session for teardown.
func (h *harness) registerSession(sess *kit.Session) {
	h.opened[sess.ID] = openedSession{machine: sess.Machine, runtime: sess.Runtime}
}

// machine returns the wire row for a machine id, if the fleet named it.
func (h *harness) machineRow(id kit.MachineID) (kit.MachineItem, bool) {
	it, ok := h.machines[id]
	return it, ok
}

// runtimeRows returns the runtime rows for one machine. A peer's rows come
// from its own service when they were read (peerRuntime), because the entry's
// `/v1/runtimes` is not guaranteed to carry them; the entry falls back to the
// fleet rows filtered by machine.
func (h *harness) runtimeRows(machine kit.MachineID) []kit.RuntimeRow {
	if rows, ok := h.peerRuntime[machine]; ok && len(rows) > 0 {
		return rows
	}
	var out []kit.RuntimeRow
	for _, row := range h.runtimes {
		if row.Machine == machine {
			out = append(out, row)
		}
	}
	return out
}

// runtimeRow returns one machine's row for a runtime.
func (h *harness) runtimeRow(machine kit.MachineID, runtime kit.RuntimeID) (kit.RuntimeRow, bool) {
	for _, row := range h.runtimeRows(machine) {
		if row.Machine == machine && row.Runtime == runtime {
			return row, true
		}
	}
	return kit.RuntimeRow{}, false
}

func key(machine kit.MachineID, runtime kit.RuntimeID) string {
	return string(machine) + "/" + string(runtime)
}

// readToken reads the bearer token from a file, expanding a leading `~/`.
func readToken(path, home string) (string, error) {
	p := kit.ExpandHome(path, home)
	raw, err := os.ReadFile(p)
	if err != nil {
		return "", fmt.Errorf("token file: %w", err)
	}
	tok := strings.TrimSpace(string(raw))
	if tok == "" {
		return "", errors.New("token file is empty")
	}
	return tok, nil
}

// loadLedger reads e2e/live/ledger.json (the test's working directory). A
// missing file is an empty ledger, not an error: the seed is deliberately bare.
func loadLedger() (*kit.Ledger, error) {
	path := "ledger.json"
	if dir := os.Getenv("MUSTER_E2E_LEDGER"); dir != "" {
		path = dir
	}
	led, err := kit.LoadLedgerFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return kit.LoadLedger([]byte("[]"))
		}
		return nil, fmt.Errorf("ledger %s: %w", path, err)
	}
	return led, nil
}

// watchInterrupt turns Ctrl-C into a run cancellation, so teardown still runs.
func watchInterrupt(cancel context.CancelFunc) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, os.Interrupt)
	<-ch
	fmt.Fprintln(os.Stderr, "live suite: interrupted; finishing teardown")
	cancel()
}

func flagWasSet(name string) bool {
	set := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == name {
			set = true
		}
	})
	return set
}

func testTimeout() time.Duration {
	f := flag.Lookup("test.timeout")
	if f == nil {
		return 0
	}
	d, err := time.ParseDuration(f.Value.String())
	if err != nil {
		return 0
	}
	return d
}

// command renders the documented invocation for a tier, for a refusal message.
func command(tier string) string {
	if tier == tierDisruptive {
		return "MUSTER_E2E_LIVE=1 MUSTER_E2E_TIER=disruptive MUSTER_E2E_DISRUPTIVE=1 go test -tags live -count=1 -v -timeout 60m ./e2e/live/"
	}
	if tier == tierFull {
		return "MUSTER_E2E_LIVE=1 MUSTER_E2E_TIER=full go test -tags live -count=1 -v -timeout 90m ./e2e/live/"
	}
	return "MUSTER_E2E_LIVE=1 go test -tags live -count=1 -v -timeout 20m ./e2e/live/"
}
