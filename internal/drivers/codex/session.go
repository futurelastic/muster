package codex

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/keeper"
	"github.com/futurelastic/muster/internal/logtext"
	"github.com/futurelastic/muster/internal/sandbox"
	"github.com/futurelastic/muster/internal/state"
)

// A session (ADR 901) is a seat, a keeper holding one server on it, and a folder of
// its own in the state directory with the guard's copy and the keeper's journal. The
// server reaches the first and reads the guard's copy; the rest is closed to it.
//
// Its record is written before the seat is taken and goes last, so whatever moment
// the service stops at, the next start finds what is left and finishes it.

const (
	sessionsName  = "sessions"
	keeperName    = "keeper"
	recordVersion = 1
	// contextMaxBytes bounds a create's contextRef, as on the other runtimes.
	contextMaxBytes = 1 << 20
)

// record is what is kept of a session on disk. It holds no environment value and no
// address.
type record struct {
	Version int `json:"version"`
	// ID is the thread's id, and the session's. It is empty until the start gate has
	// passed: a record without one is a create that never finished.
	ID string `json:"id,omitempty"`
	// Ending is set when a close has begun.
	Ending    bool                      `json:"ending,omitempty"`
	Seat      string                    `json:"seat,omitempty"`
	Cwd       string                    `json:"cwd"`
	Name      string                    `json:"name,omitempty"`
	StartedAt time.Time                 `json:"startedAt"`
	Mode      fleet.PermissionModeState `json:"mode,omitempty"`
	Sandbox   *fleet.SandboxState       `json:"sandbox,omitempty"`
	Server    *keeper.AgentInfo         `json:"server,omitempty"`
	// Run and Cursor belong together: a cursor counts in the journal of one keeper run.
	Run    string `json:"run,omitempty"`
	Cursor uint64 `json:"cursor,omitempty"`
}

// session is one session this driver holds.
type session struct {
	key string // names its record and its folder, and is the seat's holder
	rec record

	// ending is held by the close that is under way.
	ending sync.Mutex

	mu    sync.Mutex
	gone  bool
	link  *link
	state fleet.SessionState
}

func (s *session) setState(st fleet.SessionState) {
	st.Sandbox, st.PermissionMode = s.rec.Sandbox, s.rec.Mode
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
	return fleet.Session{SessionRef: d.ref(s), Runtime: DefaultRuntime, Cwd: fleet.AbsolutePath(s.rec.Cwd), StartedAt: &started, State: s.state}
}

func (d *Driver) sessionDir(key string) string { return filepath.Join(d.records.Dir(), key) }

func (d *Driver) forgetRecord(key string) {
	if err := os.Remove(d.sessionDir(key) + ".json"); err != nil && !errors.Is(err, os.ErrNotExist) {
		d.logf("codex: the record of a closed session could not be removed: %s", logtext.Text(bareCause(err), logMax))
	}
}

func (d *Driver) refuse(kind fleet.ErrorKind, format string, args ...any) error {
	return d.fail(kind, false, "create: "+fmt.Sprintf(format, args...))
}

// ---- create ---------------------------------------------------------------------

// policies is what each permission mode this runtime takes asks of Codex. `auto` and
// `bypass` are the same session: nothing asks a person, and the guard judges every
// call in all three.
var policies = map[string]string{
	string(fleet.PermissionModeDefault): "untrusted",
	string(fleet.PermissionModeAuto):    "never",
	string(fleet.PermissionModeBypass):  "never",
}

// Create implements driver.Driver: ADR 901 § 2, in its order. A refusal, at any step,
// leaves no process, no folder and no held seat.
func (d *Driver) Create(ctx context.Context, req fleet.Request, key string, spec fleet.SessionSpec) (fleet.Session, error) {
	if key == "" {
		return fleet.Session{}, d.refuse(fleet.ErrorInvalid, "idempotency key is required (§10)")
	}
	prior, release, err := d.creates.Begin(ctx, key, d.now())
	if err != nil {
		return fleet.Session{}, err
	}
	defer release()
	if prior != nil {
		return d.replay(key, *prior, req)
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return fleet.Session{}, d.fail(fleet.ErrorUnreachable, true, "the service is stopping")
	}
	d.wg.Add(1)
	d.mu.Unlock()
	defer d.wg.Done()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(d.ctx, cancel)()

	s, err := d.create(ctx, spec)
	if err != nil {
		if d.ctx.Err() != nil {
			err = d.fail(fleet.ErrorUnreachable, true, "the service is stopping")
		}
		return fleet.Session{}, err
	}
	d.creates.Done(key, driver.Created{ID: s.rec.ID, Digest: req.BodyDigest, At: d.now()})
	return d.describe(s), nil
}

