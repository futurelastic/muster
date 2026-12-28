package opencode

// Messages that wait for a session's next turn (muster #749,
// docs/adr/749-a-waiting-message-joins-the-next-turn.md): this driver's half.
//
// The runtime can record a user message without starting a turn (`noReply` on
// 1.x, `resume: false` on 2.x). Such a message posted while the session is idle
// would be readable at once, and nobody could take it back, so nothing is posted
// then: it waits in the session's spool, and is posted
//
//   - just before a prompt this driver sends, so the turn that prompt starts
//     reads it, and
//   - as soon as the session is seen busy with a turn something else started.
//
// Neither post can start a turn, so a turn that ends under a post only means the
// message is read by the one after.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/nextturn"
)

const (
	// nextTurnDirName is where the per-session spools live, beside the session
	// records.
	nextTurnDirName = "nextturn"
	// nextTurnLook is how often a session with a message waiting is looked at,
	// for a turn its event stream did not report.
	nextTurnLook = 2 * time.Second
)

var _ driver.NextTurnDeliverer = (*Driver)(nil)

func (d *Driver) nextTurnRoot() string {
	if d.stateDir == "" {
		return ""
	}
	return filepath.Join(stateBase(d.stateDir), nextTurnDirName)
}

func (d *Driver) nextTurnSpool(id string) (nextturn.Spool, bool) {
	root := d.nextTurnRoot()
	// The id is the runtime's own; escaped, it cannot name anything but one
	// directory under the root.
	name := url.PathEscape(id)
	if root == "" || name == "" || name == "." || name == ".." {
		return nextturn.Spool{}, false
	}
	return nextturn.Spool{Dir: filepath.Join(root, name)}, true
}

// dropNextTurn removes a session's spool once nothing is kept in it. One that
// still holds a message stays for the service to read what became of it, and goes
// when the service has finished with the last one (ForgetNextTurn).
func (d *Driver) dropNextTurn(id string) {
	if s, ok := d.nextTurnSpool(id); ok && !s.Holds() {
		_ = os.RemoveAll(s.Dir)
	}
}

// NextTurnCheck implements driver.NextTurnDeliverer. The runtime never uses a
// session id twice, so a target names no run.
func (d *Driver) NextTurnCheck(_ context.Context, ref fleet.SessionRef) (driver.NextTurnTarget, string, error) {
	var target driver.NextTurnTarget
	if d.nextTurnRoot() == "" {
		return target, "this service keeps no state directory for this runtime, so it cannot keep a message waiting for a next turn", nil
	}
	k, ok := d.wasSeen(ref.ID)
	if !ok {
		return target, "", fmt.Errorf("%w: %q", fleet.ErrNoSuchSession, ref.ID)
	}
	if err := d.requireLive(k); err != nil {
		return target, "", err
	}
	return target, "", nil
}

// NextTurnPoll implements driver.NextTurnDeliverer.
func (d *Driver) NextTurnPoll(_ context.Context, ref fleet.SessionRef, _ string) ([]driver.NextTurnResult, error) {
	var out []driver.NextTurnResult
	if s, ok := d.nextTurnSpool(ref.ID); ok {
		for _, r := range s.Results() {
			out = append(out, driver.NextTurnResult{ID: r.ID, Outcome: r.Outcome, Reason: r.Reason})
		}
	}
	if _, ok := d.wasSeen(ref.ID); !ok {
		return out, fmt.Errorf("%w: %q", fleet.ErrNoSuchSession, ref.ID)
	}
	return out, nil
}

// StageNextTurn implements driver.NextTurnDeliverer.
func (d *Driver) StageNextTurn(_ context.Context, ref fleet.SessionRef, msg driver.NextTurnMessage) error {
	s, ok := d.nextTurnSpool(ref.ID)
	if !ok {
		return &fleet.Error{Kind: fleet.ErrorUnsupported, Machine: d.machine,
			Message: "this service can no longer keep a message waiting for this session"}
	}
	if err := s.Stage(nextturn.Message{ID: msg.ID, Seq: msg.Seq, Text: msg.Text,
		ExpiresAt: time.Time(msg.ExpiresAt), Delivery: msg.Delivery}); err != nil {
		return err
	}
	d.followNextTurn(ref.ID)
	return nil
}

