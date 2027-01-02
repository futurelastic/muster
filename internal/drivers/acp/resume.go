package acp

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/keeper"
	"github.com/futurelastic/muster/internal/logtext"
	"github.com/futurelastic/muster/internal/sandbox"
	"github.com/futurelastic/muster/internal/sessionenv"
)

// A session's agent is replaced when it ended, or when it cannot be spoken to as
// it is (ADR 805 § 3): a new one is started, takes the session up with
// session/resume or session/load, and proves its guard again. The messages of the
// session are the agent's to keep. No prompt is ever sent a second time: a turn
// that was open is `interrupted`. A session whose agent cannot be started again
// is `dead`, and says why.

// The bounds of starting again are limits.retry, whose length is how many starts
// in a row are tried, and limits.steady: an agent that ends before that and
// finished no turn counts as one of them.

// park leaves a session without an agent until a caller does something about it.
// st is what the session is from then on.
func (d *Driver) park(s *session, st fleet.SessionState) {
	d.setState(s, st)
	s.mu.Lock()
	s.parked = true
	s.mu.Unlock()
}

func (d *Driver) dead(s *session, why string) {
	at := d.now().UTC()
	d.park(s, fleet.ObservedState(fleet.StatusDead, why, &at))
}

// lost ends what was open: the agent that would have finished it is gone.
func (v *view) lost(at time.Time) {
	v.end(&turnEnd{Outcome: "interrupted", Reason: reasonLost}, at)
	v.Asks, v.Loading, v.described = nil, 0, nil
}

// bringBack replaces the agent of a session. why is what happened to it. It
// returns with the new one up, or with the session saying why it has none.
func (d *Driver) bringBack(s *session, why string) {
	s.ending.Lock()
	s.mu.Lock()
	if s.gone || s.closing || d.ctx.Err() != nil {
		// A close is under way, and says what becomes of the session. If it does
		// not get as far as removing it, this is tried again.
		s.again = why
		s.mu.Unlock()
		s.ending.Unlock() // the close takes it
		select {
		case <-s.kick:
		case <-time.After(d.limits.relink):
		case <-d.ctx.Done():
		}
		return
	}
	defer s.ending.Unlock()
	// An agent that served is not one of the starts that failed in a row.
	if !s.upAt.IsZero() && (d.now().Sub(s.upAt) >= d.limits.steady || s.view.Answered > s.answered) {
		s.tries = 0
	}
	s.upAt = time.Time{}
	old := s.link
	before := d.current(s)
	at := d.now().UTC()
	s.view.lost(at)
	s.link, s.up, s.stuck, s.again = nil, false, "", ""
	s.state = fleet.ObservedState(fleet.StatusStarting, why+"; it is being started again", &at)
	if d.current(s).MateriallyDiffers(before) {
		d.announceNow(s)
	}
	s.moved()
	rec, env := s.rec, maps.Clone(s.env)
	s.mu.Unlock()
	if old != nil {
		old.close()
	}

	// Nothing of the agent of before runs on, whatever follows.
	if err := d.endAgent(s.key); err != nil {
		d.logf("%s: a session's agent could not be confirmed stopped, and is tried again: %s", d.runtime, logtext.Text(bareCause(err), logMax))
		d.setState(s, fleet.UnknownState(fleet.ConfidenceObserved, why+", and it could not be confirmed stopped; this is tried again"))
		select {
		case <-time.After(d.limits.relink):
		case <-s.kick:
		case <-d.ctx.Done():
		}
		s.mu.Lock()
		s.again = why
		s.mu.Unlock()
		return
	}
	s.reread() // the journal now holds how the agent ended
	switch {
	case rec.Start == nil:
		d.dead(s, why+", and the session was made by an earlier build, which did not record what it was started with")
		return
	case rec.Resume == "":
		d.dead(s, why+", and this agent cannot take a session up again")
		return
	case len(rec.Start.EnvNames) > 0 && env == nil:
		s.mu.Lock()
		s.wanted = true
		s.mu.Unlock()
		d.park(s, fleet.UnknownState(fleet.ConfidenceObserved, why+"; the session was created with environment of its caller, "+
			"which the service no longer has. Revive it with the same names, or close it"))
		return
	}

	happened, last := why, ""
	for {
		ctx, cancel := context.WithCancel(d.ctx)
		s.mu.Lock()
		tries, closing := s.tries, s.closing
		s.cancel = cancel
		s.mu.Unlock()
		if closing {
			cancel()
			return
		}
		if tries >= len(d.limits.retry) {
			cancel()
			if last != "" {
				last = "; the last start: " + last
			}
			d.dead(s, happened+"; it was started "+strconv.Itoa(tries)+" times in a row without serving, and is not started again"+last)
			return
		}
		select {
		case <-time.After(d.limits.retry[tries]):
		case <-ctx.Done():
			return // a close, or the service stops
		}
		s.mu.Lock()
		s.tries++
		s.mu.Unlock()
		err := d.restart(ctx, s, rec, env)
		cancel()
		s.mu.Lock()
		s.cancel = nil
		if s.gone || s.closing || d.ctx.Err() != nil {
			s.mu.Unlock()
			return
		}
		s.attempts++
		s.tried = err
		s.moved()
		s.mu.Unlock()
		if err == nil {
			return
		}
		s.reread() // what the failed start wrote is in the journal
		last = err.Error()
		d.logf("%s: a session's agent could not be started again: %s", d.runtime, logtext.Text(last, logMax))
		d.setState(s, fleet.ObservedState(fleet.StatusStarting, happened+"; it could not be started again ("+last+"), and is tried again", &at))
	}
}