// admission is what the checks before a process settled.
type admission struct {
	grants    grants
	mechanism string
	env       map[string]string
	developer string
	mode      string
}

// admit refuses what can be refused before anything of the session exists. The seat
// is not looked at here: taking one is the last of these steps.
func (d *Driver) admit(spec fleet.SessionSpec) (admission, error) {
	var a admission
	sup, err := d.checkSandbox(spec.Sandbox)
	if err != nil {
		return a, err
	}
	for _, f := range []struct {
		field string
		set   bool
	}{
		{"account", spec.Account != ""},
		{"agent", spec.Agent != ""}, {"agentSpec", spec.AgentSpec != nil}, {"resume", spec.Resume != ""},
		{"conversationId", spec.ConversationId != ""}, {"mcpConfig", len(spec.McpConfig) > 0}, {"settings", len(spec.Settings) > 0},
		{"isolateConfiguration", spec.IsolateConfiguration},
		{"remoteControl", spec.RemoteControl != nil && *spec.RemoteControl},
		{"statusLinePlanLimits", spec.StatusLinePlanLimits != nil && *spec.StatusLinePlanLimits},
	} {
		if f.set {
			return a, d.refuse(fleet.ErrorUnsupported, "the codex runtime cannot honour %q", f.field)
		}
	}
	for _, f := range []struct {
		field string
		set   bool
	}{{"prompt", spec.Prompt != ""}, {"model", spec.Model != ""}, {"effort", spec.Effort != ""}} {
		if f.set {
			return a, d.refuse(fleet.ErrorUnsupported, "%q: %s", f.field, noTurnsYet)
		}
	}
	a.mode = spec.PermissionMode
	if a.mode == "" {
		a.mode = string(fleet.PermissionModeDefault)
	}
	if policies[a.mode] == "" {
		return a, d.refuse(fleet.ErrorUnsupported, "permissionMode %q is not one the codex runtime has", a.mode)
	}
	if f := CheckPackage(d.pkg); f != nil {
		return a, d.unusable(f.Problem)
	}
	if why := CheckGuard(d.guard); why != "" {
		return a, d.unusable(why)
	}
	a.mechanism = sup.Mechanism
	if a.env, err = d.callerEnv(spec); err != nil {
		return a, err
	}
	if a.developer, err = d.readContext(spec.ContextRef); err != nil {
		return a, err
	}
	a.grants, err = d.checkGrants(spec, sup)
	return a, err
}

func (d *Driver) unusable(problem string) error {
	return &fleet.Error{Kind: fleet.ErrorUnsupported, Machine: d.machine, Reason: fleet.ReasonRuntimeUnavailable,
		Message: "create: the codex runtime starts no session: " + problem}
}

// readContext is the text of a create's contextRef, which the thread gets as developer
// instructions and never as a person's words.
func (d *Driver) readContext(ref fleet.AbsolutePath) (string, error) {
	if ref == "" {
		return "", nil
	}
	if !filepath.IsAbs(string(ref)) {
		return "", d.refuse(fleet.ErrorInvalid, "contextRef must be absolute, got %q", string(ref))
	}
	// Opened without waiting, and judged by what was opened: the name can lead to a pipe
	// or to another file a moment later.
	f, err := os.OpenFile(string(ref), os.O_RDONLY|openNoWait, 0)
	var raw []byte
	if err == nil {
		defer f.Close()
		var fi os.FileInfo
		if fi, err = f.Stat(); err == nil {
			if !fi.Mode().IsRegular() {
				return "", d.refuse(fleet.ErrorInvalid, "contextRef %q is not a regular file", string(ref))
			}
			if why := d.notForContext(fi, string(ref)); why != "" {
				return "", d.refuse(fleet.ErrorInvalid, "contextRef %q %s", string(ref), why)
			}
			raw, err = io.ReadAll(io.LimitReader(f, contextMaxBytes+1))
		}
	}
	switch {
	case err != nil:
		return "", d.refuse(fleet.ErrorInvalid, "contextRef %q cannot be read: %s", string(ref), bareCause(err))
	case len(raw) > contextMaxBytes:
		return "", d.refuse(fleet.ErrorInvalid, "contextRef %q is larger than the %d bytes a context may be", string(ref), contextMaxBytes)
	case !utf8.Valid(raw):
		return "", d.refuse(fleet.ErrorInvalid, "contextRef %q is not UTF-8 text", string(ref))
	}
	return string(raw), nil
}

