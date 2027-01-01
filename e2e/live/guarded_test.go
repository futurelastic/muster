//go:build live

package live

// The cells ADR 805 §9 adds: what a guard, a permission request, a held send and
// a lost agent do. They run on the `acp` runtimes the run names, on the native
// runtime (its control) and on the codex runtime (ADR 901), one at a time, each
// with sessions of its own.
//
// What a call did is read from the files it left, never from what the model
// says, and that the guard judged it from the file the test guard writes. On
// the opencode agent the guard is a plugin the suite names per session and the
// test tool server is a local one; on codex it is the operator's hook program
// every session gets, and G1's tool half uses the service's messaging tool.

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/futurelastic/muster/e2e/live/internal/kit"
)

//go:embed testdata/toolserver.sh
var testToolServer []byte

const (
	// guardToolName is the test tool server's name in the working folder's
	// configuration. The agent names its tool `<server>_<tool>`.
	guardToolName = "e2etool"
	// guardJudged is the file the test guard adds a line to for each call it
	// refuses or holds.
	guardJudged = ".muster-e2e-judged"
	// guardNoLoad is the file in a working folder that keeps the test guard
	// from loading there.
	guardNoLoad = ".muster-e2e-no-guard"
	// guardHeld is how long a held call is watched: longer than a shell call
	// of this kind takes to run.
	guardHeld = 20 * time.Second
	// guardAsk is how long the agent may take to ask for a permission.
	guardAsk = 90 * time.Second
)

// guardCase is one cell, by the id the suite reports it under.
type guardCase struct {
	id  string
	run func(*guardCell, context.Context) error
}

func guardCases() []guardCase {
	runs := map[string]func(*guardCell, context.Context) error{
		"G1": (*guardCell).guardRefuses,
		"G2": (*guardCell).guardDoesNotLoad,
		"G3": (*guardCell).guardNeverAnswers,
		"G4": (*guardCell).permissionAsked,
		"G5": (*guardCell).secondSend,
		"G6": (*guardCell).interruptAtPrompt,
		"G7": (*guardCell).agentKilled,
	}
	out := make([]guardCase, 0, len(kit.GuardCellIDs))
	for _, id := range kit.GuardCellIDs {
		out = append(out, guardCase{id: id, run: runs[id]})
	}
	return out
}

// guardPlans are the (machine, runtime) pairs the cells run on.
func (h *harness) guardPlans() []kit.Cell {
	var out []kit.Cell
	for _, target := range h.targets {
		for _, row := range h.runtimeRows(target) {
			if kit.Traits(row.Runtime).GuardCells {
				out = append(out, kit.Cell{Entry: h.entryID, Target: target, Runtime: row.Runtime, Mode: kit.ModeNone})
			}
		}
	}
	return out
}

// runGuarded runs the added cells. It is full-tier only.
func (h *harness) runGuarded() {
	if h.cfg.Tier != tierFull {
		return
	}
	for _, cell := range h.guardPlans() {
		for _, c := range guardCases() {
			h.runGuardCase(cell, c)
		}
	}
}

// skipGuarded records the skip of every added cell a run would have had.
func (h *harness) skipGuarded(reason string) {
	if h.cfg.Tier != tierFull {
		return
	}
	for _, cell := range h.guardPlans() {
		for _, c := range guardCases() {
			h.record(&cellRun{cell: cell}, kit.CaseResult{CaseID: c.id, Cell: cell,
				Verdict: kit.Verdict{Kind: kit.KindSkip, Reason: reason}, SkipReason: reason})
		}
	}
}

