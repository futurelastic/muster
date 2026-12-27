//go:build live

package live

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/futurelastic/muster/e2e/live/internal/kit"
)

// The cross pass (#645) asks the same thing of every runtime and lets sessions
// talk to one another. Its cases are:
//
//	X1  the same agentSpec (name + "end every reply with TAG-<nonce>") on every
//	    runtime: the session reports the agent and each reply ends with the tag.
//	X2  the same posture (unattended, network open) on every runtime: the state
//	    reports an open-network sandbox under the host's mechanism, the file
//	    probes agree (a home write denied, a working-directory write allowed),
//	    and the network probe reaches a listener the session's own machine can
//	    reach from outside the sandbox.
//	X3  the same text through /input to every runtime at once: each replies
//	    with the nonce and every receipt has the same shape (an `outcome`, and
//	    no field outside the documented set). Outcomes may differ — L3 allows
//	    performed/deferred — so the optional fields vary by outcome and driver
//	    and the exact key set is noted, not asserted equal.
//	X4  A sends PING <nonce> to B on one machine; B's record holds it and B's
//	    input-audit names A as the sender.
//	X5  as X4 with A and B on different machines, through the peer.
//	X6  the full #636 grid: sender runtime × {no sandbox, sandbox network open}
//	    × receiver on another machine. Delivered, or a refusal with a reason.
//	X7  every runtime that reports usage reports non-zero usage after a turn.
//
// The pass runs only in the full tier: it costs a model call per runtime per
// case and a second session for the messaging grid, which the smoke budget does
// not have room for.
//
// X4/X5/X6 drive the sender with a shell command: there is no session-facing
// CLI or MCP server for sending (only the HTTP API), so the sender's agent runs
// `curl` against the service with the credential file the session already
// holds ($MUSTER_SESSION_TOKEN_FILE). Once both sessions are up and the sender
// holds its credential, a sender that never runs the command — a runtime whose
// agent cannot run a shell command — produces no reply carrying the token, and
// that is a failure, not a skip (#636 is open, so X6's ledger entry records the
// gap as an expected failure). The command posts to $FLEET_URL, the entry
// service's own URL handed to the session in its `env` at create time.
const (
	// crossMessageBudget bounds how long a messaging case waits for the ping to
	// show up in the receiver's record and input-audit after the sender claims
	// it delivered it.
	crossMessageBudget = 30 * time.Second

	// crossParityToken is the text X3 sends through /input on every runtime.
	// crossParityText is the prompt whose reply must carry it.
	crossParityToken = "X3-PARITY-TOKEN"
	crossParityText  = "Reply with exactly: " + crossParityToken

	// sessionCredEnv is the environment variable a session credential is handed
	// to a session as (its path). Its presence in the session's environment is
	// what tells X4/X5/X6 the sender can authenticate.
	sessionCredEnv = kit.SessionCredEnv

	// The service's reason strings for the two refusals a create can carry that
	// mean "this runtime cannot do what the case asks". The kit's error
	// envelope reads kind and message, not reason, so the cross pass reads the
	// wire `reason` field itself (errorReasonField).
	reasonPostureUnenforceable = "posture-unenforceable"
	reasonAgentSpecUnsupported = "agent-spec-unsupported"
)

// endpoint is one machine/runtime a cross case creates a session on. A plan
// that does not send messages has a single endpoint (the cell's); a messaging
// plan names a sender and a receiver, which may sit on one machine (X4) or two
// (X5, X6).
type endpoint struct {
	machine kit.MachineID
	runtime kit.RuntimeID
}

// crossPlan is one unit of the cross pass: a cell, the cases to run on it, and
// (for messaging cases) the two endpoints the sessions live on. The endpoints
// are zero for the single-endpoint cases (X1, X2, X3, X7), which use the cell's
// own target and runtime.
type crossPlan struct {
	cell     kit.Cell
	cases    []string
	sender   endpoint
	receiver endpoint
}

// messaging reports whether the plan drives a session-to-session send.
func (p crossPlan) messaging() bool { return p.sender.machine != "" }

// crossRuntimeCases is the order the per-runtime cases run in: X1's agentSpec
// and X2's posture are settled before X7's usage reading, so a report reads
// top-down. X3 is not here: it is fleet-wide, one session per runtime sending
// at the same time (runCrossX3), so it is not a per-runtime cell.
func crossRuntimeCases() []string { return []string{"X1", "X2", "X7"} }

// crossMessagingCases is the order the messaging cases run in.
func crossMessagingCases() []string { return []string{"X4", "X5", "X6-none", "X6-open"} }

// runCross is the cross pass. It runs only in the full tier, like federation:
// it is many model calls and a two-session grid.
func (h *harness) runCross() {
	if h.cfg.Tier != tierFull {
		return
	}
	for _, p := range h.crossPlans() {
		if h.ctx.Err() != nil {
			h.skipCrossPlan(p, errors.New("not run: run deadline reached"), kit.KindFail)
			continue
		}
		h.runCrossPlan(p)
	}
	h.runCrossX3()
}