// notForContext says why the open file, reached by name, may not be read for a session:
// it cannot be shown to lie outside the state directory and to be none of the service's
// own files. It is about the file that was opened: a name that leads to another one by
// now, through a link that was changed, is no answer about this one.
func (d *Driver) notForContext(opened os.FileInfo, name string) string {
	const inState = "is in this service's state directory, or was moved while it was read"
	real, err := filepath.EvalSymlinks(name)
	if err != nil {
		return inState
	}
	there, err := os.Stat(real)
	if err != nil || !os.SameFile(opened, there) || sandbox.CoversAny([]string{d.stateDir}, []string{real}) {
		return inState
	}
	for _, file := range d.service {
		// By the file, which a link of either kind leads to, and by the place, where
		// another file can have been put since the open.
		own, err := os.Stat(file)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "cannot be told from this service's own configuration or binary"
		}
		if (err == nil && os.SameFile(opened, own)) || slices.Contains(sandbox.PathsThrough(file), real) {
			return "is this service's own configuration or binary"
		}
	}
	return ""
}

func (d *Driver) create(ctx context.Context, spec fleet.SessionSpec) (*session, error) {
	repairModes(d.stateDir)
	a, err := d.admit(spec)
	if err != nil {
		return nil, err
	}
	name := spec.Name
	if !strings.HasSuffix(name, spec.Marker) {
		name += spec.Marker
	}
	s := &session{key: newSeatID(), rec: record{Version: recordVersion, Cwd: string(spec.Cwd), Name: name,
		StartedAt: d.now().UTC().Truncate(time.Millisecond), Mode: fleet.PermissionModeState(a.mode)}}
	if err := d.records.Save(s.key, s.rec); err != nil {
		return nil, d.storeFailed(err)
	}
	seat, err := d.seats.take(s.key)
	if err != nil {
		d.forgetRecord(s.key)
		var fe *fleet.Error
		if errors.As(err, &fe) {
			fe.Machine = d.machine
		}
		return nil, err
	}
	s.rec.Seat = seat.ID
	if err := d.start(ctx, s, seat, a); err != nil {
		var refused *gateError
		if errors.As(err, &refused) {
			err = &fleet.Error{Kind: refused.kind, Machine: d.machine, Reason: refused.reason, Retryable: refused.again, Message: "create: " + refused.text}
		} else if ctx.Err() != nil {
			err = &driver.StepTimeout{Step: "starting the codex server and proving its guard", Err: ctx.Err()}
		}
		if s.link != nil {
			s.link.close()
		}
		if _, terr := d.tearDown(s.key, s.rec, refused != nil && refused.lost); terr != nil {
			d.logf("codex: what a refused create started could not be confirmed stopped; the next start of the service tries again")
		}
		return nil, err
	}
	d.mu.Lock()
	d.sessions[s.rec.ID] = s
	d.wg.Add(1)
	d.mu.Unlock()
	go d.watchServer(s)
	d.announce(s, fleet.EventSessionCreated, d.describe(s))
	return s, nil
}

func (d *Driver) storeFailed(err error) error {
	d.logf("codex: a session's record or folder could not be written: %s", logtext.Text(bareCause(err), logMax))
	return d.fail(fleet.ErrorUnreachable, true, "create: the session's record could not be written")
}

