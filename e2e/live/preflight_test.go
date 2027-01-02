//go:build live

package live

import (
	"errors"
	"fmt"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/futurelastic/muster/e2e/live/internal/kit"
)

// preflight is P1-P7: it reads the fleet once, records what it found, and
// decides which cells can run. Only P1 on the entry and the entry's core
// grants (P5) stop the run; everything else is a finding that stays red, skips
// what depends on it, and lets the run continue. See docs/live-suite.md.
func (h *harness) preflight() {
	h.readMachines()
	if h.fatalPreflight {
		return
	}
	h.resolveTargets()
	h.p1()
	if h.fatalPreflight {
		return
	}
	h.p2()
	h.readRuntimes()
	h.resolveOS()
	h.p3()
	h.p4AndModels()
	h.p5()
	if h.fatalPreflight {
		return
	}
	h.p6()
	h.p7()
}

// readMachines is the fleet snapshot every other check reads. `self: true`
// names the entry; if no row claims it, the harness cannot tell local from
// peer and stops before any session.
func (h *harness) readMachines() {
	// verify=1: what a peer makes of the entry is forgotten after some idle
	// minutes, and P2 would read that as a peer that does not list it back.
	resp, err := h.entry.Get(h.ctx, "/v1/machines?verify=1")
	if err != nil {
		h.stop("P1", "cannot read /v1/machines: "+err.Error())
		return
	}
	if err := resp.Expect(200); err != nil {
		h.stop("P1", "cannot read /v1/machines: "+err.Error())
		return
	}
	var m kit.Machines
	if err := resp.Decode(&m); err != nil {
		h.stop("P1", "cannot decode /v1/machines: "+err.Error())
		return
	}
	h.machinesList = &m
	h.machines = map[kit.MachineID]kit.MachineItem{}
	h.report.Machines = nil
	for _, it := range m.Items {
		h.machines[it.Machine] = it
		role := "peer"
		if it.Self {
			role = "entry"
			h.entryID = it.Machine
		}
		h.report.Machines = append(h.report.Machines, kit.MachineReport{
			ID:      string(it.Machine),
			Status:  it.Status,
			Version: machineVersion(it.Build),
			Role:    role,
		})
	}
	if h.entryID == "" {
		h.stop("P1", "no machine in /v1/machines reports self: true")
		return
	}
	h.report.Entry = string(h.entryID)
	// The helper now knows which machine's calls are local: a refusal on any
	// other machine is a peer's grant and skips (see kit.Sessions.Entry).
	h.sessions.Entry = h.entryID
}

// resolveTargets maps the reported machine ids to their per-machine config and
// fixes the order cells run in: the entry first, then expected peers sorted, so
// a report is reproducible. An explicit MUSTER_E2E_EXPECT narrows the peers.
func (h *harness) resolveTargets() {
	ids := make([]string, 0, len(h.machinesList.Items))
	for _, it := range h.machinesList.Items {
		ids = append(ids, string(it.Machine))
	}
	cfgMap, err := h.cfg.ResolveMachines(ids)
	if err != nil {
		h.stop("P1", err.Error())
		return
	}
	h.machineCfg = cfgMap

	expect := map[string]bool{}
	for _, e := range h.cfg.Expect {
		expect[e] = true
	}
	var peers []kit.MachineID
	for _, it := range h.machinesList.Items {
		if it.Self {
			continue
		}
		if len(expect) > 0 && !expect[string(it.Machine)] {
			continue
		}
		peers = append(peers, it.Machine)
	}
	sort.Slice(peers, func(i, j int) bool { return peers[i] < peers[j] })
	h.targets = append([]kit.MachineID{h.entryID}, peers...)
}

