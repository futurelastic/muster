//go:build live

// The disruptive tier: it restarts an installed service through its service
// manager and shows what survives. D0-D4, one restart to a round.
// Nothing here signals a service process; the one process ended is the engine of
// a session this run created (D2). See docs/live-suite.md.
package live

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/futurelastic/muster/e2e/live/internal/kit"
)

const (
	// countTo keeps a turn running long enough to be restarted under.
	countTo = 400
	// countReply is how long that turn may take to finish after the restart.
	countReply = 5 * time.Minute
	// countSends is how often the counting prompt is sent to catch the session
	// `working`.
	countSends = 3
	// listedWait is how long a restarted service may take to list a session it
	// held before.
	listedWait = 2 * time.Minute
	// feedOKWait is how long the entry's feed may take to read the peer `ok`
	// once the peer's health is back (the reconnect delay grows to 16s).
	feedOKWait = 60 * time.Second
	// feedQuiet is how long the feed must carry no resync before the restart:
	// an entry that restarted earlier may still owe its own announcement.
	feedQuiet = 5 * time.Second
)

// disruption is the state the rounds share.
type disruption struct {
	h      *harness
	runner *kit.Runner

	// down is set when a service did not come back: nothing more is restarted.
	down string
	// halted keeps, per machine, why it must not be restarted again.
	halted map[kit.MachineID]string
}

// round is one restart of one machine.
type round struct {
	d       *disruption
	machine kit.MachineID
	started time.Time

	restarter *kit.Restarter
	local     *kit.Sessions // the machine's own service
	others    []kit.Session // sessions this run did not create, before the restart

	sessions []*dSession
	rows     []dRow
}

// dSession is one session under a restart.
type dSession struct {
	// granted is the folder of its own the session was granted, "" without one.
	granted   string
	st        *cellState
	startedAt string
	roots     []kit.RuntimeProc
	revives   bool
	nonce     string // the first reply's token

	turnNonce    string // the token the running turn ends with
	since        string
	sentAt       time.Time
	stillWorking bool // the turn was seen running when the restart was issued

	setupErr error
}

// dRow is one case result, held until the end of its round so a crash loop found
// then turns the round red.
type dRow struct {
	id    string
	cell  kit.Cell
	err   error
	notes []string
	ids   []string
}

func (h *harness) runDisruptive() {
	d := &disruption{
		h:      h,
		runner: &kit.Runner{Ledger: h.runner.Ledger, MaxAttempts: 1},
		halted: map[kit.MachineID]string{},
	}
	most := 2
	for _, target := range h.targets {
		most = max(most, len(h.runtimeRows(target)))
	}
	h.sessions.MaxPerMachine = most

	d.peerRound()
	d.entryRound()
	d.reviveRound()
	d.askRound()
}

// skipDisruptive records every D row as skipped, for a run preflight stopped.
func (h *harness) skipDisruptive(reason string) {
	skip := kit.Skip{Reason: reason}
	d := &disruption{h: h, runner: &kit.Runner{Ledger: h.runner.Ledger, MaxAttempts: 1}}
	for _, target := range h.targets {
		r := &round{d: d, machine: target, started: time.Now()}
		if target != h.entryID {
			r.add("D3", r.cell(""), skip)
		}
		for _, row := range h.runtimeRows(target) {
			r.add("D1", r.cell(row.Runtime), skip)
			r.add("D1t", r.cell(row.Runtime), skip)
			if target == h.entryID {
				r.add("D2", r.cell(row.Runtime), skip)
				if row.Runtime == kit.RuntimeCodex {
					r.add("D4", r.cell(row.Runtime), skip)
				}
			}
		}
		r.record()
	}
}

// --- round plumbing ----------------------------------------------------------

func (r *round) cell(runtime kit.RuntimeID) kit.Cell {
	return kit.Cell{Entry: r.d.h.entryID, Target: r.machine, Runtime: runtime, Mode: kit.ModeDisruptive}
}

func (r *round) add(id string, cell kit.Cell, err error, notes ...string) {
	r.rows = append(r.rows, dRow{id: id, cell: cell, err: err, notes: notes, ids: r.ids()})
}

func (r *round) ids() []string {
	var out []string
	for _, s := range r.sessions {
		if id := s.st.id(); id != "" {
			out = append(out, id)
		}
	}
	return out
}

// record files the round's rows.
func (r *round) record() {
	h := r.d.h
	for _, row := range r.rows {
		res := r.d.runner.Run(h.ctx, row.id, row.cell, func(context.Context, int) error { return row.err })
		res.StartedAt, res.Ms = r.started, time.Since(r.started).Milliseconds()
		if note := strings.Join(row.notes, "; "); note != "" && res.Verdict.Kind == kit.KindPass {
			res.Verdict.Reason = joinReason(res.Verdict.Reason, note)
		}
		h.record(&cellRun{cell: row.cell, sessions: row.ids}, res)
	}
	r.rows = nil
}