// endAgent stops the agent and its keeper and keeps the journal.
func (d *Driver) endAgent(key string) error {
	kd := filepath.Join(d.sessionDir(key), keeperName)
	return keeper.End(kd, keeper.SocketPath(d.stateDir, kd), sandbox.Launcher())
}

// inOurWords is a refusal of a create's checks as one of a start again.
func inOurWords(err error) error {
	var fe *fleet.Error
	if errors.As(err, &fe) {
		return refusal("%s", strings.TrimPrefix(fe.Message, "create: "))
	}
	return refusal("the session cannot be started as it was")
}

// restart is one start of a session's agent again. Its error's text is the
// service's own.
func (d *Driver) restart(ctx context.Context, s *session, rec record, env map[string]string) (err error) {
	if _, why, refused := d.RuntimeRefusal(ctx); refused {
		return refusal("%s", why)
	}
	cwd, err := d.checkCwd(fleet.AbsolutePath(rec.Start.Cwd))
	if err != nil {
		return inOurWords(err)
	}
	// The folder too: a sessionEnv entry can leave a session out by it (#885).
	full, err := d.callerEnv(fleet.SessionSpec{Env: env, Name: rec.Name, Cwd: fleet.AbsolutePath(cwd)})
	if err != nil {
		return inOurWords(err)
	}
	confine, err := d.savedSandbox(ctx, rec.Start)
	if err != nil {
		return inOurWords(err)
	}
	if d.profile.harness {
		// Recorded sandbox/mode and approval/policy events in the session's own
		// log outrank the launch settings (muster #819).
		preApproved := string(rec.Mode) != string(fleet.PermissionModeDefault)
		if err := dshRecordedPermissions(d.sessionDir(s.key), cwd, rec.ID, preApproved); err != nil {
			return err
		}
	}
	path := d.credentials.PathFor(d.runtime, rec.ID)
	tool := d.toolFor(path)
	h, p, hidden, err := d.launch(s.key, admission{cwd: cwd, env: full, mode: string(rec.Mode), model: rec.Start.Model, confine: confine}, tool, path)
	if err != nil {
		var refused *startError
		if errors.As(err, &refused) {
			return refused
		}
		return refusal("the session's folders could not be written")
	}
	defer func() {
		if err == nil {
			return
		}
		s.unlink()
		if eerr := d.endAgent(s.key); eerr != nil {
			d.logf("%s: what a failed start left could not be confirmed stopped: %s", d.runtime, logtext.Text(bareCause(eerr), logMax))
		}
	}()

	outer := ctx
	ctx, cancel := context.WithTimeout(ctx, d.limits.start)
	defer cancel()
	l, err := d.join(ctx, s)
	if err != nil {
		return stepError(outer, nil, err, "it was started")
	}
	says, err := d.greet(ctx, l, hidden)
	if err != nil {
		return stepError(outer, l, err, "it was started")
	}
	method, known := resumeMethods[says.resume]
	if !known {
		return refusal("this agent cannot take a session up again")
	}
	if !says.http {
		tool = tool.without(messagingNoHTTP)
	}
	s.mu.Lock()
	s.view.Tool = tool.record.Name
	s.mu.Unlock()
	var got struct {
		ConfigOptions []configOption `json:"configOptions"`
	}
	if err := l.call(ctx, method, map[string]any{"sessionId": rec.ID, "cwd": cwd, "mcpServers": tool.servers()}, &got); err != nil {
		return stepError(outer, l, err, "the session was taken up again")
	}
	if err := d.proveGuard(ctx, p); err != nil {
		return stepError(outer, l, err, "its guard was looked for")
	}
	options, err := chooseModel(ctx, l, rec.ID, got.ConfigOptions, rec.Start.Model, hidden)
	if err != nil {
		return stepError(outer, l, err, "the model was chosen")
	}
	options, err = chooseEffort(ctx, l, rec.ID, options, rec.Start.Effort, hidden)
	if err != nil {
		return stepError(outer, l, err, "the effort level was chosen")
	}
	s.mu.Lock()
	seen := s.view.atRest()
	s.mu.Unlock()
	if err := d.change(s, false, func(r *record) {
		r.Server, r.Closes, r.Resume, r.Tool = h.Run.Agent, says.closes, says.resume, &tool.record
		r.Env, r.Offers, r.Sandbox = p.env, offeredBy(options), p.sandbox
		r.Run, r.Cursor, r.View = seen.Run, seen.Seq, seen
	}); err != nil {
		return refusal("the session's record could not be written")
	}
	s.mu.Lock()
	d.cameUp(s)
	s.mu.Unlock()
	d.probeSoon()
	return nil
}

