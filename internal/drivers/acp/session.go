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

// confinedRecordVersion is the version of a sandboxed session's record. A build
// that knows no sandbox leaves such a record alone, so it never starts that
// session's agent again unconfined.
const confinedRecordVersion = 2

func knownRecord(version int) bool {
	return version == recordVersion || version == confinedRecordVersion
}

// record is what is kept of a session on disk. It holds no environment value.
// Fields are only ever added: a record of an earlier build lacks the newer ones.
type record struct {
	Version int `json:"version"`
	// ID is the agent's session id, and the session's. It is empty until the guard
	// is proved: a record without one is a create that never finished. With one,
	// Run names a keeper run whose guard was proved.
	ID string `json:"id,omitempty"`
	// Ending is set when a close has begun.
	Ending    bool                      `json:"ending,omitempty"`
	Cwd       string                    `json:"cwd"`
	Name      string                    `json:"name,omitempty"`
	StartedAt time.Time                 `json:"startedAt"`
	Mode      fleet.PermissionModeState `json:"mode,omitempty"`
	Server    *keeper.AgentInfo         `json:"server,omitempty"`
	// Closes is whether the agent said it takes a close of its session, and Resume
	// how it takes one up again: "resume", "load" or "" for not at all.
	Closes bool   `json:"closes,omitempty"`
	Resume string `json:"resume,omitempty"`
	// Run and Cursor belong together: a cursor counts in the journal of one keeper run.
	Run    string `json:"run,omitempty"`
	Cursor uint64 `json:"cursor,omitempty"`
	// View is what the journal said up to the cursor, saved when nothing was open.
	// Without it the journal is read from its beginning.
	View *view `json:"view,omitempty"`

	Start *startRecord `json:"start,omitempty"`
	Tool  *toolRecord  `json:"tool,omitempty"`
	// Offers is what a switch needs of the settings the session offers, as the
	// agent answered last. A record without it is an earlier build's.
	Offers *offeredSettings `json:"offers,omitempty"`
	// Env is what the newest start gave the agent's process, by name.
	Env    *envRecord            `json:"env,omitempty"`
	Prompt *fleet.PromptDelivery `json:"prompt,omitempty"`
	// Sandbox is what the newest start of the agent was confined by, nil for none.
	Sandbox *fleet.SandboxState `json:"sandbox,omitempty"`
}

// startRecord is what a session was started with, for starting its agent again.
// A record without it is an earlier build's and says nothing of it, so every
// field is written, also an empty one.
type startRecord struct {
	// Cwd is the working folder, resolved.
	Cwd    string `json:"cwd"`
	Marker string `json:"marker"`
	// Model and Effort are what a start of the agent sets: what the create named,
	// and from then on what the session was last switched to.
	Model  string `json:"model"`
	Effort string `json:"effort,omitempty"`
	// EnvNames are the caller's variables, by name only.
	EnvNames []string `json:"envNames"`
	// Sandbox is what the create asked for, resolved; null for none.
	Sandbox *sandboxAsked `json:"sandbox"`
}

// session is one session this driver holds.
type session struct {
	key string // names its record and its folder

	// ending is held by the close that is under way, and by a start of the agent
	// again.
	ending sync.Mutex
	// writing holds one value while somebody writes a prompt or interrupts.
	writing chan struct{}
	// kick wakes the session's watcher: something it looks at has changed.
	kick chan struct{}
	// indexing is held while the index of the record is made.
	indexing sync.Mutex

	mu   sync.Mutex
	rec  record // changed by Driver.change only
	gone bool
	link *link
	// up: the agent runs, its guard is proved and the view is current. Until then,
	// and once it is out of reach, state is the answer.
	up    bool
	state fleet.SessionState
	view  view
	// index is the record's marks, nil until a page is read (record.go). newest
	// is the newest of the live ones, unsaid until a session.record says it, and
	// saying while one is due.
	index  *index
	newest mark
	unsaid bool
	saying bool
	// told: the state was announced since the agent came up, and each change of it is.
	told    bool
	changed chan struct{} // closed, and made anew, when the view changes

	// env is what the caller added to the environment. It is in memory only, and
	// nil when a restart of the service lost it.
	env map[string]string
	// wanted: the agent cannot be started again without that environment. counted:
	// the start of the service found it so.
	wanted, counted bool
	// closing is set by a close, and cancel ends a start of the agent under way.
	closing bool
	cancel  context.CancelFunc
	// stuck says why the agent must be replaced though it runs.
	stuck string
	// tries counts the starts again in a row, upAt is when the agent last came up
	// and answered the turns answered by then.
	tries    int
	upAt     time.Time
	answered uint64
	// again is why the agent is to be started again, when the watcher has no link
	// to tell it.
	again string
	// parked: the agent is not started again, until a caller brings the environment
	// or for good.
	parked bool
	// attempts counts the starts again that have ended, and tried is how the
	// newest of them failed, nil if it did not.
	attempts int
	tried    error

	// opening is set while the create's prompt is being delivered, openedBy the
	// call that carried it.
	opening  bool
	openedBy string
}