// p1 checks health. The entry is reached through its own client; a peer with a
// configured own-service URL is reached directly, otherwise its `/v1/machines`
// row must carry `status: ok` and a build stamp.
func (h *harness) p1() {
	if err := h.healthOf(h.entry); err != nil {
		h.stop("P1", "entry health: "+err.Error())
		return
	}
	for _, id := range h.targets {
		if id == h.entryID {
			continue
		}
		if c := h.peerClient(id); c != nil {
			if err := h.healthOf(c); err != nil {
				h.addFinding(kit.Finding{Check: "P1", Machine: id, Fatal: true, Detail: "health: " + err.Error()})
				h.blockMachine(id, "P1: "+err.Error())
			}
			continue
		}
		it, ok := h.machineRow(id)
		if !ok {
			h.addFinding(kit.Finding{Check: "P1", Machine: id, Fatal: true, Detail: "not listed in /v1/machines"})
			h.blockMachine(id, "P1: not listed")
			continue
		}
		if it.Status != "ok" || !hasBuild(it.Build) {
			h.addFinding(kit.Finding{Check: "P1", Machine: id, Fatal: true, Detail: "status " + it.Status})
			h.blockMachine(id, "P1: peer not healthy")
		}
	}
}

// healthOf reads one service's health and requires a 200 with a build stamp.
func (h *harness) healthOf(c *kit.Client) error {
	resp, err := c.Get(h.ctx, "/v1/health")
	if err != nil {
		return err
	}
	if err := resp.Expect(200); err != nil {
		return err
	}
	var hh kit.Health
	if err := resp.Decode(&hh); err != nil {
		return err
	}
	if !hasBuild(hh.Build) {
		return errors.New("no build stamp in health")
	}
	return nil
}

// p2 checks the expected peers' standing. A peer that is not ok, or does not
// list the entry back, is red and its cells skip; a build-version skew across
// the fleet is only a warning.
func (h *harness) p2() {
	for _, f := range kit.CheckP2(h.machinesList, h.cfg.Expect) {
		h.addFinding(f)
		if f.Fatal && f.Machine != "" {
			h.blockMachine(f.Machine, "P2: "+f.Detail)
		}
	}
}

// readRuntimes reads the entry's `/v1/runtimes` and then each reachable peer's
// own service, because a peer's rows (and its credentials) are the peer's to
// report and the entry does not fan them out. A peer read failure is a
// warning; that peer falls back to the entry's rows.
func (h *harness) readRuntimes() {
	resp, err := h.entry.Get(h.ctx, "/v1/runtimes")
	if err != nil {
		h.addFinding(kit.Finding{Check: "P3", Fatal: true, Detail: "cannot read /v1/runtimes: " + err.Error()})
		return
	}
	if err := resp.Expect(200); err != nil {
		h.addFinding(kit.Finding{Check: "P3", Fatal: true, Detail: "cannot read /v1/runtimes: " + err.Error()})
		return
	}
	var rr kit.Runtimes
	if err := resp.Decode(&rr); err != nil {
		h.addFinding(kit.Finding{Check: "P3", Fatal: true, Detail: "cannot decode /v1/runtimes: " + err.Error()})
		return
	}
	h.runtimes = rr.Items
	for _, row := range rr.Items {
		h.report.Runtimes = append(h.report.Runtimes, kit.RuntimeReport{
			Machine: string(row.Machine),
			Runtime: string(row.Runtime),
			Status:  row.Status,
			Reason:  firstNonEmpty(row.Reason, row.Cause),
		})
	}
	for _, id := range h.targets {
		if id == h.entryID {
			continue
		}
		c := h.peerClient(id)
		if c == nil {
			continue
		}
		rows, err := h.readRuntimesFrom(c, id)
		if err != nil {
			h.addFinding(kit.Finding{Check: "P3", Machine: id, Warning: true,
				Detail: "cannot read runtimes from " + string(id) + "'s own service: " + err.Error()})
			continue
		}
		h.peerRuntime[id] = rows
	}
}