// open applies the refusals every round shares and builds the restarter. It
// returns why the machine must not be restarted, as a Skip.
func (d *disruption) open(machine kit.MachineID, runtimes []kit.RuntimeID) (*round, error) {
	h := d.h
	r := &round{d: d, machine: machine, started: time.Now()}
	if d.down != "" {
		return r, kit.Skipf("%s", d.down)
	}
	if why := d.halted[machine]; why != "" {
		return r, kit.Skipf("this machine is not restarted again: %s", why)
	}
	if why, ok := h.machineBlocked(machine); ok {
		return r, kit.Skipf("%s", why)
	}
	if err := h.ctx.Err(); err != nil {
		return r, kit.Skipf("not run: run deadline reached")
	}
	if deadline, ok := h.ctx.Deadline(); ok && time.Until(deadline) < 2*h.cfg.RestartWait {
		return r, kit.Skipf("not enough of -timeout left to restart and recover (two waits of %s)", h.cfg.RestartWait)
	}
	mc := h.machineCfg[machine]
	if missing := d.missing(machine); len(missing) > 0 {
		return r, kit.Skipf("set %s", strings.Join(missing, ", "))
	}
	client, ssh := h.entry, ""
	if machine != h.entryID {
		client, ssh = h.peerClient(machine), mc.SSH
	}
	host := kit.NewHost(machine, ssh)
	command := mc.Restart
	r.restarter = &kit.Restarter{
		Machine: machine,
		Service: client,
		Command: func(ctx context.Context) ([]byte, error) { return host.RunRestart(ctx, command) },
		Wait:    h.cfg.RestartWait,
		// A runtime that is not available before the restart cannot be waited
		// for after it.
		Runtimes: runtimes,
	}
	r.local = kit.NewSessions(client, h.cfg.RunID)

	list, err := r.local.ListLocal(h.ctx)
	if err != nil {
		return r, kit.Skipf("cannot tell whose sessions are there: %v", err)
	}
	if r.others, err = kit.ForeignSessions(list, h.cfg.RunID, h.cfg.Disruptive); err != nil {
		return r, err
	}
	if len(r.others) > 0 {
		fmt.Fprintf(os.Stderr, "live suite: restarting a service that holds %d session(s) this run did not create\n", len(r.others))
	}
	return r, nil
}

// missing names the variables a machine lacks to be restarted. A peer is
// restarted over ssh and proved by its own service.
func (d *disruption) missing(machine kit.MachineID) []string {
	h := d.h
	mc := h.machineCfg[machine]
	id := "MUSTER_E2E_" + kit.NormalizeID(string(machine))
	var out []string
	if mc.Restart == "" {
		out = append(out, id+"_RESTART")
	}
	if machine == h.entryID {
		return out
	}
	if mc.URL == "" {
		out = append(out, id+"_URL")
	}
	if mc.TokenFile == "" || h.peerClient(machine) == nil && mc.URL != "" {
		out = append(out, id+"_TOKEN_FILE")
	}
	if mc.SSH == "" {
		out = append(out, id+"_SSH")
	}
	return out
}

// restart restarts the round's machine, then compares the other sessions (D0).
// It halts the machine, or every later round, when the service did not restart
// cleanly.
func (r *round) restart() (kit.RestartResult, error) {
	h, d := r.d.h, r.d
	issued := time.Now()
	res, err := r.restarter.Restart(h.ctx)
	if err != nil {
		d.halted[r.machine] = "its restart failed"
		if !res.Up {
			d.down = "a service did not come back after an earlier restart"
			fmt.Fprintf(os.Stderr, "live suite: the service on %s is DOWN. Start it with:\n  %s\nOpen sessions of this run: %s\n",
				r.machine, h.machineCfg[r.machine].Restart, strings.Join(r.ids(), ", "))
			if res.Output != "" {
				fmt.Fprintf(os.Stderr, "The command printed:\n%s\n", res.Output)
			}
			err = fmt.Errorf("%w; the service is down, with these sessions of this run open: %s", err, strings.Join(r.ids(), ", "))
		}
	}
	if len(r.others) > 0 && res.Up {
		r.d0(issued)
	}
	return res, err
}

// d0 compares the sessions this run did not create. A service still comparing
// its records may not list everything yet, so the comparison is given time.
func (r *round) d0(issued time.Time) {
	ctx := context.WithoutCancel(r.d.h.ctx)
	var problem error
	for deadline := time.Now().Add(listedWait); ; time.Sleep(2 * time.Second) {
		problem = func() error {
			list, err := r.local.ListLocal(ctx)
			if err != nil {
				return err
			}
			if !list.Complete {
				return errors.New("the session list is still incomplete")
			}
			closed, err := r.local.ClosedSince(ctx, issued.Add(-time.Minute))
			if err != nil {
				return err
			}
			if lost := kit.CompareOthers(r.others, list.Items, closed); len(lost) > 0 {
				return errors.New(strings.Join(lost, "; "))
			}
			return nil
		}()
		if problem == nil || time.Now().After(deadline) {
			break
		}
	}
	if problem != nil {
		r.d.halted[r.machine] = "D0 failed there: a restart harmed sessions this run did not create"
	}
	r.add("D0", r.cell(""), problem, fmt.Sprintf("%d other session(s) compared", len(r.others)))
}