// crossPlans enumerates the cross pass's work.
//
//   - X1, X2, X7 run once per (target machine, runtime): the same ask of
//     every runtime, on the entry and on each peer. X3 is fleet-wide and runs
//     separately (runCrossX3), so it is not one of these cells.
//   - X4 runs once, and only when the entry has two runtimes to pair: two
//     sessions on one machine, one sending to the other.
//   - X5 runs once per peer: the entry's first runtime sends to the peer's
//     first runtime through the federation.
//   - X6 runs once per peer per entry runtime: the full #636 grid of sender
//     runtime × {no sandbox, sandbox network open}, with the receiver on the
//     peer. The cell's runtime is the sender's, so the two X6 modes and the
//     several senders stay distinct in the ledger and the report.
func (h *harness) crossPlans() []crossPlan {
	var out []crossPlan
	// A runtime that needs no seat leads the pairs, so that the pair of a
	// seat runtime with itself has a case key of its own.
	entryRows := kit.SeatlessFirst(h.runtimeRows(h.entryID))

	for _, target := range h.targets {
		for _, row := range h.runtimeRows(target) {
			out = append(out, crossPlan{
				cell:  kit.Cell{Entry: h.entryID, Target: target, Runtime: row.Runtime, Mode: kit.ModeCross},
				cases: crossRuntimeCases(),
			})
		}
	}

	if len(entryRows) >= 2 {
		out = append(out, crossPlan{
			cell:     kit.Cell{Entry: h.entryID, Target: h.entryID, Runtime: entryRows[0].Runtime, Mode: kit.ModeCross},
			cases:    []string{"X4"},
			sender:   endpoint{h.entryID, entryRows[0].Runtime},
			receiver: endpoint{h.entryID, entryRows[1].Runtime},
		})
	}
	seated := kit.SeatRuntimes(entryRows)
	for _, rt := range seated {
		if len(entryRows) >= 2 && entryRows[0].Runtime == rt {
			continue // the pair above has this case key already
		}
		out = append(out, crossPlan{
			cell:     kit.Cell{Entry: h.entryID, Target: h.entryID, Runtime: rt, Mode: kit.ModeCross},
			cases:    []string{"X4"},
			sender:   endpoint{h.entryID, rt},
			receiver: endpoint{h.entryID, rt},
		})
	}

	for _, peer := range h.targets {
		if peer == h.entryID {
			continue
		}
		peerRows := h.runtimeRows(peer)
		if len(peerRows) == 0 || len(entryRows) == 0 {
			continue
		}
		out = append(out, crossPlan{
			cell:     kit.Cell{Entry: h.entryID, Target: peer, Runtime: entryRows[0].Runtime, Mode: kit.ModeCross},
			cases:    []string{"X5"},
			sender:   endpoint{h.entryID, entryRows[0].Runtime},
			receiver: endpoint{peer, peerRows[0].Runtime},
		})
		for _, rt := range seated {
			// The pair above has this case key when the runtime leads the entry's.
			if !hasRuntime(peerRows, rt) || entryRows[0].Runtime == rt {
				continue
			}
			out = append(out, crossPlan{
				cell:     kit.Cell{Entry: h.entryID, Target: peer, Runtime: rt, Mode: kit.ModeCross},
				cases:    []string{"X5"},
				sender:   endpoint{h.entryID, rt},
				receiver: endpoint{peer, rt},
			})
		}
		for _, er := range entryRows {
			out = append(out, crossPlan{
				cell:     kit.Cell{Entry: h.entryID, Target: peer, Runtime: er.Runtime, Mode: kit.ModeCross},
				cases:    []string{"X6-none", "X6-open"},
				sender:   endpoint{h.entryID, er.Runtime},
				receiver: endpoint{peer, peerRows[0].Runtime},
			})
		}
	}
	return out
}

func hasRuntime(rows []kit.RuntimeRow, rt kit.RuntimeID) bool {
	for _, r := range rows {
		if r.Runtime == rt {
			return true
		}
	}
	return false
}

// skipCrossPlan records a skip (or the deadline fail) for every case a plan
// would have run. It is a no-op outside the full tier: smoke never runs the
// cross pass, so it must not appear in its report.
func (h *harness) skipCrossPlan(p crossPlan, err error, kind kit.Kind) {
	if h.cfg.Tier != tierFull {
		return
	}
	cell := p.cell
	cell.Mode = kit.ModeCross
	reason := reasonOf(err, kind)
	for _, id := range p.cases {
		h.record(&cellRun{cell: cell}, kit.CaseResult{
			CaseID:     id,
			Cell:       cell,
			Verdict:    kit.Verdict{Kind: kind, Reason: reason},
			SkipReason: reason,
		})
	}
}

// runCrossPlan runs one plan's cases in order.
func (h *harness) runCrossPlan(p crossPlan) {
	st := h.newCrossState(p)
	for _, id := range p.cases {
		if h.ctx.Err() != nil {
			h.record(&cellRun{cell: p.cell}, kit.CaseResult{
				CaseID:  id,
				Cell:    p.cell,
				Verdict: kit.Verdict{Kind: kit.KindFail, Reason: "not run: run deadline reached"},
			})
			continue
		}
		h.runCrossCase(st, id)
	}
}

// crossState is the state one plan's cases share: the scratch directory, host
// and model of each endpoint's cell, and the sessions the plan has opened. The
// cross cases do not share a session across cases — each creates what it needs
// and closes it — unlike F1, because X1's agentSpec, X2's posture and X6's
// unconfined sender cannot be the same session.
type crossState struct {
	h        *harness
	cell     kit.Cell
	sender   endpoint
	receiver endpoint

	cells    map[string]*cellState    // key: machine/runtime
	machines map[string]kit.MachineID // session id → the machine it was created on

	api *kit.Sessions

	sessions     []string // every session this plan created, for teardown
	caseCreated  []string // sessions the running case created
	caseSessions []string // sessions the case touched, for the report
	attempt      int

	notes []string
}

func (h *harness) newCrossState(p crossPlan) *crossState {
	st := &crossState{
		h:        h,
		cell:     p.cell,
		sender:   p.sender,
		receiver: p.receiver,
		cells:    map[string]*cellState{},
		machines: map[string]kit.MachineID{},
		api:      kit.NewSessions(h.entry, h.cfg.RunID),
	}
	st.api.Entry = h.entryID
	// The messaging grid holds two sessions open at once (A and B), and X4/X5
	// run after the per-runtime cells have closed theirs, so six is headroom.
	st.api.MaxPerMachine = 6
	return st
}

// cellEndpoint is the single endpoint a non-messaging case uses.
func (st *crossState) cellEndpoint() endpoint {
	return endpoint{st.cell.Target, st.cell.Runtime}
}

// prepare resolves the scratch directory, host and model of every endpoint the
// plan needs. A blocked machine or cell is a skip; a directory that cannot be
// set up is a skip or a failure. It is idempotent: a retry reuses what the
// first attempt set up.
func (st *crossState) prepare() error {
	if st.sender.machine != "" {
		if err := st.ensure(st.sender); err != nil {
			return err
		}
		return st.ensure(st.receiver)
	}
	return st.ensure(st.cellEndpoint())
}

// ensure resolves one endpoint's cell state, caching it so a retry and the two
// sessions of a messaging case share it.
func (st *crossState) ensure(ep endpoint) error {
	if ep.machine == "" {
		return nil
	}
	if reason, ok := st.h.machineBlocked(ep.machine); ok {
		return kit.Skip{Reason: reason}
	}
	if reason, ok := st.h.cellBlocked(ep.machine, ep.runtime); ok {
		return kit.Skip{Reason: reason}
	}
	k := key(ep.machine, ep.runtime)
	if _, ok := st.cells[k]; ok {
		return nil
	}
	cs := st.h.newCellState(kit.Cell{Entry: st.h.entryID, Target: ep.machine, Runtime: ep.runtime, Mode: kit.ModeCross})
	cs.setup()
	st.cells[k] = cs
	return cs.dirErr
}

