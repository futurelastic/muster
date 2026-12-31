package codex

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/keeper"
	"github.com/futurelastic/muster/internal/logtext"
	"github.com/futurelastic/muster/internal/sandbox"
)

// Starting a session again whose server has ended (ADR 901 §§ 2, 7): on the seat it
// holds, with its conversation, through the same start and the same gate as a new one.
// The turn that was cut is reported as interrupted, and nothing is sent again.
//
// The order is what keeps it safe. What the old server left is stopped, and the answer is
// on disk, before anything else is done. A seat that was not shown clear is never written
// into again: a process of the session could lead the service's own write out of it. The
// session then goes to another seat (moveseat.go).
//
// One goroutine per session does all of it, the one that watches its server. A close ends
// a try and waits for it.

// final is why a session can never be started again. Any other error may pass.
type final string

// needsServer is why a resume waits: a tool server the definition named is not
// configured or no longer applies. It is tried again once the operator restores it.
type needsServer string

func (e needsServer) Error() string { return string(e) }

func (e final) Error() string { return string(e) }

// waitsFor is what a session waits for before it is tried again.
type waitsFor int

const (
	aWhile  waitsFor = iota // the next of limits.again
	aMoment                 // a close was in the way
	aSeat                   // a free seat of its account
	itsEnv                  // its caller, with the environment (Revive)
	aBoot                   // the machine to start again
	nothing                 // it is dead
	theEnd                  // the service stops
)

// setback is why a session was not started again, as the end of a sentence for a person.
type setback struct {
	why string
	on  waitsFor
}

// cut is the end of the service at a step, in a test: nothing is cleaned up after it.
type cut struct{ error }

func (d *Driver) at(step string) error {
	if d.fault == nil {
		return nil
	}
	if err := d.fault(step); err != nil {
		return cut{err}
	}
	return nil
}

func (s *session) wake() {
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

// kickAll wakes every session's goroutine: a seat has become free.
func (d *Driver) kickAll() {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, s := range d.sessions {
		s.wake()
	}
}

// closing is held by a close from before it waits for the session: it ends the try that is
// under way and lets no other begin.
func (s *session) closing() (done func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closes++
	if s.cancel != nil {
		s.cancel()
	}
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.closes--
	}
}

// bringBack starts the session's server again, as often as it takes. how is what became of
// the last one. It answers false when there is nothing left to look after.
func (d *Driver) bringBack(s *session, how string) bool {
	s.mu.Lock()
	l, gone := s.link, s.gone
	s.link, s.live, s.told, s.down = nil, false, false, true
	var back *setback
	if !s.upAt.IsZero() && time.Since(s.upAt) < d.limits.steady {
		back = &setback{why: "it had only just been started again"}
		s.failed++
	} else {
		s.failed = 0
	}
	s.mu.Unlock()
	if l != nil {
		l.close()
	}
	if gone {
		return false
	}
	// The first is announced whatever it is: nothing has said yet that the server ended.
	first := true
	if back == nil {
		d.say(s, fleet.UnknownState(fleet.ConfidenceObserved, how+"; it is started again"), first)
		first = false
	}
	for {
		if back != nil {
			st := fleet.UnknownState(fleet.ConfidenceObserved, how+"; "+back.why)
			if back.on == nothing {
				at := d.now().UTC()
				st = fleet.ObservedState(fleet.StatusDead, how+"; "+back.why+". Close the session", &at)
			}
			d.say(s, st, first)
			first = false
		}
		s.mu.Lock()
		close(s.changed) // for a caller that waits for a try (Revive)
		s.changed = make(chan struct{})
		s.mu.Unlock()
		if back != nil && !d.pause(s, back.on) {
			return false
		}
		back = d.startAgain(s)
		s.mu.Lock()
		if back == nil {
			s.upAt = time.Now()
			close(s.changed)
			s.changed = make(chan struct{})
			s.mu.Unlock()
			d.announceState(s)
			d.wantLimits(s.account)
			return true
		}
		if back.on == aWhile {
			s.failed++
		}
		s.mu.Unlock()
		if d.ctx.Err() == nil && back.on != aMoment {
			d.logf("codex: a session's server was not started again: %s", logtext.Text(back.why, logMax))
		}
	}
}

