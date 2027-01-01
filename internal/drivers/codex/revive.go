package codex

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// A session that was created with environment of its caller is not started again by a
// restart of the service, because the values are kept in memory only (muster #282). Its
// caller brings them again (muster #427). They must have exactly the names the create
// had: with fewer it is another session, and so it is with more.

// NeedingRecreation implements driver.RecreationReporter.
func (d *Driver) NeedingRecreation() (left, waiting int) {
	d.mu.Lock()
	all := slices.Collect(maps.Values(d.sessions))
	d.mu.Unlock()
	for _, s := range all {
		s.mu.Lock()
		if s.wanted && s.env == nil && !s.gone && s.state.Status != fleet.StatusDead {
			waiting++
		}
		s.mu.Unlock()
	}
	return d.left, waiting
}

// Revive implements driver.Reviver.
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
	// A try that is under way ends first: the session may run after it, and a session that
	// the service has just found may only then be known to wait for its environment.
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
	gone, runs, dead := s.gone, !s.down && !s.wanted, s.down && s.state.Status == fleet.StatusDead
	s.mu.Unlock()
	switch {
	case gone:
		return fleet.Session{}, d.noSession(ref)
	case rec.Start == nil || len(rec.Start.EnvNames) == 0:
		return no(fleet.ErrorConflict, fleet.ReasonNotRevivable, "the session was not created with environment of its caller, so none is missing")
	case dead:
		return no(fleet.ErrorConflict, fleet.ReasonNotRevivable, "the session cannot be started again; its state says why")
	case runs:
		return no(fleet.ErrorConflict, fleet.ReasonNotRevivable, "the session has its server; there is nothing to bring back")
	}
	if err := sameNames(rec.Start.EnvNames, spec.Env); err != nil {
		return no(fleet.ErrorInvalid, "", "%s", err.Error())
	}
	switch {
	case spec.ContextRef != "" && (rec.Start.ContextRef == "" || rec.Start.ContextRef == definitionOnly || rec.Start.ContextRef == instructionsOnly):
		return no(fleet.ErrorInvalid, "", "contextRef is set but this session was created without one")
	case spec.ContextRef != "" && string(spec.ContextRef) != rec.Start.ContextRef:
		return no(fleet.ErrorInvalid, "", "contextRef does not name the file this session was created with")
	case string(rec.Mode) != string(fleet.PermissionModeDefault) && !spec.MayBypass:
		return no(fleet.ErrorUnauthorized, "", "this session was created pre-approved (permissionMode %s), which a caller needs the send grant to start",
			strconv.Quote(string(rec.Mode)))
	}

	s.mu.Lock()
	s.env, s.hurry = maps.Clone(spec.Env), true
	tries := s.tries
	s.mu.Unlock()
	release()
	s.wake()
	for {
		s.mu.Lock()
		gone, done, tried, more := s.gone, s.tries > tries, s.tried, s.changed
		s.mu.Unlock()
		switch {
		case gone:
			return fleet.Session{}, d.noSession(ref)
		case done && tried == nil:
			d.logf("codex: a session was started again with its caller's environment (%d variables)", len(spec.Env))
			return d.describe(s), nil
		case done && tried.on == nothing:
			return no(fleet.ErrorConflict, fleet.ReasonNotRevivable, "%s", tried.why)
		case done:
			return fleet.Session{}, d.fail(fleet.ErrorUnreachable, true, "revive: "+tried.why)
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

// sameNames refuses an environment whose names are not exactly the recorded ones. It
// speaks of names and never of values.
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