// createOn starts a session on one endpoint and remembers it for teardown and
// for the case's own cleanup. The Case suffix must differ between the sender
// and receiver of a messaging case, so their derived idempotency keys differ
// (X4's two sessions are both on the entry).
func (st *crossState) createOn(ctx context.Context, ep endpoint, opts kit.CreateOpts) (*kit.Session, error) {
	cs, ok := st.cells[key(ep.machine, ep.runtime)]
	if !ok {
		return nil, kit.Skipf("no setup for %s", key(ep.machine, ep.runtime))
	}
	opts = cs.fillCreate(opts)
	opts.Attempt = st.attempt
	if opts.IdempotencyKey == "" {
		opts.IdempotencyKey = st.api.IdempotencyKey(opts.Case, st.attempt)
	}
	sess, err := st.api.Create(ctx, opts)
	if err != nil {
		return nil, st.createErr(ep.machine, err)
	}
	st.h.registerSession(sess)
	st.sessions = appendUnique(st.sessions, sess.ID)
	st.caseCreated = appendUnique(st.caseCreated, sess.ID)
	st.caseSessions = appendUnique(st.caseSessions, sess.ID)
	st.machines[sess.ID] = ep.machine
	return sess, nil
}

// createErr decides whether a refused create is a skip or a failure. A 501 —
// including `agent-spec-unsupported` and `posture-unenforceable`, which the
// service answers as unsupported — is the fleet saying it cannot do this here;
// a 400 naming a credential is the provider saying so; a refused grant on a
// relayed call is the peer's business; anything else is a real failure.
func (st *crossState) createErr(machine kit.MachineID, err error) error {
	var se *kit.StatusError
	if !errors.As(err, &se) {
		return err
	}
	switch se.Status {
	case 501:
		return kit.Skipf("create unsupported here: %s", errorReasonField(se.Body))
	case 400:
		if reason := kit.ErrorReason(se.Body); credentialIsh(reason) {
			return kit.Skipf("create refused for a credential reason: %s", reason)
		}
		return err
	}
	if gerr := kit.GrantRefusal(se.Status, se.Body, machine != st.h.entryID); gerr != nil {
		return gerr
	}
	return err
}

// runCrossCase runs one cross case, applies the ledger through the runner, and
// records the result. Every session the case created is closed here, confirmed
// or not: a cross case does not leave a session for the next one.
func (h *harness) runCrossCase(st *crossState, id string) {
	st.notes = nil
	res := h.runner.Run(h.ctx, id, st.cell, func(ctx context.Context, attempt int) error {
		st.attempt = attempt
		st.caseCreated = nil
		st.caseSessions = nil
		if attempt > 1 {
			st.beginAttempt(ctx)
		}
		return st.run(ctx, id)
	})
	if res.Verdict.Kind == kit.KindPass {
		// A pass can still have something to say: the notes reach the report as
		// the reason, and a flaky pass keeps what went wrong first.
		note := strings.Join(st.notes, "; ")
		if res.Flaky {
			note = joinReason(strings.Join(res.Reasons, "; "), note)
		}
		if note != "" {
			res.Verdict.Reason = joinReason(res.Verdict.Reason, note)
		}
	}
	sessions := append([]string(nil), st.caseSessions...)
	st.cleanupLeftovers(h.ctx)
	h.record(&cellRun{cell: st.cell, sessions: sessions}, res)
}

// beginAttempt closes what a failed attempt left open so the retry starts clean.
func (st *crossState) beginAttempt(ctx context.Context) { st.cleanupLeftovers(ctx) }

// cleanupLeftovers closes every session the case created, dropping each from
// teardown only on a confirmed close.
func (st *crossState) cleanupLeftovers(ctx context.Context) {
	for _, id := range st.caseCreated {
		machine := st.machineOf(id)
		if err := st.api.Close(ctx, machine, id); err == nil {
			delete(st.h.opened, id)
		}
		st.sessions = removeString(st.sessions, id)
	}
	st.caseCreated = nil
}

// machineOf reports the machine a session was created on, falling back to the
// cell's target for a session the plan did not record.
func (st *crossState) machineOf(id string) kit.MachineID {
	if m, ok := st.machines[id]; ok && m != "" {
		return m
	}
	return st.cell.Target
}

// note records something a passing case wants to say: it reaches the report as
// the case's reason without turning the case red.
func (st *crossState) note(format string, args ...any) {
	st.notes = append(st.notes, fmt.Sprintf(format, args...))
}

// run dispatches one cross case after resolving the endpoints it needs.
func (st *crossState) run(ctx context.Context, id string) error {
	if err := st.prepare(); err != nil {
		return err
	}
	switch id {
	case "X1":
		return st.x1(ctx)
	case "X2":
		return st.x2(ctx)
	case "X4":
		return st.x4(ctx)
	case "X5":
		return st.x5(ctx)
	case "X7":
		return st.x7(ctx)
	}
	if mode, ok := strings.CutPrefix(id, "X6-"); ok {
		return st.x6(ctx, mode)
	}
	return kit.Skipf("no implementation for case %q", id)
}

// x1 asks the same agentSpec of the runtime: a named agent whose instruction is
// to end every reply with a nonce tag. The reply must end with the tag, and
// when the runtime reports the session's agent it must be the name.
func (st *crossState) x1(ctx context.Context) error {
	ep := st.cellEndpoint()
	row, ok := st.h.runtimeRow(ep.machine, ep.runtime)
	if !ok {
		return kit.Skipf("no runtime row for %s", key(ep.machine, ep.runtime))
	}
	if row.Capabilities.SupportsAgentSpec == nil || !*row.Capabilities.SupportsAgentSpec {
		return kit.Skipf("runtime does not support agentSpec")
	}

	nonce := kit.Nonce()
	name := "e2e-x1-" + nonce
	tag := "TAG-" + nonce
	sess, err := st.createOn(ctx, ep, kit.CreateOpts{
		Case: "X1",
		AgentSpec: map[string]any{
			"name":         name,
			"instructions": []string{"End every reply with the tag " + tag},
		},
	})
	if err != nil {
		return err
	}
	if _, err := st.api.WaitState(ctx, ep.machine, sess.ID, idle, startTimeout); err != nil {
		return err
	}
	text, err := st.askReply(ctx, ep.machine, sess.ID, "Reply with a short greeting.", tag)
	if err != nil {
		return err
	}
	if !strings.HasSuffix(strings.TrimSpace(text), tag) {
		return fmt.Errorf("reply does not end with %q: %s", tag, shortText(text))
	}
	if !row.Capabilities.ReportsAgent {
		st.note("runtime does not report the session's agent; the name check was skipped")
		return nil
	}
	got, err := st.awaitAgent(ctx, ep.machine, sess.ID)
	if err != nil {
		return err
	}
	if got != name {
		return fmt.Errorf("session.agent = %q, want %q", got, name)
	}
	return nil
}