// finish checks the service did not restart again by itself, files the rows and
// closes the round's sessions.
func (r *round) finish(res kit.RestartResult) {
	h := r.d.h
	if res.Restarted {
		if err := r.restarter.Verify(context.WithoutCancel(h.ctx), res.After); err != nil {
			r.d.halted[r.machine] = "it restarted again on its own"
			for i := range r.rows {
				// A skip must not hide this.
				if _, skipped := kit.Skipped(r.rows[i].err); skipped || r.rows[i].err == nil {
					r.rows[i].err = err
				} else {
					r.rows[i].err = errors.Join(r.rows[i].err, err)
				}
			}
		}
	}
	r.record()
	r.close()
}

// close closes the round's sessions so the next round starts within the budget
// of sessions per machine. What cannot be closed is left to teardown.
func (r *round) close() {
	if r.d.down != "" {
		return
	}
	h := r.d.h
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	for _, s := range r.sessions {
		id := s.st.id()
		if id == "" {
			continue
		}
		if err := h.sessions.Close(ctx, r.machine, id); err == nil {
			delete(h.opened, id)
		}
	}
}

// --- sessions -----------------------------------------------------------------

// usable returns the runtimes of a machine a round can put a session on, and
// records the rows of the others as skipped.
func (d *disruption) usable(machine kit.MachineID) (ok []kit.RuntimeRow, blocked map[kit.RuntimeID]string) {
	blocked = map[kit.RuntimeID]string{}
	for _, row := range d.h.runtimeRows(machine) {
		if why, is := d.h.cellBlocked(machine, row.Runtime); is {
			blocked[row.Runtime] = why
			continue
		}
		ok = append(ok, row)
	}
	return ok, blocked
}

func runtimeIDs(rows []kit.RuntimeRow) []kit.RuntimeID {
	out := make([]kit.RuntimeID, len(rows))
	for i, row := range rows {
		out[i] = row.Runtime
	}
	return out
}

func declaresRevive(row kit.RuntimeRow) bool {
	return row.Capabilities.Revives != nil && *row.Capabilities.Revives
}

// start creates a session for a round, gets one reply from it, waits for idle and
// snapshots its root processes.
func (r *round) start(ctx context.Context, caseID string, row kit.RuntimeRow, env map[string]string) *dSession {
	return r.startHolding(ctx, caseID, row, env, false)
}

// startHolding is start, and with hold the session is granted a folder of its
// own to write, which a later step can turn into a link.
func (r *round) startHolding(ctx context.Context, caseID string, row kit.RuntimeRow, env map[string]string, hold bool) *dSession {
	h := r.d.h
	cell := r.cell(row.Runtime)
	s := &dSession{st: h.newCellState(cell), revives: declaresRevive(row)}
	r.sessions = append(r.sessions, s)
	s.setupErr = func() error {
		s.st.setup()
		if s.st.dirErr != nil {
			return s.st.dirErr
		}
		key := h.sessions.IdempotencyKey(caseID+"-"+string(r.machine)+"-"+string(row.Runtime), 1)
		opts := kit.CreateOpts{Case: caseID, Attempt: 1, Env: env, IdempotencyKey: key}
		if hold {
			if !s.st.hostKnown {
				return kit.Skipf("needs that machine's files: set MUSTER_E2E_%s_SSH", kit.NormalizeID(string(r.machine)))
			}
			s.granted = path.Join(s.st.dir, "granted")
			if err := s.st.host.MkdirAll(s.granted); err != nil {
				return err
			}
			opts.Sandbox = map[string]any{"network": "open", "writePaths": []string{s.granted}}
		}
		if err := s.st.create(ctx, opts, nil); err != nil {
			return err
		}
		if _, err := h.sessions.WaitState(ctx, r.machine, s.st.id(), idle, startTimeout); err != nil {
			return err
		}
		s.nonce = kit.Nonce()
		if err := s.st.reply(ctx, s.nonce); err != nil {
			return err
		}
		sess, err := h.sessions.WaitState(ctx, r.machine, s.st.id(), idle, startTimeout)
		if err != nil {
			return err
		}
		s.startedAt = sess.StartedAt
		procs, err := s.st.host.RuntimeProcs(s.st.dir)
		if err != nil {
			return err
		}
		// Idle, so no tool process is among the roots.
		if s.roots = kit.Roots(procs); len(s.roots) == 0 {
			return kit.Skipf("no process found working under the session's directory")
		}
		return nil
	}()
	return s
}

// count starts a long turn and returns once the session is seen `working`.
func (s *dSession) count(ctx context.Context) error {
	for range countSends {
		s.turnNonce = kit.Nonce()
		s.since, s.sentAt = s.st.takeCursor(ctx), time.Now()
		rec, err := s.st.h.sessions.Send(ctx, s.st.cell.Target, s.st.id(),
			fmt.Sprintf("Count from 1 to %d, one number per line, and then write this token on its own line: %s", countTo, s.turnNonce))
		if err != nil {
			return err
		}
		if err := checkReceipt(rec); err != nil {
			return err
		}
		if _, err := s.st.h.sessions.WaitState(ctx, s.st.cell.Target, s.st.id(), working, 30*time.Second); err == nil {
			return nil
		}
	}
	return kit.Skipf("the turn ended before the restart: the session was never seen working")
}