// NeedingRecreation implements driver.RecreationReporter.
func (d *Driver) NeedingRecreation() (left, waiting int) {
	d.mu.Lock()
	all := slices.Collect(maps.Values(d.sessions))
	d.mu.Unlock()
	for _, s := range all {
		s.mu.Lock()
		if s.counted && s.wanted && s.env == nil && !s.gone && s.state.Status != fleet.StatusDead {
			waiting++
		}
		s.mu.Unlock()
	}
	return d.left, waiting
}

// Revive implements driver.Reviver: a caller brings again the environment a
// session was created with, which the service kept in memory only (muster #427).
func (d *Driver) Revive(ctx context.Context, req fleet.Request, ref fleet.SessionRef, spec driver.ReviveSpec) (fleet.Session, error) {
	no := func(kind fleet.ErrorKind, reason, format string, args ...any) (fleet.Session, error) {
		return fleet.Session{}, &fleet.Error{Kind: kind, Reason: reason, Machine: d.machine, Session: &ref, Message: "revive: " + fmt.Sprintf(format, args...)}
	}
	s := d.find(ref.ID)
	if s == nil {
		return fleet.Session{}, d.noSession(ref)
	}
	rec := s.record()
	if want := req.Expect.StartedAt; want != nil && !rec.StartedAt.Equal(*want) {
		return fleet.Session{}, fmt.Errorf("%w: id %q holds a session started at %s; the caller meant the one started at %s",
			fleet.ErrAmbiguousTarget, ref.ID, rec.StartedAt.Format(time.RFC3339Nano), want.Format(time.RFC3339Nano))
	}
	// A start that is under way ends first: a session that the service has just
	// found may only then be known to wait for its environment.
	for !s.ending.TryLock() {
		select {
		case <-time.After(10 * time.Millisecond):
		case <-ctx.Done():
			return fleet.Session{}, d.fail(fleet.ErrorUnreachable, true, "revive: the session is being started or closed; read its state")
		case <-d.ctx.Done():
			return fleet.Session{}, d.fail(fleet.ErrorUnreachable, true, "the service is stopping")
		}
	}
	held := true
	release := func() {
		if held {
			held = false
			s.ending.Unlock()
		}
	}
	defer release()
	s.mu.Lock()
	gone, wanted, dead := s.gone, s.wanted && s.env == nil, !s.up && s.state.Status == fleet.StatusDead
	s.mu.Unlock()
	switch {
	case gone:
		return fleet.Session{}, d.noSession(ref)
	case rec.Start == nil || len(rec.Start.EnvNames) == 0:
		return no(fleet.ErrorConflict, fleet.ReasonNotRevivable, "the session was not created with environment of its caller, so none is missing")
	case dead:
		return no(fleet.ErrorConflict, fleet.ReasonNotRevivable, "the session's agent is not started again; its state says why")
	case !wanted:
		return no(fleet.ErrorConflict, fleet.ReasonNotRevivable, "the session has its agent; there is nothing to bring back")
	case spec.ContextRef != "":
		return no(fleet.ErrorInvalid, "", "contextRef is set but this session was created without one")
	case rec.Mode != fleet.PermissionModeState(fleet.PermissionModeDefault) && !spec.MayBypass:
		return no(fleet.ErrorUnauthorized, "", "this session was created pre-approved (permissionMode %s), which a caller needs the send grant to start",
			strconv.Quote(string(rec.Mode)))
	}
	if err := sameNames(rec.Start.EnvNames, spec.Env); err != nil {
		return no(fleet.ErrorInvalid, "", "%s", err.Error())
	}
	if err := sessionenv.CheckEnv(spec.Env); err != nil {
		return no(fleet.ErrorInvalid, "", "%s", err.Error())
	}

	s.mu.Lock()
	s.env, s.wanted, s.parked, s.tries = maps.Clone(spec.Env), false, false, 0
	s.again = "the session had no agent since the service was restarted"
	attempts := s.attempts
	s.mu.Unlock()
	release() // the start takes it
	s.wake()
	return d.revived(ctx, s, ref, attempts, len(spec.Env))
}