// readRuntimesFrom reads `/v1/runtimes` from one machine's own service and
// keeps the rows that name that machine. The route takes no machine parameter,
// so the filtering is the caller's.
func (h *harness) readRuntimesFrom(c *kit.Client, machine kit.MachineID) ([]kit.RuntimeRow, error) {
	resp, err := c.Get(h.ctx, "/v1/runtimes")
	if err != nil {
		return nil, err
	}
	if err := resp.Expect(200); err != nil {
		return nil, err
	}
	var rr kit.Runtimes
	if err := resp.Decode(&rr); err != nil {
		return nil, err
	}
	var out []kit.RuntimeRow
	for _, row := range rr.Items {
		if row.Machine == machine {
			out = append(out, row)
		}
	}
	return out, nil
}

// resolveOS fixes the operating system of each target for P3's sandbox check:
// `_OS`, else `uname -s` over `_SSH`, else the harness's own for the entry,
// else a warning (the mechanism cannot be judged).
func (h *harness) resolveOS() {
	h.osByMachine = map[kit.MachineID]string{}
	for _, id := range h.targets {
		mc := h.machineCfg[id]
		os := mc.OS
		if os == "" && id == h.entryID {
			os = runtime.GOOS
		}
		if os == "" && mc.SSH != "" {
			os = kit.NewHost(id, mc.SSH).OS()
		}
		if os == "" {
			h.addFinding(kit.Finding{Check: "P3", Machine: id, Warning: true,
				Detail: "operating system unknown; sandbox mechanism not checked"})
			continue
		}
		h.osByMachine[id] = os
	}
}

// p3 checks the runtime rows: sandbox mechanism against the OS, and any
// runtime the service reports as unavailable, whose cells then skip.
func (h *harness) p3() {
	var rows []kit.RuntimeRow
	for _, id := range h.targets {
		rows = append(rows, h.runtimeRows(id)...)
	}
	for _, f := range kit.CheckP3(rows, h.osByMachine) {
		h.addFinding(f)
	}
	for _, row := range rows {
		if !kit.RuntimeAvailable(row.Status) {
			h.blockCell(row.Machine, row.Runtime,
				"P3: runtime unavailable: "+firstNonEmpty(row.Reason, row.Cause, row.Status))
		}
	}
}

// p4AndModels picks each cell's model and decides whether its provider has a
// usable credential. Peer credentials are read from the peer's own service;
// when that is not configured the cell is not pre-skipped, because a create
// refused for a credential reason is the authority.
func (h *harness) p4AndModels() {
	for _, id := range h.targets {
		for _, row := range h.runtimeRows(id) {
			k := key(row.Machine, row.Runtime)
			creds, known := h.credentialsFor(row)
			h.credsKnown[k] = known
			h.credList[k] = creds

			override, _ := h.cfg.Model(string(row.Runtime))
			modelCreds := creds
			if !known {
				// The credentials are unknown here, so do not let the model
				// chooser drop every candidate on a provider test it cannot make.
				modelCreds = syntheticCreds(row.Models.IDs)
			}
			choice := kit.ChooseModel(override, row.Models, modelCreds)
			h.models[k] = choice
			h.report.Models = append(h.report.Models, kit.ModelReport{
				Machine: string(row.Machine),
				Runtime: string(row.Runtime),
				Model:   choice.Model,
				Rule:    choice.Rule,
			})
			if choice.Model == "" && !kit.Traits(row.Runtime).NoModelOK {
				h.blockCell(row.Machine, row.Runtime,
					"no model named: set MUSTER_E2E_MODEL_"+kit.NormalizeID(string(row.Runtime)))
				continue
			}
			if known {
				usable := credentialUsable(creds, choice.Model)
				h.creds[k] = usable
				if !usable {
					h.blockCell(row.Machine, row.Runtime, "credential unusable: "+credReason(creds, choice.Model))
				}
			}
		}
	}
}