// WithdrawNextTurn implements driver.NextTurnDeliverer.
func (d *Driver) WithdrawNextTurn(ref fleet.SessionRef, _, id string) bool {
	s, ok := d.nextTurnSpool(ref.ID)
	if !ok {
		return false
	}
	return s.Withdraw(id)
}

// ForgetNextTurn implements driver.NextTurnDeliverer.
func (d *Driver) ForgetNextTurn(ref fleet.SessionRef, _, id string) {
	s, ok := d.nextTurnSpool(ref.ID)
	if !ok {
		return
	}
	s.Forget(id)
	if _, seen := d.wasSeen(ref.ID); !seen {
		d.dropNextTurn(ref.ID)
	}
}

// postNextTurn writes what waits for session id into its record, oldest first,
// without starting a turn. The caller holds the session's lock, so no prompt and
// no close runs under it. It never fails the caller: what could not be written
// stays waiting.
func (d *Driver) postNextTurn(ctx context.Context, known knownSession, id string) {
	s, ok := d.nextTurnSpool(id)
	if !ok || s.Waiting() == 0 {
		return
	}
	msgs := s.Take(d.now(), nextturn.Taken{}, nil)
	// back returns everything from msgs[i] on, so a later message is never
	// written ahead of an earlier one.
	back := func(i int) {
		for _, m := range msgs[i:] {
			if err := s.Return(nextturn.Taken{Message: m}); err != nil {
				d.say("opencode: a waiting message of session %s could not be put back to wait: %v (#749)", id, err)
			}
		}
	}
	// muster #816: a panic leaves none of them taken for ever. The one being posted
	// is unknown if it may be on the wire; the rest go back to wait.
	at, probe, settled := 0, &sendProbe{}, false
	defer func() {
		if settled || at >= len(msgs) {
			return
		}
		if probe.mayHaveSent() {
			d.finishNextTurn(s, id, msgs[at].ID, fleet.OutcomeUnknown,
				"posting it panicked; the message may have arrived and is not sent again")
			at++
		}
		back(at)
	}()
	for i, m := range msgs {
		at, probe = i, &sendProbe{}
		pctx, cancel := d.bounded(ctx)
		link := d.linkMessage(id, m.Delivery, m.Text, true)
		err := d.sendQuietPrompt(withProbe(pctx, probe), known.srv, id, m.Text,
			known.specAgent, known.context, known.specEffort, link.Message)
		cancel()
		unwritten := err != nil && (isNotFound(err) || isRuntimeRefusal(err) || !probe.mayHaveSent())
		switch {
		case link.ID == "":
		case err == nil:
			link.Until = d.now()
			d.links.PutLink(link)
		case unwritten:
			d.links.RemoveLink(link.ID)
		}
		switch {
		case err == nil:
			d.finishNextTurn(s, id, m.ID, fleet.OutcomeQueued, "")
		case isRuntimeRefusal(err):
			// Refused for what it is: offering it again would be refused again.
			d.finishNextTurn(s, id, m.ID, fleet.OutcomeRefused, "the runtime refused the message: "+err.Error())
		case unwritten:
			settled = true
			back(i)
			return
		default:
			d.finishNextTurn(s, id, m.ID, fleet.OutcomeUnknown,
				"the runtime gave no answer; the message may have arrived and is not sent again")
			settled = true
			back(i + 1)
			return
		}
	}
	settled = true
}

func (d *Driver) finishNextTurn(s nextturn.Spool, session, id string, outcome fleet.Outcome, reason string) {
	if err := s.Finish(id, outcome, reason); err != nil {
		d.say("opencode: how a waiting message of session %s ended could not be recorded: %v (#749)", session, err)
	}
}