// say sets the state of a session without a server, and announces it if it is another one
// or always is set.
func (d *Driver) say(s *session, st fleet.SessionState, always bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	before := d.current(s)
	s.state, s.live = st, false
	if !s.gone && (always || d.current(s).MateriallyDiffers(before)) {
		d.announceNow(s)
	}
}

// pause waits until the session is to be tried again. It answers false when that is never.
func (d *Driver) pause(s *session, on waitsFor) bool {
	var due <-chan time.Time
	s.mu.Lock()
	failed := s.failed
	s.mu.Unlock()
	// A sign-in that is not there is asked for again after the ordinary waits, also when a
	// seat is free. Only one that becomes free now ends the wait.
	early := on == aSeat || on == aWhile && !d.canMove(s)
	after := func(n int) <-chan time.Time {
		return time.After(d.limits.again[min(max(n, 0), len(d.limits.again)-1)])
	}
	switch on {
	case nothing, theEnd:
		return false
	case aWhile:
		due = after(failed - 1)
	case aMoment:
		due = time.After(d.limits.relink)
	case aSeat: // the register wakes it; the clock is for what the register cannot see
		due = after(len(d.limits.again))
	}
	for {
		s.mu.Lock()
		gone, hurry := s.gone, s.hurry
		s.mu.Unlock()
		switch {
		case gone:
			return false
		case hurry, early && d.canMove(s):
			return true
		}
		select {
		case <-due:
			return true
		case <-s.kick:
		case <-d.ctx.Done():
			return false
		}
	}
}

// canMove reports whether the session, for what is known of its seat, would be given
// another one now.
func (d *Driver) canMove(s *session) bool {
	doc := d.seats.view()
	row := doc.seat(doc.heldBy(s.key))
	s.mu.Lock()
	lost := s.lost
	s.mu.Unlock()
	if row == nil || !lost && row.Tree != treeKept {
		return false
	}
	to, _, err := d.another(s, *row, lost)
	return err == nil && to != ""
}

// startAgain is one try. nil is a session that runs and whose guard has proved itself.
func (d *Driver) startAgain(s *session) (back *setback) {
	var needs needsServer
	s.mu.Lock()
	restored := s.restored
	s.mu.Unlock()
	if restored { // a start of the service finds many at once
		select {
		case d.starting <- struct{}{}:
			defer func() { <-d.starting }()
		case <-d.ctx.Done():
			return &setback{why: "the service is stopping", on: theEnd}
		}
	}
	s.ending.Lock()
	defer s.ending.Unlock()
	ctx, cancel := context.WithCancel(d.ctx)
	defer cancel()
	s.mu.Lock()
	if s.gone || s.closes > 0 {
		s.mu.Unlock()
		return &setback{why: "it is being closed", on: aMoment}
	}
	s.cancel, s.hurry, s.proving = cancel, false, true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if back == nil || back.on != aMoment {
			s.tries++
			s.tried = back
		}
	}()

	err := keeper.ErrHeld
	// A keeper that was started earlier and came first is ended by the next round.
	for round := 0; round < 5 && errors.Is(err, keeper.ErrHeld); round++ {
		err = d.once(ctx, s)
	}
	s.mu.Lock()
	l := s.link
	s.cancel, s.proving = nil, false
	if err == nil {
		s.lost, s.wanted, s.restored, s.down = false, false, false, false
		s.mu.Unlock()
		return nil
	}
	s.link, s.live, s.told = nil, false, false
	closing := s.closes > 0
	s.mu.Unlock()
	if l != nil {
		l.close()
	}
	var refused *gateError
	var waits *setback
	var why final
	var stopped cut
	switch {
	case errors.As(err, &stopped):
		return &setback{why: "the service is stopping", on: theEnd}
	case closing:
		return &setback{why: "it is being closed", on: aMoment}
	case errors.As(err, &waits):
		return waits
	}
	// Nothing goes on running that has not passed: the next try can be long away.
	if _, held, serr := d.stopFor(s); serr == nil {
		_ = held.Release()
	}
	switch {
	case errors.As(err, &why):
		return &setback{why: "it cannot be started again: " + string(why), on: nothing}
	case errors.As(err, &needs):
		return &setback{why: string(needs), on: aWhile}
	case errors.As(err, &refused) && refused.lost:
		s.mu.Lock()
		s.lost = true
		s.mu.Unlock()
		// Asked for again after the ordinary waits, and maybe on another seat: the answer
		// can be wrong.
		doc := d.seats.view()
		if row := doc.seat(doc.heldBy(s.key)); row != nil {
			if to, none, err := d.another(s, *row, true); err == nil && to == "" {
				return &setback{why: none.why}
			}
		}
		return &setback{why: "its signed-in home has lost its sign-in; it is tried again later, and can go to another one of the same account"}
	}
	return &setback{why: "it could not be started again and is tried again later: " + whyNot(err)}
}

