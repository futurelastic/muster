//go:build live

package live

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/futurelastic/muster/e2e/live/internal/kit"
)

// cellRun is what a lifecycle case leaves behind for the report: the cell's
// session ids and the usage the case actually spent.
type cellRun struct {
	cell     kit.Cell
	sessions []string
	usage    *kit.Usage
}

func (r *cellRun) sessionIDs() []string {
	if r == nil {
		return nil
	}
	return append([]string(nil), r.sessions...)
}

func (r *cellRun) usageDelta() *kit.Usage {
	if r == nil {
		return nil
	}
	return r.usage
}

// runCell runs one cell: the tier's lifecycle cases in order, on one session
// that is created once and closed at L8. A blocked machine or cell is skipped
// whole, and a cell whose scratch directory cannot be set up is skipped or
// failed before any session is created.
func (h *harness) runCell(cell kit.Cell) {
	if reason, ok := h.machineBlocked(cell.Target); ok {
		h.skipCell(cell, kit.Skip{Reason: reason}, kit.KindSkip)
		return
	}
	if reason, ok := h.cellBlocked(cell.Target, cell.Runtime); ok {
		h.skipCell(cell, kit.Skip{Reason: reason}, kit.KindSkip)
		return
	}
	st := h.newCellState(cell)
	st.setup()
	if st.dirErr != nil {
		h.skipCell(cell, st.dirErr, kindOf(st.dirErr))
		return
	}
	for _, id := range h.caseOrder() {
		if h.ctx.Err() != nil {
			h.record(&cellRun{cell: cell}, kit.CaseResult{
				CaseID:  id,
				Cell:    cell,
				Verdict: kit.Verdict{Kind: kit.KindFail, Reason: "not run: run deadline reached"},
			})
			continue
		}
		h.runCase(st, id)
	}
}

// runCase runs one case of a cell, applies the ledger through the runner, and
// records the result with the sessions and usage the case touched.
func (h *harness) runCase(st *cellState, id string) {
	if reason, ok := st.prereqSkip(id); ok {
		h.record(&cellRun{cell: st.cell}, kit.CaseResult{
			CaseID:     id,
			Cell:       st.cell,
			Verdict:    kit.Verdict{Kind: kit.KindSkip, Reason: reason},
			SkipReason: reason,
		})
		return
	}
	st.caseCreated = nil
	st.caseSessions = append([]string(nil), st.sessions...)
	st.notes = nil
	before := st.usageSnapshot(h.ctx)
	res := h.runner.Run(h.ctx, id, st.cell, func(ctx context.Context, attempt int) error {
		return st.dispatch(ctx, id, attempt)
	})
	after := st.usageSnapshot(h.ctx)
	switch res.Verdict.Kind {
	case kit.KindPass:
		// A pass can still have something to say: the notes reach the report
		// as the reason, and a flaky pass keeps what went wrong first.
		note := strings.Join(st.notes, "; ")
		if res.Flaky {
			note = joinReason(strings.Join(res.Reasons, "; "), note)
		}
		if note != "" {
			res.Verdict.Reason = joinReason(res.Verdict.Reason, note)
		}
	case kit.KindFail:
		// A failing case says more when the session is asked one more time: it
		// separates "an assertion failed" from "the session is wedged". This
		// only runs when the deadline has not passed.
		if h.ctx.Err() == nil {
			res.Verdict.Reason = joinReason(res.Verdict.Reason, st.followUp(h.ctx))
		}
	}
	run := &cellRun{
		cell:     st.cell,
		sessions: append([]string(nil), st.caseSessions...),
		usage:    usageDelta(before, after),
	}
	h.record(run, res)
	st.outcome[id] = res.Verdict.Kind
}

// joinReason appends a second reason to a first, keeping whichever is present.
func joinReason(a, b string) string {
	switch {
	case b == "":
		return a
	case a == "":
		return b
	default:
		return a + "; " + b
	}
}

// cellState is the state one cell's cases share: the session created at L1, its
// host and scratch directory, the tokens sent, and what each case left behind.
type cellState struct {
	h    *harness
	cell kit.Cell

	host       *kit.Host
	hostKnown  bool // a host we can act on locally or over ssh
	dir        string
	perSession bool // the scratch directory is this run's per-cell subdirectory
	dirErr     error

	model string

	sess         *kit.Session
	sessions     []string // all sessions of the cell still open
	caseCreated  []string // sessions this case created (closed on retry)
	caseSessions []string // sessions the case had available, for the report
	attempt      int

	nonce1 string
	nonce2 string

	convID    string
	convKnown bool

	haveProcs bool
	procsSeen bool
	probeErr  error

	// notes collects things a passing case wants to say — a switch-back that
	// was skipped, a follow-up that proved the session was still alive. They
	// reach the report as the case's reason without turning it red.
	notes []string

	outcome  map[string]kit.Kind // case id → verdict kind
	closedID string              // a session L8 closed, for its retry path
}

func (h *harness) newCellState(cell kit.Cell) *cellState {
	return &cellState{h: h, cell: cell, attempt: 1, outcome: map[string]kit.Kind{}}
}

// setup resolves the cell's host, model and scratch directory. It is the only
// place a cell's directory is created, so L10 can watch processes under it.
func (st *cellState) setup() {
	mc := st.h.machineCfg[st.cell.Target]
	ssh := mc.SSH
	if st.cell.Target == st.h.entryID {
		ssh = ""
	}
	st.host = kit.NewHost(st.cell.Target, ssh)
	st.hostKnown = st.cell.Target == st.h.entryID || ssh != ""
	st.model = st.h.models[key(st.cell.Target, st.cell.Runtime)].Model

	dir, perSession, err := st.resolveDir(mc)
	if err != nil {
		st.dirErr = err
		return
	}
	st.dir = dir
	st.perSession = perSession
	if !perSession {
		return
	}
	if err := st.host.MkdirAll(dir); err != nil {
		st.dirErr = err
		return
	}
	st.h.dirs = append(st.h.dirs, madeDir{path: dir, machine: st.cell.Target, ssh: st.host.SSH})
}