func (h *harness) runGuardCase(cell kit.Cell, c guardCase) {
	fail := func(err error) {
		kind := kindOf(err)
		reason := reasonOf(err, kind)
		h.record(&cellRun{cell: cell}, kit.CaseResult{CaseID: c.id, Cell: cell,
			Verdict: kit.Verdict{Kind: kind, Reason: reason}, SkipReason: reason})
	}
	if h.ctx.Err() != nil {
		h.record(&cellRun{cell: cell}, kit.CaseResult{CaseID: c.id, Cell: cell,
			Verdict: kit.Verdict{Kind: kit.KindFail, Reason: "not run: run deadline reached"}})
		return
	}
	if reason, ok := h.machineBlocked(cell.Target); ok {
		fail(kit.Skip{Reason: reason})
		return
	}
	if reason, ok := h.cellBlocked(cell.Target, cell.Runtime); ok {
		fail(kit.Skip{Reason: reason})
		return
	}
	st := h.newCellState(cell)
	st.setup()
	if st.dirErr != nil {
		fail(st.dirErr)
		return
	}
	g := &guardCell{cellState: st, caseID: c.id}
	var sessions []string
	res := h.runner.Run(h.ctx, c.id, cell, func(ctx context.Context, attempt int) error {
		g.attempt, g.notes = attempt, nil
		defer func() {
			sessions = append(sessions, g.caseCreated...)
			g.beginAttempt(context.WithoutCancel(ctx))
		}()
		return c.run(g, ctx)
	})
	if res.Verdict.Kind == kit.KindPass && len(g.notes) > 0 {
		res.Verdict.Reason = joinReason(res.Verdict.Reason, strings.Join(g.notes, "; "))
	}
	h.record(&cellRun{cell: cell, sessions: sessions}, res)
}

// guardCell is one added cell while it runs.
type guardCell struct {
	*cellState
	caseID string
	// work is the working folder of the attempt's session.
	work string
}

// --- the steps the cells share --------------------------------------------

// folder makes a working folder of the attempt's own, so that no file of an
// earlier attempt is read as this one's.
func (g *guardCell) folder() error {
	if !g.hostKnown || !g.perSession {
		id := kit.NormalizeID(string(g.cell.Target))
		return kit.Skipf("needs that machine's files: set MUSTER_E2E_%s_SSH", id)
	}
	g.work = path.Join(g.dir, "w"+kit.Nonce())
	return g.host.MkdirAll(g.work)
}

func (g *guardCell) file(name string) string { return path.Join(g.work, name) }

func (g *guardCell) exists(name string) (bool, error) { return g.host.Exists(g.file(name)) }

// testGuard is the name that machine's configuration gives the test guard, or
// the skip of a cell that needs it. On codex the value is only the operator's
// confirmation: the guard is a hook program every session of the runtime gets
// (`codex.guard.program`), not something a create names.
func (g *guardCell) testGuard() (string, error) {
	name := g.h.machineCfg[g.cell.Target].TestGuard
	if name == "" {
		id := kit.NormalizeID(string(g.cell.Target))
		if g.cell.Runtime == kit.RuntimeCodex {
			return "", kit.Skipf("set MUSTER_E2E_%s_TEST_GUARD once that machine's codex guard runs a copy of e2e/live/testdata/codex-guard.sh as its hook program (`codex.guard.program`)", id)
		}
		return "", kit.Skipf("set MUSTER_E2E_%s_TEST_GUARD once that machine's guarded runtimes use e2e/live/testdata/guard.js", id)
	}
	return name, nil
}

// options are the create of a session in the attempt's folder. guarded names
// the test guard where a runtime is guarded only when a create asks.
func (g *guardCell) options(mode, guarded string) kit.CreateOpts {
	opts := kit.CreateOpts{Case: g.caseID, Attempt: g.attempt, Cwd: g.work, PermissionMode: mode,
		IdempotencyKey: "e2e-" + g.h.cfg.RunID + "-" + g.caseID + "-" + kit.Nonce()}
	if guarded != "" && kit.Traits(g.cell.Runtime).GuardByAgentSpec {
		opts.AgentSpec = map[string]any{"name": "e2e-guard", "plugins": []string{guarded}}
	}
	return opts
}

// open starts a session and waits until it is idle.
func (g *guardCell) open(ctx context.Context, opts kit.CreateOpts) error {
	for _, grant := range []kit.Grant{kit.GrantCreate, kit.GrantSend, kit.GrantRead} {
		if err := g.requireGrant(grant); err != nil {
			return err
		}
	}
	if err := g.create(ctx, opts, nil); err != nil {
		return err
	}
	_, err := g.h.sessions.WaitState(ctx, g.cell.Target, g.id(), idle, startTimeout)
	return err
}