func (b *setback) Error() string { return b.why }

const (
	noSeatLost = "its signed-in home has lost its sign-in and no other one of the same account is free: " +
		"it goes on once the account is signed in once more, or another session on it is closed"
	noSeatLostAgain = "its signed-in home has lost its sign-in, and it has been given another one for that already: " +
		"it gets the next one once the account is signed in once more"
	noSeatKept = "it was not shown that all its last server started has ended, so its signed-in home is not used again until this machine starts again, " +
		"and no other one of the same account is free: it goes on once one is"
	noSeatAgain = "it was not shown that all its last server started has ended, so its signed-in home is not used again until this machine starts again. " +
		"It has been given another one for that already since this machine started, and gets no more: it goes on when this machine has started again"
	// The same where the system can be asked again (macOS).
	noSeatYet = "it is not shown yet that all its last server started has ended, so its signed-in home is not used, " +
		"and no other one of the same account can be given to it now: it is looked at again later"
)

// whyNot is an error as the end of a sentence. The refusals it shares with a create name
// what they refuse.
func whyNot(err error) string {
	var fe *fleet.Error
	if errors.As(err, &fe) {
		return strings.TrimPrefix(fe.Message, "create: ")
	}
	var refused *gateError
	if errors.As(err, &refused) {
		return refused.text
	}
	return logtext.Text(bareCause(err), logMax)
}

// once is a try from its first step to the gate. keeper.ErrHeld means that another keeper
// of the session came first, and that everything is to be done anew.
func (d *Driver) once(ctx context.Context, s *session) error {
	rec := s.record()
	if rec.Start == nil {
		return final("an earlier build made the session and did not record what it was started with")
	}
	// 1. Stop, and write what became of it. The next keeper writes over the only other
	// place that says so.
	clear, held, err := d.stopFor(s)
	if err != nil {
		return err
	}
	defer held.Release()
	if err := d.at("stopped"); err != nil {
		return err
	}
	// 2. Judge again what the create was allowed.
	s.mu.Lock()
	env, lost := s.env, s.lost
	s.mu.Unlock()
	if len(rec.Start.EnvNames) > 0 && env == nil {
		return &setback{on: itsEnv, why: "it needs re-creation: it was created with environment of its caller, which this service does not keep over a restart. " +
			"Revive it with the same variables, or close it"}
	}
	a, err := d.admitAgain(s.key, rec, env)
	if err != nil {
		return err
	}
	// 3. Take its conversation out of the seat, for this seat or for the next one.
	doc := d.seats.view()
	seat := *doc.seat(doc.heldBy(s.key)) // stopFor has found it
	moved := false
	if lost || !clear {
		if seat, moved, err = d.moveSeat(ctx, s, seat, lost, clear); err != nil {
			return err
		}
	}
	if !moved {
		if err := d.takeRollout(ctx, s, seat.ID, seat.ID); err != nil {
			return err
		}
	}
	if err := d.at("conversation taken"); err != nil {
		return err
	}
	if err := d.dropRollouts(s.key, seat.ID); err != nil {
		return err
	}
	// 4. The start of every session, and its gate.
	return d.start(ctx, s, seat, a, opening{again: true, held: held, token: d.credentials.PathFor(DefaultRuntime, rec.ID)})
}

