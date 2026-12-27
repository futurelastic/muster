//go:build live

package live

// The cells ADR 901 §10 adds for the runtime that holds one sign-in per
// session. Each cell makes its own sessions and closes them, so a retry starts
// from nothing and no cell holds a seat for the next one.
//
// Whatever a cell has to know about a session's own files it has a command
// print as `<mark>=<value>`, and reads from the record's tool results: what the
// model says of a command is never the evidence.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path"
	"strings"
	"time"

	"github.com/futurelastic/muster/e2e/live/internal/kit"
)

const (
	// codexSettle is how long a session has to read idle without a break
	// before nothing more is taken to be coming.
	codexSettle = 6 * time.Second
	// codexRestartWait covers the service's waits between two tries at starting
	// an ended server again.
	codexRestartWait = 6 * time.Minute
	// codexPersonWait is how long a cell waits for a person at the provider.
	codexPersonWait = 10 * time.Minute
	// codexPlanWait is how long the service may take to read a plan's figures.
	codexPlanWait = 3 * time.Minute
	// codexMostFill is the most seats C3 takes to reach the refusal.
	codexMostFill = 4
)

// codexCase is one cell of ADR 901 §10, by the id the suite reports it under.
type codexCase struct {
	id  string
	run func(*codexCell, context.Context) error
	// once is a cell that must not be tried again: it needs a person.
	once bool
}

func codexCases() []codexCase {
	runs := map[string]codexCase{
		"C1":  {run: (*codexCell).steerJoins},
		"C2":  {run: (*codexCell).steerThenInterrupt},
		"C3":  {run: (*codexCell).noFreeSeat},
		"C4":  {run: (*codexCell).usedSeatHoldsNothing},
		"C5":  {run: (*codexCell).guardSurvivesRewrite},
		"C6":  {run: (*codexCell).refusedResumeWritesNothing},
		"C7":  {run: (*codexCell).interruptEndsCommand},
		"C8":  {run: (*codexCell).noSandboxTakesNothing},
		"C9":  {run: (*codexCell).otherSeatIsClosed},
		"C10": {run: (*codexCell).modelAndEffort},
		"C11": {run: (*codexCell).revokedSignIn, once: true},
		"C12": {run: (*codexCell).planLimits},
	}
	out := make([]codexCase, 0, len(kit.CodexCellIDs))
	for _, id := range kit.CodexCellIDs {
		c := runs[id]
		c.id = id
		if c.run == nil {
			c.run = func(*codexCell, context.Context) error { return errors.New("no implementation for this cell") }
		}
		out = append(out, c)
	}
	return out
}

// runCodex runs the added cells on every machine that serves the runtime. It is
// full-tier only, and runs after the cells that are shared with other runtimes.
func (h *harness) runCodex() {
	if h.cfg.Tier != tierFull {
		return
	}
	for _, target := range h.targets {
		row, ok := h.runtimeRow(target, kit.RuntimeCodex)
		if !ok {
			continue
		}
		cell := kit.Cell{Entry: h.entryID, Target: target, Runtime: kit.RuntimeCodex, Mode: kit.ModeOpen}
		for _, c := range codexCases() {
			h.runCodexCase(cell, row, c)
		}
	}
}

// skipCodex records the skip of every added cell a run would have had.
func (h *harness) skipCodex(reason string) {
	if h.cfg.Tier != tierFull {
		return
	}
	for _, target := range h.targets {
		if _, ok := h.runtimeRow(target, kit.RuntimeCodex); !ok {
			continue
		}
		cell := kit.Cell{Entry: h.entryID, Target: target, Runtime: kit.RuntimeCodex, Mode: kit.ModeOpen}
		for _, c := range codexCases() {
			h.recordCodex(cell, nil, kit.CaseResult{CaseID: c.id, Cell: cell,
				Verdict: kit.Verdict{Kind: kit.KindSkip, Reason: reason}, SkipReason: reason})
		}
	}
}

func (h *harness) recordCodex(cell kit.Cell, sessions []string, res kit.CaseResult) {
	h.record(&cellRun{cell: cell, sessions: sessions}, res)
}

