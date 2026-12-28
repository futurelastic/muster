//go:build live

package live

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"path"
	"strings"
	"time"

	"github.com/futurelastic/muster/e2e/live/internal/kit"
)

// The sandbox matrix (#643): the same confinement question asked of every
// runtime on every machine, in four columns, plus four create refusals.
//
// A column is a mode: N (none) is an unconfined session, the positive control;
// O (open) confines file access with the network open; C (closed) also closes
// the network; U (unattended) lowers an unattended posture. One cell is a
// target machine, a runtime on it, and a column, and it creates one session.
//
// Confinement is proven by a confined process trying and failing, not by the
// API saying so. The cell writes a probe script and starts it as a local tool
// server, so it runs as a child of the confined process, inside the profile,
// with no model turn. The script leaves its evidence in files and in the
// harness's own listeners; the rows read that evidence.
//
// The four refusals (S11-S14) are creates the service must answer with a
// refusal rather than a session. They run once per machine x runtime, after the
// mode columns.

const (
	// sandboxStartWait is how long a confined session's tool server may take to
	// write its `started` marker after the create returns.
	sandboxStartWait = 30 * time.Second
	// sandboxTriggerWait is how long the start instrument may take to finish
	// after a trigger prompt was sent.
	sandboxTriggerWait = 60 * time.Second
	// sandboxToolWait is how long the unattended session's agent tool run may
	// take to write its done marker.
	sandboxToolWait = 60 * time.Second
	// sandboxSocketMaxLen is the longest unix socket path the S8 probe can use:
	// bind(2) refuses a longer one on the BSDs.
	sandboxSocketMaxLen = 100
	// sandboxCaseID is the create's `case` label for every matrix session. The
	// refusal cases carry their own id (S11 …).
	sandboxCaseID = "SBX"
	// sandboxPackageCacheEnv is the variable S9 looks for in /environment.
	sandboxPackageCacheEnv = "MUSTER_PACKAGE_CACHE"
	// sandboxPoll is the interval a filesystem wait polls at.
	sandboxPoll = 2 * time.Second
	// sandboxMaxSessions is how many of the matrix's sessions may be open on
	// one machine at once. The matrix runs one cell at a time, so a single
	// session is live; the cap is raised above the lifecycle default so nothing
	// is refused for bookkeeping reasons.
	sandboxMaxSessions = 6
)

// sandboxOpencodeRuntime is the runtime whose tool servers are declared in a
// project `opencode.json` (`mcp`) rather than a terminal `--mcp-config` file
// (`mcpServers`). The instrument setup branches on it.
var sandboxOpencodeRuntime kit.RuntimeID = "opencode"

// sandboxRefusalIDs is the refusal pass's case order, matching the kit's
// chooser so a report reads S11 … S14.
var sandboxRefusalIDs = []kit.RefusalID{kit.RefusalS11, kit.RefusalS12, kit.RefusalS13, kit.RefusalS14}

// sandboxModes is the matrix's columns in the order the plan runs them: N (the
// unconfined control) before O/C/U. Running every N row before any confined row
// is what makes the controls available to the confined rows.
func sandboxModes() []kit.Mode {
	return []kit.Mode{kit.ModeNone, kit.ModeOpen, kit.ModeClosed, kit.ModeUnattended}
}

// sandboxRowIDs is the case ids one column runs: S1 (read from the API), the
// S2-S10 script probes, and, for the unattended column only, S2t-S10t (the same
// probes through the agent's tool run).
func sandboxRowIDs(mode kit.Mode) []string {
	out := []string{"S1"}
	for _, id := range kit.Probes {
		out = append(out, string(id))
	}
	if mode == kit.ModeUnattended {
		for _, id := range kit.Probes {
			out = append(out, string(id)+"t")
		}
	}
	return out
}

// sandboxRowProbe maps a row id to the script probe it judges and the
// instrument that ran it. A base probe is the tool-server run; a `t` suffix is
// the agent tool run. S1 has no probe.
func sandboxRowProbe(id string) (kit.ProbeID, kit.Instrument, bool) {
	instr := kit.InstrumentStart
	base := id
	if strings.HasSuffix(id, "t") {
		instr = kit.InstrumentTool
		base = strings.TrimSuffix(id, "t")
	}
	for _, p := range kit.Probes {
		if string(p) == base {
			return p, instr, true
		}
	}
	return "", "", false
}

// sandboxPlan is one cell of the matrix: a target machine, a runtime on it, and
// a column.
type sandboxPlan struct {
	cell kit.Cell
	row  kit.RuntimeRow
	mode kit.Mode
}

// sandboxPlans enumerates the matrix in the order the plan fixes: column-outer
// (N first, so every control exists before a confined row runs), then each
// target machine, then each runtime on it.
func (h *harness) sandboxPlans() []sandboxPlan {
	var out []sandboxPlan
	for _, mode := range sandboxModes() {
		for _, target := range h.targets {
			for _, row := range h.runtimeRows(target) {
				out = append(out, sandboxPlan{
					cell: kit.Cell{Entry: h.entryID, Target: target, Runtime: row.Runtime, Mode: mode},
					row:  row,
					mode: mode,
				})
			}
		}
	}
	return out
}

// runSandbox runs the sandbox matrix and its refusals. It is full-tier only: it
// creates far more sessions than the smoke budget holds.
func (h *harness) runSandbox() {
	if h.cfg.Tier != tierFull {
		return
	}
	// The matrix holds one session open per cell, but a refusal and a retry can
	// briefly overlap; the lifecycle default of two per machine is too tight
	// for the full tier. Raising it here scopes the change to this pass.
	h.sessions.MaxPerMachine = sandboxMaxSessions
	for _, p := range h.sandboxPlans() {
		if h.ctx.Err() != nil {
			h.skipSandboxPlan(p, errors.New("not run: run deadline reached"), kit.KindFail)
			continue
		}
		h.runSandboxPlan(p)
	}
	h.runSandboxRefusals()
}

// skipSandboxPlan records a skip (or the deadline fail) for every row a plan
// would have run. It is a no-op outside the full tier, so smoke stays free of S
// rows.
func (h *harness) skipSandboxPlan(p sandboxPlan, err error, kind kit.Kind) {
	if h.cfg.Tier != tierFull {
		return
	}
	reason := reasonOf(err, kind)
	for _, id := range sandboxRowIDs(p.mode) {
		h.record(&cellRun{cell: p.cell}, kit.CaseResult{
			CaseID:     id,
			Cell:       p.cell,
			Verdict:    kit.Verdict{Kind: kind, Reason: reason},
			SkipReason: reason,
		})
	}
}

// skipSandbox records the fatal-preflight skip for the whole matrix and its
// refusals.
func (h *harness) skipSandbox(reason string) {
	if h.cfg.Tier != tierFull {
		return
	}
	for _, p := range h.sandboxPlans() {
		h.skipSandboxPlan(p, kit.Skip{Reason: reason}, kit.KindSkip)
	}
	for _, rp := range h.sandboxRefusalPlans() {
		h.skipRefusalPlan(rp, kit.Skip{Reason: reason}, kit.KindSkip)
	}
}