// stopFor ends what is left of the session's last server and writes down in the register
// whether nothing of it still runs. Until the caller releases held, no keeper can start.
func (d *Driver) stopFor(s *session) (clear bool, held *keeper.Held, err error) {
	keeperDir := filepath.Join(d.sessionDir(s.key), keeperName)
	end := d.enderOf(s.key, s.record())
	if err := end.try(func() (err error) {
		held, err = keeper.Hold(keeperDir, keeper.SocketPath(d.stateDir, keeperDir), sandbox.Launcher())
		return err
	}); err != nil {
		return false, nil, fmt.Errorf("its last server could not be confirmed stopped: %w", err)
	}
	repairModes(d.stateDir, s.key)
	doc := d.seats.view()
	seat := doc.seat(doc.heldBy(s.key))
	if seat == nil {
		return false, nil, errors.Join(final("it holds no signed-in home any more"), held.Release())
	}
	clear, err = d.judgeSeat(s.key, *seat, keeperDir)
	if err != nil {
		return false, nil, errors.Join(err, held.Release())
	}
	s.mu.Lock()
	look := !clear && s.searched != seat.ID
	if look {
		s.searched = seat.ID
	}
	s.mu.Unlock()
	if look {
		d.stopWhatIsFound(seat.ID, seat.Label)
	}
	return clear, held, nil
}

// admitAgain is admit for a session that has been: what a create is refused for by this
// host, the package, the guard, the environment and the folders is judged once more, by
// the rules of today.
func (d *Driver) admitAgain(key string, rec record, env map[string]string) (admission, error) {
	a := admission{mode: string(rec.Mode)}
	sup, err := d.mustConfine()
	if err != nil {
		return a, err
	}
	a.mechanism = sup.Mechanism
	if f := d.candidate.checkPackage(d.pkg); f != nil {
		return a, d.unusable(f.Problem)
	}
	if why := CheckGuard(d.guard); why != "" {
		return a, d.unusable(why)
	}
	if policies[a.mode] == "" {
		return a, final("its permission mode is not one this build has")
	}
	spec := fleet.SessionSpec{Cwd: fleet.AbsolutePath(rec.Cwd), Marker: rec.Start.Marker, PermissionMode: a.mode, Env: env}
	if rec.Start.Agent != "" { // what the machine adds can be for this agent only
		spec.AgentSpec = &fleet.AgentSpec{Name: rec.Start.Agent, McpServers: slices.Clone(rec.Start.McpServers)}
	}
	if a.env, err = d.callerEnv(spec); err != nil {
		return a, err
	}
	if a.developer, err = d.keptContext(key, rec.Start); err != nil {
		return a, err
	}
	a.grants, err = d.savedGrants(rec.Start, sup)
	if err != nil {
		return a, err
	}
	a.servers, err = d.selectToolServers(spec, a.env, a.mode, a.grants)
	if err != nil && len(rec.Start.McpServers) > 0 {
		return a, needsServer("a tool server its definition named is not configured for it any more: " + whyNot(err) +
			". It goes on when the operator restores it")
	}
	return a, err
}

// keptContext is the developer instructions the session was created with, from the copy in
// its folder.
func (d *Driver) keptContext(key string, start *startRecord) (string, error) {
	if start.ContextRef == "" {
		return "", nil
	}
	const gone = final("the text it was created with (contextRef, agentSpec, instructions) is gone or has been changed")
	f, err := os.Open(filepath.Join(d.sessionDir(key), contextName))
	if errors.Is(err, fs.ErrNotExist) {
		return "", gone
	}
	if err != nil {
		return "", err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, keptMaxBytes+1))
	if err != nil {
		return "", err
	}
	if sum := sha256.Sum256(raw); hex.EncodeToString(sum[:]) != start.ContextDigest {
		return "", gone
	}
	return string(raw), nil
}