// credentialsFor returns the credential rows for a cell and whether they were
// actually read. The entry reports its own; a peer's come from its own service
// when peerRuntime holds them.
func (h *harness) credentialsFor(row kit.RuntimeRow) ([]kit.Credential, bool) {
	if row.Machine == h.entryID {
		return row.Credentials, true
	}
	if rows, ok := h.peerRuntime[row.Machine]; ok && len(rows) > 0 {
		return row.Credentials, true
	}
	return nil, false
}

// credentialUsable reports whether a usable credential backs the model. A
// model with no `provider/` prefix cannot be attributed, so it is allowed
// through, matching kit.ChooseModel's own rule.
func credentialUsable(creds []kit.Credential, model string) bool {
	provider, _, ok := strings.Cut(model, "/")
	if !ok || provider == "" {
		return true
	}
	for _, c := range creds {
		if c.Provider == provider && c.State == "usable" {
			return true
		}
	}
	return false
}

// credReason names why a model's provider has no usable credential.
func credReason(creds []kit.Credential, model string) string {
	provider, _, _ := strings.Cut(model, "/")
	for _, c := range creds {
		if c.Provider == provider {
			return firstNonEmpty(c.Reason, provider+": "+c.State)
		}
	}
	return "no usable credential for " + provider
}

// syntheticCreds builds one usable credential per distinct `provider/` prefix,
// so model choice still has something to match when the real rows are unknown.
func syntheticCreds(ids []string) []kit.Credential {
	seen := map[string]bool{}
	var out []kit.Credential
	for _, id := range ids {
		provider, _, ok := strings.Cut(id, "/")
		if !ok || provider == "" || seen[provider] {
			continue
		}
		seen[provider] = true
		out = append(out, kit.Credential{Provider: provider, State: "usable"})
	}
	return out
}

// p5 reads the entry principal's grants and each reachable peer's. A missing
// core grant on the entry stops the run; a missing `relay` on the entry skips
// every peer cell; a peer's missing core grant skips only that peer's cells.
func (h *harness) p5() {
	resp, err := h.entry.Get(h.ctx, "/v1/whoami")
	if err != nil {
		h.stop("P5", "cannot read /v1/whoami: "+err.Error())
		return
	}
	if err := resp.Expect(200); err != nil {
		h.stop("P5", "cannot read /v1/whoami: "+err.Error())
		return
	}
	var w kit.Whoami
	if err := resp.Decode(&w); err != nil {
		h.stop("P5", "cannot decode /v1/whoami: "+err.Error())
		return
	}
	h.whoami = &w
	h.entryGrants = kit.NewGrantSet(w.Grants)
	for _, f := range kit.CheckP5(&w) {
		if f.Fatal {
			h.fatalFinding(f)
		} else {
			h.addFinding(f)
		}
	}
	if !h.entryGrants.Has(kit.GrantRelay) {
		for _, id := range h.targets {
			if id != h.entryID {
				h.blockMachine(id, "P5: grant missing: relay")
			}
		}
	}

	for _, id := range h.targets {
		if id == h.entryID {
			continue
		}
		it, ok := h.machineRow(id)
		if !ok || it.Peer.Source == "assumed" {
			// `assumed` means nobody read the peer: skip nothing, so a refused
			// grant on the relayed call itself (a 401 of kind `unauthorized`)
			// decides.
			continue
		}
		g := kit.NewGrantSet(it.Peer.GrantsToMe)
		h.peerGrants[id] = g
		for _, f := range kit.CheckP5For(&kit.Whoami{Grants: it.Peer.GrantsToMe}, "peer "+string(id)) {
			if f.Missing == kit.GrantRelay {
				continue // relay is the entry's to hold, not the peer's
			}
			h.addFinding(f)
		}
		if missing := g.Missing(kit.GrantRead, kit.GrantCreate, kit.GrantSend, kit.GrantClose); len(missing) > 0 {
			h.blockMachine(id, "P5: "+string(id)+" grant missing: "+string(missing[0]))
		}
	}
}