// resolveDir picks the directory a session runs in. A local or ssh-reachable
// machine gets a fresh per-run, per-cell subdirectory so L10 can watch it; a
// peer configured only with `_CWD` uses that base as-is (it is the operator's
// existing scratch space). A peer with neither cannot run at all.
func (st *cellState) resolveDir(mc kit.MachineConfig) (string, bool, error) {
	local := st.cell.Target == st.h.entryID
	remote := st.host.Remote()
	if !local && !remote && mc.CWD == "" {
		id := kit.NormalizeID(string(st.cell.Target))
		return "", false, kit.Skipf("set MUSTER_E2E_%s_CWD or MUSTER_E2E_%s_SSH", id, id)
	}
	home := st.host.Home()
	base := mc.CWD
	if base == "" {
		if home == "" {
			return "", false, fmt.Errorf("no home directory to resolve a scratch path for %s", st.cell.Target)
		}
		base = filepath.Join(home, ".cache", "muster-e2e", "scratch")
	} else {
		base = kit.ExpandHome(base, home)
	}
	if !local && !remote {
		return base, false, nil
	}
	return filepath.Join(base, st.h.cfg.RunID, strconv.Itoa(st.h.nextDir())), true, nil
}

// fillCreate fills the parts of a create body the cell knows: the cell, the
// scratch directory, the chosen model and the cwd trust flag. The caller keeps
// the filled value, so a replay sends the same bytes.
func (st *cellState) fillCreate(opts kit.CreateOpts) kit.CreateOpts {
	opts.Cell = st.cell
	if opts.Cwd == "" {
		opts.Cwd = st.dir
	}
	if opts.Model == "" {
		opts.Model = st.model
	}
	opts.TrustCwd = true
	return opts
}

// create starts the cell's session and remembers it. onErr decides how a
// failure is reported: createErr by default, or a case's own (L9's resume).
func (st *cellState) create(ctx context.Context, opts kit.CreateOpts, onErr func(error) error) error {
	opts = st.fillCreate(opts)
	sess, err := st.h.sessions.Create(ctx, opts)
	if err != nil {
		if onErr != nil {
			return onErr(err)
		}
		return st.createErr(err)
	}
	st.sess = sess
	st.h.registerSession(sess)
	st.sessions = appendUnique(st.sessions, sess.ID)
	st.caseCreated = appendUnique(st.caseCreated, sess.ID)
	st.caseSessions = appendUnique(st.caseSessions, sess.ID)
	return nil
}

// dispatch runs one case of the cell. It remembers the attempt and, on a retry,
// closes what the previous attempt left open before starting again.
func (st *cellState) dispatch(ctx context.Context, id string, attempt int) error {
	st.attempt = attempt
	if attempt > 1 {
		st.beginAttempt(ctx)
	}
	switch id {
	case "L1":
		return st.l1(ctx)
	case "L2":
		return st.l2(ctx)
	case "L3":
		return st.l3(ctx)
	case "L4":
		return st.l4(ctx)
	case "L5a":
		return st.l5a(ctx)
	case "L5b":
		return st.l5b(ctx)
	case "L6":
		return st.l6(ctx)
	case "L7":
		return st.l7(ctx)
	case "L8":
		return st.l8(ctx)
	case "L10":
		return st.l10(ctx)
	case "L9":
		return st.l9(ctx)
	case "FX1":
		return st.fx1(ctx)
	}
	return kit.Skipf("no implementation for case %q", id)
}

// beginAttempt cleans up after a case's failed attempt: every session it
// created is closed, and only a confirmed close is dropped from teardown (an
// unconfirmed one stays, so teardown retries it).
func (st *cellState) beginAttempt(ctx context.Context) {
	for _, id := range st.caseCreated {
		if err := st.h.sessions.Close(ctx, st.cell.Target, id); err == nil {
			delete(st.h.opened, id)
		}
		st.closedID = id
		st.sessions = removeString(st.sessions, id)
		if st.sess != nil && st.sess.ID == id {
			st.sess = nil
		}
	}
	st.caseCreated = nil
}

// prereqSkip names why a case can be skipped before it starts: most cases need
// L1's session, L9 needs a known conversation, L10 needs L8's close.
func (st *cellState) prereqSkip(id string) (string, bool) {
	switch id {
	case "L1", "FX1", "L8":
		return "", false
	case "L9":
		if !st.passed("L3") {
			return "needs L3", true
		}
		if !st.convKnown || st.nonce1 == "" {
			return "conversation id not known", true
		}
		return "", false
	case "L10":
		if !st.passed("L8") {
			return "needs L8", true
		}
		return "", false
	default:
		if !st.passed("L1") {
			return "needs L1", true
		}
		return "", false
	}
}

// hasGrant reports whether the cell's target holds a grant. When no grant set
// was read for it, nothing is enforced: the call itself decides.
func (st *cellState) hasGrant(g kit.Grant) bool {
	set, ok := st.grantsFor(st.cell.Target)
	if !ok {
		return true
	}
	return set.Has(g)
}

func (st *cellState) grantsFor(target kit.MachineID) (kit.GrantSet, bool) {
	if target == st.h.entryID {
		if st.h.entryGrants == nil {
			return nil, false
		}
		return st.h.entryGrants, true
	}
	g, ok := st.h.peerGrants[target]
	return g, ok
}