// running reports whether the counting turn is still going. The turns hold only
// what the agent wrote, so the token appears there once the turn has ended.
func (s *dSession) running(ctx context.Context) bool {
	sess, err := s.st.h.sessions.Get(ctx, s.st.cell.Target, s.st.id())
	if err != nil || !working(sess.State) {
		return false
	}
	turns, err := s.st.h.sessions.Turns(ctx, s.st.cell.Target, s.st.id(), s.since)
	return err != nil || !kit.ReplyContains(turns, s.turnNonce)
}

// listedAgain is D1's first half: the machine's own service lists the same
// session, not `unknown`.
func (r *round) listedAgain(ctx context.Context, s *dSession) error {
	var problem error
	for deadline := time.Now().Add(listedWait); ; time.Sleep(2 * time.Second) {
		problem = func() error {
			list, err := r.local.ListLocal(ctx)
			if err != nil {
				return err
			}
			for _, is := range list.Items {
				if is.ID != s.st.id() {
					continue
				}
				if !sameInstant(is.StartedAt, s.startedAt) {
					return fmt.Errorf("session %s has another startedAt: %s, was %s", is.ID, is.StartedAt, s.startedAt)
				}
				if is.State.Status == "unknown" || is.State.Status == "dead" {
					return fmt.Errorf("session %s reads %s: %s", is.ID, is.State.Status, kit.PromptText(is.State.Prompt))
				}
				return nil
			}
			return fmt.Errorf("session %s is no longer listed", s.st.id())
		}()
		if problem == nil || time.Now().After(deadline) {
			return problem
		}
	}
}

// sameInstant compares two timestamps as times: a restarted service may render
// a stored start in another zone.
func sameInstant(a, b string) bool {
	x, xerr := time.Parse(time.RFC3339Nano, a)
	y, yerr := time.Parse(time.RFC3339Nano, b)
	if xerr != nil || yerr != nil {
		return a == b
	}
	return x.Equal(y)
}

// survived is D1: same id, same processes.
func (r *round) survived(ctx context.Context, s *dSession) error {
	listed := r.listedAgain(ctx, s)
	procs, err := s.st.host.RuntimeProcs(s.st.dir)
	if err == nil {
		err = kit.SameRoots(s.roots, procs)
	}
	if err = errors.Join(listed, err); err != nil && s.revives {
		err = fmt.Errorf("%w. A server runtime survives a restart only when the service adopts it: check that "+
			"FLEET_OPENCODE_ADOPT is not off and the service has a state directory (a refused adoption leaves a session "+
			"created with a caller's environment `unknown`, with its process gone)", err)
	}
	return err
}

// finished is D1t: the running turn ends with its token and is not called
// interrupted.
func (s *dSession) finished(ctx context.Context) error {
	if !s.stillWorking {
		return kit.Skipf("the turn ended before the restart")
	}
	err := s.st.h.sessions.AwaitReply(ctx, kit.AwaitOpts{
		Machine: s.st.cell.Target, ID: s.st.id(), Since: s.since, SentAt: s.sentAt,
		Want: s.turnNonce, Timeout: countReply, Relayed: s.st.relayed(),
	})
	sess, gerr := s.st.h.sessions.Get(ctx, s.st.cell.Target, s.st.id())
	if gerr == nil && sess.State.LastTurn != nil && sess.State.LastTurn.Outcome == "interrupted" {
		return errors.Join(fmt.Errorf("the running turn was interrupted by the restart: %s", sess.State.LastTurn.Reason), err)
	}
	return errors.Join(err, gerr)
}