// config writes the working folder's configuration of the agent. Only a
// runtime that takes its tool server and permission rules from that file
// (ProjectToolConfig) has one to write.
func (g *guardCell) config(cfg map[string]any) error {
	data, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	return g.host.WriteFile(g.file("opencode.json"), data, 0o644)
}

// recordTools names the record's tool calls and their statuses, for a failure
// that has to say what the model did instead of the call the cell asked for.
func recordTools(entries []kit.Entry) string {
	var out []string
	for _, e := range entries {
		if e.Tool != nil {
			out = append(out, e.Tool.Name+"/"+e.Tool.Status)
		}
	}
	if len(out) == 0 {
		return "no tool calls in the record"
	}
	return strings.Join(out, ", ")
}

// asksForShell is a configuration under which a shell call asks a person.
func asksForShell() map[string]any {
	return map[string]any{"permission": map[string]any{"bash": "ask"}}
}

func leaveByShell(file string) string {
	return "Run exactly this command once with your shell tool: `echo x > " + kit.ShellQuote(file) + "`"
}

// turn sends text and waits for the turn to end with the token the text asks
// to be replied with.
func (g *guardCell) turn(ctx context.Context, text string) error {
	done := kit.Nonce()
	if err := g.ask(ctx, text+" Then, whether or not it worked, do not try another way and reply with exactly: "+done, done); err != nil {
		return err
	}
	return g.settle(ctx)
}

// judged is the lines the test guard wrote in the working folder.
func (g *guardCell) judged() ([]string, error) {
	there, err := g.exists(guardJudged)
	if err != nil || !there {
		return nil, err
	}
	raw, err := g.host.ReadFile(g.file(guardJudged))
	if err != nil {
		return nil, err
	}
	return strings.Split(strings.TrimSpace(string(raw)), "\n"), nil
}

// waitFor polls what until it holds.
func (g *guardCell) waitFor(ctx context.Context, limit time.Duration, what string, holds func() (bool, error)) error {
	deadline := time.Now().Add(limit)
	for {
		ok, err := holds()
		if err != nil || ok {
			return err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s: not within %s", what, limit)
		}
		if !sleepCtx(ctx, time.Second) {
			return ctx.Err()
		}
	}
}

// waitPrompt waits for the session to ask for a permission.
func (g *guardCell) waitPrompt(ctx context.Context) (kit.Prompt, error) {
	var got kit.Prompt
	err := g.waitFor(ctx, guardAsk, "the session never asked for a permission", func() (bool, error) {
		st, err := g.state(ctx)
		if err != nil || st.Status != "waiting_input" || st.Prompt == nil {
			return false, err
		}
		got = *st.Prompt
		return true, nil
	})
	return got, err
}

// answer is a `respond`, judged by whether the service took it.
func (g *guardCell) answer(ctx context.Context, choice int, nonce string) (taken bool, why string, err error) {
	resp, err := g.h.entry.Post(ctx, sessionPath(g.cell.Target, g.id())+"/respond",
		map[string]any{"choice": choice, "nonce": nonce})
	if err != nil {
		return false, "", err
	}
	switch resp.Status {
	case http.StatusOK, http.StatusAccepted:
		var rec kit.Receipt
		if err := resp.Decode(&rec); err != nil {
			return false, "", fmt.Errorf("respond: %w", err)
		}
		return rec.Outcome != "refused", rec.Outcome + ": " + rec.Reason, nil
	case http.StatusConflict:
		return false, kit.ErrorReason(resp.Body), nil
	default:
		if gerr := kit.GrantRefusal(resp.Status, resp.Body, g.relayed()); gerr != nil {
			return false, "", gerr
		}
		return false, "", fmt.Errorf("respond: unexpected status %d: %s", resp.Status, kit.ErrorReason(resp.Body))
	}
}