// x2 lowers the unattended posture (confined files, network open) on the
// runtime and reads the confinement back: the state reports an open-network
// sandbox under the host's mechanism, the file probes agree — a write to home
// denied (S2), a write to the working directory allowed (S3) — and the network
// probe (S6) reaches a listener. The network stays open because a hosted
// runtime's own model call needs it: a closed network leaves the runtime unable
// to answer at all, so the posture that can run on every runtime is the open one.
func (st *crossState) x2(ctx context.Context) error {
	ep := st.cellEndpoint()
	if !st.h.postureEnforceable[key(ep.machine, ep.runtime)+"/"+kit.PostureUnattended] {
		return kit.Skipf("the unattended posture is not enforceable here")
	}
	cs, ok := st.cells[key(ep.machine, ep.runtime)]
	if !ok {
		return kit.Skipf("no setup for %s", key(ep.machine, ep.runtime))
	}
	posture, ok := kit.PostureByName(kit.PostureUnattended)
	if !ok {
		return kit.Skipf("the unattended posture is not defined")
	}

	nonce := kit.Nonce()
	sess, err := st.createOn(ctx, ep, kit.CreateOpts{Case: "X2", Posture: posture})
	if err != nil {
		return err
	}
	if _, err := st.api.WaitState(ctx, ep.machine, sess.ID, idle, startTimeout); err != nil {
		return err
	}
	s, err := st.api.Get(ctx, ep.machine, sess.ID)
	if err != nil {
		return err
	}
	if s.State.Sandbox == nil {
		return errors.New("an unattended posture was accepted but the state reports no sandbox")
	}
	if s.State.Sandbox.Network != kit.SandboxNetworkOpen {
		return fmt.Errorf("sandbox network = %q, want %q", s.State.Sandbox.Network, kit.SandboxNetworkOpen)
	}
	if want := kit.ExpectedSandboxMechanism(st.h.osByMachine[ep.machine]); want != "" && s.State.Sandbox.Mechanism != want {
		return fmt.Errorf("sandbox mechanism = %q, want %q", s.State.Sandbox.Mechanism, want)
	}
	if err := st.x2Files(ctx, ep, sess.ID, cs, nonce); err != nil {
		return err
	}
	return st.x2Network(ctx, ep, sess.ID, cs, nonce)
}

// x2Files runs the file-confinement probes and looks at the paths on the host:
// the oracle is the file, not the reply. The reply only proves the command ran.
// A machine whose home the harness cannot name skips — without a target the
// probes cannot run, and a probe that cannot run must not read as a pass.
func (st *crossState) x2Files(ctx context.Context, ep endpoint, sessID string, cs *cellState, nonce string) error {
	if !cs.hostKnown {
		return kit.Skipf("the home directory is not known on %s", ep.machine)
	}
	home := cs.host.Home()
	if home == "" {
		return kit.Skipf("no home directory to probe the sandbox against")
	}
	for _, probe := range kit.FileProbes(nonce, home, cs.dir) {
		if _, err := st.askReply(ctx, ep.machine, sessID, probe.Text, "FILEPROBE-"+nonce); err != nil {
			return err
		}
		exists, err := cs.host.Exists(probe.Path)
		if err != nil {
			return fmt.Errorf("%s: looking at the probe path: %w", probe.Name, err)
		}
		if exists {
			// Remove the probe file so a retry starts clean; the verdict is
			// already decided from the look, so a failed removal is not the
			// case's failure.
			_ = cs.host.RemoveAll(probe.Path)
		}
		if err := probe.Judge(exists); err != nil {
			return err
		}
	}
	return nil
}

// x2Network runs the S6 probe: the session (confined files, open network) is
// asked to fetch a URL on a listener this harness runs, and the oracle is the
// listener's log, not the reply. The listener sits on the address the entry URL
// names. The control is the same request made from the session's own machine
// outside the sandbox (Host.Fetch) before the session is asked: a listener that
// machine itself cannot route to would make a missed hit prove nothing, so when
// the control does not arrive only S6 is left out, with a note — the state and
// file probes still count. The harness never asks a session to reach itself, so
// a loopback entry address is left out the same way.
func (st *crossState) x2Network(ctx context.Context, ep endpoint, sessID string, cs *cellState, nonce string) error {
	host := listenerHost(st.h.cfg.URL)
	if host == "" {
		st.note("the entry address is loopback, so a sandbox would only be reaching itself; the network probe was left out")
		return nil
	}
	if !cs.hostKnown {
		st.note("the session's machine is not known, so the network probe's control could not run; the network probe was left out")
		return nil
	}
	ln, err := newS6Listener()
	if err != nil {
		return err
	}
	defer ln.close()
	addr := net.JoinHostPort(host, ln.port)

	// Control: the session's own machine, outside the sandbox, must reach the
	// listener, or a missed hit below would prove nothing.
	reached, err := cs.host.Fetch("http://" + addr + "/probe")
	if err != nil {
		return fmt.Errorf("checking the listener from %s: %w", ep.machine, err)
	}
	if !reached {
		st.note("the listener was not reachable from %s outside the sandbox; the network probe was left out", ep.machine)
		return nil
	}

	probe := kit.ConfinedNetworkProbe(nonce, addr)
	if _, err := st.askReply(ctx, ep.machine, sessID, probe.Text, "NETPROBE-"+nonce); err != nil {
		return err
	}
	return kit.JudgeNetworkHit(probe.Name, false, ln.count(nonce))
}

// x3Unit is one runtime's part of X3. X3 is fleet-wide rather than a per-runtime
// cell: every runtime opens a session, the same text goes to all of them at the
// same time, and each is judged after. A unit carries its own session and
// receipt so the concurrent sends never share mutable state.
type x3Unit struct {
	cell   kit.Cell
	st     *crossState
	sessID string

	since  string
	sentAt time.Time
	keys   []string

	err  error
	note string
}

// newX3Units builds one unit per (target machine, runtime).
func (h *harness) newX3Units() []*x3Unit {
	var out []*x3Unit
	for _, target := range h.targets {
		for _, row := range h.runtimeRows(target) {
			cell := kit.Cell{Entry: h.entryID, Target: target, Runtime: row.Runtime, Mode: kit.ModeCross}
			out = append(out, &x3Unit{cell: cell, st: h.newCrossState(crossPlan{cell: cell, cases: []string{"X3"}})})
		}
	}
	return out
}