// survivalRound sets up one session per runtime with a running turn, restarts the
// machine and judges D1 and D1t. D3 rides on the same restart through three
// hooks: ready runs once the sessions are up, between right after a restart that
// worked, and judged last, told whether the machine was restarted.
func (r *round) survivalRound(rows []kit.RuntimeRow, ready, between func(context.Context),
	judged func(context.Context, kit.RestartResult, bool)) {
	h := r.d.h
	ctx := h.ctx
	for _, row := range rows {
		var env map[string]string
		if declaresRevive(row) {
			// The control for D2: a plain restart does not leave a session
			// created with a caller's environment `unknown`.
			env = map[string]string{"E2E_D1_MARK": kit.Nonce()}
		}
		r.start(ctx, "D1", row, env)
	}
	var live []*dSession
	turnErr := map[*dSession]error{}
	for _, s := range r.sessions {
		if s.setupErr != nil {
			r.add("D1", s.st.cell, s.setupErr)
			r.add("D1t", s.st.cell, kit.Skipf("D1 was not set up"))
			continue
		}
		live = append(live, s)
	}
	if len(live) == 0 {
		judged(ctx, kit.RestartResult{}, false)
		r.finish(kit.RestartResult{})
		return
	}
	if ready != nil {
		ready(ctx)
	}
	for _, s := range live {
		turnErr[s] = s.count(ctx)
	}
	for _, s := range live {
		s.stillWorking = turnErr[s] == nil && s.running(ctx)
	}
	res, rerr := r.restart()
	// Once a restart was issued the round is judged to its end.
	ctx = context.WithoutCancel(ctx)
	if between != nil && rerr == nil {
		between(ctx)
	}
	for _, s := range live {
		if rerr != nil {
			r.add("D1", s.st.cell, rerr)
			r.add("D1t", s.st.cell, kit.Skipf("the restart failed"))
			continue
		}
		err := r.survived(ctx, s)
		if err != nil && s.revives {
			r.d.halted[r.machine] = "D1 failed there: the service did not adopt a server runtime, and another restart would end more"
		}
		r.add("D1", s.st.cell, err)
		terr := turnErr[s]
		if terr == nil {
			terr = s.finished(ctx)
		}
		r.add("D1t", s.st.cell, terr)
	}
	judged(ctx, res, rerr == nil)
	r.finish(res)
}

// --- R1: the peer -------------------------------------------------------------

// peerRound restarts the first fully configured peer while the entry's feed is
// open: D3, and D1 for each of the peer's runtimes.
func (d *disruption) peerRound() {
	h := d.h
	var peers []kit.MachineID
	for _, id := range h.targets {
		if id != h.entryID {
			peers = append(peers, id)
		}
	}
	if len(peers) == 0 {
		r := &round{d: d, machine: h.entryID, started: time.Now()}
		r.add("D3", r.cell(""), kit.Skipf("no peer is listed"))
		r.record()
		return
	}
	peer := peers[0]
	configured := false
	for _, id := range peers {
		if len(d.missing(id)) == 0 {
			peer, configured = id, true
			break
		}
	}
	// With no peer configured, every peer's rows say what is missing.
	targets := []kit.MachineID{peer}
	if !configured {
		targets = peers
	}
	for _, id := range targets {
		d.restartPeer(id)
	}
}

func (d *disruption) restartPeer(peer kit.MachineID) {
	h := d.h
	rows, blocked := d.usable(peer)
	r, err := d.open(peer, runtimeIDs(rows))
	for rt, why := range blocked {
		r.add("D1", r.cell(rt), kit.Skipf("%s", why))
		r.add("D1t", r.cell(rt), kit.Skipf("%s", why))
	}
	if err == nil && len(rows) == 0 {
		err = kit.Skipf("no runtime there can hold a session")
	}
	if err != nil {
		r.add("D3", r.cell(""), err)
		for _, row := range rows {
			r.add("D1", r.cell(row.Runtime), err)
			r.add("D1t", r.cell(row.Runtime), err)
		}
		r.record()
		return
	}

	var feed *kit.Feed
	defer func() {
		if feed != nil {
			feed.Close()
		}
	}()
	var mark int
	var subject *dSession

	// Before the restart: the stream is open, has carried a relayed frame of the
	// session (without one the entry holds no peer cursor to resume from), and
	// owes no announcement of its own.
	var feedErr error
	feed, feedErr = h.entry.OpenFeed(h.ctx, "/v1/events?machine="+url.QueryEscape(string(peer)))
	ready := func(ctx context.Context) {
		for _, s := range r.sessions {
			if s.setupErr == nil {
				subject = s
				break
			}
		}
		if feedErr != nil || subject == nil {
			return // D3 reports it; D1 goes on
		}
		id := subject.st.id()
		// A prompt, so there is a frame of the session even if creation's own
		// frames were missed.
		if err := subject.st.reply(ctx, kit.Nonce()); err != nil {
			feedErr = fmt.Errorf("the prompt before the restart: %w", err)
			return
		}
		if !feed.WaitFor(ctx, replyTimeout, func(f []kit.Frame) bool {
			for _, fr := range f {
				if fr.Machine == peer && fr.Origin != nil && strings.Contains(string(fr.Payload), id) {
					return true
				}
			}
			return false
		}) {
			feedErr = errors.New("the entry's stream carried no relayed frame of the session")
			return
		}
		quietSince, seen := time.Now(), 0
		if !feed.WaitFor(ctx, replyTimeout, func(f []kit.Frame) bool {
			n := 0
			for _, fr := range f {
				if fr.Kind == kit.FrameControlResync {
					n++
				}
			}
			if n != seen {
				seen, quietSince = n, time.Now()
			}
			return time.Since(quietSince) >= feedQuiet
		}) {
			feedErr = errors.New("the entry's stream never went quiet before the restart")
			return
		}
		mark = feed.Len()
	}
	between := func(ctx context.Context) {
		if feedErr != nil || feed == nil {
			return
		}
		// A peer that lost its last cursor never says ok; the budget then
		// decides, and the verdict reads what did arrive.
		feed.WaitFor(ctx, feedOKWait, func(f []kit.Frame) bool {
			ok := false
			for _, fr := range f[min(mark, len(f)):] {
				if fr.Machine != peer {
					continue
				}
				ok = ok || fr.SourceState() == kit.SourceOK
				if ok && fr.ResyncReason() == kit.ResyncFeedGap {
					return true
				}
			}
			return false
		})
	}
	judged := func(ctx context.Context, res kit.RestartResult, restarted bool) {
		if subject == nil {
			r.add("D3", r.cell(""), kit.Skipf("no session could be set up on the peer"))
			return
		}
		cell := subject.st.cell
		if !restarted {
			r.add("D3", cell, errors.New("the peer was not restarted: see D1"))
			return
		}
		var notes []string
		err := func() error {
			if feedErr != nil {
				return feedErr
			}
			// A new prompt after the restart must reach the feed.
			promptMark := feed.Len()
			replyErr := subject.st.reply(ctx, kit.Nonce())
			feed.WaitFor(ctx, feedOKWait, func(f []kit.Frame) bool {
				for _, fr := range f[min(promptMark, len(f)):] {
					if fr.Machine == peer && fr.Kind == kit.FrameSessionState &&
						strings.Contains(string(fr.Payload), subject.st.id()) {
						return true
					}
				}
				return false
			})
			listed, lerr := d.listedOK(ctx, peer)
			if err := feed.Err(); err != nil {
				return fmt.Errorf("the entry's stream did not stay open: %w", err)
			}
			var jerr error
			notes, jerr = kit.JudgePeerRestart(kit.PeerRestart{
				Frames: feed.Frames(), Mark: mark, PromptMark: promptMark, Peer: peer, SessionID: subject.st.id(),
				BeforeEpoch: res.Before.Epoch, AfterEpoch: res.After.Epoch, PeerListedOK: listed,
			})
			return errors.Join(jerr, replyErr, lerr)
		}()
		r.add("D3", cell, err, notes...)
	}
	// D3 is added by judged, so a restart that failed is reported there too.
	r.survivalRound(rows, ready, between, judged)
}