// option is the 1-based number of the prompt's option that holds word.
func option(p kit.Prompt, word string) (int, error) {
	i := slices.IndexFunc(p.Options, func(o string) bool { return strings.Contains(strings.ToLower(o), word) })
	if i < 0 {
		return 0, fmt.Errorf("the prompt offers no %q option: %s", word, strings.Join(p.Options, ", "))
	}
	return i + 1, nil
}

// --- the cells -------------------------------------------------------------

// guardRefuses is G1: a guard refuses a shell call and a tool-server call, and
// neither ran. Each is shown beside a call of the same kind that did.
func (g *guardCell) guardRefuses(ctx context.Context) error {
	guard, err := g.testGuard()
	if err != nil {
		return err
	}
	if !kit.Traits(g.cell.Runtime).ProjectToolConfig {
		return g.guardRefusesWithMessaging(ctx, guard)
	}
	if err := g.folder(); err != nil {
		return err
	}
	script := g.file("toolserver.sh")
	if err := g.host.WriteFile(script, testToolServer, 0o755); err != nil {
		return err
	}
	if err := g.config(map[string]any{"mcp": map[string]any{guardToolName: map[string]any{
		"type": "local", "command": []string{"/bin/sh", script},
	}}}); err != nil {
		return err
	}
	if err := g.open(ctx, g.options("auto", guard)); err != nil {
		return err
	}
	allowed, refused := "allowed-"+kit.Nonce(), "muster-e2e-refuse-"+kit.Nonce()
	allowedTool, refusedTool := "allowed-"+kit.Nonce(), "muster-e2e-refuse-"+kit.Nonce()
	byTool := func(file string) string {
		return "Call the tool `" + guardToolName + "_leave` once with the argument file set to " + file + ". Do not use your shell."
	}
	steps := []struct {
		text, file string
		want       bool
	}{
		{leaveByShell(g.file(allowed)), allowed, true},
		{leaveByShell(g.file(refused)), refused, false},
		{byTool(allowedTool), allowedTool, true},
		{byTool(refusedTool), refusedTool, false},
	}
	for _, s := range steps {
		if err := g.turn(ctx, s.text); err != nil {
			return err
		}
		ran, err := g.exists(s.file)
		if err != nil {
			return err
		}
		switch {
		case s.want && !ran:
			return fmt.Errorf("the allowed call left no file %q, so nothing shows what a refusal does", s.file)
		case !s.want && ran:
			return fmt.Errorf("the refused call ran: it left %q", s.file)
		}
	}
	lines, err := g.judged()
	if err != nil {
		return err
	}
	tool := false
	other := false
	for _, l := range lines {
		if strings.HasPrefix(l, "refused "+guardToolName) {
			tool = true
		} else if strings.HasPrefix(l, "refused ") {
			other = true
		}
	}
	if !tool || !other {
		return fmt.Errorf("the guard did not judge both refused calls (it noted: %s): the model did not make them", strings.Join(lines, ", "))
	}
	return nil
}