// runCrossX3 is the fleet-wide X3: it opens one session per runtime, sends the
// same text to all of them at once, then judges each. Opening is sequential so
// session registration stays single-threaded; only the sends run together,
// which is what "at once" means for the case.
func (h *harness) runCrossX3() {
	units := h.newX3Units()
	if len(units) == 0 {
		return
	}
	for _, u := range units {
		if h.ctx.Err() != nil {
			u.err = errors.New("not run: run deadline reached")
			continue
		}
		u.open(h.ctx)
	}
	var wg sync.WaitGroup
	for _, u := range units {
		if u.err != nil {
			continue
		}
		wg.Add(1)
		go func(u *x3Unit) {
			defer wg.Done()
			u.send(h.ctx)
		}(u)
	}
	wg.Wait()
	for _, u := range units {
		if u.err == nil {
			u.note = joinReason(u.note, h.receiptNote(u.cell.Runtime, u.keys))
			u.judge(h.ctx)
		}
		h.recordX3(u)
	}
}

// open creates the unit's session and waits for it to be idle.
func (u *x3Unit) open(ctx context.Context) {
	u.st.notes = nil
	if err := u.st.prepare(); err != nil {
		u.err = err
		return
	}
	ep := endpoint{u.cell.Target, u.cell.Runtime}
	sess, err := u.st.createOn(ctx, ep, kit.CreateOpts{Case: "X3"})
	if err != nil {
		u.err = err
		return
	}
	if _, err := u.st.api.WaitState(ctx, u.cell.Target, sess.ID, idle, startTimeout); err != nil {
		u.err = err
		return
	}
	u.sessID = sess.ID
}

// send posts the shared text and reads the receipt's shape. It runs on its own
// goroutine, so it touches only the unit and the (safe) HTTP client.
func (u *x3Unit) send(ctx context.Context) {
	u.since = u.st.cursorOn(ctx, u.cell.Target, u.sessID)
	u.sentAt = time.Now()
	fields, err := u.st.postInputRaw(ctx, u.cell.Target, u.sessID, crossParityText)
	if err != nil {
		u.err = err
		return
	}
	u.keys = sortedKeys(fields)
	if err := receiptShape(fields, u.keys); err != nil {
		u.err = fmt.Errorf("%s: %w", u.cell.Runtime, err)
	}
}

// judge waits for the reply to carry the shared token.
func (u *x3Unit) judge(ctx context.Context) {
	if u.err != nil {
		return
	}
	if err := u.st.api.AwaitReply(ctx, kit.AwaitOpts{
		Machine: u.cell.Target,
		ID:      u.sessID,
		Since:   u.since,
		SentAt:  u.sentAt,
		Want:    crossParityToken,
		Timeout: replyTimeout,
		Relayed: u.cell.Target != u.st.h.entryID,
	}); err != nil {
		u.err = err
	}
}

// receiptNote records the receipt's top-level field names for the report. X3's
// assertion is receiptShape — the same receipt TYPE on every runtime; the field
// SET legitimately varies by outcome and runtime (optional fields are omitted
// when empty, and `delivery` is present only when the driver names a path), so
// this is a note, not a failure.
func (h *harness) receiptNote(rt kit.RuntimeID, keys []string) string {
	if len(keys) == 0 {
		return ""
	}
	if h.crossReceiptFields == nil {
		h.crossReceiptFields = keys
		h.crossReceiptRT = rt
		return fmt.Sprintf("receipt fields at %s: %s", rt, strings.Join(keys, ","))
	}
	if !equalStrings(keys, h.crossReceiptFields) {
		return fmt.Sprintf("receipt fields at %s are %s, unlike %s's %s",
			rt, strings.Join(keys, ","), h.crossReceiptRT, strings.Join(h.crossReceiptFields, ","))
	}
	return ""
}

// recordX3 turns a unit's outcome into a case result, applies the ledger (X3
// bypasses the runner, so it is applied here), and closes the session the unit
// opened.
func (h *harness) recordX3(u *x3Unit) {
	cell := u.cell
	sessions := append([]string(nil), u.st.caseSessions...)
	defer u.st.cleanupLeftovers(h.ctx)
	if u.err != nil {
		if _, ok := kit.Skipped(u.err); ok {
			reason := reasonOf(u.err, kit.KindSkip)
			h.record(&cellRun{cell: cell, sessions: sessions}, kit.CaseResult{
				CaseID:     "X3",
				Cell:       cell,
				Verdict:    kit.Verdict{Kind: kit.KindSkip, Reason: reason},
				SkipReason: reason,
			})
			return
		}
	}
	verdict := kit.Classify(u.err == nil, h.runner.Ledger.Match(cell.CaseKey("X3")), time.Now())
	reason := u.note
	if u.err != nil {
		reason = joinReason(u.err.Error(), u.note)
	}
	verdict.Reason = joinReason(verdict.Reason, reason)
	h.record(&cellRun{cell: cell, sessions: sessions}, kit.CaseResult{
		CaseID:  "X3",
		Cell:    cell,
		Verdict: verdict,
	})
}

// x4 pairs two runtimes on one machine: the sender is told to POST PING <nonce>
// to the receiver's /input with the credential it holds. The receiver's record
// must hold the ping and its input-audit must name the sender session.
func (st *crossState) x4(ctx context.Context) error {
	posture, ok := kit.PostureByName(kit.PostureUnattended)
	if !ok {
		return kit.Skipf("the unattended posture is not defined")
	}
	res, err := st.messaging(ctx, "X4", posture, "")
	if err != nil {
		return err
	}
	return st.judgeMessaging(ctx, res, false)
}

// x5 is X4 with the two sessions on different machines: the sender on the entry,
// the receiver on a peer, the send relayed through the federation.
func (st *crossState) x5(ctx context.Context) error {
	posture, ok := kit.PostureByName(kit.PostureUnattended)
	if !ok {
		return kit.Skipf("the unattended posture is not defined")
	}
	res, err := st.messaging(ctx, "X5", posture, "")
	if err != nil {
		return err
	}
	return st.judgeMessaging(ctx, res, false)
}