func (st *cellState) requireGrant(g kit.Grant) error {
	if st.hasGrant(g) {
		return nil
	}
	return kit.Skipf("grant missing: %s", g)
}

func (st *cellState) id() string {
	if st.sess != nil {
		return st.sess.ID
	}
	return ""
}

func (st *cellState) passed(id string) bool {
	return st.outcome[id] == kit.KindPass
}

// takeCursor reads the turns cursor a later poll uses as `since`. A runtime
// that offers no turn stream answers 501; the wait then falls back to the
// record on its own, so the cursor stays empty.
func (st *cellState) takeCursor(ctx context.Context) string {
	id := st.id()
	if id == "" {
		return ""
	}
	t, status, err := st.readTurns(ctx, id, "")
	if err != nil || status != 200 || t == nil {
		return ""
	}
	return t.Next
}

// readTurns reads a session's turns directly, so a non-200 status is visible
// (the kit helper hides it behind Expect).
func (st *cellState) readTurns(ctx context.Context, id, since string) (*kit.Turns, int, error) {
	p := sessionPath(st.cell.Target, id) + "/turns"
	if since != "" {
		p += "?since=" + url.QueryEscape(since)
	}
	resp, err := st.h.entry.Get(ctx, p)
	if err != nil {
		return nil, 0, err
	}
	if resp.Status != 200 {
		return nil, resp.Status, nil
	}
	var t kit.Turns
	if err := resp.Decode(&t); err != nil {
		return nil, resp.Status, err
	}
	return &t, resp.Status, nil
}

// recordBody reads a session's raw record, because the 501/401 that means
// "unsupported here" or "refused" must be told from a real failure.
func (st *cellState) recordBody(ctx context.Context) ([]byte, int, error) {
	resp, err := st.h.entry.Get(ctx, sessionPath(st.cell.Target, st.id())+"/record")
	if err != nil {
		return nil, 0, err
	}
	return resp.Body, resp.Status, nil
}

// reply sends the neutral prompt L3/L7 use and waits for the token back.
func (st *cellState) reply(ctx context.Context, nonce string) error {
	return st.ask(ctx, "Reply with exactly: "+nonce, nonce)
}

// ask sends text, checks the receipt, and waits for want to appear in a turn.
func (st *cellState) ask(ctx context.Context, text, want string) error {
	sentAt := time.Now()
	since := st.takeCursor(ctx)
	rec, err := st.h.sessions.Send(ctx, st.cell.Target, st.id(), text)
	if err != nil {
		return err
	}
	if err := checkReceipt(rec); err != nil {
		return err
	}
	return st.awaitReply(ctx, since, sentAt, want)
}

// awaitReply waits for the session's reply in the shared kit, which owns the
// turns/record fallback, the 404 retry and the 409 cursor reset. Keeping the
// wait in the kit is what lets hermetic tests exercise it; the suite only
// supplies the cell. On a relayed call a refused grant skips there.
func (st *cellState) awaitReply(ctx context.Context, since string, sentAt time.Time, want string) error {
	return st.h.sessions.AwaitReply(ctx, kit.AwaitOpts{
		Machine: st.cell.Target,
		ID:      st.id(),
		Since:   since,
		SentAt:  sentAt,
		Want:    want,
		Timeout: replyTimeout,
		Relayed: st.relayed(),
	})
}

// relayed reports whether this cell's calls go through a peer. On the entry the
// service is local; everywhere else the fleet relays, and a refused grant is the
// peer's business, not this run's.
func (st *cellState) relayed() bool {
	return st.cell.Target != st.h.entryID
}

// note records something a passing case wants to say. It reaches the report as
// the case's reason without turning the case red.
func (st *cellState) note(format string, args ...any) {
	st.notes = append(st.notes, fmt.Sprintf(format, args...))
}

// followUp is what a failed case does next: if the session is still alive, send
// one more prompt so the report can say whether the session itself answered at
// all. That separates "this case's assertion failed" from "the session is
// wedged". The result is a sentence folded into the case's reason, never a
// verdict of its own.
func (st *cellState) followUp(ctx context.Context) string {
	id := st.id()
	if id == "" {
		return ""
	}
	sess, err := st.h.sessions.Get(ctx, st.cell.Target, id)
	if err != nil {
		return fmt.Sprintf("follow-up: session not readable: %v", err)
	}
	switch sess.State.Status {
	case "dead":
		return fmt.Sprintf("follow-up: session is %s", sess.State.Status)
	}
	nonce := kit.Nonce()
	// The send time is taken before Send: a reply that lands while Send is
	// still in flight must not be read as pre-existing.
	sentAt := time.Now()
	rec, err := st.h.sessions.Send(ctx, st.cell.Target, id, "Reply with exactly: "+nonce)
	if err != nil {
		return fmt.Sprintf("follow-up: send failed: %v", err)
	}
	if err := checkReceipt(rec); err != nil {
		return fmt.Sprintf("follow-up: %v", err)
	}
	if err := st.awaitReply(ctx, "", sentAt, nonce); err != nil {
		return fmt.Sprintf("follow-up: %v", err)
	}
	return "follow-up: the session still answered a fresh prompt"
}

// captureProcs remembers whether a runtime process has been seen under the
// cell's directory, the positive control L10 needs. It is best-effort: a host
// with no probe leaves haveProcs false, which L10 reports as a skip.
func (st *cellState) captureProcs() {
	if !st.hostKnown || !st.perSession {
		return
	}
	procs, err := st.host.ProcsUnder(st.dir)
	if err != nil {
		st.probeErr = err
		return
	}
	st.haveProcs = true
	if len(procs) > 0 {
		st.procsSeen = true
	}
}

