package acp

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/keeper"
	"github.com/futurelastic/muster/internal/logtext"
	"github.com/futurelastic/muster/internal/privfs"
	"github.com/futurelastic/muster/internal/sandbox"
)

// A session is one agent process under one keeper, with a folder of its own in
// the state directory: its home, the guard's copy, the receipt and the keeper's
// journal. Its record is written before any of them and goes last, so whatever
// moment the service stops at, the next start finds what is left and finishes it.

const recordVersion = 1

// record is what is kept of a session on disk. It holds no environment value.
type record struct {
	Version int `json:"version"`
	// ID is the agent's session id, and the session's. It is empty until the guard
	// is proved: a record without one is a create that never finished.
	ID string `json:"id,omitempty"`
	// Ending is set when a close has begun.
	Ending    bool                      `json:"ending,omitempty"`
	Cwd       string                    `json:"cwd"`
	Name      string                    `json:"name,omitempty"`
	StartedAt time.Time                 `json:"startedAt"`
	Mode      fleet.PermissionModeState `json:"mode,omitempty"`
	Server    *keeper.AgentInfo         `json:"server,omitempty"`
	// Closes is whether the agent said it takes a close of its session.
	Closes bool `json:"closes,omitempty"`
	// Run and Cursor belong together: a cursor counts in the journal of one keeper run.
	Run    string `json:"run,omitempty"`
	Cursor uint64 `json:"cursor,omitempty"`
}

// session is one session this driver holds.
type session struct {
	key string // names its record and its folder
	rec record

	// ending is held by the close that is under way.
	ending sync.Mutex

	mu    sync.Mutex
	gone  bool
	link  *link
	state fleet.SessionState
}

func (s *session) setState(st fleet.SessionState) {
	st.PermissionMode = s.rec.Mode
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state = st
}

func (d *Driver) ref(s *session) fleet.SessionRef {
	return fleet.SessionRef{Machine: d.machine, ID: s.rec.ID, Name: s.rec.Name}
}

func (d *Driver) describe(s *session) fleet.Session {
	started := s.rec.StartedAt
	s.mu.Lock()
	defer s.mu.Unlock()
	return fleet.Session{SessionRef: d.ref(s), Runtime: d.runtime, Cwd: fleet.AbsolutePath(s.rec.Cwd), StartedAt: &started, State: s.state}
}

func (d *Driver) announce(s *session, kind fleet.EventKind, payload any) {
	d.watchers.Publish(s.rec.ID, s.rec.Cwd, fleet.Event{Machine: d.machine, Kind: kind, Payload: payload})
}

func (d *Driver) announceState(s *session) {
	d.announce(s, fleet.EventSessionState, fleet.SessionStatePayload{Ref: d.ref(s), State: d.describe(s).State})
}

func (d *Driver) sessionDir(key string) string { return filepath.Join(d.records.Dir(), key) }

// bareCause is the innermost cause of err, without the path a file error carries.
func bareCause(err error) string {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err.Error()
	}
	return err.Error()
}

func idle(at time.Time) fleet.SessionState {
	at = at.UTC()
	return fleet.ObservedState(fleet.StatusIdle, "the session is open, its guard is proved, and no prompt runs", &at)
}

// watch watches a session's agent until it ends, the session is closed or the
// service stops. A connection to the keeper that breaks is made again.
func (d *Driver) watch(s *session) {
	defer d.wg.Done()
	dir := filepath.Join(d.sessionDir(s.key), keeperName)
	var told string
	for {
		s.mu.Lock()
		l, gone := s.link, s.gone
		s.mu.Unlock()
		if gone {
			return
		}
		if l != nil {
			select {
			case <-l.done:
			case <-d.ctx.Done():
				l.close() // the keeper and its agent go on without this service
				return
			}
			if e := l.ended(); e != nil {
				d.agentEnded(s, "its agent ended ("+exitText(e)+")")
				return
			}
			s.mu.Lock()
			gone = s.gone
			s.mu.Unlock()
			if gone {
				return // a close ended the link, and must be the only one to speak to the keeper
			}
		}
		state, exit, err := keeper.Inspect(dir)
		var next *link
		switch {
		case err != nil:
		case state != keeper.Alive:
			if exit != nil {
				d.agentEnded(s, "its agent ended ("+exitText(exit)+")")
			} else {
				d.agentEnded(s, "the process that kept its agent is gone; a close stops what may be left of the agent")
			}
			return
		default:
			ctx, cancel := context.WithTimeout(d.ctx, d.limits.start)
			next, err = reopenLink(ctx, dir, s.rec.Run, s.rec.Cursor)
			cancel()
		}
		if err != nil && told == "" {
			told = logtext.Text(bareCause(err), logMax)
			d.logf("%s: a session's agent cannot be reached and is tried again: %s", d.runtime, told)
		}
		s.mu.Lock()
		if s.gone { // closed meanwhile
			s.mu.Unlock()
			if next != nil {
				next.close()
			}
			return
		}
		s.link = next
		s.mu.Unlock()
		if next != nil {
			told = ""
			s.setState(idle(d.now()))
			d.announceState(s)
			continue
		}
		s.setState(fleet.UnknownState(fleet.ConfidenceObserved, "the session's agent cannot be reached; it is tried again"))
		select {
		case <-time.After(d.limits.relink):
		case <-d.ctx.Done():
			return
		}
	}
}