// another is the one rule for giving the session another seat of its account than old,
// which has lost its sign-in or was not shown clear: it returns the seat, or why there is
// none now. Whoever asks, and whoever waits, asks here.
func (d *Driver) another(s *session, old seatRecord, lost bool) (to string, none *setback, err error) {
	if kept := old.Tree == treeKept; kept {
		if none = (&setback{why: noSeatKept, on: aSeat}); old.Label != "" {
			none.why = noSeatYet
		}
		off, err := d.seats.movedOff(s.key)
		if err != nil {
			return "", nil, err
		}
		if off && old.Label == "" {
			none = &setback{why: noSeatAgain, on: aBoot}
		}
		if off {
			return "", none, nil
		}
	}
	if lost {
		none = &setback{why: noSeatLost, on: aSeat}
		if doc := d.seats.view(); s.record().LostMove.spent(&doc, old) {
			none.why = noSeatLostAgain
			return "", none, nil
		}
	}
	return d.seats.spare(old.Account), none, nil
}

// moveSeat gives the session another seat of its account, with its conversation, and
// returns it (moveseat.go). A session on a seat that is clear and has lost its sign-in,
// and that gets no other one, stays there: its server is asked again.
func (d *Driver) moveSeat(ctx context.Context, s *session, old seatRecord, lost, clear bool) (seat seatRecord, moved bool, err error) {
	defer d.keepSeats()()
	to, none, err := d.another(s, old, lost)
	if err != nil {
		return old, false, err
	}
	stay := func() (seatRecord, bool, error) {
		if clear {
			return old, false, nil
		}
		return old, false, none
	}
	if to == "" {
		return stay()
	}
	if err := d.takeRollout(ctx, s, old.ID, to); err != nil {
		return old, false, err
	}
	if err := d.at("copied for the next seat"); err != nil {
		return old, false, err
	}
	if lost {
		doc := d.seats.view()
		if err := d.change(s, false, func(r *record) { r.LostMove = &lostMove{From: old.ID, Seats: seatsOf(&doc, old.Account)} }); err != nil {
			return old, false, d.storeFailed(err)
		}
		if err := d.at("move counted"); err != nil {
			return old, false, err
		}
	}
	if err := d.seats.move(s.key, old.ID, to, lost); errors.Is(err, errNoSpareSeat) {
		return stay()
	} else if err != nil {
		return old, false, err
	}
	s.mu.Lock()
	s.lost = false
	s.mu.Unlock()
	d.logf("codex: a session goes on in signed-in home %s, of the same account as %s, which it left", to, old.ID)
	if err := d.at("moved"); err != nil {
		return old, false, err
	}
	doc := d.seats.view()
	return *doc.seat(to), true, nil
}

// lookForSignIn asks the server once after each turn that was refused for the sign-in
// whether the seat still has one. It answers false when that is to be asked again.
func (d *Driver) lookForSignIn(s *session, l *link) bool {
	s.mu.Lock()
	if !s.view.unauthorized() {
		s.lost, s.askedFor = false, ""
	}
	due := s.view.unauthorized() && s.view.Turn == "" && s.askedFor != s.view.Last.ID
	s.mu.Unlock()
	if !due {
		return true
	}
	_, answered := d.askSignIn(s, l)
	return answered
}

// canLeave reports whether the session, whose seat has lost its sign-in, can go on in
// another one now. Until then its server is left alone.
func (d *Driver) canLeave(s *session) bool {
	s.mu.Lock()
	// Another server would end a sub-agent that still works, so it is waited for too.
	_, subs := s.view.subsAtWork()
	rec, lost := s.rec, s.lost && s.live && s.view.Turn == "" && subs == 0 && !s.view.unlisted && !s.interrupting && !s.gone
	s.mu.Unlock()
	return lost && rec.Start != nil && rolloutPath(rec.Start.Rollout, rec.ID) == nil && d.canMove(s)
}