// revived waits for the next start of the session's agent to end.
func (d *Driver) revived(ctx context.Context, s *session, ref fleet.SessionRef, attempts, variables int) (fleet.Session, error) {
	for {
		s.mu.Lock()
		gone, done, tried, more := s.gone, s.attempts > attempts, s.tried, s.changed
		s.mu.Unlock()
		switch {
		case gone:
			return fleet.Session{}, d.noSession(ref)
		case done && tried == nil:
			d.logf("%s: a session was started again with its caller's environment (%d variables)", d.runtime, variables)
			return d.describe(s), nil
		case done:
			return fleet.Session{}, d.fail(fleet.ErrorUnreachable, true, "revive: "+tried.Error()+"; read the session's state")
		}
		select {
		case <-more:
		case <-ctx.Done():
			return fleet.Session{}, d.fail(fleet.ErrorUnreachable, true, "revive: the session is still being started; read its state")
		case <-d.ctx.Done():
			return fleet.Session{}, d.fail(fleet.ErrorUnreachable, true, "the service is stopping")
		}
	}
}

// sameNames refuses an environment whose names are not exactly the recorded ones.
// It speaks of names and never of values.
func sameNames(recorded []string, env map[string]string) error {
	var missing, extra []string
	for _, n := range recorded {
		if _, there := env[n]; !there {
			missing = append(missing, n)
		}
	}
	for n := range env {
		if !slices.Contains(recorded, n) {
			extra = append(extra, n)
		}
	}
	if len(missing) == 0 && len(extra) == 0 {
		return nil
	}
	slices.Sort(extra)
	msg := "env must name exactly the variables the session was created with"
	if len(missing) > 0 {
		msg += "; missing: " + strings.Join(missing, ", ")
	}
	if len(extra) > 0 {
		msg += "; not in the create: " + strings.Join(extra, ", ")
	}
	return errors.New(msg)
}