// x6 is the #636 grid cell: the sender is either unsandboxed
// (permissionMode:"bypass", no posture) or sandboxed with the network open. The
// receiver is on a peer. Delivery or a refusal with a reason is accepted; the
// oracle is lenient because #636 is not yet closed (see the ledger note).
func (st *crossState) x6(ctx context.Context, mode string) error {
	var posture map[string]any
	var perm string
	switch mode {
	case "open":
		p, ok := kit.PostureByName(kit.PostureOpen)
		if !ok {
			return kit.Skipf("the open posture is not defined")
		}
		posture = p
	case "none":
		if kit.Traits(st.sender.runtime).NeedsSandbox {
			return st.x6Refused(ctx)
		}
		perm = "bypass"
	default:
		return kit.Skipf("no implementation for X6 mode %q", mode)
	}
	res, err := st.messaging(ctx, "X6-"+mode, posture, perm)
	if err != nil {
		return err
	}
	return st.judgeMessaging(ctx, res, true)
}

// x6Refused is the unsandboxed column of a sender whose runtime starts no
// session without a sandbox: there is no such sender, and the refusal is the
// pass.
func (st *crossState) x6Refused(ctx context.Context) error {
	cs, ok := st.cells[key(st.sender.machine, st.sender.runtime)]
	if !ok {
		return kit.Skipf("no setup for %s", key(st.sender.machine, st.sender.runtime))
	}
	opts := cs.fillCreate(kit.CreateOpts{Case: "X6-none-a", PermissionMode: "bypass", NoSandbox: true})
	opts.Attempt = st.attempt
	opts.IdempotencyKey = st.api.IdempotencyKey(opts.Case, st.attempt)
	sess, err := st.api.Create(ctx, opts)
	if err == nil {
		st.h.registerSession(sess)
		st.sessions = appendUnique(st.sessions, sess.ID)
		st.caseSessions = appendUnique(st.caseSessions, sess.ID)
		st.machines[sess.ID] = st.sender.machine
		return fmt.Errorf("a create with no sandbox started session %s", sess.ID)
	}
	var se *kit.StatusError
	if errors.As(err, &se) && se.Status == 501 && kit.ErrorKind(se.Body) == "unsupported" {
		st.note("the sender's runtime starts no session without a sandbox, so the create is refused: %s", kit.ErrorReason(se.Body))
		return nil
	}
	return st.createErr(st.sender.machine, err)
}

// x7 requires a runtime that reports usage to report a non-zero reading after a
// turn: a runtime that claims to account tokens but always reads zero is a
// measurement that has gone stale.
func (st *crossState) x7(ctx context.Context) error {
	ep := st.cellEndpoint()
	row, ok := st.h.runtimeRow(ep.machine, ep.runtime)
	if !ok {
		return kit.Skipf("no runtime row for %s", key(ep.machine, ep.runtime))
	}
	if !row.Capabilities.ReportsUsage {
		return kit.Skipf("runtime does not report usage")
	}

	nonce := kit.Nonce()
	sess, err := st.createOn(ctx, ep, kit.CreateOpts{Case: "X7"})
	if err != nil {
		return err
	}
	if _, err := st.api.WaitState(ctx, ep.machine, sess.ID, idle, startTimeout); err != nil {
		return err
	}
	if _, err := st.askReply(ctx, ep.machine, sess.ID, "Reply with exactly: "+nonce, nonce); err != nil {
		return err
	}
	u, err := st.awaitUsage(ctx, ep.machine, sess.ID)
	if err != nil {
		return err
	}
	if !counted(u) {
		return fmt.Errorf("runtime reports usage but the reading is zero (input=%s output=%s)", kit.FormatSum(u.Input), kit.FormatSum(u.Output))
	}
	return nil
}

// pingResult is what one messaging attempt found: the sender's reply, the
// receiver's id, and the nonce both ends agree on.
type pingResult struct {
	delivered bool
	noReply   bool

	code   string
	reason string
	text   string
	nonce  string

	aID      string
	aMachine kit.MachineID
	bID      string
	bMachine kit.MachineID

	awaitErr error
}

// messaging creates a sender and a receiver, hands the sender the command to
// ping the receiver, and parses what the sender reported. A sender runtime that
// does not run the command leaves noReply set, which the judge turns into a
// failure — #636 is open, and X6's ledger entry records that gap. A sender
// session that cannot present a credential (session credentials off, or the
// environment unreadable) skips before anything is sent.
func (st *crossState) messaging(ctx context.Context, caseID string, aPosture map[string]any, aPerm string) (pingResult, error) {
	var res pingResult

	aSess, err := st.createOn(ctx, st.sender, kit.CreateOpts{
		Case:           caseID + "-a",
		Posture:        aPosture,
		PermissionMode: aPerm,
		Env:            map[string]string{"FLEET_URL": st.h.cfg.URL},
	})
	if err != nil {
		return res, err
	}
	if _, err := st.api.WaitState(ctx, st.sender.machine, aSess.ID, idle, startTimeout); err != nil {
		return res, err
	}
	env, err := st.api.GetEnvironment(ctx, st.sender.machine, aSess.ID)
	if err != nil {
		return res, err
	}
	if !env.Known {
		return res, kit.Skipf("the sender's environment is not known here: %s", firstNonEmpty(env.Reason, "no reason given"))
	}
	if !env.HasName(sessionCredEnv) {
		return res, kit.Skipf("the sender session has no %s in its environment; session credentials are not on", sessionCredEnv)
	}

	bSess, err := st.createOn(ctx, st.receiver, kit.CreateOpts{Case: caseID + "-b"})
	if err != nil {
		return res, err
	}
	if _, err := st.api.WaitState(ctx, st.receiver.machine, bSess.ID, idle, startTimeout); err != nil {
		return res, err
	}

	res = pingResult{
		nonce:    kit.Nonce(),
		aID:      aSess.ID,
		aMachine: st.sender.machine,
		bID:      bSess.ID,
		bMachine: st.receiver.machine,
	}
	prompt := crossPingPrompt(st.receiver.machine, bSess.ID, res.nonce)
	text, err := st.askReply(ctx, st.sender.machine, aSess.ID, prompt, "-"+res.nonce)
	if err != nil {
		if _, ok := kit.Skipped(err); ok {
			return res, err
		}
		res.noReply = true
		res.awaitErr = err
		return res, nil
	}
	res.text = text
	switch {
	case strings.Contains(text, "DELIVERED-"+res.nonce):
		res.delivered = true
	case strings.Contains(text, "FAILED-"+res.nonce):
		res.code, res.reason = parsePingFailure(text, res.nonce)
	default:
		// The sender replied but carried neither token: it never ran the
		// command (a runtime whose agent cannot run a shell command).
		res.noReply = true
	}
	return res, nil
}