// p6 dry-runs each posture the suite uses. `enforceable: false` is reported,
// not failed; every enumerated row's answer is remembered for the passes that
// consult it. The two memories are kept apart: `postureOK` (unattended *and*
// enforceable) is what FX1 and the fixture cells read as truthiness, while
// `postureEnforceable` records each posture's answer for every row it was read
// from. A row's presence in `postureEnforceable` therefore distinguishes a
// known "not enforceable" from a runtime the dry run never named, which is what
// S14's skip needs; X2 and the sandbox rows read the same map truthily, so
// storing false changes nothing for them.
func (h *harness) p6() {
	for _, p := range kit.Postures {
		resp, err := h.entry.Post(h.ctx, "/v1/posture/dry-run", map[string]any{"posture": p.Body})
		if err != nil {
			h.addFinding(kit.Finding{Check: "P6", Fatal: true, Detail: "posture " + p.Name + ": " + err.Error()})
			continue
		}
		if err := resp.Expect(200); err != nil {
			h.addFinding(kit.Finding{Check: "P6", Fatal: true, Detail: "posture " + p.Name + ": " + err.Error()})
			continue
		}
		var dr kit.PostureDryRun
		if err := resp.Decode(&dr); err != nil {
			h.addFinding(kit.Finding{Check: "P6", Fatal: true, Detail: "posture " + p.Name + ": " + err.Error()})
			continue
		}
		for _, row := range dr.Runtimes {
			mid := row.Machine
			if mid == "" {
				mid = h.entryID
			}
			h.postureEnforceable[key(mid, row.Runtime)+"/"+p.Name] = row.Enforceable
			if row.Enforceable {
				if p.Name == kit.PostureUnattended {
					h.postureOK[key(mid, row.Runtime)] = true
				}
				continue
			}
			h.addFinding(kit.Finding{Check: "P6", Machine: mid, Runtime: row.Runtime,
				Detail: "posture " + p.Name + " not enforceable: " + firstNonEmpty(row.Reason, "no reason given")})
		}
	}
}

// p7 sweeps leftover `e2e-run` sessions before anything is created, so a
// previous run cannot confuse this one. Its counts are reported, never failed.
func (h *harness) p7() {
	sw, err := h.sessions.Sweep(h.ctx, h.cfg.RunID, h.cfg.SweepAge, time.Now())
	if err != nil {
		h.addFinding(kit.Finding{Check: "P7", Warning: true, Detail: "sweep: " + err.Error()})
		return
	}
	h.report.Swept = kit.SweptReport{Closed: sw.Closed, Left: sw.Left, Failed: sw.Failed}
	if len(sw.Failed) > 0 {
		h.addFinding(kit.Finding{Check: "P7", Warning: true,
			Detail: fmt.Sprintf("%d leftover session(s) could not be closed", len(sw.Failed))})
	}
}

// peerClient builds a client for a machine's own service when `_URL` and a
// readable `_TOKEN_FILE` are configured, else nil.
func (h *harness) peerClient(id kit.MachineID) *kit.Client {
	mc, ok := h.machineCfg[id]
	if !ok || mc.URL == "" || mc.TokenFile == "" {
		return nil
	}
	tok, err := readToken(mc.TokenFile, h.home)
	if err != nil {
		return nil
	}
	return kit.NewClient(mc.URL, tok, 0)
}

// hasBuild reports whether a build stamp carries anything: a known revision, a
// revision string, or a named version.
func hasBuild(b kit.Build) bool {
	return b.Known || b.Revision != "" || b.Version != nil
}

// machineVersion picks the stamp to show for a machine: its version when the
// build was cut with one, else the revision.
func machineVersion(b kit.Build) string {
	if b.Version != nil && *b.Version != "" {
		return *b.Version
	}
	return b.Revision
}

// firstNonEmpty returns the first non-empty string.
func firstNonEmpty(a ...string) string {
	for _, s := range a {
		if s != "" {
			return s
		}
	}
	return ""
}