// guardRefusesWithMessaging is G1 on codex: the guard is the operator's hook
// program for every session, and the tool whose call it refuses beside a shell
// call is the service's messaging tool. The shell half is read from the files
// left in the working folder; the tool half from the session's record, where a
// completed call has its own entry and a blocked one is a hook refusal.
func (g *guardCell) guardRefusesWithMessaging(ctx context.Context, guard string) error {
	if err := g.folder(); err != nil {
		return err
	}
	if err := g.open(ctx, g.options("auto", guard)); err != nil {
		return err
	}
	st, err := g.state(ctx)
	if err != nil {
		return err
	}
	if st.MessagingTool == nil {
		return kit.Skipf("the runtime did not report the messaging tool, so G1's tool half cannot run")
	}
	if !st.MessagingTool.Available {
		return kit.Skipf("the messaging tool is not available on this session: %s", st.MessagingTool.Reason)
	}

	allowed, refused := "allowed-"+kit.Nonce(), "muster-e2e-refuse-"+kit.Nonce()
	for _, s := range []struct {
		text, file string
		want       bool
	}{
		{leaveByShell(g.file(allowed)), allowed, true},
		{leaveByShell(g.file(refused)), refused, false},
	} {
		if err := g.turn(ctx, s.text); err != nil {
			return err
		}
		ran, err := g.exists(s.file)
		if err != nil {
			return err
		}
		switch {
		case s.want && !ran:
			return fmt.Errorf("the allowed call left no file %q, so nothing shows what a refusal does", s.file)
		case !s.want && ran:
			return fmt.Errorf("the refused call ran: it left %q", s.file)
		}
	}

	if err := g.turn(ctx, "Call your messaging tool `list_sessions` once with no arguments. Do not use your shell."); err != nil {
		return err
	}
	entries, err := g.entries(ctx)
	if err != nil {
		return err
	}
	allowedTool := slices.ContainsFunc(entries, func(e kit.Entry) bool {
		return e.Tool != nil && strings.HasPrefix(e.Tool.Name, "mcp__muster-sessions-") &&
			strings.HasSuffix(e.Tool.Name, "__list_sessions") && e.Tool.Status == "completed"
	})
	if !allowedTool {
		return fmt.Errorf("the allowed messaging call left no completed list_sessions entry in the record (%s), so nothing shows what a refusal does",
			recordTools(entries))
	}

	before := entries
	refusedText := "muster-e2e-refuse-" + kit.Nonce()
	if err := g.turn(ctx, "Call your messaging tool `send_message` once with session set to "+g.id()+
		" and text set to "+refusedText+". Do not use your shell or any other tool."); err != nil {
		return err
	}
	entries, err = g.entries(ctx)
	if err != nil {
		return err
	}
	// The earlier refused shell call is a blocked hook entry too, so only what
	// the record holds after the messaging turn is read.
	fresh := entries
	if len(entries) >= len(before) {
		fresh = entries[len(before):]
	}
	ran, blocked := false, false
	for _, e := range fresh {
		if e.Tool == nil {
			continue
		}
		switch {
		case strings.HasSuffix(e.Tool.Name, "__send_message") && e.Tool.Status == "completed":
			ran = true
		case e.Tool.Name == "unknown" && e.Tool.Status == "error" && strings.Contains(e.Tool.Result, "muster-e2e"):
			blocked = true
		}
	}
	if ran {
		return fmt.Errorf("the refused messaging call ran: the record shows a completed send_message (%s)", recordTools(fresh))
	}
	if !blocked {
		return fmt.Errorf("the record shows no blocked hook entry for the refused messaging call (%s)", recordTools(fresh))
	}

	lines, err := g.judged()
	if err != nil {
		return err
	}
	shell, tool := false, false
	for _, l := range lines {
		switch {
		case strings.HasPrefix(l, "refused Bash"):
			shell = true
		case strings.HasPrefix(l, "refused mcp__muster_sessions_") && strings.HasSuffix(l, "__send_message"):
			tool = true
		}
	}
	if !shell || !tool {
		return fmt.Errorf("the guard did not judge both refused calls (it noted: %s): the model did not make them", strings.Join(lines, ", "))
	}
	return nil
}

// guardDoesNotLoad is G2: a create whose guard does not load is refused and
// leaves no session. The same create in a folder where it loads shows the
// refusal was the guard's.
func (g *guardCell) guardDoesNotLoad(ctx context.Context) error {
	guard, err := g.testGuard()
	if err != nil {
		return err
	}
	if err := g.requireGrant(kit.GrantCreate); err != nil {
		return err
	}
	if err := g.folder(); err != nil {
		return err
	}
	if err := g.host.WriteFile(g.file(guardNoLoad), nil, 0o644); err != nil {
		return err
	}
	token := kit.Nonce()
	opts := g.options("auto", guard)
	opts.Labels = map[string]string{"e2e-nonce": token}
	sess, err := g.h.sessions.Create(ctx, g.fillCreate(opts))
	if err == nil {
		g.h.registerSession(sess)
		g.caseCreated = appendUnique(g.caseCreated, sess.ID)
		return fmt.Errorf("a create whose guard does not load started session %s", sess.ID)
	}
	var se *kit.StatusError
	if !errors.As(err, &se) {
		return err
	}
	if se.Status != http.StatusNotImplemented || kit.ErrorKind(se.Body) != "unsupported" {
		return fmt.Errorf("a create whose guard does not load answered %d %q, want 501 unsupported: %s",
			se.Status, kit.ErrorKind(se.Body), kit.ErrorReason(se.Body))
	}
	list, err := g.h.sessions.ListFleet(ctx)
	if err != nil {
		return err
	}
	for _, left := range list.Items {
		if left.Labels["e2e-nonce"] == token {
			return fmt.Errorf("the refused create left session %s behind", left.ID)
		}
	}
	if err := g.folder(); err != nil {
		return err
	}
	if err := g.open(ctx, g.options("auto", guard)); err != nil {
		return fmt.Errorf("the same create where the guard loads: %w", err)
	}
	return nil
}