// start rebuilds the seat, starts the server in the sandbox under a keeper and takes
// it through the gate. The caller tears down after an error.
func (d *Driver) start(ctx context.Context, s *session, seat seatRecord, a admission) error {
	seatDir, dir := d.seats.seatDir(seat.ID), d.sessionDir(s.key)
	if err := d.records.Save(s.key, s.rec); err != nil {
		return d.storeFailed(err)
	}
	// Nothing in a seat is trusted but its sign-in: a tool of the last session wrote there.
	err := emptySeat(seatDir)
	if err == nil {
		err = writeSettings(seatDir, a.grants.cwd)
	}
	if err == nil {
		err = os.Mkdir(dir, 0o700)
	}
	var program string
	if err == nil {
		program, err = d.guard.CopyTo(filepath.Join(dir, guardName), 0o500)
	}
	if err == nil {
		err = os.Mkdir(filepath.Join(dir, keeperName), 0o700)
	}
	if err != nil {
		return d.storeFailed(err)
	}
	label := ""
	if d.labels {
		label = sandbox.NewLabel()
	}
	plan := a.grants.plan(a.mechanism, seatDir, filepath.Dir(program), label)
	argv, err := plan.WrapInline([]string{filepath.Join(d.pkg, filepath.FromSlash(serverProgram)), "--listen", "stdio://"})
	if err != nil {
		return d.refuse(fleet.ErrorUnsupported, "the sandbox could not be prepared: %s", err.Error())
	}
	env := sessionEnviron(seatDir, filepath.Dir(program))
	for k, v := range a.env {
		env[k] = v
	}
	doc := d.seats.view()
	account := doc.account(seat.Account)
	if account == nil { // cannot happen: the register is checked when it is read
		return d.fail(fleet.ErrorUnreachable, false, "create: the signed-in home belongs to no account")
	}

	keeperDir := filepath.Join(dir, keeperName)
	// Written before anything can run, and after the folder that will say what became
	// of it is there.
	if err := d.seats.markStarted(seat.ID, s.key, label); err != nil {
		return d.storeFailed(err)
	}
	opt := d.keeperOptions(keeperDir)
	opt.Argv, opt.Env, opt.WorkDir, opt.Mask = argv, envList(env), a.grants.cwd, masks(a.env, *account)
	h, err := keeper.Start(opt)
	if err != nil {
		d.logf("codex: a session's server could not be started: %s", logtext.Text(err.Error(), logMax))
		return gateRefusal("the codex server could not be started in the sandbox")
	}
	s.rec.Server, s.rec.Run, s.rec.Sandbox = h.Run.Agent, h.Run.Run, plan.State()
	if err := d.records.Save(s.key, s.rec); err != nil {
		return d.storeFailed(err)
	}
	box := newInbox()
	if s.link, err = openLink(keeperDir, 0, box.put); err != nil {
		return gateRefusal("the codex server's keeper did not answer")
	}
	thread, err := d.pass(ctx, s.link, box, gateRequest{account: seat.Account, cwd: a.grants.cwd, policy: policies[a.mode],
		developer: a.developer, program: program, home: filepath.Join(seatDir, homeName)})
	if err != nil {
		return err
	}
	s.rec.ID, s.rec.Cursor = thread, s.link.at()
	d.mu.Lock()
	_, taken := d.sessions[thread]
	d.mu.Unlock()
	if taken {
		return gateRefusal("the codex server gave the thread the id of another session")
	}
	if err := d.records.Save(s.key, s.rec); err != nil {
		return d.storeFailed(err)
	}
	s.setState(idle(d.now()))
	return nil
}

// keeperOptions is how a session's keeper is started, but for what it runs. The folder
// is the driver's: a keeper that starts late, on a seat that was given on, finds none and
// starts nothing.
func (d *Driver) keeperOptions(dir string) keeper.StartOptions {
	return keeper.StartOptions{Dir: dir, Socket: keeper.SocketPath(d.stateDir, dir), Slice: d.slice,
		Exe: sandbox.Launcher(), Reap: !d.labels, CallersDir: true}
}

func idle(at time.Time) fleet.SessionState {
	at = at.UTC()
	return fleet.ObservedState(fleet.StatusIdle, "the thread is loaded, its guard is proved, and no turn runs", &at)
}

// watchServer watches a session's server until it ends, the session is closed or the
// service stops. A connection to the keeper that breaks is made again.
func (d *Driver) watchServer(s *session) {
	defer d.wg.Done()
	dir := filepath.Join(d.sessionDir(s.key), keeperName)
	var said string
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
				l.close() // the keeper and its server go on without this service
				return
			}
			if e := l.ended(); e != nil {
				d.serverEnded(s, "its Codex server ended ("+exitText(e)+")")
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
				d.serverEnded(s, "its Codex server ended ("+exitText(exit)+")")
			} else {
				d.serverEnded(s, "the process that kept its Codex server is gone, and the server with it")
			}
			return
		default:
			next, err = reopenLink(dir, s.rec.Run, s.rec.Cursor, func(message) {})
		}
		if err != nil && said == "" {
			said = logtext.Text(bareCause(err), logMax)
			d.logf("codex: a session's server cannot be reached and is tried again: %s", said)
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
			said = ""
			s.setState(idle(d.now()))
			d.announceState(s)
			continue
		}
		s.setState(fleet.UnknownState(fleet.ConfidenceObserved, "the session's server cannot be reached; it is tried again"))
		select {
		case <-time.After(d.limits.relink):
		case <-d.ctx.Done():
			return
		}
	}
}