func newSession(key string, rec record) *session {
	s := &session{key: key, rec: rec, writing: make(chan struct{}, 1), kick: make(chan struct{}, 1),
		changed: make(chan struct{})}
	if rec.View != nil && rec.View.Run == rec.Run {
		s.view = *rec.View.atRest()
	}
	s.view.Session = rec.ID
	if rec.Tool != nil {
		s.view.Tool = rec.Tool.Name
	}
	return s
}

func (s *session) record() record {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rec
}

func (s *session) wake() {
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

// unlink takes the session's link, if it has one, and ends it. The keeper and the
// agent are not touched.
func (s *session) unlink() {
	s.mu.Lock()
	l := s.link
	s.link = nil
	s.mu.Unlock()
	if l != nil {
		l.close()
	}
}

// moved tells whoever waits that the session is not what it was. The caller has
// its lock.
func (s *session) moved() {
	close(s.changed)
	s.changed = make(chan struct{})
}

var errClosed = errors.New("the session is closed")

// change changes the record and saves it, or does neither. A session that is
// being closed is changed by its close alone: a record written after it would
// bring the session back.
func (d *Driver) change(s *session, closing bool, f func(*record)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.gone && !closing {
		return errClosed
	}
	next := s.rec
	f(&next)
	if err := d.records.Save(s.key, next); err != nil {
		return err
	}
	s.rec = next
	return nil
}

func (d *Driver) refTo(rec record) fleet.SessionRef {
	return fleet.SessionRef{Machine: d.machine, ID: rec.ID, Name: rec.Name}
}

func (d *Driver) ref(s *session) fleet.SessionRef { return d.refTo(s.record()) }

// current is the session's state. The caller has its lock.
func (d *Driver) current(s *session) fleet.SessionState {
	st := s.state
	if s.up {
		st = s.view.state()
		if st.Since == nil {
			at := s.rec.StartedAt
			st.Since = &at
		}
	} else if st.Status != fleet.StatusDead {
		st.LastTurn = s.view.Last.report()
	}
	st.PermissionMode = s.rec.Mode
	st.Sandbox = s.rec.Sandbox
	st.MessagingTool = d.messagingTool(s.rec, s.view.ToolSeen)
	st.Usage = s.view.usage()
	return st
}

func (d *Driver) describe(s *session) fleet.Session {
	s.mu.Lock()
	defer s.mu.Unlock()
	started := s.rec.StartedAt
	return fleet.Session{SessionRef: d.refTo(s.rec), Runtime: d.runtime, Cwd: fleet.AbsolutePath(s.rec.Cwd),
		StartedAt: &started, State: d.current(s), PromptDelivery: s.rec.Prompt,
		Conversation: fleet.ResolvedConversation(s.rec.ID, fleet.ConversationCaptured, "the agent's own id of the session, which the journal of its record is kept for")}
}

func (d *Driver) announce(rec record, kind fleet.EventKind, payload any) {
	d.watchers.Publish(rec.ID, rec.Cwd, fleet.Event{Machine: d.machine, Kind: kind, Payload: payload})
}

// announceNow publishes the state. The caller has the session's lock, so that two
// events cannot change places; publishing never blocks.
func (d *Driver) announceNow(s *session) {
	d.announce(s.rec, fleet.EventSessionState, fleet.SessionStatePayload{Ref: d.refTo(s.rec), State: d.current(s)})
}

// setState says what the session is while its journal cannot, and tells the
// subscribers of a session that has been told of.
func (d *Driver) setState(s *session, st fleet.SessionState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	before := d.current(s)
	s.state, s.up = st, false
	if s.rec.ID != "" && !s.gone && d.current(s).MateriallyDiffers(before) {
		d.announceNow(s)
	}
	s.moved()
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

// fold takes one frame of the session's keeper, before anything else sees it.
func (d *Driver) fold(s *session, l *link, f keeper.Frame, body []byte) {
	s.mu.Lock()
	if s.link != l {
		s.mu.Unlock()
		return
	}
	before := d.current(s)
	s.view.apply(f, body)
	if f.K == frameDrop && s.index != nil {
		s.index.drop(f.Through)
	}
	d.grew(s, s.view.marks)
	if s.up && s.told && !s.gone && d.current(s).MateriallyDiffers(before) {
		d.announceNow(s)
	}
	s.moved()
	s.mu.Unlock()
	s.wake()
}

// errOtherRun is a keeper whose run is not the one the guard was proved in.
var errOtherRun = errors.New("the agent was started by a run that did not finish")

// connect makes cl the session's link and folds what the journal holds. The view
// goes on where it is, unless the keeper is another one than it was made from.
func (d *Driver) connect(ctx context.Context, s *session, cl *keeper.Client) (*link, error) {
	// A line the keeper does not read is given up in the time it has to be written
	// down in (muster #942).
	cl.SendWait = d.limits.confirm
	s.mu.Lock()
	if s.view.Run != cl.Hello.Run {
		s.view = view{Run: cl.Hello.Run, Session: s.view.Session, Tool: s.view.Tool}
	}
	s.up, s.told = false, false
	s.index = nil // the journal may hold what no view was given
	var l *link
	ready := make(chan struct{})
	l = newLink(cl, func(at *link, f keeper.Frame, body []byte) {
		<-ready
		d.fold(s, at, f, body)
	})
	s.link = l
	s.mu.Unlock()
	close(ready)
	if err := l.catchUp(ctx); err != nil {
		return nil, err
	}
	s.mu.Lock()
	l.above(s.view.MaxID)
	s.mu.Unlock()
	return l, nil
}

// cameUp marks the agent as running and reached. The caller has the session's
// lock, and announces.
func (d *Driver) cameUp(s *session) {
	s.up, s.upAt, s.answered, s.wanted = true, d.now(), s.view.Answered, false
	d.grew(s, nil)
	s.moved()
}

// reach attaches again to the keeper of a session whose agent runs.
func (d *Driver) reach(s *session) error {
	s.mu.Lock()
	run, proved, seq := s.view.Run, s.rec.Run, s.view.Seq
	s.mu.Unlock()
	cl, err := attach(filepath.Join(d.sessionDir(s.key), keeperName), run, seq)
	if err != nil {
		return err
	}
	if cl.Hello.Run != proved {
		_ = cl.Close()
		return errOtherRun
	}
	ctx, cancel := context.WithTimeout(d.ctx, d.limits.start)
	defer cancel()
	l, err := d.connect(ctx, s, cl)
	if err != nil {
		return err
	}
	// What the agent asked while nobody was there, and is not a question for a
	// person, holds its turn until it is answered.
	s.mu.Lock()
	open := slices.Clone(s.view.Asks)
	if !s.gone && s.link == l {
		d.cameUp(s)
	}
	s.mu.Unlock()
	for _, a := range open {
		if a.Method != requestPermission {
			_ = l.refuse(a.ID)
		}
	}
	return nil
}

// drop gives up a link that broke or whose agent is being replaced, and reports
// whether it was still the session's. The keeper and the agent are not touched.
func (d *Driver) drop(s *session, l *link, evidence string) bool {
	s.mu.Lock()
	if s.link != l || s.gone {
		s.mu.Unlock()
		return false
	}
	before := d.current(s)
	s.link, s.up, s.index = nil, false, nil
	s.state = fleet.UnknownState(fleet.ConfidenceObserved, evidence)
	if d.current(s).MateriallyDiffers(before) {
		d.announceNow(s)
	}
	s.moved()
	s.mu.Unlock()
	return true
}

// giveUp drops a link and closes it, so that the watcher makes another. A link
// that is no longer the session's is left alone: a close that took it still has
// to speak over it.
func (d *Driver) giveUp(s *session, l *link, evidence string) {
	if d.drop(s, l, evidence) {
		l.close()
	}
}

// watch watches a session's agent until it cannot be started again, the session
// is closed or the service stops. A connection to the keeper that breaks is made
// again, and an agent that ended is started again (ADR 805 § 3).
func (d *Driver) watch(s *session) {
	defer d.wg.Done()
	dir := filepath.Join(d.sessionDir(s.key), keeperName)
	var told string
	for {
		s.mu.Lock()
		l, gone, parked := s.link, s.gone, s.parked
		s.mu.Unlock()
		if gone || d.ctx.Err() != nil {
			if l != nil {
				l.close() // the keeper and its agent go on without this service
			}
			return
		}
		if parked {
			select {
			case <-s.kick:
			case <-d.ctx.Done():
			}
			continue
		}
		if l != nil {
			why := d.follow(s, l)
			s.mu.Lock()
			gone = s.gone
			s.mu.Unlock()
			if gone {
				return // a close ended the link, and must be the only one to speak to the keeper
			}
			if d.ctx.Err() != nil {
				l.close()
				return
			}
			if why == "" {
				if e := l.ended(); e != nil {
					why = "its agent ended (" + exitText(e) + ")"
				}
			}
			if why != "" {
				d.bringBack(s, why)
				continue
			}
			d.drop(s, l, "the connection to the session's agent broke, and is made again")
		}
		state, exit, err := keeper.Inspect(dir)
		why := s.pending()
		switch {
		case why != "" || err != nil:
		case state != keeper.Alive:
			why = "the process that kept its agent is gone"
			if exit != nil {
				why = "its agent ended (" + exitText(exit) + ")"
			}
		default:
			err = d.reach(s)
			switch {
			case errors.Is(err, errOtherRun):
				why = errOtherRun.Error()
			case errors.Is(err, keeper.ErrNoProtocol):
				why = "the process that keeps its agent speaks another protocol than this build"
			}
		}
		if why != "" {
			d.bringBack(s, why)
			continue
		}
		if err == nil {
			told = ""
			continue
		}
		if told == "" {
			told = logtext.Text(bareCause(err), logMax)
			d.logf("%s: a session's agent cannot be reached and is tried again: %s", d.runtime, told)
		}
		d.setState(s, fleet.UnknownState(fleet.ConfidenceObserved, "the session's agent cannot be reached; it is tried again"))
		select {
		case <-time.After(d.limits.relink):
		case <-s.kick:
		case <-d.ctx.Done():
			return
		}
	}
}

// pending is why a session without a link is to be started again whatever its
// keeper's state, "" when it is not.
func (s *session) pending() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.again
}

// follow looks after a session while its link lasts. It answers why the agent
// must be replaced, or "" when the link ended or the service stops.
func (d *Driver) follow(s *session, l *link) string {
	for {
		s.mu.Lock()
		why := ""
		switch {
		case s.gone || s.link != l:
			s.mu.Unlock()
			return ""
		case s.stuck != "":
			why = s.stuck
		case s.view.Blind:
			why = "a part of its journal is gone"
		case s.view.Broken:
			why = "a line to its agent was not wholly written"
		case s.view.Exited:
			why = "its agent ended (" + exitText(l.ended()) + ")"
		}
		s.mu.Unlock()
		if why != "" {
			return why
		}
		d.tend(s, l)
		select {
		case <-l.done:
			return ""
		case <-d.ctx.Done():
			return ""
		case <-s.kick:
		}
	}
}

// tend does what the view asks for: the state is announced once the agent is up,
// a turn that ended is saved, and a create's prompt whose fate a restart left open
// is settled.
func (d *Driver) tend(s *session, l *link) {
	s.mu.Lock()
	if !s.up || s.link != l || s.gone {
		s.mu.Unlock()
		return
	}
	if !s.told {
		s.told = true
		d.announceNow(s)
	}
	saved := s.rec.View
	due := s.view.quiet() && (saved == nil || saved.Run != s.view.Run || saved.Turns != s.view.Turns)
	var prompt *fleet.PromptDelivery
	if p := s.rec.Prompt; p != nil && p.Outcome == nil && !s.opening {
		if s.view.Prompted {
			prompt = fleet.PromptDelivered(fleet.OutcomeQueued, "the service was restarted; the session's journal shows that the prompt was written")
		} else {
			prompt = fleet.PromptDelivered(fleet.OutcomeRefused, "the service was restarted before the prompt was written")
		}
	}
	s.mu.Unlock()
	if !due && prompt == nil {
		return
	}
	err := d.change(s, false, func(r *record) {
		if prompt != nil {
			r.Prompt = prompt
		}
		if s.view.quiet() { // else the next turn's end is time enough
			r.Run, r.Cursor, r.View = s.view.Run, s.view.Seq, s.view.atRest()
		}
	})
	if err != nil && !errors.Is(err, errClosed) {
		d.logf("%s: a session's record could not be written; after a restart more of its journal is read: %s",
			d.runtime, logtext.Text(bareCause(err), logMax))
	}
}

func (d *Driver) find(id string) *session {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.sessions[id]
}

// Close implements driver.Driver: a running turn is cancelled, the agent is asked
// to close its session where it declared that, and its process group is stopped.
// An agent that cannot be asked is closed the same way, and the answer says so
// (ADR 473).
func (d *Driver) Close(ctx context.Context, req fleet.Request, ref fleet.SessionRef) (fleet.Ack, error) {
	s := d.find(ref.ID)
	if s == nil {
		return fleet.Ack{}, d.noSession(ref)
	}
	rec := s.record()
	if want := req.Expect.StartedAt; want != nil && !rec.StartedAt.Equal(*want) {
		return fleet.Ack{}, fmt.Errorf("%w: id %q holds a session started at %s; the caller meant the one started at %s",
			fleet.ErrAmbiguousTarget, ref.ID, rec.StartedAt.Format(time.RFC3339Nano), want.Format(time.RFC3339Nano))
	}
	// A start of the agent that is under way is given up first.
	s.mu.Lock()
	s.closing = true
	if s.cancel != nil {
		s.cancel()
	}
	s.mu.Unlock()
	s.wake()
	s.ending.Lock()
	defer s.ending.Unlock()
	if d.find(ref.ID) != s {
		return fleet.Ack{}, d.noSession(ref) // another close was first
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return fleet.Ack{}, d.fail(fleet.ErrorUnreachable, true, "the service is stopping")
	}
	d.wg.Add(1)
	d.mu.Unlock()
	defer d.wg.Done()

	if err := d.change(s, true, func(r *record) { r.Ending = true }); err != nil {
		s.mu.Lock()
		s.closing = false
		s.mu.Unlock()
		s.wake()
		return fleet.Ack{}, d.fail(fleet.ErrorUnreachable, true, "close: the session's record could not be written; nothing was stopped")
	}
	s.mu.Lock()
	// A session that is not being started again has no agent to ask.
	status, parked := d.current(s).Status, s.parked
	rec = s.rec
	s.gone = true
	l, running, asked := s.link, s.view.Prompt != 0, s.view.permissions()
	s.link, s.up = nil, false
	s.moved()
	s.mu.Unlock()
	s.wake()
	if l != nil && running {
		// In this order: answered first, the turn would go on once more.
		_ = l.notify("session/cancel", map[string]string{"sessionId": rec.ID})
		for _, a := range asked {
			_ = l.reply(a.ID, cancelledOutcome)
		}
	}
	note := d.askToClose(ctx, rec, l, status == fleet.StatusDead || parked)
	if err := d.tearDown(s.key); err != nil {
		d.logf("%s: a session could not be ended, and is kept: %s", d.runtime, logtext.Text(bareCause(err), logMax))
		d.setState(s, fleet.UnknownState(fleet.ConfidenceObserved, "a close did not finish, and the session's agent may still run; close it again"))
		s.mu.Lock()
		d.announceNow(s)
		s.mu.Unlock()
		return fleet.Ack{}, d.fail(fleet.ErrorUnreachable, true, "close: not everything of the session could be stopped and removed; it is kept, close it again")
	}
	d.mu.Lock()
	delete(d.sessions, rec.ID)
	d.mu.Unlock()
	d.announce(rec, fleet.EventSessionClosed, fleet.SessionStatePayload{Ref: d.refTo(rec),
		State: fleet.ObservedState(fleet.StatusDead, "the session was closed", nil)})
	return fleet.Ack{Accepted: true, Note: note}, nil
}

// askToClose asks a reachable agent to close its session, ends the link, and
// returns what the close's answer says of it.
func (d *Driver) askToClose(ctx context.Context, rec record, l *link, ended bool) string {
	const unasked = "the agent could not be asked to close its session; it was stopped"
	if l == nil {
		if ended {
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
// whose keepers went on or whose agents are started again, and whatever a create
// or a close did not finish.
func (d *Driver) takeOver() error {
	entries, err := os.ReadDir(d.records.Dir())
	if err != nil {
		return err
	}
	var unfinished []string
	var held []*session
	for _, e := range entries {
		key, isRecord := strings.CutSuffix(e.Name(), ".json")
		if !isRecord || !isKey(key) {
			continue
		}
		var rec record
		if _, err := d.records.Load(key, &rec); err != nil || !knownRecord(rec.Version) {
			d.logf("%s: the record %s of a session cannot be read; the session is left as it is", d.runtime, key)
			continue
		}
		if rec.ID == "" || rec.Ending {
			unfinished = append(unfinished, key)
			continue
		}
		s := newSession(key, rec)
		s.state = fleet.UnknownState(fleet.ConfidenceObserved, "the service has started and has not reached the session's agent yet")
		// One whose agent did not go on, and whose caller's environment is lost.
		if rec.Start != nil && len(rec.Start.EnvNames) > 0 {
			// A keeper stays a while after its agent for a service to hear of the exit.
			if state, exit, err := keeper.Inspect(filepath.Join(d.sessionDir(key), keeperName)); err == nil && (state != keeper.Alive || exit != nil) {
				s.wanted, s.counted = true, true
				d.left++
			}
		}
		d.sessions[rec.ID] = s
		held = append(held, s)
	}
	for _, s := range held {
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