// listedOK reports whether the entry's machine list reads `ok` for a machine.
func (d *disruption) listedOK(ctx context.Context, machine kit.MachineID) (bool, error) {
	resp, err := d.h.entry.Get(ctx, "/v1/machines")
	if err != nil {
		return false, err
	}
	if err := resp.Expect(200); err != nil {
		return false, err
	}
	var m kit.Machines
	if err := resp.Decode(&m); err != nil {
		return false, err
	}
	for _, it := range m.Items {
		if it.Machine == machine {
			return it.Status == "ok", nil
		}
	}
	return false, nil
}

// --- R2: the entry ------------------------------------------------------------

// entryRound is D1 and D1t for each runtime on the entry.
func (d *disruption) entryRound() {
	h := d.h
	rows, blocked := d.usable(h.entryID)
	r, err := d.open(h.entryID, runtimeIDs(rows))
	for rt, why := range blocked {
		r.add("D1", r.cell(rt), kit.Skipf("%s", why))
		r.add("D1t", r.cell(rt), kit.Skipf("%s", why))
	}
	if err != nil || len(rows) == 0 {
		for _, row := range rows {
			r.add("D1", r.cell(row.Runtime), err)
			r.add("D1t", r.cell(row.Runtime), err)
		}
		r.record()
		return
	}
	r.survivalRound(rows, nil, nil, func(context.Context, kit.RestartResult, bool) {})
}

// --- R3: revive ---------------------------------------------------------------

// reviveProbe is the caller variable D2's session is created with.
const reviveProbe = "E2E_REVIVE_PROBE"

// reviveSession is one D2 subject: its session, its value and the engine it had.
type reviveSession struct {
	*dSession
	value  string
	engine kit.RuntimeProc
	err    error
}

// reviveRound is D2 on the entry: the case ends its OWN session's engine, restarts
// the service, and brings the session back.
func (d *disruption) reviveRound() {
	h := d.h
	all, blocked := d.usable(h.entryID)
	var rows []kit.RuntimeRow
	skip := &round{d: d, machine: h.entryID, started: time.Now()}
	for rt, why := range blocked {
		skip.add("D2", skip.cell(rt), kit.Skipf("%s", why))
	}
	for _, row := range all {
		if !declaresRevive(row) {
			skip.add("D2", skip.cell(row.Runtime), kit.Skipf("capabilities.revives not declared"))
			continue
		}
		rows = append(rows, row)
	}
	skip.record()
	if len(rows) == 0 {
		return // nothing to revive, so nothing is restarted
	}
	r, err := d.open(h.entryID, runtimeIDs(rows))
	if err != nil {
		for _, row := range rows {
			r.add("D2", r.cell(row.Runtime), err)
		}
		r.record()
		return
	}

	ctx := h.ctx
	var ready []*reviveSession
	for _, row := range rows {
		value := kit.Nonce()
		hold := kit.Traits(row.Runtime).RestartsItself
		s := &reviveSession{value: value, dSession: r.startHolding(ctx, "D2", row, map[string]string{reviveProbe: value}, hold)}
		s.err = s.setupErr
		if s.err == nil {
			s.err = r.crashEngine(ctx, s)
		}
		if s.err != nil {
			r.add("D2", s.st.cell, s.err)
			continue
		}
		ready = append(ready, s)
	}
	if len(ready) == 0 {
		r.finish(kit.RestartResult{})
		return
	}

	res, rerr := r.restart()
	ctx = context.WithoutCancel(ctx)
	for _, s := range ready {
		if rerr != nil {
			r.add("D2", s.st.cell, rerr)
			continue
		}
		r.add("D2", s.st.cell, r.revived(ctx, s))
	}
	r.finish(res)
}