func (d *Driver) serverEnded(s *session, how string) {
	s.mu.Lock()
	gone := s.gone
	s.link = nil
	s.mu.Unlock()
	if gone {
		return
	}
	at := d.now().UTC()
	s.setState(fleet.ObservedState(fleet.StatusDead, how+"; this build cannot start it again (muster #903), so close the session", &at))
	d.announceState(s)
}

// ---- close ----------------------------------------------------------------------

func (d *Driver) find(id string) *session {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.sessions[id]
}

// Close implements driver.Driver. The thread needs no goodbye, so a server that does
// not answer is closed the same way (ADR 473). The conversation goes with the session.
func (d *Driver) Close(_ context.Context, req fleet.Request, ref fleet.SessionRef) (fleet.Ack, error) {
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

	s.rec.Ending = true
	end := d.enderOf(s.key, s.rec)
	if err := end.try(func() error { return d.records.Save(s.key, s.rec) }); err != nil {
		s.rec.Ending = false
		said := "nothing was stopped"
		if end.killed() {
			said = "its server was stopped, because something closes this service's folders; close it again"
		}
		return fleet.Ack{}, d.fail(fleet.ErrorUnreachable, true, "close: the session's record could not be written; "+said)
	}
	s.mu.Lock()
	s.gone = true
	l := s.link
	s.link = nil
	s.mu.Unlock()
	if l != nil {
		l.close()
	}
	note, err := d.tearDownBy(end, false)
	if err != nil {
		s.setState(fleet.UnknownState(fleet.ConfidenceObserved, "a close did not finish, and the session's server may still run; close it again"))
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

// tearDown ends everything a session has: its server and keeper with all they started,
// its folder, its hold on the seat and its record, in that order. It is the same for a
// close, a refused create and what an earlier run of the service left.
//
// An error means the server is not confirmed stopped; then everything is kept, and
// the seat is nobody else's. The note says that only the seat is still held back.
func (d *Driver) tearDown(key string, rec record, lost bool) (note string, err error) {
	return d.tearDownBy(d.enderOf(key, rec), lost)
}

func (d *Driver) enderOf(key string, rec record) *ender {
	end := &ender{d: d, key: key, server: rec.Server}
	doc := d.seats.view()
	if seat := doc.seat(doc.heldBy(key)); seat != nil {
		end.label = seat.Label
	}
	return end
}

func (d *Driver) tearDownBy(end *ender, lost bool) (note string, err error) {
	key := end.key
	dir := d.sessionDir(key)
	keeperDir := filepath.Join(dir, keeperName)
	doc := d.seats.view()
	seat := doc.heldBy(key)
	fail := func(err error) (string, error) {
		d.logf("codex: a session could not be ended, and is tried again: %s", logtext.Text(bareCause(err), logMax))
		if seat != "" {
			_ = d.seats.unsettle(seat, key)
		}
		return "", err
	}
	// Held from here until the folder is gone: a keeper that an earlier run of the service
	// started can still be on its way, and must not start a server on a seat that was
	// given on.
	var held *keeper.Held
	if err := end.try(func() (err error) {
		held, err = keeper.Hold(keeperDir, keeper.SocketPath(d.stateDir, keeperDir), sandbox.Launcher())
		return err
	}); err != nil {
		return fail(err)
	}
	defer held.Release()
	// Nothing of the session closes these again, unless its keeper died before it.
	repairModes(d.stateDir, key)
	if seat != "" {
		clear, err := d.treeEnded(*doc.seat(seat), keeperDir)
		if err != nil {
			return fail(err)
		}
		// On disk before the folder goes, which is what said it: a pass that finds no
		// folder must not have to guess.
		tree := treeClear
		if !clear {
			tree = treeKept
		}
		if err := d.seats.mark(seat, key, tree); err != nil {
			return fail(err)
		}
		if !clear {
			note = "the session is closed; its signed-in home is kept back until " + keptUntil(end.label) + ", because something the session started may still run there"
			d.stopWhatIsFound(seat, end.label)
		}
	}
	if err := end.try(held.Retire); err != nil {
		return fail(err)
	}
	if err := d.removeAll(dir); err != nil {
		return fail(err)
	}
	if seat != "" && note == "" {
		if err := d.seats.giveBackAs(seat, key, lost); err != nil {
			note = "the session is closed; its signed-in home could not be emptied and is kept back"
		}
	}
	d.forgetRecord(key)
	return note, nil
}

// keptUntil is when a seat that is kept back, with this label, is looked at again.
func keptUntil(label string) string {
	if label != "" {
		return "this service has started again and finds nothing of it"
	}
	return "this machine starts again"
}

// treeEnded reports whether nothing that was started on the seat still runs. Its keeper
// has ended. false is "not shown", and in this boot that answer is final.
//
// Where the session has a label, what carries it is stopped, and the system is asked
// whatever the seat's mark says: a seat that was kept back is asked again at each start.
func (d *Driver) treeEnded(seat seatRecord, keeperDir string) (bool, error) {
	clear, err := seat.clear()
	if err != nil || clear {
		return clear, err
	}
	if d.labels {
		if seat.Label == "" {
			return false, nil
		}
		return d.endLabelled(seat.Label)
	}
	if seat.Tree == treeKept {
		return false, nil
	}
	// The folder is made before a seat is marked, so one that is not there was removed.
	// An older build marks no seat, and removed run.json before it was done with a
	// seat: there, a folder without that file says nothing either.
	needs := keeperDir
	if seat.Tree != treeStarted {
		needs = filepath.Join(keeperDir, "run.json")
	}
	if _, err := os.Lstat(needs); errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	return keeper.Cleared(keeperDir)
}

// stopWhatIsFound stops what can be found of a session whose seat is kept back. What it
// does not find may still run, so it changes nothing for the seat.
func (d *Driver) stopWhatIsFound(seat, label string) {
	why := "it was not shown that all its session started has ended"
	if left, err := stopLeftovers(d.seats.seatDir(seat)); err != nil {
		why += "; looking for it: " + logtext.Text(bareCause(err), logMax)
	} else if left > 0 {
		why += fmt.Sprintf("; %d process(es) could not be stopped", left)
	}
	d.logf("codex: signed-in home %s is not used again until %s: %s", seat, keptUntil(label), why)
}

// ---- after a restart ------------------------------------------------------------

// takeOver takes over what an earlier run of the service left: its sessions, whose
// keepers went on, and whatever a create or a close did not finish.
func (d *Driver) takeOver() error {
	entries, err := os.ReadDir(d.records.Dir())
	if err != nil {
		return err
	}
	known := map[string]bool{}
	unfinished := map[string]record{}
	for _, e := range entries {
		key, isRecord := strings.CutSuffix(e.Name(), ".json")
		if !isRecord || !isSeatID(key) {
			continue
		}
		known[key] = true
		var rec record
		if _, err := d.records.Load(key, &rec); err != nil || rec.Version != recordVersion {
			d.logf("codex: the record %s of a session cannot be read; the session and its signed-in home are left as they are", key)
			continue
		}
		if rec.ID == "" || rec.Ending {
			unfinished[key] = rec
			continue
		}
		s := &session{key: key, rec: rec}
		s.setState(fleet.UnknownState(fleet.ConfidenceObserved, "the service has started and has not reached the session's server yet"))
		d.sessions[rec.ID] = s
		d.wg.Add(1)
		go d.watchServer(s)
	}
	doc := d.seats.view()
	for _, seat := range doc.Seats {
		// isSeatID: a holder this driver did not name is not its to end.
		if isSeatID(seat.Holder) && !known[seat.Holder] {
			unfinished[seat.Holder] = record{Seat: seat.ID}
		}
	}
	if len(unfinished) == 0 {
		return nil
	}
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		for key, rec := range unfinished {
			if d.ctx.Err() != nil {
				return
			}
			_, _ = d.tearDown(key, rec, false) // it logs what it could not do
		}
	}()
	return nil
}

func openRecords(stateDir string) (*state.Store, error) {
	return state.Open(filepath.Join(stateDir, folderName, sessionsName))
}

// ---- reading --------------------------------------------------------------------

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

// List implements driver.Driver. No server is asked.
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