func (d *Driver) agentEnded(s *session, how string) {
	s.mu.Lock()
	gone := s.gone
	s.link = nil
	s.mu.Unlock()
	if gone {
		return
	}
	at := d.now().UTC()
	s.setState(fleet.ObservedState(fleet.StatusDead, how+"; this build cannot resume it (muster #893), so close the session", &at))
	d.announceState(s)
}

func (d *Driver) find(id string) *session {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.sessions[id]
}

// Close implements driver.Driver: the agent is asked to close its session where
// it declared that, and its process group is stopped. An agent that cannot be
// asked is closed the same way, and the answer says so (ADR 473).
func (d *Driver) Close(ctx context.Context, req fleet.Request, ref fleet.SessionRef) (fleet.Ack, error) {
	s := d.find(ref.ID)
	if s == nil {
		return fleet.Ack{}, d.noSession(ref)
	}
	s.ending.Lock()
	defer s.ending.Unlock()
	if d.find(ref.ID) != s {
		return fleet.Ack{}, d.noSession(ref) // another close was first
	}
	if want := req.Expect.StartedAt; want != nil && !s.rec.StartedAt.Equal(*want) {
		return fleet.Ack{}, fmt.Errorf("%w: id %q holds a session started at %s; the caller meant the one started at %s",
			fleet.ErrAmbiguousTarget, ref.ID, s.rec.StartedAt.Format(time.RFC3339Nano), want.Format(time.RFC3339Nano))
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return fleet.Ack{}, d.fail(fleet.ErrorUnreachable, true, "the service is stopping")
	}
	d.wg.Add(1)
	d.mu.Unlock()
	defer d.wg.Done()

	ending := s.rec
	ending.Ending = true
	if err := d.records.Save(s.key, ending); err != nil {
		return fleet.Ack{}, d.fail(fleet.ErrorUnreachable, true, "close: the session's record could not be written; nothing was stopped")
	}
	s.mu.Lock()
	s.gone = true
	l, status := s.link, s.state.Status
	s.link = nil
	s.mu.Unlock()
	note := d.askToClose(ctx, ending, l, status)
	if err := d.tearDown(s.key); err != nil {
		d.logf("%s: a session could not be ended, and is kept: %s", d.runtime, logtext.Text(bareCause(err), logMax))
		s.setState(fleet.UnknownState(fleet.ConfidenceObserved, "a close did not finish, and the session's agent may still run; close it again"))
		d.announceState(s)
		return fleet.Ack{}, d.fail(fleet.ErrorUnreachable, true, "close: not everything of the session could be stopped and removed; it is kept, close it again")
	}
	d.mu.Lock()
	delete(d.sessions, s.rec.ID)
	d.mu.Unlock()
	d.announce(s, fleet.EventSessionClosed, fleet.SessionStatePayload{Ref: d.ref(s),
		State: fleet.ObservedState(fleet.StatusDead, "the session was closed", nil)})
	return fleet.Ack{Accepted: true, Note: note}, nil
}