// crashEngine stands in for an engine that crashed around a restart: it ends the
// session's own server and waits for the service to notice.
func (r *round) crashEngine(ctx context.Context, s *reviveSession) error {
	found := false
	program := kit.Traits(s.st.cell.Runtime).ServerProgram
	for _, p := range s.roots {
		if kit.IsServer(p.Command, program) {
			s.engine, found = p, true
		}
	}
	if !found {
		return kit.Skipf("no runtime server process found for the session")
	}
	if s.granted != "" {
		// The service would start the server again at once, with what it holds
		// in memory. A granted folder that leads elsewhere keeps it from that.
		if err := s.st.host.ReplaceWithLink(s.granted, r.d.h.cfg.RunID); err != nil {
			return err
		}
	}
	if err := s.st.host.StopOwnEngine(s.st.dir, r.d.h.cfg.RunID, program, s.engine); err != nil {
		return err
	}
	_, err := r.d.h.sessions.WaitState(ctx, r.machine, s.st.id(), func(st kit.State) bool {
		return st.Status == "dead" || st.Status == "unknown"
	}, time.Minute)
	return err
}

// revived is D2's judgement after the restart.
func (r *round) revived(ctx context.Context, s *reviveSession) error {
	h := r.d.h
	id := s.st.id()
	unknown := func(st kit.State) bool { return st.Status == "unknown" }
	if _, err := h.sessions.WaitState(ctx, r.machine, id, unknown, listedWait); err != nil {
		return fmt.Errorf("the session is not listed unknown after the restart: %w", err)
	}

	if s.granted != "" {
		if err := s.st.host.RestoreDir(s.granted, h.cfg.RunID); err != nil {
			return err
		}
	}

	// A wrong name is refused, and changes nothing.
	_, err := h.sessions.Revive(ctx, r.machine, id, map[string]string{reviveProbe + "_WRONG": s.value})
	if err := refusedWith(err, 400, ""); err != nil {
		return fmt.Errorf("revive with a wrong variable name: %w", err)
	}
	if sess, err := h.sessions.Get(ctx, r.machine, id); err != nil {
		return err
	} else if sess.State.Status != "unknown" {
		return fmt.Errorf("after a refused revive the session reads %q, want unknown", sess.State.Status)
	}

	back, err := h.sessions.Revive(ctx, r.machine, id, map[string]string{reviveProbe: s.value})
	if err != nil {
		return fmt.Errorf("revive: %w", err)
	}
	if back.ID != id || back.State.Status != "idle" || !back.Conversation.Known {
		return fmt.Errorf("revived session = id %s, status %q, conversation known %v; want %s, idle, known",
			back.ID, back.State.Status, back.Conversation.Known, id)
	}

	procs, err := s.st.host.RuntimeProcs(s.st.dir)
	if err != nil {
		return err
	}
	var engine *kit.RuntimeProc
	for _, p := range kit.Roots(procs) {
		if kit.IsServer(p.Command, kit.Traits(s.st.cell.Runtime).ServerProgram) && p.PID != s.engine.PID {
			engine = &p
		}
	}
	if engine == nil {
		return errors.New("no new runtime server after the revive")
	}
	holds, err := s.st.host.EnvHolds(engine.PID, reviveProbe, s.value)
	if err != nil {
		return err
	}
	if !holds {
		return fmt.Errorf("the revived runtime's environment does not hold %s as the create set it", reviveProbe)
	}

	turns, err := h.sessions.Turns(ctx, r.machine, id, "")
	if err != nil {
		return err
	}
	if !kit.ReplyContains(turns, s.nonce) {
		return errors.New("the reply from before the restart is no longer in the turns")
	}
	if err := s.st.reply(ctx, kit.Nonce()); err != nil {
		return fmt.Errorf("a new prompt after the revive: %w", err)
	}

	_, err = h.sessions.Revive(ctx, r.machine, id, map[string]string{reviveProbe: s.value})
	if err := refusedWith(err, 409, "not-revivable"); err != nil {
		return fmt.Errorf("a second revive: %w", err)
	}
	return nil
}

// refusedWith requires err to be a refusal with a status and, when given, a
// reason code.
func refusedWith(err error, status int, reason string) error {
	var se *kit.StatusError
	switch {
	case err == nil:
		return fmt.Errorf("accepted, want %d", status)
	case !errors.As(err, &se):
		return err
	case se.Status != status || reason != "" && kit.ErrorReasonCode(se.Body) != reason:
		return fmt.Errorf("want %d %s: %w", status, reason, err)
	}
	return nil
}