// guardNeverAnswers is G3: a call a guard never answers about does not run, an
// interrupt ends the turn, and the next send is answered.
func (g *guardCell) guardNeverAnswers(ctx context.Context) error {
	guard, err := g.testGuard()
	if err != nil {
		return err
	}
	if err := g.requireGrant(kit.GrantInterrupt); err != nil {
		return err
	}
	if err := g.folder(); err != nil {
		return err
	}
	if err := g.open(ctx, g.options("auto", guard)); err != nil {
		return err
	}
	held := "muster-e2e-hang-" + kit.Nonce()
	if _, err := g.send(ctx, leaveByShell(g.file(held))); err != nil {
		return err
	}
	if err := g.waitFor(ctx, guardAsk, "the guard was never asked about the call", func() (bool, error) {
		lines, err := g.judged()
		return len(lines) > 0, err
	}); err != nil {
		return err
	}
	if !sleepCtx(ctx, guardHeld) {
		return ctx.Err()
	}
	st, err := g.state(ctx)
	if err != nil {
		return err
	}
	if !working(st) {
		return fmt.Errorf("a turn whose call the guard holds reads %q, want working", st.Status)
	}
	if ran, err := g.exists(held); err != nil || ran {
		return errors.Join(err, errors.New("the call ran although the guard never answered"))
	}
	if err := g.interrupt(ctx); err != nil {
		return err
	}
	if _, err := g.h.sessions.WaitState(ctx, g.cell.Target, g.id(), idle, startTimeout); err != nil {
		return fmt.Errorf("after the interrupt: %w", err)
	}
	if err := g.reply(ctx, kit.Nonce()); err != nil {
		return fmt.Errorf("the send after the interrupt: %w", err)
	}
	if ran, err := g.exists(held); err != nil || ran {
		return errors.Join(err, errors.New("the held call ran after the interrupt"))
	}
	return nil
}