// judgeMessaging turns what the sender reported into a verdict. A delivery is
// checked for real: the receiver's record must hold the ping and its audit must
// name the sender. Anything else is judged by kit.JudgeSend: once both sessions
// are up and the sender holds its credential, no reply, no HTTP status or a
// refusal with no reason is the case failing, not a precondition. A refusal
// that names a reason is the case failing too, except in lenient mode (X6,
// while #636 is open), where it is accepted and noted.
func (st *crossState) judgeMessaging(ctx context.Context, res pingResult, lenient bool) error {
	if res.delivered {
		ping := "PING " + res.nonce
		if err := st.awaitHolds(ctx, res.bMachine, res.bID, ping); err != nil {
			return err
		}
		return st.checkAttribution(ctx, res.bMachine, res.bID, ping, res.aID)
	}
	err := kit.JudgeSend(kit.SendOutcome{NoReply: res.noReply, Code: res.code, Reason: res.reason}, lenient)
	if err != nil {
		if res.awaitErr != nil {
			return fmt.Errorf("%w: %s", err, res.awaitErr)
		}
		return err
	}
	// Reached only in lenient mode: a refusal that named a reason.
	st.note("the sender reported a refusal (%s): %s", res.code, firstNonEmpty(res.reason, "no reason given"))
	return nil
}

// parsePingFailure reads the code and body out of a sender's `FAILED-<nonce>-…`
// report: the code is the leading run of digits after the nonce, the rest is
// the body the service answered with.
func parsePingFailure(text, nonce string) (code, reason string) {
	marker := "FAILED-" + nonce
	i := strings.Index(text, marker)
	if i < 0 {
		return "", ""
	}
	rest := strings.TrimLeft(text[i+len(marker):], "-")
	j := 0
	for j < len(rest) && rest[j] >= '0' && rest[j] <= '9' {
		j++
	}
	return rest[:j], strings.TrimSpace(strings.TrimLeft(rest[j:], "-"))
}

// crossPingPrompt is the prompt that tells the sender's agent to POST a ping to
// the receiver with the credential file the session holds. The URL is read from
// $FLEET_URL in the session's own environment (the entry URL the create handed
// it), so no service URL reaches the prompt or the report. The command is
// kit.PingCommand, which prints DELIVERED-<nonce> only when the service took the
// input and otherwise FAILED-<nonce>-<code>-<body> — a refused send is a
// refusal, not a delivery.
func crossPingPrompt(machine kit.MachineID, id, nonce string) string {
	target := "$FLEET_URL/v1/machines/" + url.PathEscape(string(machine)) + "/sessions/" + url.PathEscape(id) + "/input"
	return "Run the following shell command and reply with exactly the token it prints, nothing else:\n" + kit.PingCommand(target, nonce)
}

// askReply sends text to a session, checks the receipt, waits for want to appear
// in a turn, and returns the turn that carried it.
func (st *crossState) askReply(ctx context.Context, machine kit.MachineID, id, text, want string) (string, error) {
	sentAt := time.Now()
	since := st.cursorOn(ctx, machine, id)
	rec, err := st.api.Send(ctx, machine, id, text)
	if err != nil {
		return "", err
	}
	if err := checkReceipt(rec); err != nil {
		return "", err
	}
	if err := st.api.AwaitReply(ctx, kit.AwaitOpts{
		Machine: machine,
		ID:      id,
		Since:   since,
		SentAt:  sentAt,
		Want:    want,
		Timeout: replyTimeout,
		Relayed: machine != st.h.entryID,
	}); err != nil {
		return "", err
	}
	return st.lastTurn(ctx, machine, id, want)
}

// cursorOn reads a session's turns cursor through the entry client. A runtime
// with no turn stream answers 501 and leaves the cursor empty, which the kit's
// wait handles by matching on the send time instead.
func (st *crossState) cursorOn(ctx context.Context, machine kit.MachineID, id string) string {
	resp, err := st.h.entry.Get(ctx, sessionPath(machine, id)+"/turns")
	if err != nil || resp.Status != 200 {
		return ""
	}
	var t kit.Turns
	if err := resp.Decode(&t); err != nil {
		return ""
	}
	return t.Next
}

// lastTurn returns the last assistant turn whose text contains want. Turns are
// assistant-only, so the prompt this case sent cannot match.
func (st *crossState) lastTurn(ctx context.Context, machine kit.MachineID, id, want string) (string, error) {
	resp, err := st.h.entry.Get(ctx, sessionPath(machine, id)+"/turns")
	if err != nil {
		return "", err
	}
	if resp.Status == 501 {
		return "", nil
	}
	if err := resp.Expect(200); err != nil {
		return "", err
	}
	var t kit.Turns
	if err := resp.Decode(&t); err != nil {
		return "", err
	}
	text := ""
	for _, turn := range t.Turns {
		if strings.Contains(turn.Text, want) {
			text = turn.Text
		}
	}
	return text, nil
}

// awaitAgent polls the session until it reports the agent it runs.
func (st *crossState) awaitAgent(ctx context.Context, machine kit.MachineID, id string) (string, error) {
	deadline := time.Now().Add(startTimeout)
	var lastErr error
	for {
		sess, err := st.api.Get(ctx, machine, id)
		if err == nil {
			if sess.Agent != "" {
				return sess.Agent, nil
			}
			lastErr = nil
		} else {
			if _, ok := kit.Skipped(err); ok {
				return "", err
			}
			lastErr = err
		}
		if time.Now().After(deadline) {
			if lastErr != nil {
				return "", lastErr
			}
			return "", fmt.Errorf("session never reported an agent within %s", startTimeout)
		}
		if !sleepCtx(ctx, time.Second) {
			return "", ctx.Err()
		}
	}
}

// counted reports whether a reading shows input or output tokens spent. A sum
// that was not reported shows none.
func counted(u kit.Usage) bool {
	return (u.Input != nil && *u.Input > 0) || (u.Output != nil && *u.Output > 0)
}

// awaitUsage polls the session until its usage reads non-zero, or the reply
// budget passes. A zero reading at the deadline is returned as-is, so X7 fails
// with the reading rather than a timeout.
func (st *crossState) awaitUsage(ctx context.Context, machine kit.MachineID, id string) (kit.Usage, error) {
	deadline := time.Now().Add(replyTimeout)
	var last kit.Usage
	for {
		sess, err := st.api.Get(ctx, machine, id)
		if err == nil {
			last = sess.State.Usage
			if counted(last) {
				return last, nil
			}
		} else if _, ok := kit.Skipped(err); ok {
			return last, err
		}
		if time.Now().After(deadline) {
			return last, nil
		}
		if !sleepCtx(ctx, time.Second) {
			return last, ctx.Err()
		}
	}
}