func (st *cellState) captureConversation(ctx context.Context) {
	sess, err := st.h.sessions.Get(ctx, st.cell.Target, st.id())
	if err != nil {
		return
	}
	if sess.Conversation.Known && sess.Conversation.ID != "" {
		st.convID = sess.Conversation.ID
		st.convKnown = true
	}
}

// recordUsage indexes the session's final usage in the report, when the service
// reported any.
func (st *cellState) recordUsage(ctx context.Context, id string) {
	sess, err := st.h.sessions.Get(ctx, st.cell.Target, id)
	if err != nil || !kit.UsageKnown(sess.State.Usage) {
		return
	}
	u := sess.State.Usage
	machine, rt := st.cell.Target, st.cell.Runtime
	if sess.Machine != "" {
		machine = sess.Machine
	}
	if sess.Runtime != "" {
		rt = sess.Runtime
	}
	st.h.report.AddSession(kit.SessionReport{ID: id, Machine: string(machine), Runtime: string(rt), Usage: &u})
}

// usageSnapshot reads the usage of every session the cell has open.
func (st *cellState) usageSnapshot(ctx context.Context) map[string]kit.Usage {
	out := map[string]kit.Usage{}
	for _, id := range st.sessions {
		sess, err := st.h.sessions.Get(ctx, st.cell.Target, id)
		if err != nil || !kit.UsageKnown(sess.State.Usage) {
			continue
		}
		out[id] = sess.State.Usage
	}
	return out
}

// switchHalf exercises one switch (model or effort): it reads the value the
// session is using, switches to a different advertised value, polls until the
// session reads that value back, then switches back to where it started. A
// runtime that offers no other value leaves the half unrun; a switch accepted
// but never observed is a failure, because the service then claimed an effect
// it did not have. When the starting value was never reported, the switch back
// is skipped and said so rather than guessed.
func (st *cellState) switchHalf(ctx context.Context, id, kind string, g kit.Grant, values []string) (bool, string, error) {
	if err := st.requireGrant(g); err != nil {
		return false, kind + ": grant missing", nil
	}
	sess, err := st.h.sessions.Get(ctx, st.cell.Target, id)
	if err != nil {
		return false, "", fmt.Errorf("read applied %s: %w", kind, err)
	}
	start := applied(sess, kind)
	if start == "" {
		start = pinned(sess, kind)
	}
	target := ""
	for _, v := range values {
		if v != start {
			target = v
			break
		}
	}
	if target == "" {
		return false, kind + ": no value other than the current one", nil
	}
	if why, err := st.switchTo(ctx, id, kind, target); err != nil {
		return false, "", err
	} else if why != "" {
		return false, why, nil
	}
	if start == "" {
		st.note("%s switch-back skipped: the starting %s was not reported", kind, kind)
		return true, "", nil
	}
	if why, err := st.switchTo(ctx, id, kind, start); err != nil {
		return false, "", err
	} else if why != "" {
		return false, "", fmt.Errorf("%s switch-back: %s", kind, why)
	}
	return true, "", nil
}

// switchTo sends one switch and waits for the session to read the value back.
// A 501 means the runtime cannot switch at all, which leaves the half unrun
// (the other half still gets its chance); a refused grant is a skip on a
// relayed call and a failure on the entry; a value the allow-list itself
// rejected is a real failure, because the advertised capability lied.
func (st *cellState) switchTo(ctx context.Context, id, kind, value string) (string, error) {
	resp, err := st.h.entry.Post(ctx, sessionPath(st.cell.Target, id)+"/"+kind, map[string]any{kind: value})
	if err != nil {
		return "", err
	}
	switch resp.Status {
	case 200:
		// A runtime's effort levels are of its models together, so a session
		// whose model takes none refuses one (muster #936): that half did not run.
		var rec kit.Receipt
		if kind == "effort" && json.Unmarshal(resp.Body, &rec) == nil && rec.Outcome == "refused" {
			return fmt.Sprintf("%s switch refused: %s", kind, firstNonEmpty(rec.Reason, "no reason")), nil
		}
	default:
		if err := kit.GrantRefusal(resp.Status, resp.Body, st.relayed()); err != nil {
			return "", err
		}
		if resp.Status == 501 {
			return fmt.Sprintf("%s switch unsupported: %s", kind, kit.ErrorReason(resp.Body)), nil
		}
		return "", fmt.Errorf("%s %q: unexpected status %d: %s", kind, value, resp.Status, kit.ErrorReason(resp.Body))
	}
	if kit.Traits(st.cell.Runtime).SwitchPins {
		return "", st.confirmByPin(ctx, id, kind, value)
	}
	return "", st.waitSwitch(ctx, id, kind, value)
}

// confirmByPin confirms a switch on a runtime that says what it applied only
// with the next turn: it sends one and reads the session's pins.
func (st *cellState) confirmByPin(ctx context.Context, id, kind, want string) error {
	if err := st.reply(ctx, kit.Nonce()); err != nil {
		return fmt.Errorf("the turn after the %s switch: %w", kind, err)
	}
	sess, err := st.h.sessions.Get(ctx, st.cell.Target, id)
	if err != nil {
		return fmt.Errorf("read the %s pin: %w", kind, err)
	}
	return kit.PinHonoured(sess, kind, want)
}

// pinned is the value a session's pin says was applied, or "".
func pinned(sess *kit.Session, kind string) string {
	if pin := kit.PinOf(sess, kind); pin != nil {
		return pin.Applied
	}
	return ""
}