// followNextTurn makes sure something watches session id for a turn while a
// message waits for it.
func (d *Driver) followNextTurn(id string) {
	d.waitMu.Lock()
	defer d.waitMu.Unlock()
	if d.waitClosed {
		return
	}
	if _, ok := d.waitFollow[id]; ok {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	if d.waitFollow == nil {
		d.waitFollow = map[string]context.CancelFunc{}
	}
	d.waitFollow[id] = cancel
	d.waitWG.Add(1)
	go func() {
		defer d.waitWG.Done()
		defer func() {
			if p := recover(); p != nil {
				d.sayPanic("following a session for its next turn", p)
			}
			d.waitMu.Lock()
			delete(d.waitFollow, id)
			d.waitMu.Unlock()
			cancel()
		}()
		d.watchForTurn(ctx, id)
	}()
}

// watchForTurn runs until nothing waits for the session, or it is gone. It
// follows the server's event bus, so a turn is seen as it starts, and looks at
// the status now and then, for one the stream did not carry.
func (d *Driver) watchForTurn(ctx context.Context, id string) {
	busy := make(chan struct{}, 1)
	var sub *subscription
	var subSrv *server
	defer func() {
		if sub != nil {
			_ = sub.Close()
		}
	}()
	tick := time.NewTicker(nextTurnLook)
	defer tick.Stop()
	for {
		s, ok := d.nextTurnSpool(id)
		if !ok || s.Waiting() == 0 {
			return
		}
		k, ok := d.wasSeen(id)
		if !ok {
			return
		}
		// A parked, replaced or unlaunched session runs no turn; a prompt that
		// revives it takes what waits.
		if d.phaseOf(k.srv) == phaseRunning {
			if sub != nil && (subSrv != k.srv || sub.ctx.Err() != nil) {
				_ = sub.Close()
				sub = nil
			}
			if sub == nil {
				sub, subSrv = d.watchBus(ctx, k.srv, id, busy), k.srv
			}
			if d.seenBusy(ctx, k.srv, id) {
				d.handNextTurn(ctx, id)
			}
		}
		// A working event only brings the next look forward: the status is read
		// again, so a turn that has already ended is not written into.
		select {
		case <-ctx.Done():
			return
		case <-busy:
		case <-tick.C:
		}
	}
}

// watchBus follows srv's bus and signals busy when session id starts or goes on
// working. nil when the bus could not be joined; the next look tries again.
func (d *Driver) watchBus(ctx context.Context, srv *server, id string, busy chan<- struct{}) *subscription {
	sctx, cancel := context.WithCancel(ctx)
	s := &subscription{
		d: d, ctx: sctx, cancel: cancel,
		failed:   make(chan struct{}),
		attached: map[*server]*busTap{},
		watch: func(ev busEvent) {
			if eventSaysBusy(ev, id) {
				select {
				case busy <- struct{}{}:
				default:
				}
			}
		},
	}
	if err := s.attach(srv); err != nil {
		cancel()
		return nil
	}
	return s
}

func (d *Driver) seenBusy(ctx context.Context, srv *server, id string) bool {
	ctx, cancel := d.bounded(ctx)
	defer cancel()
	// Read, never taken from the cache: a stale "busy" would write into an idle
	// session.
	m, err := d.fetchStatus(ctx, srv)
	if err != nil {
		return false // unknown is not busy: nothing is written on a guess
	}
	st, ok := m[id]
	return ok && (st.Type == "busy" || st.Type == "retry")
}

// handNextTurn posts what waits for a session seen working.
func (d *Driver) handNextTurn(ctx context.Context, id string) {
	// Asked before liveFor, which would start a parked session: a message that
	// waits never starts anything.
	if k, ok := d.wasSeen(id); !ok || d.phaseOf(k.srv) != phaseRunning {
		return
	}
	k, unlock, err := d.liveFor(ctx, id)
	if err != nil {
		return
	}
	defer unlock()
	d.postNextTurn(ctx, k, id)
}

// eventSaysBusy is a status event naming session id as working. 2.x events are
// translated to the same shape before any follower sees them.
func eventSaysBusy(ev busEvent, id string) bool {
	if ev.Type != "session.status" {
		return false
	}
	var p busProps
	if json.Unmarshal(ev.Properties, &p) != nil || p.SessionID != id || p.Status == nil {
		return false
	}
	return p.Status.Type == "busy" || p.Status.Type == "retry"
}

// stopNextTurn ends every follower and waits for them.
func (d *Driver) stopNextTurn() {
	d.waitMu.Lock()
	d.waitClosed = true
	for _, cancel := range d.waitFollow {
		cancel()
	}
	for _, f := range d.stopFollows {
		f.end()
	}
	d.waitMu.Unlock()
	d.waitWG.Wait()
}