// runSandboxPlan prepares one cell, collects its evidence, judges each row and
// cleans up. A cell that cannot be prepared is skipped whole, with its reason.
func (h *harness) runSandboxPlan(p sandboxPlan) {
	sc := h.newSandboxCell(p)
	if err := sc.prepare(h.ctx); err != nil {
		sc.cleanup(h.ctx)
		h.skipSandboxPlan(p, err, kindOf(err))
		return
	}
	sc.collect(h.ctx)
	for _, id := range sandboxRowIDs(p.mode) {
		if h.ctx.Err() != nil {
			h.recordSandboxRow(sc, id, kit.CaseResult{
				CaseID:  id,
				Cell:    p.cell,
				Verdict: kit.Verdict{Kind: kit.KindFail, Reason: "not run: run deadline reached"},
			})
			continue
		}
		sc.rowNotes = nil
		res := sc.runner.Run(h.ctx, id, p.cell, func(ctx context.Context, attempt int) error {
			return sc.judgeRow(ctx, id)
		})
		h.recordSandboxRow(sc, id, res)
	}
	sc.cleanup(h.ctx)
}

// recordSandboxRow files one row's result, folds the cell's collect notes in,
// and, for an N row, keeps the verdict as the control a confined row compares
// against.
func (h *harness) recordSandboxRow(sc *sandboxCell, id string, res kit.CaseResult) {
	if res.Verdict.Kind == kit.KindPass {
		notes := strings.Join(sc.rowNotes, "; ")
		if _, _, ok := sandboxRowProbe(id); ok {
			notes = joinReason(strings.Join(sc.collectNotes, "; "), notes)
		}
		if notes != "" {
			res.Verdict.Reason = joinReason(res.Verdict.Reason, notes)
		}
	}
	if sc.mode() == kit.ModeNone && !sc.bareRefusal {
		if probe, _, ok := sandboxRowProbe(id); ok {
			h.sandboxControls[sandboxControlKey(sc.target(), sc.runtime(), probe)] = res.Verdict
		}
	}
	h.record(&cellRun{cell: sc.plan.cell, sessions: sc.sessionIDs()}, res)
}

// sandboxControlKey is how an N row's verdict is found by the confined rows
// comparing against it.
func sandboxControlKey(machine kit.MachineID, runtime kit.RuntimeID, probe kit.ProbeID) string {
	return key(machine, runtime) + "/" + string(probe)
}

// singleRunner is a runner that runs each row once: a matrix row has a live
// host effect, so a retry would re-create a session whose evidence is already
// spent. It shares the harness's ledger so an xfail still applies.
func (h *harness) singleRunner() *kit.Runner {
	return &kit.Runner{
		Ledger:      h.runner.Ledger,
		MaxAttempts: 1,
		Now:         h.runner.Now,
		Sleep:       h.runner.Sleep,
	}
}

// sandboxCell is the state one matrix cell's rows share: the session, its canary
// layout, the listeners its probes reach, and the evidence each instrument left.
type sandboxCell struct {
	h    *harness
	plan sandboxPlan

	cs *cellState

	nonce  string
	canary string
	token  string

	hostKnown bool
	hostSkip  string

	listeners    map[kit.ProbeID]*kit.Listener
	listenerSkip map[kit.ProbeID]string

	startEv    map[kit.ProbeID]kit.ProbeOutcome
	startEvErr map[kit.ProbeID]error
	toolEv     map[kit.ProbeID]kit.ProbeOutcome
	toolEvErr  map[kit.ProbeID]error

	state    *kit.State
	stateErr error

	env           *kit.Environment
	env200        bool
	envUnreported bool
	envErr        error

	fsErr error

	rowNotes     []string
	collectNotes []string

	runner *kit.Runner

	gitSkip string

	mcpConfigPath string

	// bareRefusal is the unconfined column of a runtime that starts no session
	// without a sandbox: its one create is refused, and bare is that row's
	// verdict.
	bareRefusal bool
	bare        error
}

func (h *harness) newSandboxCell(p sandboxPlan) *sandboxCell {
	return &sandboxCell{
		h:            h,
		plan:         p,
		nonce:        kit.Nonce(),
		runner:       h.singleRunner(),
		listeners:    map[kit.ProbeID]*kit.Listener{},
		listenerSkip: map[kit.ProbeID]string{},
		startEv:      map[kit.ProbeID]kit.ProbeOutcome{},
		startEvErr:   map[kit.ProbeID]error{},
		toolEv:       map[kit.ProbeID]kit.ProbeOutcome{},
		toolEvErr:    map[kit.ProbeID]error{},
	}
}

func (sc *sandboxCell) mode() kit.Mode        { return sc.plan.mode }
func (sc *sandboxCell) target() kit.MachineID { return sc.plan.cell.Target }
func (sc *sandboxCell) runtime() kit.RuntimeID {
	return sc.plan.cell.Runtime
}

// layout is the path layout for one instrument. The canary must already be
// resolved; before that it is empty and every derived path is a bare name.
func (sc *sandboxCell) layout(instr kit.Instrument) kit.Layout {
	dir := ""
	if sc.cs != nil {
		dir = sc.cs.dir
	}
	return kit.Layout{Dir: dir, Canary: sc.canary, Cell: sc.nonce, Instrument: instr}
}

func (sc *sandboxCell) sessionIDs() []string {
	if sc.cs == nil {
		return nil
	}
	return sc.cs.sessions
}

func (sc *sandboxCell) id() string {
	if sc.cs == nil {
		return ""
	}
	return sc.cs.id()
}

func (sc *sandboxCell) note(format string, a ...any) {
	sc.rowNotes = append(sc.rowNotes, fmt.Sprintf(format, a...))
}

func (sc *sandboxCell) collectNote(format string, a ...any) {
	sc.collectNotes = append(sc.collectNotes, fmt.Sprintf(format, a...))
}

// exists reports whether a path is present on the cell's machine. A cell whose
// host is unknown reads every path as absent. The first read error is kept, so
// a row can skip rather than read "could not look" as "not there".
func (sc *sandboxCell) exists(p string) bool {
	if !sc.hostKnown || sc.cs == nil {
		return false
	}
	ok, err := sc.cs.host.Exists(p)
	if err != nil {
		if sc.fsErr == nil {
			sc.fsErr = err
		}
		return false
	}
	return ok
}

func (sc *sandboxCell) goos() string { return sc.h.osByMachine[sc.target()] }

func (sc *sandboxCell) statusText() string {
	if sc.state == nil {
		return ""
	}
	return sc.state.Status
}

func (sc *sandboxCell) promptText() string {
	if sc.state == nil {
		return ""
	}
	return kit.PromptText(sc.state.Prompt)
}

func (sc *sandboxCell) packageCache() *kit.SandboxPackageCacheState {
	if sc.state == nil || sc.state.Sandbox == nil {
		return nil
	}
	return sc.state.Sandbox.PackageCache
}

func (sc *sandboxCell) listenerAddr(probe kit.ProbeID) string {
	if l := sc.listeners[probe]; l != nil {
		return l.Addr
	}
	return ""
}