// askToClose asks a reachable agent to close its session, ends the link, and
// returns what the close's answer says of it.
func (d *Driver) askToClose(ctx context.Context, rec record, l *link, status fleet.Status) string {
	const unasked = "the agent could not be asked to close its session; it was stopped"
	if l == nil {
		if status == fleet.StatusDead {
			return ""
		}
		return unasked
	}
	defer l.close()
	switch {
	case l.ended() != nil || !rec.Closes:
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, d.limits.closeAsk)
	defer cancel()
	if err := l.call(ctx, "session/close", map[string]string{"sessionId": rec.ID}, nil); err != nil {
		return unasked
	}
	return ""
}

// tearDown ends everything a session has: its agent and keeper, its folder and
// its record, in that order. It is the same for a close, a refused create and
// what an earlier run of the service left. An error means the agent is not
// confirmed stopped, and then everything is kept.
func (d *Driver) tearDown(key string) error {
	dir := d.sessionDir(key)
	kd := filepath.Join(dir, keeperName)
	if err := keeper.End(kd, keeper.SocketPath(d.stateDir, kd), sandbox.Launcher()); err != nil {
		return err
	}
	if err := privfs.RemoveAll(dir); err != nil {
		return err
	}
	if err := os.Remove(dir + ".json"); err != nil && !errors.Is(err, os.ErrNotExist) {
		d.logf("%s: the record of a closed session could not be removed: %s", d.runtime, logtext.Text(bareCause(err), logMax))
	}
	return nil
}

// isKey reports whether s names a session's record, as this driver makes them.
func isKey(s string) bool {
	b, err := hex.DecodeString(s)
	return err == nil && len(b) == 16
}

// takeOver takes over what an earlier run of the service left: its sessions,
// whose keepers went on, and whatever a create or a close did not finish.
func (d *Driver) takeOver() error {
	entries, err := os.ReadDir(d.records.Dir())
	if err != nil {
		return err
	}
	var unfinished []string
	for _, e := range entries {
		key, isRecord := strings.CutSuffix(e.Name(), ".json")
		if !isRecord || !isKey(key) {
			continue
		}
		var rec record
		if _, err := d.records.Load(key, &rec); err != nil || rec.Version != recordVersion {
			d.logf("%s: the record %s of a session cannot be read; the session is left as it is", d.runtime, key)
			continue
		}
		if rec.ID == "" || rec.Ending {
			unfinished = append(unfinished, key)
			continue
		}
		s := &session{key: key, rec: rec}
		s.setState(fleet.UnknownState(fleet.ConfidenceObserved, "the service has started and has not reached the session's agent yet"))
		d.sessions[rec.ID] = s
		d.wg.Add(1)
		go d.watch(s)
	}
	if len(unfinished) == 0 {
		return nil
	}
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		for _, key := range unfinished {
			if d.ctx.Err() != nil {
				return
			}
			if err := d.tearDown(key); err != nil {
				d.logf("%s: what an unfinished session left could not be ended; the next start tries again: %s",
					d.runtime, logtext.Text(bareCause(err), logMax))
			}
		}
	}()
	return nil
}

// Holds implements driver.RecordHolder.
func (d *Driver) Holds(id string) bool { return d.find(id) != nil }

// State implements driver.Driver, from what this driver last saw.
func (d *Driver) State(_ context.Context, _ fleet.Request, ref fleet.SessionRef) (fleet.SessionState, error) {
	s := d.find(ref.ID)
	if s == nil {
		return fleet.SessionState{}, d.noSession(ref)
	}
	return d.describe(s).State, nil
}

// List implements driver.Driver. No agent is asked.
func (d *Driver) List(_ context.Context, _ fleet.Request, f driver.ListFilter) (fleet.Collection[fleet.Session], error) {
	d.mu.Lock()
	all := make([]*session, 0, len(d.sessions))
	for _, s := range d.sessions {
		all = append(all, s)
	}
	d.mu.Unlock()
	out := []fleet.Session{}
	for _, s := range all {
		got := d.describe(s)
		if (f.ID != "" && f.ID != got.ID) || (f.Status != "" && f.Status != got.State.Status) || f.Agent != "" ||
			!strings.HasPrefix(string(got.Cwd), f.CwdPrefix) {
			continue
		}
		out = append(out, got)
	}
	slices.SortFunc(out, func(a, b fleet.Session) int { return a.StartedAt.Compare(*b.StartedAt) })
	n := len(out)
	return fleet.NewCollection(out, []fleet.SourceStatus{{Machine: d.machine, Status: fleet.SourceOK, Count: &n, ObservedAt: d.now().UTC()}})
}