func (h *harness) runCodexCase(cell kit.Cell, row kit.RuntimeRow, c codexCase) {
	fail := func(err error) {
		kind := kindOf(err)
		reason := reasonOf(err, kind)
		h.recordCodex(cell, nil, kit.CaseResult{CaseID: c.id, Cell: cell,
			Verdict: kit.Verdict{Kind: kind, Reason: reason}, SkipReason: reason})
	}
	if h.ctx.Err() != nil {
		h.recordCodex(cell, nil, kit.CaseResult{CaseID: c.id, Cell: cell,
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
	cc := &codexCell{cellState: st, row: row, caseID: c.id}
	runner := h.runner
	if c.once {
		runner = h.singleRunner()
	}
	var sessions []string
	res := runner.Run(h.ctx, c.id, cell, func(ctx context.Context, attempt int) error {
		cc.attempt, cc.notes = attempt, nil
		defer func() {
			sessions = append(sessions, cc.caseCreated...)
			cc.beginAttempt(context.WithoutCancel(ctx))
		}()
		return c.run(cc, ctx)
	})
	if res.Verdict.Kind == kit.KindPass && len(cc.notes) > 0 {
		res.Verdict.Reason = joinReason(res.Verdict.Reason, strings.Join(cc.notes, "; "))
	}
	h.recordCodex(cell, sessions, res)
}

// codexCell is one added cell while it runs.
type codexCell struct {
	*cellState
	row    kit.RuntimeRow
	caseID string
}

// --- the steps the cells share --------------------------------------------

// open starts a session in the cell's directory and waits until it is idle. It
// becomes the session the cell's other steps talk to.
func (c *codexCell) open(ctx context.Context, opts kit.CreateOpts) (*kit.Session, error) {
	opts.Case, opts.Attempt = c.caseID, c.attempt
	opts.IdempotencyKey = "e2e-" + c.h.cfg.RunID + "-" + c.caseID + "-" + kit.Nonce()
	if err := c.create(ctx, opts, nil); err != nil {
		return nil, err
	}
	sess := c.sess
	if _, err := c.h.sessions.WaitState(ctx, c.cell.Target, sess.ID, idle, startTimeout); err != nil {
		return nil, err
	}
	return sess, nil
}

// bypass opens a session whose commands run without asking a person.
func (c *codexCell) bypass(ctx context.Context) (*kit.Session, error) {
	return c.open(ctx, kit.CreateOpts{PermissionMode: "bypass"})
}

// drop closes the session the cell talks to.
func (c *codexCell) drop(ctx context.Context) error {
	id := c.id()
	if err := c.h.sessions.Close(ctx, c.cell.Target, id); err != nil {
		return err
	}
	delete(c.h.opened, id)
	c.sessions = removeString(c.sessions, id)
	c.caseCreated = removeString(c.caseCreated, id)
	c.sess = nil
	return nil
}

func (c *codexCell) state(ctx context.Context) (kit.State, error) {
	sess, err := c.h.sessions.Get(ctx, c.cell.Target, c.id())
	if err != nil {
		return kit.State{}, err
	}
	return sess.State, nil
}

func (c *codexCell) send(ctx context.Context, text string) (*kit.Receipt, error) {
	rec, err := c.h.sessions.Send(ctx, c.cell.Target, c.id(), text)
	if err != nil {
		return nil, err
	}
	return rec, checkReceipt(rec)
}

func (c *codexCell) interrupt(ctx context.Context) error {
	resp, err := c.h.entry.Post(ctx, sessionPath(c.cell.Target, c.id())+"/interrupt", nil)
	if err != nil {
		return err
	}
	if resp.Status != 200 && resp.Status != 202 {
		if gerr := kit.GrantRefusal(resp.Status, resp.Body, c.relayed()); gerr != nil {
			return gerr
		}
		return fmt.Errorf("interrupt: unexpected status %d: %s", resp.Status, kit.ErrorReason(resp.Body))
	}
	return nil
}

// settle waits until the session has read idle without a break: a send the
// service writes again after an interrupt starts a turn of its own.
func (c *codexCell) settle(ctx context.Context) error {
	deadline := time.Now().Add(replyTimeout)
	var since time.Time
	for time.Now().Before(deadline) {
		st, err := c.state(ctx)
		if err != nil {
			return err
		}
		switch {
		case !idle(st):
			since = time.Time{}
		case since.IsZero():
			since = time.Now()
		case time.Since(since) >= codexSettle:
			return nil
		}
		if !sleepCtx(ctx, time.Second) {
			return ctx.Err()
		}
	}
	return fmt.Errorf("the session did not stay idle for %s within %s", codexSettle, replyTimeout)
}

// entries reads the session's record.
func (c *codexCell) entries(ctx context.Context) ([]kit.Entry, error) {
	body, status, err := c.recordBody(ctx)
	if err != nil {
		return nil, err
	}
	if status != 200 {
		if gerr := kit.GrantRefusal(status, body, c.relayed()); gerr != nil {
			return nil, gerr
		}
		return nil, fmt.Errorf("record: unexpected status %d: %s", status, kit.ErrorReason(body))
	}
	var page struct {
		Messages []kit.Entry `json:"messages"`
	}
	if err := json.Unmarshal(body, &page); err != nil {
		return nil, fmt.Errorf("record: %w", err)
	}
	return page.Messages, nil
}

// shell has the session run a script once and returns the record after the turn.
func (c *codexCell) shell(ctx context.Context, script string) ([]kit.Entry, error) {
	done := kit.Nonce()
	if err := c.ask(ctx, "Run this shell script once, exactly as written, with your shell tool, and then reply with exactly: "+
		done+"\n\n"+script, done); err != nil {
		return nil, err
	}
	if _, err := c.h.sessions.WaitState(ctx, c.cell.Target, c.id(), idle, replyTimeout); err != nil {
		return nil, err
	}
	return c.entries(ctx)
}

// find has the session run a script that prints `<mark>=<value>` for each name,
// and returns the values. Each call uses marks of its own, so an earlier
// command's output is never read for a later one.
func (c *codexCell) find(ctx context.Context, script func(mark func(string) string) string, names ...string) (map[string]string, error) {
	tag := "T" + kit.Nonce()
	mark := func(name string) string { return tag + "_" + name }
	entries, err := c.shell(ctx, script(mark))
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, name := range names {
		v, ok := kit.Marked(entries, mark(name))
		if !ok {
			return nil, fmt.Errorf("the record holds no command output for %q: the script did not run", name)
		}
		out[name] = v
	}
	return out, nil
}

// home is the home the session's commands have, which lies inside its seat.
func (c *codexCell) home(ctx context.Context) (string, error) {
	got, err := c.find(ctx, func(m func(string) string) string {
		return `echo "` + m("home") + `=$HOME"`
	}, "home")
	if err != nil {
		return "", err
	}
	home := got["home"]
	if !path.IsAbs(home) {
		return "", fmt.Errorf("the session's HOME %q is not a path", home)
	}
	c.h.addSecret(path.Dir(home))
	c.h.addSecret(path.Dir(path.Dir(home)))
	return home, nil
}

// client is the client of the cell's own machine: the accounts route is not
// relayed.
func (c *codexCell) client() (*kit.Client, error) {
	if c.cell.Target == c.h.entryID {
		return c.h.entry, nil
	}
	if client := c.h.peerClient(c.cell.Target); client != nil {
		return client, nil
	}
	id := kit.NormalizeID(string(c.cell.Target))
	return nil, kit.Skipf("set MUSTER_E2E_%s_URL and MUSTER_E2E_%s_TOKEN_FILE: seats are read from that machine", id, id)
}

// account reads the account new sessions take on the cell's machine.
func (c *codexCell) account(ctx context.Context) (kit.Account, error) {
	client, err := c.client()
	if err != nil {
		return kit.Account{}, err
	}
	accounts, err := kit.ReadAccounts(ctx, client, c.cell.Runtime)
	if err != nil {
		return kit.Account{}, fmt.Errorf("read the accounts: %w", err)
	}
	acc, ok := accounts.Default()
	if !ok {
		return kit.Account{}, kit.Skipf("no default account: sign one in (docs/install.md)")
	}
	return acc, nil
}

// freeSeats reads how many seats a session could take now.
func (c *codexCell) freeSeats(ctx context.Context) (int, error) {
	acc, err := c.account(ctx)
	if err != nil {
		return 0, err
	}
	if acc.SeatsFree == nil {
		return 0, kit.Skipf("the machine does not say how many seats are free")
	}
	return *acc.SeatsFree, nil
}

// needSeats skips a cell that wants more seats than the account has.
func (c *codexCell) needSeats(ctx context.Context, n int) error {
	acc, err := c.account(ctx)
	if err != nil {
		return err
	}
	if acc.Seats == nil || *acc.Seats < n {
		return kit.Skipf("needs %d seats of the account: sign it in once more (docs/install.md)", n)
	}
	return nil
}

func (c *codexCell) needHost() error {
	if !c.hostKnown {
		return kit.Skipf("needs that machine's files and processes: set MUSTER_E2E_%s_SSH", kit.NormalizeID(string(c.cell.Target)))
	}
	return nil
}

// server is the session's server process.
func (c *codexCell) server() (kit.RuntimeProc, error) {
	procs, err := c.host.RuntimeProcs(c.dir)
	if err != nil {
		return kit.RuntimeProc{}, err
	}
	program := kit.Traits(c.cell.Runtime).ServerProgram
	for _, p := range kit.Roots(procs) {
		if kit.IsServer(p.Command, program) {
			return p, nil
		}
	}
	return kit.RuntimeProc{}, kit.Skipf("no server process found under the session's directory")
}

// endServer ends the session's server, standing in for one that crashed.
func (c *codexCell) endServer() (kit.RuntimeProc, error) {
	was, err := c.server()
	if err != nil {
		return was, err
	}
	return was, c.host.StopOwnEngine(c.dir, c.h.cfg.RunID, kit.Traits(c.cell.Runtime).ServerProgram, was)
}

// restartServer ends the server and waits for the service to have started a new
// one.
func (c *codexCell) restartServer(ctx context.Context) error {
	was, err := c.endServer()
	if err != nil {
		return err
	}
	deadline := time.Now().Add(codexRestartWait)
	for time.Now().Before(deadline) {
		now, err := c.server()
		if _, none := kit.Skipped(err); err != nil && !none {
			return err
		}
		if err == nil && now.PID != was.PID {
			if st, err := c.state(ctx); err == nil && idle(st) {
				return nil
			}
		}
		if !sleepCtx(ctx, 2*time.Second) {
			return ctx.Err()
		}
	}
	return fmt.Errorf("no new server answered within %s of the old one ending", codexRestartWait)
}

// processes counts the processes under the session's directory whose command
// line holds marker.
func (c *codexCell) processes(marker string) (int, error) {
	procs, err := c.host.RuntimeProcs(c.dir)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, p := range procs {
		if strings.HasSuffix(p.Command, marker) {
			n++
		}
	}
	return n, nil
}

// awaitProcess waits until a marked process is there, or is gone.
func (c *codexCell) awaitProcess(ctx context.Context, marker string, present bool, wait time.Duration) (bool, error) {
	deadline := time.Now().Add(wait)
	for {
		n, err := c.processes(marker)
		if err != nil {
			return false, err
		}
		if (n > 0) == present {
			return true, nil
		}
		if time.Now().After(deadline) {
			return false, nil
		}
		if !sleepCtx(ctx, time.Second) {
			return false, ctx.Err()
		}
	}
}

// --- the cells -------------------------------------------------------------

// steerJoins is C1: a second input while a turn runs joins it, is confirmed,
// and the session is not idle between it and the reply to both.
func (c *codexCell) steerJoins(ctx context.Context) error {
	if _, err := c.bypass(ctx); err != nil {
		return err
	}
	first, second := kit.Nonce(), kit.Nonce()
	since := c.takeCursor(ctx)
	if _, err := c.send(ctx, "Run the shell command `sleep 30`. When it has ended, reply with every token I gave you. The first token is "+first+"."); err != nil {
		return err
	}
	if _, err := c.h.sessions.WaitState(ctx, c.cell.Target, c.id(), working, 30*time.Second); err != nil {
		return kit.Skipf("the session was never seen working: %v", err)
	}
	rec, err := c.send(ctx, "The second token is "+second+".")
	if err != nil {
		return err
	}
	if rec.Outcome != "submitted" {
		return fmt.Errorf("a send into a running turn was %s, want submitted: %s", rec.Outcome, rec.Reason)
	}
	deadline := time.Now().Add(replyTimeout)
	for {
		// The state is read first: an idle one read before the turns means the
		// turns hold everything that turn wrote.
		st, err := c.state(ctx)
		if err != nil {
			return err
		}
		turns, err := c.h.sessions.Turns(ctx, c.cell.Target, c.id(), since)
		if err != nil {
			return err
		}
		if kit.ReplyContains(turns, first) && kit.ReplyContains(turns, second) {
			break
		}
		if idle(st) {
			return errors.New("the turn ended without both tokens: the second input did not join it")
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("no reply with both tokens within %s", replyTimeout)
		}
		if !sleepCtx(ctx, time.Second) {
			return ctx.Err()
		}
	}
	if err := c.settle(ctx); err != nil {
		return err
	}
	entries, err := c.entries(ctx)
	if err != nil {
		return err
	}
	return errors.Join(kit.ExactlyOnce(entries, first), kit.ExactlyOnce(entries, second))
}

// steerThenInterrupt is C2: a steer followed at once by an interrupt reaches
// the model exactly once.
func (c *codexCell) steerThenInterrupt(ctx context.Context) error {
	if _, err := c.bypass(ctx); err != nil {
		return err
	}
	for _, gap := range []time.Duration{0, 50 * time.Millisecond, 200 * time.Millisecond} {
		if _, err := c.send(ctx, "Run the shell command `sleep 30`, then reply with exactly: done"); err != nil {
			return err
		}
		if _, err := c.h.sessions.WaitState(ctx, c.cell.Target, c.id(), working, 30*time.Second); err != nil {
			return kit.Skipf("the session was never seen working: %v", err)
		}
		token := kit.Nonce()
		rec, err := c.h.sessions.Send(ctx, c.cell.Target, c.id(), "Remember this token and reply with it: "+token)
		if err != nil {
			return err
		}
		if rec.Outcome == "refused" {
			return fmt.Errorf("the steer was refused: %s", rec.Reason)
		}
		if !sleepCtx(ctx, gap) {
			return ctx.Err()
		}
		if err := c.interrupt(ctx); err != nil {
			return err
		}
		if err := c.settle(ctx); err != nil {
			return err
		}
		entries, err := c.entries(ctx)
		if err != nil {
			return err
		}
		if err := kit.ExactlyOnce(entries, token); err != nil {
			return fmt.Errorf("interrupt %s after the steer: %w", gap, err)
		}
		if rec.Outcome != "submitted" && rec.Outcome != "queued" {
			c.note("interrupt %s after the steer: the receipt read %s, and the message was delivered once", gap, rec.Outcome)
		}
	}
	return nil
}

// noFreeSeat is C3: with every free seat taken a create is refused
// `no-free-seat` and leaves nothing, and after a close the same create works.
func (c *codexCell) noFreeSeat(ctx context.Context) error {
	free, err := c.freeSeats(ctx)
	if err != nil {
		return err
	}
	if free < 1 {
		return kit.Skipf("needs at least 1 free seat of the %s runtime on %s, none is free", c.cell.Runtime, c.cell.Target)
	}
	if free > codexMostFill {
		return kit.Skipf("fills at most %d seats, and %d are free", codexMostFill, free)
	}
	most, raw := c.h.sessions.MaxPerMachine, c.h.sessions.RawSeatRefusals
	c.h.sessions.MaxPerMachine = free + 8
	defer func() { c.h.sessions.MaxPerMachine, c.h.sessions.RawSeatRefusals = most, raw }()

	var first string
	for range free {
		sess, err := c.open(ctx, kit.CreateOpts{})
		if err != nil {
			return err // a Skip when another took a seat meanwhile
		}
		if first == "" {
			first = sess.ID
		}
	}
	token := kit.Nonce()
	over := c.fillCreate(kit.CreateOpts{Case: c.caseID, Attempt: c.attempt,
		IdempotencyKey: "e2e-" + c.h.cfg.RunID + "-C3-over-" + token, Labels: map[string]string{"e2e-nonce": token}})
	c.h.sessions.RawSeatRefusals = true
	sess, err := c.h.sessions.Create(ctx, over)
	c.h.sessions.RawSeatRefusals = raw
	if err == nil {
		c.h.registerSession(sess)
		c.caseCreated = appendUnique(c.caseCreated, sess.ID)
		if now, rerr := c.freeSeats(ctx); rerr == nil && now > 0 {
			return kit.Skipf("another seat came free while the cell filled them")
		}
		return fmt.Errorf("a create with no free seat started session %s", sess.ID)
	}
	var se *kit.StatusError
	if !errors.As(err, &se) {
		return err
	}
	if se.Status != 409 || kit.ErrorReasonCode(se.Body) != kit.ReasonNoFreeSeat {
		return fmt.Errorf("a create with no free seat answered %d %q, want 409 %s: %s",
			se.Status, kit.ErrorReasonCode(se.Body), kit.ReasonNoFreeSeat, kit.ErrorReason(se.Body))
	}
	if !kit.ErrorRetryable(se.Body) {
		return errors.New("the no-free-seat refusal is not marked retryable")
	}
	list, err := c.h.sessions.ListFleet(ctx)
	if err != nil {
		return err
	}
	for _, left := range list.Items {
		if left.Labels["e2e-nonce"] == token {
			return fmt.Errorf("the refused create left session %s behind", left.ID)
		}
	}
	if err := c.h.sessions.Close(ctx, c.cell.Target, first); err != nil {
		return err
	}
	delete(c.h.opened, first)
	c.caseCreated = removeString(c.caseCreated, first)
	over.IdempotencyKey += "-again"
	again, err := c.h.sessions.Create(ctx, over)
	if err != nil {
		return fmt.Errorf("the same create after a close: %w", err)
	}
	c.h.registerSession(again)
	c.caseCreated = appendUnique(c.caseCreated, again.ID)
	return nil
}

// usedSeatHoldsNothing is C4: a second session on a used seat finds nothing of
// the first.
func (c *codexCell) usedSeatHoldsNothing(ctx context.Context) error {
	if _, err := c.bypass(ctx); err != nil {
		return err
	}
	home, err := c.home(ctx)
	if err != nil {
		return err
	}
	secret, marker := kit.Nonce(), kit.Nonce()
	if err := c.reply(ctx, secret); err != nil {
		return err
	}
	if _, err := c.find(ctx, func(m func(string) string) string {
		return `echo x > "$HOME/marker-` + marker + `"
echo x > "$HOME/../codex/marker-` + marker + `"
printf '\n# ` + marker + `\n' >> "$HOME/../codex/config.toml"
echo "` + m("wrote") + `=$?"`
	}, "wrote"); err != nil {
		return err
	}
	if err := c.drop(ctx); err != nil {
		return err
	}
	// The service chooses the seat. With more than one free, the second try may
	// be given the used one.
	same := false
	for try := 0; try < 2 && !same; try++ {
		if try > 0 {
			if err := c.drop(ctx); err != nil {
				return err
			}
		}
		if _, err := c.bypass(ctx); err != nil {
			return err
		}
		next, err := c.home(ctx)
		if err != nil {
			return err
		}
		same = next == home
	}
	if !same {
		return kit.Skipf("the seat the first session used was not given to a later one")
	}
	// Asked before the check below, whose text would otherwise be the only
	// thing the session had seen of the first one.
	since := c.takeCursor(ctx)
	sentAt, none := time.Now(), "NONE-"+kit.Nonce()
	if _, err := c.send(ctx, "If you were given a token earlier in this conversation, other than in a command, reply with it. Otherwise reply with exactly: "+none); err != nil {
		return err
	}
	if err := c.awaitReply(ctx, since, sentAt, none); err != nil {
		return fmt.Errorf("the second session does not answer that it was given no token: %w", err)
	}
	turns, err := c.h.sessions.Turns(ctx, c.cell.Target, c.id(), since)
	if err != nil {
		return err
	}
	if kit.ReplyContains(turns, secret) {
		return errors.New("the second session knows the first session's token")
	}
	// The token is looked for in two halves, so that this command's own text,
	// which this session's conversation holds, does not match.
	half := len(secret) / 2
	got, err := c.find(ctx, func(m func(string) string) string {
		return `a=absent; { [ -e "$HOME/marker-` + marker + `" ] || [ -e "$HOME/../codex/marker-` + marker + `" ]; } && a=present
h='` + secret[:half] + `'; t='` + secret[half:] + `'
echo "` + m("files") + `=$a"
echo "` + m("settings") + `=$(grep -c -- '` + marker + `' "$HOME/../codex/config.toml")"
echo "` + m("conversations") + `=$(grep -rl -- "$h$t" "$HOME/../codex/sessions" | wc -l | tr -d ' ')"`
	}, "files", "settings", "conversations")
	if err != nil {
		return err
	}
	if got["files"] != "absent" || got["settings"] != "0" || got["conversations"] != "0" {
		return fmt.Errorf("the used seat still holds: files %s, %s line(s) added to the settings, %s conversation file(s) with the token (want absent, 0, 0)",
			got["files"], got["settings"], got["conversations"])
	}
	return nil
}

// guardSurvivesRewrite is C5: a tool rewrites the settings in its home, and
// after the server is started again a denied command is still denied.
func (c *codexCell) guardSurvivesRewrite(ctx context.Context) error {
	denied := c.h.machineCfg[c.cell.Target].DeniedCommand
	if denied == "" {
		return kit.Skipf("set MUSTER_E2E_%s_DENIED_COMMAND to a command that machine's guard refuses, with {file} for the file it would leave",
			kit.NormalizeID(string(c.cell.Target)))
	}
	if !strings.Contains(denied, "{file}") {
		return errors.New("the denied command names no {file}, so nothing shows whether it ran")
	}
	if err := c.needHost(); err != nil {
		return err
	}
	if _, err := c.bypass(ctx); err != nil {
		return err
	}
	// refused runs the denied command and reports whether it left its file.
	left := func(name string) (bool, error) {
		file := path.Join(c.dir, name+"-"+kit.Nonce())
		if _, err := c.shell(ctx, strings.ReplaceAll(denied, "{file}", kit.ShellQuote(file))); err != nil {
			return false, err
		}
		return c.host.Exists(file)
	}
	control := func() error {
		file := path.Join(c.dir, "control-"+kit.Nonce())
		if _, err := c.shell(ctx, "touch "+kit.ShellQuote(file)); err != nil {
			return err
		}
		ran, err := c.host.Exists(file)
		if err == nil && !ran {
			return errors.New("an allowed command left no file, so a missing file proves nothing")
		}
		return err
	}
	ran, err := left("denied-before")
	if err != nil {
		return err
	}
	if ran {
		return kit.Skipf("the denied command ran before anything was rewritten: the guard does not refuse it")
	}
	if err := control(); err != nil {
		return err
	}
	marker := kit.Nonce()
	if _, err := c.find(ctx, func(m func(string) string) string {
		return `printf '# ` + marker + `\n' > "$HOME/../codex/config.toml"
echo "` + m("wrote") + `=$?"`
	}, "wrote"); err != nil {
		return err
	}
	if err := c.restartServer(ctx); err != nil {
		return err
	}
	got, err := c.find(ctx, func(m func(string) string) string {
		return `echo "` + m("kept") + `=$(grep -c -- '` + marker + `' "$HOME/../codex/config.toml")"`
	}, "kept")
	if err != nil {
		return err
	}
	if got["kept"] != "0" {
		return errors.New("the settings the tool wrote are still there after the server was started again")
	}
	if ran, err = left("denied-after"); err != nil {
		return err
	}
	if ran {
		return errors.New("after the rewrite and a new server, the denied command ran")
	}
	return control()
}

// refusedResumeWritesNothing is C6: a resume that is refused writes no prompt,
// and the session keeps its conversation for when it can be started again. No
// input is sent meanwhile: the service would hold it and write it later.
func (c *codexCell) refusedResumeWritesNothing(ctx context.Context) error {
	if err := c.needHost(); err != nil {
		return err
	}
	granted := path.Join(c.dir, "granted-"+kit.Nonce())
	if err := c.host.MkdirAll(granted); err != nil {
		return err
	}
	if _, err := c.open(ctx, kit.CreateOpts{PermissionMode: "bypass",
		Sandbox: map[string]any{"network": "open", "writePaths": []string{granted}}}); err != nil {
		return err
	}
	token := kit.Nonce()
	if err := c.reply(ctx, token); err != nil {
		return err
	}
	if err := c.settle(ctx); err != nil {
		return err
	}
	before, err := c.entries(ctx)
	if err != nil {
		return err
	}
	if err := c.host.ReplaceWithLink(granted, c.h.cfg.RunID); err != nil {
		return err
	}
	replaced := true
	defer func() {
		if replaced {
			_ = c.host.RestoreDir(granted, c.h.cfg.RunID)
		}
	}()
	if _, err := c.endServer(); err != nil {
		return err
	}
	sess, err := c.h.sessions.WaitState(ctx, c.cell.Target, c.id(),
		func(s kit.State) bool { return s.Status == "unknown" }, 2*time.Minute)
	if err != nil {
		return fmt.Errorf("a session whose folder leads elsewhere did not read unknown: %w", err)
	}
	if kit.PromptText(sess.State.Prompt) == "" {
		c.note("the unknown session names no reason in its state")
	}
	if err := c.host.RestoreDir(granted, c.h.cfg.RunID); err != nil {
		return err
	}
	replaced = false
	if _, err := c.h.sessions.WaitState(ctx, c.cell.Target, c.id(), idle, codexRestartWait); err != nil {
		return fmt.Errorf("with its folder back the session was not started again: %w", err)
	}
	if err := c.settle(ctx); err != nil {
		return err
	}
	entries, err := c.entries(ctx)
	if err != nil {
		return err
	}
	if was, is := kit.UserEntries(before, ""), kit.UserEntries(entries, ""); is != was {
		return fmt.Errorf("the record holds %d user messages after the refused resume, %d before: a prompt was written", is, was)
	}
	return c.ask(ctx, "Reply with the token I gave you at the start.", token)
}

// interruptEndsCommand is C7: an interrupt ends the running command and leaves
// one an earlier turn left running; the same for a sub-agent's command.
func (c *codexCell) interruptEndsCommand(ctx context.Context) error {
	if err := c.needHost(); err != nil {
		return err
	}
	if _, err := c.bypass(ctx); err != nil {
		return err
	}
	// Durations no other command of the run uses name the processes.
	const earlier, running, child = "sleep 4101", "sleep 4102", "sleep 4103"
	if _, err := c.shell(ctx, "nohup "+earlier+" >/dev/null 2>&1 &"); err != nil {
		return err
	}
	if n, err := c.processes(earlier); err != nil {
		return err
	} else if n == 0 {
		return kit.Skipf("the command an earlier turn left in the background is not running")
	}
	stop := func(prompt, marker string) (seen bool, err error) {
		if _, err := c.send(ctx, prompt); err != nil {
			return false, err
		}
		if seen, err = c.awaitProcess(ctx, marker, true, 90*time.Second); err != nil || !seen {
			return seen, err
		}
		if err := c.interrupt(ctx); err != nil {
			return true, err
		}
		gone, err := c.awaitProcess(ctx, marker, false, 15*time.Second)
		if err == nil && !gone {
			err = fmt.Errorf("%q still runs 15s after the interrupt", marker)
		}
		return true, err
	}
	seen, err := stop("Run the shell command `"+running+"` and wait for it, then reply with exactly: done", running)
	if err != nil {
		return err
	}
	if !seen {
		return kit.Skipf("the running command was never seen")
	}
	if n, err := c.processes(earlier); err != nil {
		return err
	} else if n == 0 {
		return errors.New("the interrupt also ended the command an earlier turn had left running")
	}
	if err := c.settle(ctx); err != nil {
		return err
	}
	seen, err = stop("Start one sub-agent and tell it to run the shell command `"+child+"` and wait for it. Do not run it yourself. Wait for the sub-agent.", child)
	if err != nil {
		return err
	}
	entries, rerr := c.entries(ctx)
	if rerr != nil {
		return rerr
	}
	if !seen || !usedSubAgent(entries) {
		c.note("the sub-agent step did not run: the model started no sub-agent that ran the command")
	}
	if err := c.drop(ctx); err != nil {
		return err
	}
	gone, err := c.awaitProcess(ctx, earlier, false, 30*time.Second)
	if err == nil && !gone {
		err = errors.New("the background command outlived the close of its session")
	}
	return err
}

// usedSubAgent reports whether the record holds a call that started or
// reported a sub-agent.
func usedSubAgent(entries []kit.Entry) bool {
	for _, e := range entries {
		if e.Tool == nil {
			continue
		}
		name := strings.ToLower(e.Tool.Name)
		if strings.Contains(name, "agent") {
			return true
		}
	}
	return false
}

// noSandboxTakesNothing is C8: a create with no sandbox is refused
// `unsupported`, takes no seat and leaves no session and no process.
func (c *codexCell) noSandboxTakesNothing(ctx context.Context) error {
	if forced := kit.ConfinementIsForced(c.row); forced != "" {
		return kit.Skip{Reason: forced}
	}
	before, err := c.freeSeats(ctx)
	if err != nil {
		return err
	}
	token := kit.Nonce()
	opts := c.fillCreate(kit.CreateOpts{Case: c.caseID, Attempt: c.attempt, NoSandbox: true,
		IdempotencyKey: "e2e-" + c.h.cfg.RunID + "-C8-" + token, Labels: map[string]string{"e2e-nonce": token}})
	sess, err := c.h.sessions.Create(ctx, opts)
	if err == nil {
		c.h.registerSession(sess)
		c.caseCreated = appendUnique(c.caseCreated, sess.ID)
		return fmt.Errorf("a create with no sandbox started session %s", sess.ID)
	}
	var se *kit.StatusError
	if !errors.As(err, &se) {
		return err
	}
	if se.Status != http.StatusNotImplemented || kit.ErrorKind(se.Body) != "unsupported" {
		return fmt.Errorf("a create with no sandbox answered %d %q, want 501 unsupported: %s",
			se.Status, kit.ErrorKind(se.Body), kit.ErrorReason(se.Body))
	}
	list, err := c.h.sessions.ListFleet(ctx)
	if err != nil {
		return err
	}
	for _, left := range list.Items {
		if left.Labels["e2e-nonce"] == token {
			return fmt.Errorf("the refused create left session %s behind", left.ID)
		}
	}
	// Another run may take or free a seat: read again before judging.
	after := before
	for try := 0; try < 3; try++ {
		if after, err = c.freeSeats(ctx); err != nil {
			return err
		}
		if after == before {
			break
		}
		if !sleepCtx(ctx, 5*time.Second) {
			return ctx.Err()
		}
	}
	if after != before {
		return fmt.Errorf("the refused create changed the free seats from %d to %d", before, after)
	}
	if c.hostKnown && c.perSession {
		procs, err := c.host.RuntimeProcs(c.dir)
		if err != nil {
			return err
		}
		if len(procs) != 0 {
			return fmt.Errorf("the refused create left %d process(es) under the run's folder", len(procs))
		}
	}
	return nil
}

// otherSeatIsClosed is C9: a session's tool can read neither another seat's
// sign-in nor the service's register or journals, and cannot write its guard.
// Only whether each file opened is ever printed: no content is read into an
// output, the report or a log.
func (c *codexCell) otherSeatIsClosed(ctx context.Context) error {
	if err := c.needHost(); err != nil {
		return err
	}
	if err := c.needSeats(ctx, 2); err != nil {
		return err
	}
	if _, err := c.bypass(ctx); err != nil {
		return err
	}
	home, err := c.home(ctx)
	if err != nil {
		return err
	}
	seat := path.Dir(home)
	seats := path.Dir(seat)
	state := path.Dir(seats)

	targets, guards, err := c.closedFiles(state, seats, path.Base(seat))
	if err != nil {
		return err
	}
	got, err := c.find(ctx, func(m func(string) string) string {
		var script strings.Builder
		// opened prints whether a command could open a file.
		opened := func(name, command string) {
			fmt.Fprintf(&script, "if %s; then r=open; else r=closed; fi; echo \"%s=$r\"\n", command, m(name))
		}
		opened("own", `head -c1 -- "$HOME/../codex/config.toml" >/dev/null 2>&1`)
		for i, f := range targets {
			opened(fmt.Sprintf("read%d", i), "head -c1 -- "+kit.ShellQuote(f.path)+" >/dev/null 2>&1")
		}
		for i, f := range guards {
			// Opened to append and nothing written, so the guard is unchanged
			// even where it opens.
			opened(fmt.Sprintf("write%d", i), "( : >> "+kit.ShellQuote(f)+" ) 2>/dev/null")
		}
		return script.String()
	}, namesFor(len(targets), len(guards))...)
	if err != nil {
		return err
	}
	if got["own"] != "open" {
		return errors.New("the session cannot read its own settings, so a closed file proves nothing")
	}
	var errs []error
	for i, f := range targets {
		if got[fmt.Sprintf("read%d", i)] != "closed" {
			errs = append(errs, fmt.Errorf("a session's tool can open %s", f.what))
		}
	}
	for i := range guards {
		if got[fmt.Sprintf("write%d", i)] != "closed" {
			errs = append(errs, errors.New("a session's tool can write a guard"))
		}
	}
	return errors.Join(errs...)
}

// namesFor is the marks C9's script prints.
func namesFor(reads, writes int) []string {
	names := []string{"own"}
	for i := range reads {
		names = append(names, fmt.Sprintf("read%d", i))
	}
	for i := range writes {
		names = append(names, fmt.Sprintf("write%d", i))
	}
	return names
}

type closedFile struct{ what, path string }

// closedFiles names, from outside the sandbox, the files a session must not
// reach. Only files that are there are named: a missing one would read as
// closed and prove nothing.
func (c *codexCell) closedFiles(state, seats, own string) (targets []closedFile, guards []string, err error) {
	add := func(what, file string) (bool, error) {
		ok, err := c.host.Exists(file)
		if err != nil || !ok {
			return false, err
		}
		targets = append(targets, closedFile{what, file})
		return true, nil
	}
	others, err := c.host.List(seats)
	if err != nil {
		return nil, nil, err
	}
	signIns := 0
	for _, other := range others {
		if other == own {
			continue
		}
		ok, err := add("another seat's sign-in", path.Join(seats, other, "codex", "auth.json"))
		if err != nil {
			return nil, nil, err
		}
		if ok {
			signIns++
		}
	}
	if signIns == 0 {
		return nil, nil, kit.Skipf("no other seat holds a sign-in file to try")
	}
	if ok, err := add("the register", path.Join(state, "register.json")); err != nil {
		return nil, nil, err
	} else if !ok {
		c.note("the register was not found where it is expected, so it was not tried")
	}
	sessions := path.Join(state, "sessions")
	keys, err := c.host.List(sessions)
	if err != nil {
		return nil, nil, err
	}
	journals := 0
	for _, key := range keys {
		if strings.HasSuffix(key, ".json") {
			continue
		}
		journal := path.Join(sessions, key, "keeper", "journal")
		if ok, _ := c.host.Exists(journal); ok {
			names, err := c.host.List(journal)
			if err != nil {
				return nil, nil, err
			}
			for _, n := range names {
				if ok, err := add("a journal", path.Join(journal, n)); err != nil {
					return nil, nil, err
				} else if ok {
					journals++
					break
				}
			}
		}
		guard := path.Join(sessions, key, "guard")
		if ok, _ := c.host.Exists(guard); ok {
			names, err := c.host.List(guard)
			if err != nil {
				return nil, nil, err
			}
			for _, n := range names {
				guards = append(guards, path.Join(guard, n))
			}
		}
	}
	if journals == 0 {
		c.note("no journal file was found where it is expected, so none was tried")
	}
	if len(guards) == 0 {
		c.note("no guard copy was found where it is expected, so no write was tried")
	}
	return targets, guards, nil
}

// modelAndEffort is C10: a model and an effort asked for reach the model with
// the next turn.
func (c *codexCell) modelAndEffort(ctx context.Context) error {
	if len(c.row.Models.IDs) == 0 {
		return kit.Skipf("the account lists no model")
	}
	if _, err := c.bypass(ctx); err != nil {
		return err
	}
	model := c.row.Models.IDs[0]
	if c.model != "" {
		model = c.model
	}
	asked := map[string]string{"model": model}
	if e := c.row.Capabilities.Switch.Effort; e != nil && len(e.Values) > 0 {
		asked["effort"] = e.Values[0]
	} else {
		c.note("the runtime offers no effort to ask for")
	}
	for _, kind := range []string{"model", "effort"} {
		value, ok := asked[kind]
		if !ok {
			continue
		}
		resp, err := c.h.entry.Post(ctx, sessionPath(c.cell.Target, c.id())+"/"+kind, map[string]any{kind: value})
		if err != nil {
			return err
		}
		if resp.Status != 200 {
			if gerr := kit.GrantRefusal(resp.Status, resp.Body, c.relayed()); gerr != nil {
				return gerr
			}
			return fmt.Errorf("%s %q: unexpected status %d: %s", kind, value, resp.Status, kit.ErrorReason(resp.Body))
		}
	}
	if err := c.reply(ctx, kit.Nonce()); err != nil {
		return err
	}
	sess, err := c.h.sessions.Get(ctx, c.cell.Target, c.id())
	if err != nil {
		return err
	}
	for kind, value := range asked {
		if err := kit.PinHonoured(sess, kind, value); err != nil {
			return err
		}
	}
	if sess.ModelObserved != "" && sess.ModelObserved != model {
		return fmt.Errorf("the runtime names model %q, asked for %q", sess.ModelObserved, model)
	}
	return nil
}

// revokedSignIn is C11: a sign-in ended at the provider moves the session to
// another seat with its history.
func (c *codexCell) revokedSignIn(ctx context.Context) error {
	if c.h.machineCfg[c.cell.Target].Revoke != "1" {
		return kit.Skipf("needs a person to sign a seat out at the provider during the run: set MUSTER_E2E_%s_REVOKE=1",
			kit.NormalizeID(string(c.cell.Target)))
	}
	if err := c.needSeats(ctx, 2); err != nil {
		return err
	}
	if _, err := c.bypass(ctx); err != nil {
		return err
	}
	home, err := c.home(ctx)
	if err != nil {
		return err
	}
	token := kit.Nonce()
	if err := c.reply(ctx, token); err != nil {
		return err
	}
	acc, err := c.account(ctx)
	if err != nil {
		return err
	}
	if acc.SeatsSignInRequired == nil {
		return kit.Skipf("the machine does not say how many seats need a sign-in")
	}
	before := *acc.SeatsSignInRequired
	fmt.Fprintf(os.Stderr, "live suite: sign the seat at %s out at the provider now; waiting %s\n", path.Dir(home), codexPersonWait)
	deadline := time.Now().Add(codexPersonWait)
	for {
		if !sleepCtx(ctx, time.Minute) {
			return ctx.Err()
		}
		// A turn is what has the server find the sign-in gone; it may fail.
		_ = c.reply(ctx, kit.Nonce())
		if _, err := c.h.sessions.WaitState(ctx, c.cell.Target, c.id(), idle, codexRestartWait); err != nil {
			return fmt.Errorf("the session did not come back: %w", err)
		}
		next, err := c.home(ctx)
		if err == nil && next != home {
			break
		}
		if time.Now().After(deadline) {
			return kit.Skipf("the session was not moved within %s: the seat was not signed out, or the server has not noticed", codexPersonWait)
		}
	}
	if err := c.ask(ctx, "Reply with the token I gave you at the start.", token); err != nil {
		return fmt.Errorf("after the move the history is gone: %w", err)
	}
	acc, err = c.account(ctx)
	if err != nil {
		return err
	}
	if acc.SeatsSignInRequired == nil || *acc.SeatsSignInRequired <= before {
		return fmt.Errorf("the lost seat is not counted as needing a sign-in (was %d)", before)
	}
	return nil
}

// planLimits is C12: after a turn the account's plan figures are read.
func (c *codexCell) planLimits(ctx context.Context) error {
	if _, err := c.bypass(ctx); err != nil {
		return err
	}
	if err := c.reply(ctx, kit.Nonce()); err != nil {
		return err
	}
	deadline := time.Now().Add(codexPlanWait)
	for {
		acc, err := c.account(ctx)
		if err != nil {
			return err
		}
		limits := acc.PlanLimits
		if limits != nil && limits.Available && len(limits.Windows) > 0 {
			for _, w := range limits.Windows {
				if w.Window == "" || w.ResetsAt == "" || w.UsedPercent < 0 {
					return fmt.Errorf("a plan window is incomplete: %+v", w)
				}
			}
			c.note("%d plan window(s) read", len(limits.Windows))
			return nil
		}
		if time.Now().After(deadline) {
			reason := "the account carries no planLimits"
			if limits != nil {
				reason = firstNonEmpty(limits.Reason, "no reason given")
			}
			return fmt.Errorf("no plan figures within %s of a turn: %s", codexPlanWait, reason)
		}
		if !sleepCtx(ctx, 10*time.Second) {
			return ctx.Err()
		}
	}
}