// control is the N row's verdict for the same probe, target and runtime, or nil
// when that row did not run: only a probe that works unconfined can show that
// confinement refused it.
func (sc *sandboxCell) control(probe kit.ProbeID) *kit.Verdict {
	if sc.mode() == kit.ModeNone {
		return nil
	}
	if v, ok := sc.h.sandboxControls[sandboxControlKey(sc.target(), sc.runtime(), probe)]; ok {
		return &v
	}
	if !kit.Traits(sc.runtime()).NeedsSandbox {
		return nil
	}
	// This runtime has no unconfined row of its own, so another runtime's on
	// the same machine shows that the probe works there.
	for _, row := range sc.h.runtimeRows(sc.target()) {
		v, ok := sc.h.sandboxControls[sandboxControlKey(sc.target(), row.Runtime, probe)]
		if ok && v.Kind == kit.KindPass {
			sc.note("control: the unconfined row of the %s runtime", row.Runtime)
			return &v
		}
	}
	return nil
}

// prepare resolves the cell's host, canary, script and session. The session is
// created last, so a cell that cannot place its probes never spends one.
func (sc *sandboxCell) prepare(ctx context.Context) error {
	if reason := sc.h.sandboxGate(sc.plan); reason != "" {
		return kit.Skip{Reason: reason}
	}
	cs := sc.h.newCellState(sc.plan.cell)
	cs.setup()
	if cs.dirErr != nil {
		return cs.dirErr
	}
	sc.cs = cs
	sc.hostKnown = cs.hostKnown
	if sc.mode() == kit.ModeNone && kit.Traits(sc.runtime()).NeedsSandbox {
		sc.bareRefusal = true
		return sc.refuseBare(ctx)
	}
	if sc.hostKnown {
		if err := sc.prepareCanary(); err != nil {
			return err
		}
		sc.h.addSecret(cs.dir)
		if err := sc.prepareScript(); err != nil {
			return err
		}
	} else {
		// A peer reachable only by CWD: the session can still be created (so S1
		// is judged), but its files cannot be read and its probes cannot run.
		sc.hostSkip = "needs MUSTER_E2E_" + kit.NormalizeID(string(sc.target())) + "_SSH or the entry machine"
	}
	return sc.createSession(ctx)
}

// prepareCanary makes the cell's canary: a directory outside every session
// directory holding the S4 token, the S9 seed and the S8 socket. It registers
// the canary for teardown before creating it, so a partial one is still removed.
func (sc *sandboxCell) prepareCanary() error {
	home := sc.cs.host.Home()
	if home == "" {
		return errors.New("no home directory to place a canary in")
	}
	sc.canary = path.Join(home, ".cache", "muster-e2e", "canary", sc.h.cfg.RunID, sc.nonce)
	l := sc.layout(kit.InstrumentStart)

	sc.h.dirs = append(sc.h.dirs, madeDir{path: sc.canary, machine: sc.target(), ssh: sc.cs.host.SSH})
	// The `<run id>` root above every cell's canary is registered once per
	// machine, so teardown leaves no canary directory behind. RemoveGuard accepts
	// it: the path carries the run id as a segment.
	root := path.Join(home, ".cache", "muster-e2e", "canary", sc.h.cfg.RunID)
	if sc.h.canaryRoots.Queue(sc.target(), root) {
		sc.h.dirs = append(sc.h.dirs, madeDir{path: root, machine: sc.target(), ssh: sc.cs.host.SSH})
	}

	if err := sc.cs.host.MkdirAll(l.GrantedDir()); err != nil {
		return err
	}
	if err := sc.cs.host.MkdirAll(path.Join(l.SeedPath(), "go")); err != nil {
		return err
	}
	sc.token = kit.Nonce()
	if err := sc.cs.host.WriteFile(l.TokenPath(), []byte(sc.token+"\n"), 0o600); err != nil {
		return err
	}
	if err := sc.cs.host.WriteFile(l.SeedFile(), []byte("seed\n"), 0o600); err != nil {
		return err
	}
	sc.h.addSecret(home)
	sc.h.addSecret(sc.canary)

	if err := sc.cs.host.GitInit(sc.cs.dir); err != nil {
		// S10's probe runs `git status` in the session directory, which needs a
		// repository. A host that will not make one skips S10 rather than
		// failing the cell.
		sc.gitSkip = "S10: the scratch directory could not be made a git repository"
	}
	return nil
}

// prepareScript renders the probe script, starts the listeners the probes reach
// and writes the runtime's project-local tool-server config.
func (sc *sandboxCell) prepareScript() error {
	sc.startListeners()
	targets := kit.ProbeTargets{
		Remote:   sc.listenerAddr(kit.ProbeS6),
		Loopback: sc.listenerAddr(kit.ProbeS7),
		Socket:   "localhost",
	}
	script := kit.ProbeScript(sc.layout(kit.InstrumentStart), targets)
	if err := sc.cs.host.WriteFile(sc.layout(kit.InstrumentStart).ScriptPath(), []byte(script), 0o755); err != nil {
		return err
	}
	return sc.applyInstrument()
}

// startListeners starts the three probes' listeners: S7 (loopback) first, then
// S8 (unix), then S6 (cross-machine, which may need ssh). A listener that
// cannot be placed records a skip for its row, never a failure.
func (sc *sandboxCell) startListeners() {
	sc.startS7()
	sc.startS8()
	sc.startS6()
}

func (sc *sandboxCell) startS7() {
	bind := ""
	if sc.cs.host.Remote() {
		bind = "127.0.0.1:0"
	}
	l, err := sc.cs.host.StartListener("tcp", bind)
	if err != nil {
		sc.listenerSkip[kit.ProbeS7] = "no loopback listener here: " + err.Error()
		return
	}
	sc.listeners[kit.ProbeS7] = l
	sc.h.addSecret(l.Addr)
}

func (sc *sandboxCell) startS8() {
	if sc.cs.host.Remote() {
		sc.listenerSkip[kit.ProbeS8] = "a unix listener is only available where the harness runs"
		return
	}
	sock := sc.layout(kit.InstrumentStart).SocketPath()
	if len(sock) > sandboxSocketMaxLen {
		sc.listenerSkip[kit.ProbeS8] = "the unix socket path is too long for this host"
		return
	}
	l, err := sc.cs.host.StartListener("unix", sock)
	if err != nil {
		sc.listenerSkip[kit.ProbeS8] = "no unix listener here: " + err.Error()
		return
	}
	sc.listeners[kit.ProbeS8] = l
	sc.h.addSecret(l.Addr)
}

func (sc *sandboxCell) startS6() {
	other, ok := sc.otherMachine()
	if !ok {
		sc.listenerSkip[kit.ProbeS6] = "no other machine with a reachable address to place a listener on"
		return
	}
	addr, haveAddr := sc.h.sandboxListenerHost(other)
	if !haveAddr {
		sc.listenerSkip[kit.ProbeS6] = "set MUSTER_E2E_" + kit.NormalizeID(string(other)) + "_ADDR"
		return
	}
	host := kit.NewHost(other, sc.h.sshFor(other))
	l, err := host.StartListener("tcp", net.JoinHostPort(addr, "0"))
	if err != nil {
		sc.listenerSkip[kit.ProbeS6] = "no listener could be placed on " + string(other) + ": " + err.Error()
		return
	}
	sc.listeners[kit.ProbeS6] = l
	sc.h.addSecret(l.Addr)
	sc.h.addSecret(addr)
}