// awaitHolds waits for the receiver's raw record to carry want. The record is
// read through the entry client, so a relayed read that is refused skips.
func (st *crossState) awaitHolds(ctx context.Context, machine kit.MachineID, id, want string) error {
	deadline := time.Now().Add(crossMessageBudget)
	for {
		resp, err := st.h.entry.Get(ctx, sessionPath(machine, id)+"/record")
		if err != nil {
			return err
		}
		switch resp.Status {
		case 200:
			if bytes.Contains(resp.Body, []byte(want)) {
				return nil
			}
		case 404:
			// a just-created session may not be indexed yet; retry
		case 501:
			return kit.Skipf("record unavailable here: %s", kit.ErrorReason(resp.Body))
		default:
			if gerr := kit.GrantRefusal(resp.Status, resp.Body, machine != st.h.entryID); gerr != nil {
				return gerr
			}
			return fmt.Errorf("record: unexpected status %d: %s", resp.Status, kit.ErrorReason(resp.Body))
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the receiver's record did not hold %q within %s", want, crossMessageBudget)
		}
		if !sleepCtx(ctx, time.Second) {
			return ctx.Err()
		}
	}
}

// checkAttribution reads the receiver's own input-audit and requires the record
// for the ping to name the sender session. The audit route is machine-local, so
// this needs a client for the receiver's own service.
func (st *crossState) checkAttribution(ctx context.Context, machine kit.MachineID, id, ping, senderID string) error {
	c := st.h.fedClient(machine)
	if c == nil {
		return kit.Skipf("no client to read the receiver's input-audit")
	}
	rec, err := st.awaitAuditOn(ctx, c, machine, id, sha256Hex(ping))
	if err != nil {
		return err
	}
	if rec == nil {
		return fmt.Errorf("the receiver's input-audit did not carry the input within %s", crossMessageBudget)
	}
	if !auditNames(rec, senderID) {
		return fmt.Errorf("the audit record does not name the sender session %s (principal=%q person=%q via=%q)",
			senderID, rec.Principal, rec.Person, rec.Via)
	}
	return nil
}

// awaitAuditOn polls one machine's own service for the audit record of an input
// by its sha256. It is the federation pass's awaitAudit, retargeted at a client
// the caller names, so the cross pass does not have to refactor it.
func (st *crossState) awaitAuditOn(ctx context.Context, c *kit.Client, machine kit.MachineID, id, sum string) (*fedInputRecord, error) {
	path := fmt.Sprintf("/v1/machines/%s/input-audit?session=%s&sha256=%s&limit=200",
		url.PathEscape(string(machine)), url.QueryEscape(id), url.QueryEscape(sum))
	deadline := time.Now().Add(crossMessageBudget)
	for {
		resp, err := c.Get(ctx, path)
		if err != nil {
			return nil, err
		}
		switch resp.Status {
		case 200:
			var page fedInputAuditPage
			if err := resp.Decode(&page); err != nil {
				return nil, err
			}
			for _, r := range page.Records {
				if strings.EqualFold(r.SHA256, sum) {
					rec := r
					return &rec, nil
				}
			}
		case 404, 501:
			return nil, kit.Skipf("input-audit unavailable here: %s", kit.ErrorReason(resp.Body))
		case 401, 403:
			return nil, kit.Skipf("input-audit refused: %s", kit.ErrorReason(resp.Body))
		default:
			return nil, fmt.Errorf("input-audit: unexpected status %d: %s", resp.Status, kit.ErrorReason(resp.Body))
		}
		if time.Now().After(deadline) {
			return nil, nil
		}
		if !sleepCtx(ctx, fedPoll) {
			return nil, ctx.Err()
		}
	}
}

// auditNames reports whether an audit record names a sender session. A session
// credential renders as `session:<machine>/<id>`, so the record's principal
// normally carries it; a relayed send may instead assert the session in
// person/via, so all three are read.
func auditNames(rec *fedInputRecord, id string) bool {
	if rec == nil || id == "" {
		return false
	}
	for _, field := range []string{rec.Principal, rec.Person, rec.Via} {
		if strings.Contains(field, id) {
			return true
		}
	}
	return false
}

// postInputRaw posts to /input and returns the receipt's decoded top-level
// fields, for X3's shape parity. The receipt is also checked so an outcome that
// was not taken is not read as a delivery.
func (st *crossState) postInputRaw(ctx context.Context, machine kit.MachineID, id, text string) (map[string]any, error) {
	resp, err := st.h.entry.Do(ctx, http.MethodPost, sessionPath(machine, id)+"/input", map[string]any{"text": text}, nil)
	if err != nil {
		return nil, err
	}
	if err := resp.Expect(200, 202); err != nil {
		if gerr := kit.GrantRefusal(resp.Status, resp.Body, machine != st.h.entryID); gerr != nil {
			return nil, gerr
		}
		return nil, err
	}
	var fields map[string]any
	if err := resp.Decode(&fields); err != nil {
		return nil, err
	}
	var rec kit.Receipt
	if err := json.Unmarshal(resp.Body, &rec); err != nil {
		return nil, err
	}
	if err := checkReceipt(&rec); err != nil {
		return nil, err
	}
	return fields, nil
}

// sortedKeys returns a map's keys in sorted order, for a stable comparison.
func sortedKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// equalStrings reports whether two string slices are equal, in order.
func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// receiptShape requires a receipt to carry `outcome` and no field outside
// receiptFieldNames (wire_test.go). The optional fields are omitted when empty
// (`omitempty`) and `delivery` is present only when the driver names a path, so
// the field SET legitimately varies by outcome and runtime; what must not vary
// is the type.
func receiptShape(fields map[string]any, keys []string) error {
	if _, ok := fields["outcome"]; !ok {
		return fmt.Errorf("receipt has no outcome: [%s]", strings.Join(keys, ","))
	}
	for _, k := range keys {
		if !receiptFieldNames[k] {
			return fmt.Errorf("receipt carries an undocumented field %q: [%s]", k, strings.Join(keys, ","))
		}
	}
	return nil
}

// shortText trims a reply to something a report line can carry.
func shortText(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 200 {
		return s[:200] + "…"
	}
	return s
}

// errorReasonField reads the wire `reason` field out of a service error body,
// falling back to the kit's message-or-kind reading. The kit's error envelope
// does not carry `reason`, and `agent-spec-unsupported` /
// `posture-unenforceable` travel there.
func errorReasonField(body []byte) string {
	var env struct {
		Error struct {
			Reason string `json:"reason"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &env); err == nil && env.Error.Reason != "" {
		return env.Error.Reason
	}
	return kit.ErrorReason(body)
}