// waitSwitch polls the session's applied value until it reads want.
func (st *cellState) waitSwitch(ctx context.Context, id, kind, want string) error {
	deadline := time.Now().Add(switchWait)
	for {
		sess, err := st.h.sessions.Get(ctx, st.cell.Target, id)
		if err == nil && applied(sess, kind) == want {
			return nil
		}
		if time.Now().After(deadline) {
			got := "<unreadable>"
			if err == nil {
				got = fmt.Sprintf("%q", applied(sess, kind))
			}
			return fmt.Errorf("%s did not become %q within %s (read %s)", kind, want, switchWait, got)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// applied reads the value a session reports for one switch.
func applied(sess *kit.Session, kind string) string {
	switch kind {
	case "model":
		return sess.Model
	case "effort":
		return sess.Effort
	}
	return ""
}

// l1 creates the cell's session and proves the create is idempotent: the same
// idempotency key (case + attempt) must return the same session.
func (st *cellState) l1(ctx context.Context) error {
	if err := st.requireGrant(kit.GrantCreate); err != nil {
		return err
	}
	opts := st.fillCreate(kit.CreateOpts{Case: "L1", Attempt: st.attempt})
	if err := st.create(ctx, opts, nil); err != nil {
		return err
	}
	first := st.id()
	if first == "" {
		return errors.New("create returned no session id")
	}
	if got := st.sess.State.Status; got != "" && !kit.ValidStatus(got) {
		return fmt.Errorf("unknown session status %q", got)
	}
	replay, err := st.h.sessions.Create(ctx, opts)
	if err != nil {
		return fmt.Errorf("idempotent replay: %w", err)
	}
	if replay.ID != first {
		return fmt.Errorf("idempotent replay created a second session: %s then %s", first, replay.ID)
	}
	return nil
}

// l2 waits for the session to be idle, captures the runtime process the later
// cases need as a positive control, and reads the environment endpoint.
func (st *cellState) l2(ctx context.Context) error {
	if err := st.requireGrant(kit.GrantRead); err != nil {
		return err
	}
	if _, err := st.h.sessions.WaitState(ctx, st.cell.Target, st.id(), idle, startTimeout); err != nil {
		return err
	}
	// Capture before the environment check: a skip there must not cost L10 its
	// positive control.
	st.captureProcs()
	resp, err := st.h.entry.Get(ctx, sessionPath(st.cell.Target, st.id())+"/environment")
	if err != nil {
		return err
	}
	switch resp.Status {
	case 200, 501:
		return nil
	default:
		if err := kit.GrantRefusal(resp.Status, resp.Body, st.relayed()); err != nil {
			return err
		}
		return fmt.Errorf("environment: unexpected status %d: %s", resp.Status, kit.ErrorReason(resp.Body))
	}
}

// l3 sends two neutral prompts and requires a fresh reply to each.
func (st *cellState) l3(ctx context.Context) error {
	if err := st.requireGrant(kit.GrantSend); err != nil {
		return err
	}
	st.nonce1 = kit.Nonce()
	st.nonce2 = kit.Nonce()
	if err := st.reply(ctx, st.nonce1); err != nil {
		return err
	}
	return st.reply(ctx, st.nonce2)
}

// l4 checks the raw record holds both sent tokens in a user entry and an
// assistant entry. The prompt itself puts each token in the user entry, so only
// a matching assistant entry proves the reply came back.
func (st *cellState) l4(ctx context.Context) error {
	if err := st.requireGrant(kit.GrantRecord); err != nil {
		return err
	}
	if st.nonce1 == "" || st.nonce2 == "" {
		return kit.Skip{Reason: "no tokens were sent to look for"}
	}
	body, status, err := st.recordBody(ctx)
	if err != nil {
		return err
	}
	switch status {
	case 200:
	case 501:
		return kit.Skip{Reason: "record unsupported here"}
	default:
		if err := kit.GrantRefusal(status, body, st.relayed()); err != nil {
			return err
		}
		return fmt.Errorf("record: unexpected status %d: %s", status, kit.ErrorReason(body))
	}
	for _, nonce := range []string{st.nonce1, st.nonce2} {
		if !kit.RecordHolds(body, nonce) {
			return fmt.Errorf("record does not hold %s in both a user and an assistant entry", nonce)
		}
	}
	return nil
}

// l5a renames the session. Where the id moves, the old id must stop resolving,
// the new one must resolve and keep the run label. Where the id is fixed (the
// ack carries it, muster #872), the same id must list under the new name and
// keep the label.
func (st *cellState) l5a(ctx context.Context) error {
	if err := st.requireGrant(kit.GrantRename); err != nil {
		return err
	}
	old := st.id()
	newName := "e2e-" + strings.ToLower(st.h.cfg.RunID) + "-" + kit.Nonce()[:6]
	resp, err := st.h.entry.Post(ctx, sessionPath(st.cell.Target, old)+"/rename", map[string]any{"name": newName})
	if err != nil {
		return err
	}
	if err := renameVerdict(resp, st.relayed()); err != nil {
		return err
	}
	var ack struct {
		ID string `json:"id"`
	}
	if err := resp.Decode(&ack); err != nil {
		return fmt.Errorf("rename ack: %w", err)
	}
	if ack.ID != "" {
		sess, err := st.h.sessions.Get(ctx, st.cell.Target, ack.ID)
		if err != nil {
			return fmt.Errorf("renamed session: %w", err)
		}
		if sess.ID != old || sess.Name != newName {
			return fmt.Errorf("after the rename, id %q is named %q; want id %q named %q", sess.ID, sess.Name, old, newName)
		}
		if sess.Labels["e2e-run"] != st.h.cfg.RunID {
			return errors.New("renamed session lost the run label")
		}
		st.sess = sess
		return nil
	}
	if _, err := st.h.sessions.Get(ctx, st.cell.Target, old); err == nil {
		return fmt.Errorf("old id %s still resolves after rename", old)
	} else if !kit.IsNotFound(err) {
		return fmt.Errorf("old id lookup: %w", err)
	}
	sess, err := st.h.sessions.Get(ctx, st.cell.Target, newName)
	if err != nil {
		return fmt.Errorf("renamed session: %w", err)
	}
	if sess.Labels["e2e-run"] != st.h.cfg.RunID {
		return errors.New("renamed session lost the run label")
	}
	st.h.sessions.Forget(old)
	delete(st.h.opened, old)
	st.sessions = replaceID(st.sessions, old, newName)
	st.caseCreated = replaceID(st.caseCreated, old, newName)
	st.caseSessions = replaceID(st.caseSessions, old, newName)
	st.sess = sess
	st.h.registerSession(sess)
	return nil
}

// l5b sets and then deletes a label, checking each answer's session.
func (st *cellState) l5b(ctx context.Context) error {
	if err := st.requireGrant(kit.GrantLabel); err != nil {
		return err
	}
	id := st.id()
	resp, err := st.h.entry.Post(ctx, sessionPath(st.cell.Target, id)+"/labels",
		map[string]any{"labels": map[string]any{"e2e-probe": "L5b"}})
	if err != nil {
		return err
	}
	if err := labelsVerdict(resp, st.relayed()); err != nil {
		return err
	}
	var sess kit.Session
	if err := resp.Decode(&sess); err != nil {
		return err
	}
	if sess.Labels["e2e-probe"] != "L5b" {
		return errors.New("label did not stick")
	}
	if sess.Labels["e2e-run"] != st.h.cfg.RunID {
		return errors.New("label update dropped the run label")
	}
	resp, err = st.h.entry.Post(ctx, sessionPath(st.cell.Target, id)+"/labels",
		map[string]any{"labels": map[string]any{"e2e-probe": nil}})
	if err != nil {
		return err
	}
	if err := labelsVerdict(resp, st.relayed()); err != nil {
		return err
	}
	// A fresh value: a second decode into the first one keeps its map entries,
	// and would read the deleted label back.
	sess = kit.Session{}
	if err := resp.Decode(&sess); err != nil {
		return err
	}
	if _, ok := sess.Labels["e2e-probe"]; ok {
		return errors.New("label deletion did not stick")
	}
	return nil
}

// l6 exercises each advertised switch with two of its values. A runtime that
// offers neither switch is skipped with both reasons.
func (st *cellState) l6(ctx context.Context) error {
	id := st.id()
	row, ok := st.h.runtimeRow(st.cell.Target, st.cell.Runtime)
	if !ok {
		return kit.Skipf("no runtime row for %s", st.cell.Runtime)
	}
	var modelValues, effortValues []string
	if row.Capabilities.Switch.Model != nil {
		modelValues = row.Capabilities.Switch.Model.Values
	}
	if row.Capabilities.Switch.Effort != nil {
		effortValues = row.Capabilities.Switch.Effort.Values
	}
	modelRan, modelWhy, err := st.switchHalf(ctx, id, "model", kit.GrantModel, modelValues)
	if err != nil {
		return err
	}
	effortRan, effortWhy, err := st.switchHalf(ctx, id, "effort", kit.GrantEffort, effortValues)
	if err != nil {
		return err
	}
	if !modelRan && !effortRan {
		return kit.Skipf("no switch to exercise: %s; %s", modelWhy, effortWhy)
	}
	// One half passing is enough for the case; say which half did not run so
	// the report does not read as if both did.
	if modelRan && !effortRan {
		st.note("effort switch not exercised: %s", effortWhy)
	}
	if effortRan && !modelRan {
		st.note("model switch not exercised: %s", modelWhy)
	}
	return nil
}

// l7 interrupts a working session and proves it still answers afterwards.
func (st *cellState) l7(ctx context.Context) error {
	if err := st.requireGrant(kit.GrantInterrupt); err != nil {
		return err
	}
	id := st.id()
	rec, err := st.h.sessions.Send(ctx, st.cell.Target, id,
		"Count slowly from 1 to 400, one number per line, and reply with the numbers only.")
	if err != nil {
		return err
	}
	if err := checkReceipt(rec); err != nil {
		return err
	}
	_, _ = st.h.sessions.WaitState(ctx, st.cell.Target, id, working, 20*time.Second)
	resp, err := st.h.entry.Post(ctx, sessionPath(st.cell.Target, id)+"/interrupt", nil)
	if err != nil {
		return err
	}
	switch resp.Status {
	case 200, 202:
	default:
		if err := kit.GrantRefusal(resp.Status, resp.Body, st.relayed()); err != nil {
			return err
		}
		if resp.Status == 409 || resp.Status == 501 {
			return kit.Skipf("interrupt unavailable: %s", kit.ErrorReason(resp.Body))
		}
		return fmt.Errorf("interrupt: unexpected status %d: %s", resp.Status, kit.ErrorReason(resp.Body))
	}
	if _, err := st.h.sessions.WaitState(ctx, st.cell.Target, id, idle, startTimeout); err != nil {
		return err
	}
	return st.reply(ctx, kit.Nonce())
}

// l8 closes the session and checks the closed listing still carries its run
// label. It always runs: when there is no session left (a retry), the listing
// check is what the case is for.
func (st *cellState) l8(ctx context.Context) error {
	if err := st.requireGrant(kit.GrantClose); err != nil {
		return err
	}
	id := st.id()
	if id == "" {
		id = st.closedID
	}
	if id == "" {
		return kit.Skip{Reason: "no session to close"}
	}
	if st.sess != nil {
		st.captureProcs()
		st.captureConversation(ctx)
		st.recordUsage(ctx, id)
		if err := st.h.sessions.Close(ctx, st.cell.Target, id); err != nil {
			return err
		}
		delete(st.h.opened, id)
		st.sessions = removeString(st.sessions, id)
		st.caseCreated = removeString(st.caseCreated, id)
		st.closedID = id
		st.sess = nil
	}
	return st.checkClosedListing(ctx, id)
}

// checkClosedListing finds the session in `GET /v1/sessions/closed` under this
// run's label. That a closed session keeps its label is the claim; a missing
// listing route is a skip, not a failure.
func (st *cellState) checkClosedListing(ctx context.Context, id string) error {
	q := "/v1/sessions/closed?scope=fleet&label=" + url.QueryEscape("e2e-run:"+st.h.cfg.RunID) + "&limit=200"
	resp, err := st.h.entry.Get(ctx, q)
	if err != nil {
		return err
	}
	switch resp.Status {
	case 200:
	case 501:
		return kit.Skip{Reason: "closed listing unsupported here"}
	default:
		// This is a direct read on the entry, not a call the entry relays on
		// behalf of a peer: a refused grant here is the run's own problem and
		// must fail, not skip. Only calls to a peer's session are relayed.
		if err := kit.GrantRefusal(resp.Status, resp.Body, false); err != nil {
			return err
		}
		return fmt.Errorf("closed listing: unexpected status %d: %s", resp.Status, kit.ErrorReason(resp.Body))
	}
	var list kit.SessionList
	if err := resp.Decode(&list); err != nil {
		return err
	}
	for _, sess := range list.Items {
		if sess.ID != id {
			continue
		}
		if sess.Labels["e2e-run"] != st.h.cfg.RunID {
			return errors.New("closed session lost the run label")
		}
		return nil
	}
	return fmt.Errorf("closed session %s is not in the closed listing", id)
}

// l10 proves the closed session's runtime processes are gone: it needs the
// positive control L2/L8 captured, then polls the directory to zero.
func (st *cellState) l10(ctx context.Context) error {
	if !st.hostKnown || !st.perSession {
		return kit.Skipf("no per-session directory on %s", st.cell.Target)
	}
	if st.probeErr != nil {
		return kit.Skipf("process probe failed: %v", st.probeErr)
	}
	if !st.haveProcs {
		return kit.Skipf("process probe unavailable for %s", st.cell.Target)
	}
	if !st.procsSeen {
		return kit.Skip{Reason: "no process was ever seen in the session directory"}
	}
	return st.waitNoProcs(ctx, closeWait)
}

// waitNoProcs polls the cell's directory until no process is under it, which is
// what proves a close reaped the runtime. L10 uses it for the session it closed,
// and L9 for the resumed session it closed itself.
func (st *cellState) waitNoProcs(ctx context.Context, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		procs, err := st.host.ProcsUnder(st.dir)
		if err != nil {
			return err
		}
		if len(procs) == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%d process(es) still under the session directory after close: %s", len(procs), procList(procs))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// probeAvailable reports whether the process probe can be trusted here: a host
// we can act on, a per-session directory, and a probe that worked at least once.
func (st *cellState) probeAvailable() bool {
	return st.hostKnown && st.perSession && st.probeErr == nil && st.haveProcs
}

// l9 resumes the cell's conversation in a new session and requires the token
// L3 was asked to repeat, then closes the new session.
func (st *cellState) l9(ctx context.Context) error {
	if err := st.requireGrant(kit.GrantCreate); err != nil {
		return err
	}
	if err := st.requireGrant(kit.GrantSend); err != nil {
		return err
	}
	if err := st.create(ctx, kit.CreateOpts{Case: "L9", Attempt: st.attempt, Resume: st.convID}, st.resumeErr); err != nil {
		return err
	}
	id := st.id()
	if _, err := st.h.sessions.WaitState(ctx, st.cell.Target, id, idle, startTimeout); err != nil {
		return err
	}
	sentAt := time.Now()
	since := st.takeCursor(ctx)
	rec, err := st.h.sessions.Send(ctx, st.cell.Target, id,
		"Earlier you were asked to reply with a token. Reply with the first such token only.")
	if err != nil {
		return err
	}
	if err := checkReceipt(rec); err != nil {
		return err
	}
	if err := st.awaitReply(ctx, since, sentAt, st.nonce1); err != nil {
		return fmt.Errorf("recall: %w", err)
	}
	st.recordUsage(ctx, id)
	if err := st.h.sessions.Close(ctx, st.cell.Target, id); err != nil {
		return err
	}
	delete(st.h.opened, id)
	st.sessions = removeString(st.sessions, id)
	st.caseCreated = removeString(st.caseCreated, id)
	st.closedID = id
	st.sess = nil
	// A resumed session runs in the same directory as L1's, so closing it must
	// reap its process too, not leave one for teardown to find. L10 has already
	// proved the directory empty, so this re-check is about this close.
	if st.probeAvailable() {
		if err := st.waitNoProcs(ctx, closeWait); err != nil {
			return fmt.Errorf("resumed session close: %w", err)
		}
	} else {
		st.note("process re-check skipped: no usable process probe")
	}
	return nil
}

// idle and working are the session states the cases wait for.
func idle(s kit.State) bool    { return s.Status == "idle" }
func working(s kit.State) bool { return s.Status == "working" }

// kindOf classifies a setup failure: a typed Skip is a skip, anything else is
// a failure.
func kindOf(err error) kit.Kind {
	if _, ok := kit.Skipped(err); ok {
		return kit.KindSkip
	}
	return kit.KindFail
}

// sessionPath is the per-session route, mirroring the service's own builder.
func sessionPath(machine kit.MachineID, id string) string {
	base := "/v1/sessions"
	if machine != "" {
		base = "/v1/machines/" + url.PathEscape(string(machine)) + "/sessions"
	}
	return base + "/" + url.PathEscape(id)
}

// checkReceipt accepts the outcomes that mean the input was taken.
func checkReceipt(r *kit.Receipt) error {
	if r == nil {
		return errors.New("input had no receipt")
	}
	switch r.Outcome {
	case "queued", "submitted", "deferred":
		return nil
	case "":
		return errors.New("input receipt had no outcome")
	default:
		return fmt.Errorf("input %s: %s", r.Outcome, firstNonEmpty(r.Reason, "no reason"))
	}
}

// renameVerdict accepts a rename answer: 200/202 worked, 501 means the fleet
// cannot rename and the case skips. A refused grant skips on a relayed call and
// fails on the entry.
func renameVerdict(resp *kit.Response, relayed bool) error {
	switch resp.Status {
	case 200, 202:
		return nil
	case 501:
		return kit.Skipf("rename unavailable: %s", kit.ErrorReason(resp.Body))
	default:
		if err := kit.GrantRefusal(resp.Status, resp.Body, relayed); err != nil {
			return err
		}
		return fmt.Errorf("rename: unexpected status %d: %s", resp.Status, kit.ErrorReason(resp.Body))
	}
}

// labelsVerdict accepts a labels answer; 501 means the fleet cannot label.
func labelsVerdict(resp *kit.Response, relayed bool) error {
	switch resp.Status {
	case 200:
		return nil
	case 501:
		return kit.Skipf("labels unavailable: %s", kit.ErrorReason(resp.Body))
	default:
		if err := kit.GrantRefusal(resp.Status, resp.Body, relayed); err != nil {
			return err
		}
		return fmt.Errorf("labels: unexpected status %d: %s", resp.Status, kit.ErrorReason(resp.Body))
	}
}

// createErr decides whether a refused create is a skip or a failure: a 501, or
// a refused grant on a relayed call, is the fleet saying it cannot; a 400 that
// names a credential is the provider saying so; anything else is a real
// failure.
func (st *cellState) createErr(err error) error {
	var se *kit.StatusError
	if !errors.As(err, &se) {
		return err
	}
	switch se.Status {
	case 501:
		return kit.Skipf("create unsupported here: %s", kit.ErrorReason(se.Body))
	case 400:
		if reason := kit.ErrorReason(se.Body); credentialIsh(reason) {
			return kit.Skipf("create refused for a credential reason: %s", reason)
		}
		return err
	}
	if gerr := kit.GrantRefusal(se.Status, se.Body, st.relayed()); gerr != nil {
		return gerr
	}
	return err
}

// resumeErr decides whether a refused resume is a skip: a 501, or a refused
// grant on a relayed call, means the runtime cannot resume here, which is not
// this suite's failure. Every other status — including a 400 — is a real
// failure.
func (st *cellState) resumeErr(err error) error {
	var se *kit.StatusError
	if !errors.As(err, &se) {
		return err
	}
	if se.Status == 501 {
		return kit.Skipf("resume not supported here: %s", kit.ErrorReason(se.Body))
	}
	if gerr := kit.GrantRefusal(se.Status, se.Body, st.relayed()); gerr != nil {
		return gerr
	}
	return err
}

// credentialIsh reports whether a message is about credentials or models, which
// a create 400 can name when the provider cannot be used.
func credentialIsh(s string) bool {
	s = strings.ToLower(s)
	for _, kw := range []string{
		"credential", "provider", "api key", "apikey", "unauthorized",
		"not signed in", "sign in", "authentication", "no model",
	} {
		if strings.Contains(s, kw) {
			return true
		}
	}
	return false
}

// procList names processes for a failure reason.
func procList(procs []kit.Proc) string {
	parts := make([]string, 0, len(procs))
	for _, p := range procs {
		name := p.Exe
		if name == "" && len(p.Args) > 0 {
			name = p.Args[0]
		}
		if name == "" {
			name = "?"
		}
		parts = append(parts, fmt.Sprintf("pid %d (%s)", p.PID, name))
	}
	return strings.Join(parts, ", ")
}

// usageDelta sums, per session present in both readings, what a case spent.
// An unknown delta is nil, never zero.
func usageDelta(before, after map[string]kit.Usage) *kit.Usage {
	var total kit.Usage
	found := false
	for id, a := range after {
		b, ok := before[id]
		if !ok {
			continue
		}
		d := kit.SubUsage(b, a)
		if d == nil {
			continue
		}
		total = addUsage(total, *d)
		found = true
	}
	if !found {
		return nil
	}
	return &total
}

// addUsage sums two usage readings, keeping the later source and cost. The
// applied model and provider are not part of a usage reading — they live on the
// session object — so there is nothing to carry forward here.
func addUsage(a, b kit.Usage) kit.Usage {
	a.Input = kit.AddSum(a.Input, b.Input)
	a.Output = kit.AddSum(a.Output, b.Output)
	a.CacheRead = kit.AddSum(a.CacheRead, b.CacheRead)
	a.CacheWrite = kit.AddSum(a.CacheWrite, b.CacheWrite)
	a.Reasoning += b.Reasoning
	if b.Source != "" {
		a.Source = b.Source
	}
	if b.Cost != nil {
		if a.Cost == nil {
			zero := 0.0
			a.Cost = &zero
		}
		*a.Cost += *b.Cost
	}
	return a
}

// appendUnique appends id unless it is already present.
func appendUnique(list []string, id string) []string {
	for _, s := range list {
		if s == id {
			return list
		}
	}
	return append(list, id)
}

// replaceID swaps old for new wherever it appears.
func replaceID(list []string, old, new string) []string {
	out := make([]string, len(list))
	for i, s := range list {
		if s == old {
			out[i] = new
			continue
		}
		out[i] = s
	}
	return out
}

// removeString drops every occurrence of id.
func removeString(list []string, id string) []string {
	out := make([]string, 0, len(list))
	for _, s := range list {
		if s != id {
			out = append(out, s)
		}
	}
	return out
}