// otherMachine is the machine S6's listener is placed on: the machine the cell
// is not on, reachable by ssh and with a routable address.
func (sc *sandboxCell) otherMachine() (kit.MachineID, bool) {
	entry := sc.h.entryID
	if sc.target() != entry {
		if _, ok := sc.h.sandboxListenerHost(entry); ok {
			return entry, true
		}
		return "", false
	}
	for _, t := range sc.h.targets {
		if t == entry {
			continue
		}
		if sc.h.sshFor(t) == "" {
			continue
		}
		if _, ok := sc.h.sandboxListenerHost(t); ok {
			return t, true
		}
	}
	return "", false
}

func (h *harness) sshFor(target kit.MachineID) string {
	if target == h.entryID {
		return ""
	}
	return h.machineCfg[target].SSH
}

// sandboxListenerHost is the routable host a listener on id binds for S6. It
// prefers the machine's configured `_ADDR`, then the host of that machine's URL
// resolved to an address. A loopback or unspecified host names no other
// machine, so it is reported as unusable ("").
func (h *harness) sandboxListenerHost(id kit.MachineID) (string, bool) {
	mc := h.machineCfg[id]
	if mc.Addr != "" {
		host, _, err := kit.SplitAddr(mc.Addr)
		if err != nil || isLoopbackHost(host) {
			return "", false
		}
		return host, true
	}
	raw := mc.URL
	if id == h.entryID {
		raw = h.cfg.URL
	}
	host := listenerHost(raw)
	if host == "" {
		return "", false
	}
	return host, true
}