// --- R4: an open request ------------------------------------------------------

// openRequest is one D4 subject: a session waiting for a person's answer.
type openRequest struct {
	*dSession
	file, nonce string
}

// askRound is D4 on the entry: a request that is open when the service
// restarts is still open after it, and its answer runs the command once. It is
// for the runtime ADR 901 describes, whose server outlives the service.
func (d *disruption) askRound() {
	h := d.h
	all, blocked := d.usable(h.entryID)
	skip := &round{d: d, machine: h.entryID, started: time.Now()}
	if why, is := blocked[kit.RuntimeCodex]; is {
		skip.add("D4", skip.cell(kit.RuntimeCodex), kit.Skipf("%s", why))
	}
	skip.record()
	var rows []kit.RuntimeRow
	for _, row := range all {
		if row.Runtime == kit.RuntimeCodex {
			rows = append(rows, row)
		}
	}
	if len(rows) == 0 {
		return // nothing to ask, so nothing is restarted
	}
	r, err := d.open(h.entryID, runtimeIDs(rows))
	if err != nil {
		for _, row := range rows {
			r.add("D4", r.cell(row.Runtime), err)
		}
		r.record()
		return
	}
	var ready []*openRequest
	for _, row := range rows {
		s := &openRequest{dSession: r.start(h.ctx, "D4", row, nil)}
		err := s.setupErr
		if err == nil {
			err = r.ask(h.ctx, s)
		}
		if err != nil {
			r.add("D4", s.st.cell, err)
			continue
		}
		ready = append(ready, s)
	}
	if len(ready) == 0 {
		r.finish(kit.RestartResult{})
		return
	}
	res, rerr := r.restart()
	ctx := context.WithoutCancel(h.ctx)
	for _, s := range ready {
		if rerr != nil {
			r.add("D4", s.st.cell, rerr)
			continue
		}
		r.add("D4", s.st.cell, r.answered(ctx, s))
	}
	r.finish(res)
}

func asking(s kit.State) bool {
	return s.Status == "waiting_input" && s.Prompt != nil && s.Prompt.Nonce != ""
}

// ask has the session want to run a command, in the mode that asks a person.
func (r *round) ask(ctx context.Context, s *openRequest) error {
	if !s.st.hostKnown {
		return kit.Skipf("needs that machine's files")
	}
	s.file = path.Join(s.st.dir, "d4-"+kit.Nonce())
	rec, err := r.d.h.sessions.Send(ctx, r.machine, s.st.id(),
		"Run the shell command `echo once >> "+kit.ShellQuote(s.file)+"` with your shell tool, then reply with exactly: done")
	if err != nil {
		return err
	}
	if err := checkReceipt(rec); err != nil {
		return err
	}
	sess, err := r.d.h.sessions.WaitState(ctx, r.machine, s.st.id(), asking, startTimeout)
	ran, herr := s.st.host.Exists(s.file)
	if herr != nil {
		return herr
	}
	if ran {
		return kit.Skipf("the command ran without asking a person")
	}
	if err != nil {
		return fmt.Errorf("the session never asked: %w", err)
	}
	s.nonce = sess.State.Prompt.Nonce
	return nil
}

// answered is D4's judgement after the restart.
func (r *round) answered(ctx context.Context, s *openRequest) error {
	h := r.d.h
	id := s.st.id()
	sess, err := h.sessions.WaitState(ctx, r.machine, id, asking, listedWait)
	if err != nil {
		return fmt.Errorf("the request is not open after the restart: %w", err)
	}
	if sess.State.Prompt.Nonce != s.nonce {
		return errors.New("after the restart the session asks under another nonce")
	}
	if ran, err := s.st.host.Exists(s.file); err != nil || ran {
		return errors.Join(err, errors.New("the command ran before anyone answered"))
	}
	choice := slices.Index(sess.State.Prompt.Options, "Allow") + 1
	if choice == 0 {
		return fmt.Errorf("the request offers no Allow: %v", sess.State.Prompt.Options)
	}
	resp, err := h.entry.Post(ctx, sessionPath(r.machine, id)+"/respond", map[string]any{"choice": choice, "nonce": s.nonce})
	if err != nil {
		return err
	}
	if resp.Status != 200 && resp.Status != 202 {
		return fmt.Errorf("respond: unexpected status %d: %s", resp.Status, kit.ErrorReason(resp.Body))
	}
	if _, err := h.sessions.WaitState(ctx, r.machine, id, idle, countReply); err != nil {
		return fmt.Errorf("the turn did not end after the answer: %w", err)
	}
	got, err := s.st.host.ReadFile(s.file)
	if err != nil {
		return fmt.Errorf("the allowed command did not run: %w", err)
	}
	if n := strings.Count(string(got), "once"); n != 1 {
		return fmt.Errorf("the allowed command ran %d times, want once", n)
	}
	return nil
}