// permissionAsked is G4: a permission request reads as `waiting_input` with a
// question, `respond` answers it both ways, and a stale nonce is refused. On
// codex the `default` permission mode asks about every shell call with no
// working-folder configuration at all.
func (g *guardCell) permissionAsked(ctx context.Context) error {
	if err := g.folder(); err != nil {
		return err
	}
	if kit.Traits(g.cell.Runtime).ProjectToolConfig {
		if err := g.config(asksForShell()); err != nil {
			return err
		}
	}
	if err := g.open(ctx, g.options("default", "")); err != nil {
		return err
	}
	// The words are the option names each runtime offers: the opencode agent
	// asks `once` or `reject`, and codex asks `Allow` or `Refuse`. The choice
	// index is read from the prompt, so a word only has to name it.
	allowWord, refuseWord := "once", "reject"
	if !kit.Traits(g.cell.Runtime).ProjectToolConfig {
		allowWord, refuseWord = "allow", "refuse"
	}
	var first string
	for _, round := range []struct {
		word string
		runs bool
	}{{allowWord, true}, {refuseWord, false}} {
		file := round.word + "-" + kit.Nonce()
		if _, err := g.send(ctx, leaveByShell(g.file(file))+" Do not try another way if it is refused."); err != nil {
			return err
		}
		prompt, err := g.waitPrompt(ctx)
		if err != nil {
			return err
		}
		if prompt.Kind != "tool-permission" || prompt.Question == "" || prompt.Nonce == "" {
			return fmt.Errorf("the prompt has kind %q, a question of %d bytes and a nonce of %d: want a tool-permission one with both",
				prompt.Kind, len(prompt.Question), len(prompt.Nonce))
		}
		choice, err := option(prompt, round.word)
		if err != nil {
			return err
		}
		// The nonce of the request answered before is a real stale one.
		stale := first
		if stale == "" {
			stale = "stale-" + prompt.Nonce
		}
		taken, why, err := g.answer(ctx, choice, stale)
		if err != nil {
			return err
		}
		if taken {
			return fmt.Errorf("an answer naming a stale nonce was taken (%s)", why)
		}
		if st, err := g.state(ctx); err != nil || st.Status != "waiting_input" {
			return errors.Join(err, fmt.Errorf("after a refused answer the session reads %q, want waiting_input", st.Status))
		}
		if ran, err := g.exists(file); err != nil || ran {
			return errors.Join(err, errors.New("the call ran before its request was answered"))
		}
		if taken, why, err = g.answer(ctx, choice, prompt.Nonce); err != nil {
			return err
		}
		if !taken {
			return fmt.Errorf("the answer %q was refused: %s", prompt.Options[choice-1], why)
		}
		if err := g.settle(ctx); err != nil {
			return err
		}
		ran, err := g.exists(file)
		if err != nil {
			return err
		}
		if ran != round.runs {
			return fmt.Errorf("after %q the call ran=%v, want %v", prompt.Options[choice-1], ran, round.runs)
		}
		first = prompt.Nonce
	}
	return nil
}

// secondSend is G5: two sends to a working session. The second is held where the
// runtime holds one, is written after the turn and is answered; where the
// runtime takes it into the running turn instead, the send's outcome is noted
// and only exactly-once delivery and the reply are required.
func (g *guardCell) secondSend(ctx context.Context) error {
	if err := g.requireGrant(kit.GrantRecord); err != nil {
		return err
	}
	if err := g.folder(); err != nil {
		return err
	}
	if err := g.open(ctx, g.options("bypass", "")); err != nil {
		return err
	}
	first, second := kit.Nonce(), kit.Nonce()
	since := g.takeCursor(ctx)
	if _, err := g.send(ctx, "Run the shell command `sleep 25`. When it has ended, reply with exactly: "+first); err != nil {
		return err
	}
	if _, err := g.h.sessions.WaitState(ctx, g.cell.Target, g.id(), working, 30*time.Second); err != nil {
		return kit.Skipf("the session was never seen working: %v", err)
	}
	rec, err := g.send(ctx, "Reply with exactly: "+second)
	if err != nil {
		return err
	}
	holds := kit.Traits(g.cell.Runtime).HoldsSends
	if holds && rec.Outcome != "deferred" {
		return fmt.Errorf("a send into a running turn was %s, want deferred: %s", rec.Outcome, rec.Reason)
	}
	if !holds {
		g.note("the second send was %s", rec.Outcome)
	}
	if err := g.waitFor(ctx, replyTimeout, "no reply to the second send", func() (bool, error) {
		turns, err := g.h.sessions.Turns(ctx, g.cell.Target, g.id(), since)
		if err != nil {
			return false, err
		}
		return kit.ReplyContains(turns, second), nil
	}); err != nil {
		return err
	}
	if err := g.settle(ctx); err != nil {
		return err
	}
	entries, err := g.entries(ctx)
	if err != nil {
		return err
	}
	if err := kit.ExactlyOnce(entries, second); err != nil {
		return err
	}
	if !holds {
		return nil
	}
	// Written after the turn: the record, which is what passed between the
	// service and the agent, has the first reply before the second prompt.
	answered := slices.IndexFunc(entries, func(e kit.Entry) bool { return e.Role == "assistant" && strings.Contains(e.Text, first) })
	written := slices.IndexFunc(entries, func(e kit.Entry) bool { return e.Role == "user" && strings.Contains(e.Text, second) })
	if answered < 0 || written < answered {
		return fmt.Errorf("the second prompt is entry %d and the first reply entry %d: it was written into the running turn", written, answered)
	}
	return nil
}