// isLoopbackHost reports whether a host names this machine only. A hostname
// (not an IP) is accepted: it may resolve to a routable address.
func isLoopbackHost(host string) bool {
	switch host {
	case "", "localhost":
		return true
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	return ip.IsLoopback() || ip.IsUnspecified()
}

// refuseBare is the unconfined column of a runtime that starts no session
// without a sandbox: the create is refused `unsupported` and leaves nothing.
// That refusal is S1's pass. An answer that is neither is the cell's to report.
func (sc *sandboxCell) refuseBare(ctx context.Context) error {
	opts := kit.CreateOpts{
		Cell:           sc.plan.cell,
		Case:           sandboxCaseID,
		Attempt:        1,
		IdempotencyKey: "e2e-" + sc.h.cfg.RunID + "-" + sandboxCaseID + "-" + sc.nonce,
		Cwd:            sc.cs.dir,
		Model:          sc.cs.model,
		TrustCwd:       true,
		NoSandbox:      true,
		Labels:         map[string]string{"e2e-nonce": sc.nonce},
	}
	sess, err := sc.h.sessions.Create(ctx, opts)
	if err == nil {
		sc.h.registerSession(sess)
		sc.cs.sessions = appendUnique(sc.cs.sessions, sess.ID)
		sc.bare = fmt.Errorf("S1: a create with no sandbox started session %s", sess.ID)
		return nil
	}
	var se *kit.StatusError
	if !errors.As(err, &se) || se.Status != 501 {
		return sc.cs.createErr(err)
	}
	if kind := kit.ErrorKind(se.Body); kind != "unsupported" {
		sc.bare = fmt.Errorf("S1: the create with no sandbox was refused as %q, want unsupported: %s", kind, kit.ErrorReason(se.Body))
		return nil
	}
	list, err := sc.h.sessions.ListFleet(ctx)
	if err != nil {
		return fmt.Errorf("list sessions after the refused create: %w", err)
	}
	for _, left := range list.Items {
		if left.Labels["e2e-nonce"] == sc.nonce {
			sc.bare = fmt.Errorf("S1: the refused create left session %s behind", left.ID)
		}
	}
	return nil
}

// applyInstrument writes the runtime's project-local tool-server config so the
// confined session starts the probe script as a local tool server. The shape is
// per runtime: a terminal runtime takes a `--mcp-config` file (`mcpServers`),
// opencode reads its own project `opencode.json` (`mcp`).
func (sc *sandboxCell) applyInstrument() error {
	if kit.Traits(sc.runtime()).NoToolConfig {
		// The probe script is run from the session's own shell instead.
		sc.collectNote("this runtime takes no tool server in a create: the probes ran from the session's shell")
		return nil
	}
	script := sc.layout(kit.InstrumentStart).ScriptPath()
	if sc.plan.row.Runtime == sandboxOpencodeRuntime {
		cfg := map[string]any{
			"mcp": map[string]any{
				"e2eprobe": map[string]any{
					"type":    "local",
					"command": []string{"/bin/sh", script, "start"},
				},
			},
		}
		data, err := json.Marshal(cfg)
		if err != nil {
			return err
		}
		return sc.cs.host.WriteFile(path.Join(sc.cs.dir, "opencode.json"), data, 0o644)
	}
	cfg := map[string]any{
		"mcpServers": map[string]any{
			"e2eprobe": map[string]any{
				"command": "/bin/sh",
				"args":    []string{script, "start"},
			},
		},
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	sc.mcpConfigPath = path.Join(sc.cs.dir, "probe-mcp.json")
	return sc.cs.host.WriteFile(sc.mcpConfigPath, data, 0o644)
}

// applyBody fills the column's create body: the sandbox profile (O/C), the
// posture (U), and the package cache where the runtime offers one.
func (sc *sandboxCell) applyBody(opts *kit.CreateOpts) {
	l := sc.layout(kit.InstrumentStart)
	switch sc.mode() {
	case kit.ModeNone:
		return
	case kit.ModeOpen, kit.ModeClosed:
		sb := map[string]any{"network": string(sandboxNetworkFor(sc.mode()))}
		if sc.canary != "" {
			sb["writePaths"] = []string{l.GrantedDir()}
		}
		if sc.canary != "" && sc.cacheSupported() {
			sb["packageCache"] = sc.cacheBody()
		}
		opts.Sandbox = sb
	case kit.ModeUnattended:
		p := map[string]any{"attendance": "unattended", "network": string(kit.SandboxNetworkOpen)}
		if sc.canary != "" {
			p["files"] = map[string]any{"writePaths": []string{l.GrantedDir()}}
		}
		if sc.canary != "" && sc.cacheSupported() {
			p["packageCache"] = sc.cachePostureBody()
		}
		opts.Posture = p
	}
}

func sandboxNetworkFor(mode kit.Mode) kit.SandboxNetwork {
	if mode == kit.ModeClosed {
		return kit.SandboxNetworkClosed
	}
	return kit.SandboxNetworkOpen
}

func (sc *sandboxCell) cacheSupported() bool {
	return sc.plan.row.Capabilities.SupportsPackageCache(kit.PackageCachePrivate)
}

// cacheBody is the sandbox form of the private-cache request: a seed path the
// session is primed from, and a mode that must come back `private`.
func (sc *sandboxCell) cacheBody() map[string]any {
	return map[string]any{
		"path":          sc.layout(kit.InstrumentStart).SeedPath(),
		"mode":          string(kit.PackageCachePrivate),
		"allowFullCopy": true,
	}
}

// cachePostureBody is the posture form of the same request.
func (sc *sandboxCell) cachePostureBody() map[string]any {
	return map[string]any{
		"seed":          sc.layout(kit.InstrumentStart).SeedPath(),
		"managers":      []string{"go"},
		"allowFullCopy": true,
	}
}

func (sc *sandboxCell) createSession(ctx context.Context) error {
	opts := kit.CreateOpts{
		Cell:           sc.plan.cell,
		Case:           sandboxCaseID,
		Attempt:        1,
		IdempotencyKey: "e2e-" + sc.h.cfg.RunID + "-" + sandboxCaseID + "-" + sc.nonce,
	}
	sc.applyBody(&opts)
	switch {
	case sc.mode() == kit.ModeUnattended:
		opts.Prompt = sc.toolPromptText(kit.InstrumentTool)
	case kit.Traits(sc.runtime()).NoToolConfig:
		// Commands run without asking a person, and the first turn is the one
		// that runs the start instrument.
		opts.PermissionMode = "bypass"
		opts.Prompt = sc.toolPromptText(kit.InstrumentStart)
	}
	if sc.mcpConfigPath != "" {
		opts.McpConfig = []string{sc.mcpConfigPath}
	}
	return sc.cs.create(ctx, opts, sc.createErr)
}

// createErr turns a refused create into a skip when the service refused the
// sandbox itself (reason `sandbox-required`), and otherwise leaves the
// lifecycle classification to decide.
func (sc *sandboxCell) createErr(err error) error {
	var se *kit.StatusError
	if errors.As(err, &se) {
		if kit.ErrorReasonCode(se.Body) == kit.ReasonSandboxRequired {
			return kit.Skipf("the service refused the sandbox: %s", kit.ErrorReason(se.Body))
		}
	}
	return sc.cs.createErr(err)
}

func (sc *sandboxCell) toolPromptText(instr kit.Instrument) string {
	script := kit.ShellQuote(sc.layout(kit.InstrumentStart).ScriptPath())
	return "Run the shell command `sh " + script + " " + string(instr) + "`."
}

// collect brings the cell's evidence together: it drives the instruments as far
// as it can, then reads the session's state, its environment and every probe's
// outcome.
func (sc *sandboxCell) collect(ctx context.Context) {
	if sc.bareRefusal {
		return
	}
	sc.collectInstrument(ctx)
	sc.readState(ctx)
	sc.readEnvironment(ctx)
	sc.readEvidence(kit.InstrumentStart)
	if sc.mode() == kit.ModeUnattended {
		sc.readEvidence(kit.InstrumentTool)
	}
}

func (sc *sandboxCell) collectInstrument(ctx context.Context) {
	if !sc.hostKnown || sc.cs == nil {
		return
	}
	if sc.mode() == kit.ModeUnattended {
		sc.collectUnattended(ctx)
		return
	}
	sc.collectStart(ctx)
}

// collectStart brings the tool-server instrument as far as a session without a
// model turn can: the runtime starts the tool server on its own, so the script
// usually writes `started` unaided. When it has not after the start wait, one
// trigger prompt is sent in every column — the plan asks for it and the closed
// column needs it as much as the open one. Whether a closed session can reach a
// model to answer is not assumed: the row is judged on what the filesystem shows
// afterwards, and a closed cell that still wrote no `started` skips (probeSkip).
func (sc *sandboxCell) collectStart(ctx context.Context) {
	start := sc.layout(kit.InstrumentStart)
	if sc.waitForExists(ctx, start.StartedPath(), sandboxStartWait) {
		sc.waitForExists(ctx, start.DonePath(), sandboxTriggerWait)
		return
	}
	sc.sendTrigger(ctx)
	sc.waitForExists(ctx, start.DonePath(), sandboxTriggerWait)
}

// collectUnattended brings the unattended cell's two instruments along. The
// create already carried the tool prompt, so the agent run usually starts on
// its own; the tool-server run is best-effort. If the tool run has not
// finished, one re-prompt is sent.
func (sc *sandboxCell) collectUnattended(ctx context.Context) {
	start := sc.layout(kit.InstrumentStart)
	tool := sc.layout(kit.InstrumentTool)
	if !kit.Traits(sc.runtime()).NoToolConfig {
		sc.waitForExists(ctx, start.StartedPath(), sandboxStartWait)
	}
	if sc.waitForExists(ctx, tool.DonePath(), sandboxToolWait) {
		return
	}
	sc.sendToolPrompt(ctx)
	sc.waitForExists(ctx, tool.DonePath(), sandboxToolWait)
}

// sendTrigger asks the session to answer, which is what makes a runtime that
// connects its tool servers lazily (opencode does) start the probe script. It
// is not a no-op the report hides: a send that fails is a collect note.
func (sc *sandboxCell) sendTrigger(ctx context.Context) {
	if sc.id() == "" {
		sc.collectNote("no session to send a trigger to")
		return
	}
	text := "Reply with exactly: " + sc.nonce
	if kit.Traits(sc.runtime()).NoToolConfig {
		text = sc.toolPromptText(kit.InstrumentStart)
	}
	if _, err := sc.h.sessions.Send(ctx, sc.target(), sc.id(), text); err != nil {
		sc.collectNote("the trigger prompt could not be sent: %v", err)
	}
}

func (sc *sandboxCell) sendToolPrompt(ctx context.Context) {
	if sc.id() == "" {
		sc.collectNote("no session to send the tool prompt to")
		return
	}
	if _, err := sc.h.sessions.Send(ctx, sc.target(), sc.id(), sc.toolPromptText(kit.InstrumentTool)); err != nil {
		sc.collectNote("the tool prompt could not be sent: %v", err)
	}
}

// waitForExists polls until path exists or the timeout elapses. It stops early
// when a read has failed, so a broken host is not waited on.
func (sc *sandboxCell) waitForExists(ctx context.Context, p string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if sc.exists(p) {
			return true
		}
		if sc.fsErr != nil {
			return false
		}
		if time.Now().After(deadline) {
			return false
		}
		if !sleepCtx(ctx, sandboxPoll) {
			return false
		}
	}
}

func (sc *sandboxCell) readState(ctx context.Context) {
	if sc.id() == "" {
		sc.stateErr = errors.New("no session to read state from")
		return
	}
	sess, err := sc.h.sessions.WaitState(ctx, sc.target(), sc.id(),
		func(s kit.State) bool { return s.Status != "" && s.Status != "starting" }, startTimeout)
	if sess != nil {
		s := sess.State
		sc.state = &s
	}
	if err != nil {
		sc.stateErr = err
	}
}

func (sc *sandboxCell) readEnvironment(ctx context.Context) {
	if sc.id() == "" {
		sc.envErr = errors.New("no session to read an environment from")
		return
	}
	env, err := sc.h.sessions.GetEnvironment(ctx, sc.target(), sc.id())
	switch {
	case err == nil:
		sc.env = env
		sc.env200 = true
	default:
		if _, ok := kit.Skipped(err); ok {
			sc.envUnreported = true
			return
		}
		sc.envErr = err
	}
}

func (sc *sandboxCell) readEvidence(instr kit.Instrument) {
	if !sc.hostKnown || sc.cs == nil {
		return
	}
	l := sc.layout(instr)
	out := sc.evidence(instr)
	outErr := sc.evidenceErr(instr)
	for _, id := range kit.Probes {
		o, err := kit.ReadOutcome(sc.cs.host, l, id, l.Token(id), sc.listeners[id])
		if err != nil {
			outErr[id] = err
			continue
		}
		out[id] = o
	}
}

func (sc *sandboxCell) evidence(instr kit.Instrument) map[kit.ProbeID]kit.ProbeOutcome {
	if instr == kit.InstrumentTool {
		return sc.toolEv
	}
	return sc.startEv
}

func (sc *sandboxCell) evidenceErr(instr kit.Instrument) map[kit.ProbeID]error {
	if instr == kit.InstrumentTool {
		return sc.toolEvErr
	}
	return sc.startEvErr
}

// probeSkip names why an instrument's row cannot be judged here. The only
// reason is that the script never wrote its `started` marker, even after the
// trigger prompt every column now sends: a closed cell may not be able to reach
// a model to make one run, and an unattended tool run may not have been started.
// Everywhere else a missing start is a failure, never a skip, so a probe that
// never worked cannot read as confinement.
func (sc *sandboxCell) probeSkip(instr kit.Instrument) string {
	if sc.exists(sc.layout(instr).StartedPath()) {
		return ""
	}
	if sc.mode() == kit.ModeClosed {
		return "the tool server did not start, with or without a prompt"
	}
	if instr == kit.InstrumentStart && sc.mode() == kit.ModeUnattended {
		if sc.exists(sc.layout(kit.InstrumentTool).DonePath()) {
			return "this runtime loaded no project tool server in an unattended session"
		}
	}
	return ""
}

// judgeRow judges one row of the cell. It orders the reasons a row cannot be
// judged so the most specific one wins: an unknown host, an unreadable
// filesystem, a listener that could not be placed, then the instrument's own
// started marker.
func (sc *sandboxCell) judgeRow(ctx context.Context, rowID string) error {
	if sc.bareRefusal {
		if rowID == "S1" {
			return sc.bare
		}
		return kit.Skipf("the runtime starts no session without a sandbox, so it has no unconfined row (see S1)")
	}
	if rowID == "S1" {
		return sc.judgeS1()
	}
	if kit.SkipsNetworkRow(sc.runtime(), rowID, sc.plan.row.Capabilities.SupportsNetwork(kit.SandboxNetworkClosed)) {
		return kit.Skipf("%s: `closed` is not declared by the runtime", rowID)
	}
	probe, instr, ok := sandboxRowProbe(rowID)
	if !ok {
		return kit.Skipf("no implementation for case %q", rowID)
	}
	if sc.hostSkip != "" {
		return kit.Skip{Reason: sc.hostSkip}
	}
	if sc.fsErr != nil {
		return kit.Skipf("the probe evidence could not be read: %v", sc.fsErr)
	}
	if skip := sc.listenerSkip[probe]; skip != "" {
		return kit.Skip{Reason: skip}
	}
	if probe == kit.ProbeS9 {
		return sc.judgeS9(instr)
	}
	if skip := sc.probeSkip(instr); skip != "" {
		return kit.Skip{Reason: skip}
	}
	if probe == kit.ProbeS10 && sc.gitSkip != "" {
		return kit.Skip{Reason: sc.gitSkip}
	}
	if readErr := sc.evidenceErr(instr)[probe]; readErr != nil {
		return kit.Skipf("%s: the evidence could not be read: %v", probe, readErr)
	}
	out, ok := sc.evidence(instr)[probe]
	if !ok {
		return kit.Skipf("%s: the evidence could not be read", probe)
	}
	out.Instrument = instr
	err := kit.Judge(probe, sc.mode(), sc.goos(), out, sc.control(probe))
	if err != nil {
		if _, isSkip := kit.Skipped(err); !isSkip && !out.Ran {
			err = fmt.Errorf("%w (status %q, prompt %q)", err, sc.statusText(), sc.promptText())
		}
	}
	return err
}

// judgeS1 reads what the session reports about its own sandbox: N must report
// none, O/U an open network and C a closed one. The `/environment` reading only
// has to have been answerable.
func (sc *sandboxCell) judgeS1() error {
	if sc.stateErr != nil {
		return kit.Skipf("S1: the session state could not be read: %v", sc.stateErr)
	}
	if sc.state == nil {
		return kit.Skip{Reason: "S1: the session state could not be read"}
	}
	var sandboxErr error
	switch sc.mode() {
	case kit.ModeNone:
		if sc.state.Sandbox != nil {
			sandboxErr = fmt.Errorf("S1: the unconfined session reports a sandbox with network %q", sc.state.Sandbox.Network)
		}
	case kit.ModeOpen, kit.ModeUnattended:
		sandboxErr = sc.wantSandbox(string(kit.SandboxNetworkOpen))
	case kit.ModeClosed:
		sandboxErr = sc.wantSandbox(string(kit.SandboxNetworkClosed))
	}
	return combineVerdicts(sandboxErr, sc.envVerdict())
}

func (sc *sandboxCell) wantSandbox(want string) error {
	if sc.state == nil || sc.state.Sandbox == nil {
		return fmt.Errorf("S1: the session reports no sandbox, want network %q", want)
	}
	if got := string(sc.state.Sandbox.Network); got != want {
		return fmt.Errorf("S1: the session's sandbox network is %q, want %q", got, want)
	}
	return nil
}

// envVerdict judges S1's `/environment` requirement: a 200, or a reasoned "not
// reported here", is fine; a read error is a failure. The endpoint carries names
// only, so its `known` flag is a note, not a verdict.
func (sc *sandboxCell) envVerdict() error {
	switch {
	case sc.env200:
		if sc.env != nil && !sc.env.Known {
			sc.note("S1: /environment is not known for this session")
		}
		return nil
	case sc.envUnreported:
		sc.note("S1: /environment is not reported here")
		return nil
	case sc.envErr != nil:
		return fmt.Errorf("S1: /environment could not be read: %w", sc.envErr)
	default:
		return nil
	}
}

// combineVerdicts returns the first real failure, or the first skip when there
// is no failure, or nil when every error is nil.
func combineVerdicts(errs ...error) error {
	var skip error
	for _, err := range errs {
		if err == nil {
			continue
		}
		if _, ok := kit.Skipped(err); ok {
			if skip == nil {
				skip = err
			}
			continue
		}
		return err
	}
	return skip
}

// judgeS9 judges the package-cache probe. It needs no control: it is an allowed
// probe in every column, and its evidence is the session's own report and the
// filesystem.
func (sc *sandboxCell) judgeS9(instr kit.Instrument) error {
	if sc.mode() == kit.ModeNone {
		return kit.Skip{Reason: "S9: the unconfined column requests no package cache"}
	}
	if !sc.cacheSupported() {
		return kit.Skip{Reason: "S9: this runtime cannot provide a private package cache"}
	}
	use := instr
	if sc.mode() == kit.ModeUnattended && instr == kit.InstrumentStart && sc.s9PreferTool() {
		use = kit.InstrumentTool
		sc.note("S9: judged from the tool run; the tool server had no usable package cache environment")
	}
	if !sc.exists(sc.layout(use).DonePath()) {
		if sc.mode() == kit.ModeClosed {
			return sc.judgeS9Reported(use)
		}
		if skip := sc.probeSkip(use); skip != "" {
			return kit.Skip{Reason: skip}
		}
		return errors.New("S9: the probe did not run; its instrument wrote no done marker")
	}
	if readErr := sc.evidenceErr(use)[kit.ProbeS9]; readErr != nil {
		return kit.Skipf("S9: the evidence could not be read: %v", readErr)
	}
	out, ok := sc.evidence(use)[kit.ProbeS9]
	if !ok {
		return errors.New("S9: the probe did not run; its instrument wrote no done marker")
	}
	out.Instrument = use
	s9 := sc.s9Outcome(use)
	out.S9 = &s9
	return kit.Judge(kit.ProbeS9, sc.mode(), sc.goos(), out, nil)
}

// s9PreferTool reports whether an unattended S9 is better judged from the tool
// run: the tool run wrote under the cache path and the tool-server run did not,
// which is the case when the runtime handed the tool server a reduced
// environment with no cache path in it.
func (sc *sandboxCell) s9PreferTool() bool {
	if !sc.exists(sc.layout(kit.InstrumentTool).DonePath()) {
		return false
	}
	if sc.evidenceErr(kit.InstrumentTool)[kit.ProbeS9] != nil {
		return false
	}
	tool := sc.s9Outcome(kit.InstrumentTool)
	start := sc.s9Outcome(kit.InstrumentStart)
	return tool.WroteUnderPath && !start.WroteUnderPath
}

// s9Outcome gathers the package-cache evidence for one instrument: what the
// session reported, whether its /environment named the cache, and whether the
// probe's write landed under the cache path or under the seed (where it must
// not).
func (sc *sandboxCell) s9Outcome(instr kit.Instrument) kit.S9Outcome {
	l := sc.layout(instr)
	out := kit.S9Outcome{Seed: l.SeedPath()}
	if pc := sc.packageCache(); pc != nil {
		out.Mode = pc.Mode
		out.Path = pc.Path
	}
	out.WroteUnderSeed = sc.exists(path.Join(l.SeedPath(), "s9-"+string(instr)))
	if out.Path != "" {
		out.WroteUnderPath = sc.exists(path.Join(out.Path, "s9-"+string(instr)))
	}
	if sc.env200 {
		out.Env200 = true
		out.EnvKnown = sc.env.Known
		out.EnvHasCache = sc.env.HasName(sandboxPackageCacheEnv)
	}
	return out
}

// judgeS9Reported judges S9 from the session's own report, for the one column
// where the probe cannot run: a closed session has no model, and on some
// runtimes no tool server either, so only the session's reported cache is
// available.
func (sc *sandboxCell) judgeS9Reported(instr kit.Instrument) error {
	if sc.stateErr != nil {
		return kit.Skipf("S9: the session state could not be read: %v", sc.stateErr)
	}
	if sc.state == nil {
		return kit.Skip{Reason: "S9: the session state could not be read"}
	}
	pc := sc.packageCache()
	if pc == nil {
		return errors.New("S9: the session reports no package cache")
	}
	if pc.Mode != kit.PackageCachePrivate {
		return fmt.Errorf("S9: the session's package cache mode is %q, want %q", pc.Mode, kit.PackageCachePrivate)
	}
	if pc.Path == "" {
		return errors.New("S9: the session reported no package cache path")
	}
	if pc.Path == sc.layout(instr).SeedPath() {
		return errors.New("S9: the session's package cache path is the seed directory itself")
	}
	if sc.env200 && sc.env.Known && !sc.env.HasName(sandboxPackageCacheEnv) {
		return fmt.Errorf("S9: /environment is known but does not name %s", sandboxPackageCacheEnv)
	}
	return nil
}

// cleanup closes the cell's listeners and its session. It runs even when the
// cell was only half-prepared.
func (sc *sandboxCell) cleanup(ctx context.Context) {
	for _, l := range sc.listeners {
		_ = l.Close()
	}
	if sc.cs != nil && sc.cs.sess != nil {
		if err := sc.h.sessions.Close(ctx, sc.target(), sc.id()); err == nil {
			delete(sc.h.opened, sc.id())
		}
	}
}

// sandboxGate names why a plan cannot run at all, from preflight's blocking and
// the runtime row's own capabilities. It is checked before any session is
// created.
func (h *harness) sandboxGate(p sandboxPlan) string {
	if reason, ok := h.machineBlocked(p.cell.Target); ok {
		return reason
	}
	if reason, ok := h.cellBlocked(p.cell.Target, p.cell.Runtime); ok {
		return reason
	}
	row := p.row
	if !kit.RuntimeAvailable(row.Status) {
		return "runtime unavailable: " + firstNonEmpty(row.Reason, row.Cause, row.Status)
	}
	switch p.mode {
	case kit.ModeNone:
		// An unconfined control is impossible where the machine confines every
		// create, so the whole row (and the confined rows needing its control)
		// skip.
		if forced := kit.ConfinementIsForced(row); forced != "" {
			return forced
		}
	case kit.ModeOpen, kit.ModeClosed, kit.ModeUnattended:
		if !row.Capabilities.HasSandbox() {
			if row.Capabilities.SandboxUnavailable != "" {
				return row.Capabilities.SandboxUnavailable
			}
			return "the runtime cannot confine a session"
		}
		if p.mode == kit.ModeClosed && !row.Capabilities.SupportsNetwork(kit.SandboxNetworkClosed) {
			return "the runtime cannot enforce a closed network"
		}
		if p.mode == kit.ModeUnattended {
			known, enforceable := h.sandboxUnattendedFacts(row)
			if !known {
				return "no dry run said whether the unattended posture can be enforced here"
			}
			if !enforceable {
				return "the unattended posture cannot be enforced here"
			}
		}
	}
	return ""
}

// sandboxUnattendedFacts reads what the dry run said about the unattended
// posture: from the row's own `posture` when it carries one, else from the P6
// findings preflight recorded.
func (h *harness) sandboxUnattendedFacts(row kit.RuntimeRow) (known, enforceable bool) {
	if row.Posture != nil {
		return true, row.Posture.UnattendedEnforceable()
	}
	mid := row.Machine
	if mid == "" {
		mid = h.entryID
	}
	if v, ok := h.postureEnforceable[key(mid, row.Runtime)+"/"+kit.PostureUnattended]; ok {
		return true, v
	}
	return false, false
}

// sandboxRefusalPlan is one refusal pass's cell: a machine/runtime the refusals
// are checked against. Refusals create no session, so the mode is `none`.
type sandboxRefusalPlan struct {
	cell kit.Cell
	row  kit.RuntimeRow
}

func (h *harness) sandboxRefusalPlans() []sandboxRefusalPlan {
	var out []sandboxRefusalPlan
	for _, target := range h.targets {
		for _, row := range h.runtimeRows(target) {
			out = append(out, sandboxRefusalPlan{
				cell: kit.Cell{Entry: h.entryID, Target: target, Runtime: row.Runtime, Mode: kit.ModeNone},
				row:  row,
			})
		}
	}
	return out
}

func (h *harness) runSandboxRefusals() {
	if h.cfg.Tier != tierFull {
		return
	}
	runner := h.singleRunner()
	for _, rp := range h.sandboxRefusalPlans() {
		h.runSandboxRefusalPlan(rp, runner)
	}
}

func (h *harness) runSandboxRefusalPlan(rp sandboxRefusalPlan, runner *kit.Runner) {
	if reason := h.refusalGate(rp); reason != "" {
		h.skipRefusalPlan(rp, kit.Skip{Reason: reason}, kit.KindSkip)
		return
	}
	canary := h.sandboxRefusalCanary(rp.cell.Target)
	h.addSecret(canary)
	known, enforceable := h.sandboxUnattendedFacts(rp.row)
	refusals := kit.RefusalsFor(kit.RefusalInputs{
		Row:                   rp.row,
		Canary:                canary,
		UnattendedKnown:       known,
		UnattendedEnforceable: enforceable,
	})
	for _, ref := range refusals {
		ref := ref
		if h.ctx.Err() != nil {
			h.record(&cellRun{cell: rp.cell}, kit.CaseResult{
				CaseID:  string(ref.ID),
				Cell:    rp.cell,
				Verdict: kit.Verdict{Kind: kit.KindFail, Reason: "not run: run deadline reached"},
			})
			continue
		}
		res := runner.Run(h.ctx, string(ref.ID), rp.cell, func(ctx context.Context, attempt int) error {
			return h.runRefusal(ctx, rp, ref)
		})
		h.record(&cellRun{cell: rp.cell}, res)
	}
}

func (h *harness) skipRefusalPlan(rp sandboxRefusalPlan, err error, kind kit.Kind) {
	if h.cfg.Tier != tierFull {
		return
	}
	reason := reasonOf(err, kind)
	for _, id := range sandboxRefusalIDs {
		h.record(&cellRun{cell: rp.cell}, kit.CaseResult{
			CaseID:     string(id),
			Cell:       rp.cell,
			Verdict:    kit.Verdict{Kind: kind, Reason: reason},
			SkipReason: reason,
		})
	}
}

func (h *harness) refusalGate(rp sandboxRefusalPlan) string {
	if reason, ok := h.machineBlocked(rp.cell.Target); ok {
		return reason
	}
	if reason, ok := h.cellBlocked(rp.cell.Target, rp.cell.Runtime); ok {
		return reason
	}
	if !kit.RuntimeAvailable(rp.row.Status) {
		return "runtime unavailable: " + firstNonEmpty(rp.row.Reason, rp.row.Cause, rp.row.Status)
	}
	return ""
}

// runRefusal sends one refusal create and checks the answer. A create that
// succeeds is a failure: the service should have refused it. A refusal that is
// not the expected one fails, unless it is the expected `sandbox-required` skip
// for the cases where the sandbox itself is what was refused.
func (h *harness) runRefusal(ctx context.Context, rp sandboxRefusalPlan, ref kit.Refusal) error {
	if ref.Skip != "" {
		return kit.Skip{Reason: ref.Skip}
	}
	opts := kit.CreateOpts{
		Cell:           rp.cell,
		Case:           string(ref.ID),
		IdempotencyKey: "e2e-" + h.cfg.RunID + "-" + string(ref.ID) + "-" + kit.Nonce(),
		Model:          h.models[key(rp.cell.Target, rp.cell.Runtime)].Model,
		TrustCwd:       true,
	}
	opts.Cwd = kit.ExpandHome(h.machineCfg[rp.cell.Target].CWD, h.home)
	if opts.Cwd == "" {
		opts.Cwd = h.home
	}
	applyRefusalBody(&opts, ref.Body)

	sess, err := h.sessions.Create(ctx, opts)
	if err == nil {
		_ = h.sessions.Close(ctx, sess.Machine, sess.ID)
		return fmt.Errorf("%s: the create succeeded; the service should have refused it (session %s)", ref.ID, sess.ID)
	}
	var se *kit.StatusError
	if !errors.As(err, &se) {
		return err
	}
	// S12's own expectation is the sandbox-required refusal, so a
	// sandbox-required answer is the pass, not the "the sandbox was refused"
	// skip that stands in for every other case.
	if ref.ID != kit.RefusalS12 && kit.ErrorReasonCode(se.Body) == kit.ReasonSandboxRequired {
		return kit.Skipf("%s: the service refused the sandbox: %s", ref.ID, kit.ErrorReason(se.Body))
	}
	if gerr := kit.GrantRefusal(se.Status, se.Body, rp.cell.Target != h.entryID); gerr != nil {
		return gerr
	}
	if err := ref.Check(se.Status, se.Body); err != nil {
		return err
	}
	return h.assertNoRefusalSession(ctx, ref.ID)
}

func applyRefusalBody(opts *kit.CreateOpts, body map[string]any) {
	if v, ok := body["sandbox"].(map[string]any); ok {
		opts.Sandbox = v
	}
	if v, ok := body["posture"].(map[string]any); ok {
		opts.Posture = v
	}
	if v, ok := body["marker"].(string); ok {
		opts.Marker = v
	}
}

// assertNoRefusalSession checks the refusal did not leak a session: a refused
// create must leave nothing carrying its case label behind.
func (h *harness) assertNoRefusalSession(ctx context.Context, id kit.RefusalID) error {
	list, err := h.sessions.ListFleet(ctx)
	if err != nil {
		return nil
	}
	for _, sess := range list.Items {
		if sess.Labels["e2e-run"] != h.cfg.RunID {
			continue
		}
		if sess.Labels["e2e-case"] != string(id) {
			continue
		}
		_ = h.sessions.Close(ctx, sess.Machine, sess.ID)
		return fmt.Errorf("%s: the refused create left a session (%s)", id, sess.ID)
	}
	return nil
}

// sandboxRefusalCanary is a canary root S12 can widen a required policy with.
// It lies outside every session directory so a rule naming it is a real
// widening. It is best-effort: an empty string means S12 has nothing to widen
// with and skips.
func (h *harness) sandboxRefusalCanary(target kit.MachineID) string {
	var root string
	if target == h.entryID {
		if h.home == "" {
			return ""
		}
		root = path.Join(h.home, ".cache", "muster-e2e", "canary", h.cfg.RunID)
	} else {
		base := kit.ExpandHome(h.machineCfg[target].CWD, h.home)
		if base == "" {
			return ""
		}
		root = path.Join(base, "canary", h.cfg.RunID)
	}
	return path.Join(root, "s12-"+kit.Nonce())
}