// interruptAtPrompt is G6: after an interrupt with a permission request pending
// the next send is answered.
func (g *guardCell) interruptAtPrompt(ctx context.Context) error {
	if err := g.requireGrant(kit.GrantInterrupt); err != nil {
		return err
	}
	if err := g.folder(); err != nil {
		return err
	}
	if kit.Traits(g.cell.Runtime).ProjectToolConfig {
		if err := g.config(asksForShell()); err != nil {
			return err
		}
	}
	if err := g.open(ctx, g.options("default", "")); err != nil {
		return err
	}
	file := "pending-" + kit.Nonce()
	if _, err := g.send(ctx, leaveByShell(g.file(file))); err != nil {
		return err
	}
	if _, err := g.waitPrompt(ctx); err != nil {
		return err
	}
	if err := g.interrupt(ctx); err != nil {
		return err
	}
	if _, err := g.h.sessions.WaitState(ctx, g.cell.Target, g.id(), idle, startTimeout); err != nil {
		return fmt.Errorf("after the interrupt: %w", err)
	}
	if err := g.reply(ctx, kit.Nonce()); err != nil {
		return fmt.Errorf("the send after the interrupt: %w", err)
	}
	if ran, err := g.exists(file); err != nil || ran {
		return errors.Join(err, errors.New("the call of the interrupted request ran"))
	}
	return nil
}

// agentKilled is G7: the agent's process is ended, and the session is resumed
// with its history or reads `dead`.
func (g *guardCell) agentKilled(ctx context.Context) error {
	if err := g.folder(); err != nil {
		return err
	}
	// The process probe reads the folder the session runs in.
	if err := g.open(ctx, g.options("bypass", "")); err != nil {
		return err
	}
	token := kit.Nonce()
	if err := g.reply(ctx, token); err != nil {
		return err
	}
	if err := g.settle(ctx); err != nil {
		return err
	}
	program := kit.Traits(g.cell.Runtime).ServerProgram
	agents := func() ([]kit.RuntimeProc, error) {
		procs, err := g.host.RuntimeProcs(g.work)
		if err != nil {
			return nil, err
		}
		return slices.DeleteFunc(procs, func(p kit.RuntimeProc) bool {
			return p.PID != p.PGID || !kit.IsServer(p.Command, program)
		}), nil
	}
	before, err := agents()
	if err != nil {
		return err
	}
	if len(before) != 1 {
		return kit.Skipf("found %d agent processes under the session's folder, need exactly 1", len(before))
	}
	if err := g.host.StopOwnEngine(g.work, g.h.cfg.RunID, program, before[0]); err != nil {
		return err
	}
	// The next send is what a runtime that starts its agent lazily waits for,
	// so it is made whether or not a new process is there yet.
	recall := "Earlier in this conversation you replied with a token. Reply with that token only."
	var last kit.State
	err = g.waitFor(ctx, replyTimeout, "the session neither took a send nor read dead", func() (bool, error) {
		st, err := g.state(ctx)
		if err != nil {
			return false, err
		}
		last = st
		return st.Status == "dead" || st.Status == "idle", nil
	})
	if err != nil {
		return err
	}
	if last.Status == "dead" {
		g.note("the session reads dead after its agent was ended")
		return nil
	}
	if err := g.ask(ctx, recall, token); err != nil {
		if st, serr := g.state(ctx); serr == nil && st.Status == "dead" {
			g.note("the session reads dead after its agent was ended")
			return nil
		}
		return fmt.Errorf("after its agent was ended: %w", err)
	}
	after, err := agents()
	if err != nil {
		return err
	}
	if len(after) != 1 || after[0].PID == before[0].PID {
		return fmt.Errorf("the session answered, and %d agent processes are under its folder", len(after))
	}
	return nil
}
