package codex

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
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
	"github.com/futurelastic/muster/internal/privfs"
	"github.com/futurelastic/muster/internal/sandbox"
	"github.com/futurelastic/muster/internal/sessioncred"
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
	contextName   = "context" // the developer instructions of a create (developerText)
	recordVersion = 1
	// contextMaxBytes bounds a create's contextRef, as on the other runtimes.
	contextMaxBytes = 1 << 20
	// keptMaxBytes bounds the developer text of one start, which is kept in the session's
	// folder and read back on a resume: the operator's instruction files, the definition
	// with its memory index, and the contextRef together. Each part has its own bound;
	// this states them together, because they now share the one text, with room for what
	// is written around them (muster #1037).
	keptMaxBytes = contextMaxBytes + fleet.AgentSpecMaxTotalBytes + fleet.AgentKnowledgeMaxIndexBytes +
		instructionsMaxTotalBytes + 64<<10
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
	// View is what the journal said up to the cursor, saved when no turn ran. Without it
	// the journal is read from its beginning.
	View *view `json:"view,omitempty"`
	// Unproved is set before the server is started again and until its guard has proved
	// itself. A server found running with it is stopped, and never spoken to.
	Unproved bool `json:"unproved,omitempty"`
	// LostMove is the session's newest move after a lost sign-in (moveseat.go).
	LostMove *lostMove `json:"lostMove,omitempty"`

	Start     *startRecord          `json:"start,omitempty"`
	Messaging *messagingRecord      `json:"messaging,omitempty"`
	Prompt    *fleet.PromptDelivery `json:"prompt,omitempty"`
}

// startRecord is what the session was started with, and is started again with
// (resume.go). A record without it is an older build's and says nothing of it, so every
// field is written, also an empty one: absent and empty are different.
type startRecord struct {
	// Cwd, Read and Write are the folders the create named, resolved. What every start
	// adds (the system's, the package, the guard, the seat) is not among them.
	Cwd   string   `json:"cwd"`
	Read  []string `json:"read"`
	Write []string `json:"write"`
	// EnvNames are the caller's variables, by name only.
	EnvNames []string `json:"envNames"`
	Marker   string   `json:"marker"`
	// Agent is the name of the create's definition, "" for none (agentspec.go).
	Agent string `json:"agent"`
	// McpServers are the tool servers the create's definition named, kept so a resume
	// that no longer finds every one of them waits for it instead of starting without.
	McpServers []string `json:"mcpServers,omitempty"`
	// ContextRef is the create's, or definitionOnly, or instructionsOnly. ContextDigest is
	// of the developer instructions, which are kept in the session's folder; both are ""
	// when there are none.
	ContextRef    string `json:"contextRef"`
	ContextDigest string `json:"contextDigest"`
	Model         string `json:"model"`
	Effort        string `json:"effort"`
	// SwitchedAt is set while no turn has started since the model or the effort was
	// switched: the turn that was the newest then (view.newest).
	SwitchedAt string `json:"switchedAt,omitempty"`
	// Rollout is the conversation's file, relative to the seat, "" until it is known.
	Rollout string `json:"rollout"`
}

// session is one session this driver holds.
type session struct {
	key string // names its record and its folder, and is the seat's holder
	// account is the register's id of the account it runs on, the same for its life.
	account string

	// ending is held by the close that is under way, and by a try to start the session
	// again. A close ends the try first (closes, cancel).
	ending sync.Mutex
	// writing holds one value while somebody writes to the thread (hold).
	writing chan struct{}
	// kick wakes the session's watcher: the view has changed.
	kick chan struct{}

	mu   sync.Mutex
	rec  record // changed by Driver.change only
	gone bool
	link *link
	// live: the link has given all the journal held, so the view is what is so now. Until
	// then, and once the server is out of reach, state is the answer.
	live  bool
	state fleet.SessionState
	view  view
	// told: the state was announced since the link was made, and each change of it is.
	told    bool
	changed chan struct{} // closed, and made anew, when the view changes
	// followed are the messages somebody still waits for.
	followed map[string]bool
	// openedBy is the call that carried the create's prompt.
	openedBy string

	// Reading the record (record.go). index is nil until somebody has read, and indexing
	// is held while it is made. newest is the last mark of all, unsaid while no event has
	// said it, and saying while one is about to.
	indexing       sync.Mutex
	index          *index
	newest         mark
	unsaid, saying bool

	// What starting the session again needs (resume.go).

	// interrupting is set while an interrupt speaks to the server, which is not left then.
	interrupting bool
	// switching is held while a model or an effort is switched (switch.go).
	switching sync.Mutex
	// env is the caller's environment, in memory only: nil after a restart of the service.
	env map[string]string
	// wanted is set when the start of the service found the session in need of it.
	wanted bool
	// restored is set until a session of an earlier run of the service has a server.
	restored bool
	// down: the session has no server, and is started again or waits for that.
	down bool
	// proving: a server is there and the start gate has not passed. Nothing is written to
	// it but by the gate.
	proving bool
	// lost: the seat was said to have lost its sign-in. askedFor is the turn after which
	// the server was asked for it.
	lost     bool
	askedFor string
	// closes is how many closes are under way or waiting, and cancel ends the try that is.
	closes int
	cancel context.CancelFunc
	// hurry makes the next try come at once; tries counts them, and tried is how the
	// newest one ended, nil for well. All three change while ending is held.
	hurry bool
	tries int
	tried *setback
	// upAt is when the server was last started again, and failed how often in a row that did
	// not last.
	upAt   time.Time
	failed int
	// searched is the seat whose leftovers were looked for.
	searched string
}

func newSession(key string, rec record) *session {
	s := &session{key: key, rec: rec, writing: make(chan struct{}, 1), kick: make(chan struct{}, 1),
		changed: make(chan struct{}), followed: map[string]bool{}}
	s.view.asksTools = rec.Mode == fleet.PermissionModeDefault
	if rec.View != nil { // also one of an earlier keeper run: startRun says what of it goes on
		s.view = *rec.View.atRest()
		// A record that an earlier build saved says nothing of the sub-agents.
		s.view.unlisted = !rec.View.Tracked
	}
	s.view.Thread = rec.ID
	return s
}

// setState says what the session is while its journal cannot.
func (s *session) setState(st fleet.SessionState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state, s.live = st, false
}

func (s *session) record() record {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rec
}

var errClosed = errors.New("the session is closed")

// change changes the record and saves it, or does neither. Several of them can want to at
// once, and a session that is being closed is changed by its close alone: a record written
// after it would bring the session back.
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
	if s.live && !s.proving {
		st = s.view.state()
	} else if s.view.Last != nil {
		st.LastTurn = s.view.Last.report()
	}
	if st.Since == nil && s.live && !s.proving && st.Status == fleet.StatusIdle {
		at := s.rec.StartedAt
		st.Since = &at
	}
	st.Sandbox, st.PermissionMode = s.rec.Sandbox, s.rec.Mode
	st.MessagingTool = d.messagingTool(s.rec, s.view.Tool)
	st.Usage = s.view.usage()
	return d.withQuota(s, st)
}

func (d *Driver) describe(s *session) fleet.Session {
	s.mu.Lock()
	defer s.mu.Unlock()
	started := s.rec.StartedAt
	out := fleet.Session{SessionRef: d.refTo(s.rec), Runtime: DefaultRuntime, Cwd: fleet.AbsolutePath(s.rec.Cwd), StartedAt: &started,
		State: d.current(s), Pins: pins(s.rec, &s.view), PromptDelivery: s.rec.Prompt, Account: s.account,
		Conversation: fleet.ResolvedConversation(s.rec.ID, fleet.ConversationCaptured, "the id of the session's thread, from the server that started it")}
	if s.rec.Start != nil { // a build that recorded no start took no definition
		out.Agent = fleet.AgentId(s.rec.Start.Agent)
	}
	return out
}

// deliveredBy is the call whose prompt the session was handed, "" for none.
func (s *session) deliveredBy() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p := s.rec.Prompt; p != nil && p.Outcome != nil && *p.Outcome == fleet.OutcomeRefused {
		return ""
	}
	return s.openedBy
}

// interested keeps a message in the view while somebody waits for it.
func (s *session) interested(id string, yes bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if yes {
		s.followed[id] = true
	} else {
		delete(s.followed, id)
	}
}

// fold takes one frame of the session's keeper, before anything else sees it.
func (d *Driver) fold(s *session, l *link, f keeper.Frame, body []byte) {
	s.mu.Lock()
	before := d.current(s)
	said := s.view.apply(f, body)
	// The account knows it before anybody is told.
	blocked := d.plans.take(s.account, said)
	s.view.notPassedOn(notPassedOn(f))
	var open []*ask
	if f.K == frameLive {
		s.live, open = true, slices.DeleteFunc(slices.Clone(s.view.Asks), func(a *ask) bool { return a.Shown })
	}
	if f.K == frameDrop && s.index != nil {
		s.index.drop(f.Through)
	}
	d.grew(s, said.marks)
	if s.view.Exited && s.live {
		s.live, s.told = false, false // the watcher says what it means
		s.state = fleet.UnknownState(fleet.ConfidenceObserved, "the session's Codex server has ended")
	} else if s.live && s.told && !s.gone && d.current(s).MateriallyDiffers(before) {
		d.announceNow(s)
	}
	close(s.changed)
	s.changed = make(chan struct{})
	s.mu.Unlock()
	if blocked {
		d.quotaChanged(s.account, s)
	}
	if said.ask {
		d.wantLimits(s.account)
	}
	// What the server asked while nobody was there holds its turn until it is answered. What
	// a person is asked is in the state by now.
	for _, a := range open {
		l.refuse(a.ID, a.Method)
	}
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

// connect makes cl the session's link. The view goes on where it is, unless the keeper is
// another one than it was made from.
func (d *Driver) connect(s *session, cl *keeper.Client, notice func(message)) *link {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.view.startRun(cl.Hello.Run)
	s.live, s.told = false, false
	for _, a := range s.view.Asks {
		a.given = nil // the journal says whether the last link's answer got through
	}
	person := func(m message) bool {
		if m.Method == askTool {
			s.mu.Lock()
			ok := s.view.wouldShowToolApproval(taken{ID: m.ID, Method: m.Method, Params: m.Params})
			s.mu.Unlock()
			return ok
		}
		return newAsk(taken{ID: m.ID, Method: m.Method, Params: m.Params}, time.Time{}, nil).Shown
	}
	s.link = newLink(cl, func(l *link, f keeper.Frame, body []byte) { d.fold(s, l, f, body) }, notice, person)
	s.link.version = d.candidate.runs()
	return s.link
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

	s, err := d.create(ctx, spec, req.DeliveryID)
	if err != nil {
		if d.ctx.Err() != nil {
			err = d.fail(fleet.ErrorUnreachable, true, "the service is stopping")
		}
		return fleet.Session{}, err
	}
	out := d.describe(s)
	out.AccountDigest = out.Account // an account's id is its digest; for the audit line of the bind
	d.creates.Done(key, driver.Created{ID: out.ID, Digest: req.BodyDigest, At: d.now()})
	return out, nil
}

// admission is what the checks before a process settled.
type admission struct {
	grants    grants
	mechanism string
	env       map[string]string
	developer string
	mode      string
	servers   toolServersStart
}

// admit refuses what can be refused before anything of the session exists. The seat
// is not looked at here: taking one is the last of these steps.
func (d *Driver) admit(spec fleet.SessionSpec) (admission, error) {
	var a admission
	if err := d.checkDefinition(spec); err != nil {
		return a, err
	}
	sup, err := d.checkSandbox(spec.Sandbox)
	if err != nil {
		return a, err
	}
	spec.Sandbox = withHome(*spec.Sandbox, spec.AgentSpec)
	for _, f := range []struct {
		field string
		set   bool
	}{
		{"agent", spec.Agent != ""}, {"resume", spec.Resume != ""},
		{"conversationId", spec.ConversationId != ""}, {"mcpConfig", len(spec.McpConfig) > 0}, {"settings", len(spec.Settings) > 0},
		{"isolateConfiguration", spec.IsolateConfiguration},
		{"remoteControl", spec.RemoteControl != nil && *spec.RemoteControl},
		{"statusLinePlanLimits", spec.StatusLinePlanLimits != nil && *spec.StatusLinePlanLimits},
	} {
		if f.set {
			return a, d.refuse(fleet.ErrorUnsupported, "the codex runtime cannot honour %q", f.field)
		}
	}
	if opensLikeTheProbe(spec.Prompt) {
		return a, d.refuse(fleet.ErrorInvalid, "a prompt of the codex runtime may not open with %s: the session's guard answers that itself", probeWord)
	}
	a.mode = spec.PermissionMode
	if a.mode == "" {
		a.mode = string(fleet.PermissionModeDefault)
	}
	if policies[a.mode] == "" {
		return a, d.refuse(fleet.ErrorUnsupported, "permissionMode %q is not one the codex runtime has", a.mode)
	}
	if f := d.candidate.checkPackage(d.pkg); f != nil {
		return a, d.unusable(f.Problem)
	}
	if why := CheckGuard(d.guard); why != "" {
		return a, d.unusable(why)
	}
	a.mechanism = sup.Mechanism
	if a.env, err = d.callerEnv(spec); err != nil {
		return a, err
	}
	if a.grants, err = d.checkGrants(spec, sup); err != nil {
		return a, err
	}
	a.developer, err = d.developerText(spec, a.grants)
	if err != nil {
		return a, err
	}
	a.servers, err = d.selectToolServers(spec, a.env, a.mode, a.grants)
	return a, err
}

func (d *Driver) unusable(problem string) error {
	return &fleet.Error{Kind: fleet.ErrorUnsupported, Machine: d.machine, Reason: fleet.ReasonRuntimeUnavailable,
		Message: "create: the codex runtime starts no session: " + problem}
}

// readText is the text of a file the create names in field, "" for none. The thread gets
// it as developer instructions and never as a person's words. within are the folders it
// must lie in, nil for any.
func (d *Driver) readText(field string, ref fleet.AbsolutePath, limit int, within []string) (string, error) {
	if ref == "" {
		return "", nil
	}
	if !filepath.IsAbs(string(ref)) {
		return "", d.refuse(fleet.ErrorInvalid, "%s must be absolute, got %q", field, string(ref))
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
				return "", d.refuse(fleet.ErrorInvalid, "%s %q is not a regular file", field, string(ref))
			}
			if why := d.notForContext(fi, string(ref), within); why != "" {
				return "", d.refuse(fleet.ErrorInvalid, "%s %q %s", field, string(ref), why)
			}
			raw, err = io.ReadAll(io.LimitReader(f, int64(limit)+1))
		}
	}
	switch {
	case err != nil:
		return "", d.refuse(fleet.ErrorInvalid, "%s %q cannot be read: %s", field, string(ref), bareCause(err))
	case len(raw) > limit:
		return "", d.refuse(fleet.ErrorInvalid, "%s %q is larger than the %d bytes it may be", field, string(ref), limit)
	case !utf8.Valid(raw):
		return "", d.refuse(fleet.ErrorInvalid, "%s %q is not UTF-8 text", field, string(ref))
	}
	return string(raw), nil
}

// notForContext says why the open file, reached by name, may not be read for a session:
// it cannot be shown to lie outside the state directory, to be none of the service's own
// files and, with within, to lie in one of these folders. It is about the file that was
// opened: a name that leads to another one by now, through a link that was changed, is no
// answer about this one.
func (d *Driver) notForContext(opened os.FileInfo, name string, within []string) string {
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
	if within != nil && !sandbox.CoversAny(within, []string{real}) {
		return "leads to a file outside what the session may read"
	}
	return ""
}

func (d *Driver) create(ctx context.Context, spec fleet.SessionSpec, call string) (*session, error) {
	repairModes(d.stateDir)
	a, err := d.admit(spec)
	if err != nil {
		return nil, err
	}
	name := spec.Name
	if !strings.HasSuffix(name, spec.Marker) {
		name += spec.Marker
	}
	if spec.Name != "" {
		// muster #926: numbered around a name another session answers to.
		var free bool
		if name, free = driver.ClaimNumbered(ctx, name); !free {
			return nil, d.refuse(fleet.ErrorConflict, "create: too many sessions already answer to %q", spec.Name)
		}
	}
	s := newSession(newSeatID(), record{Version: recordVersion, Cwd: string(spec.Cwd), Name: name,
		StartedAt: d.now().UTC().Truncate(time.Millisecond), Mode: fleet.PermissionModeState(a.mode), Start: a.startRecord(spec)})
	s.env = maps.Clone(spec.Env)
	if spec.Prompt != "" {
		s.openedBy = call
		s.rec.Prompt = fleet.PromptPending("", "the prompt is written as the session's first message")
	}
	if err := d.records.Save(s.key, s.rec); err != nil {
		return nil, d.storeFailed(err)
	}
	// Until the create ends: a read of the models may not have the seat this one needs.
	defer d.keepSeats()()
	seat, err := d.seats.take(s.key, spec.Account)
	if err != nil {
		d.forgetRecord(s.key)
		var fe *fleet.Error
		if errors.As(err, &fe) {
			fe.Machine = d.machine
		}
		return nil, err
	}
	s.rec.Seat, s.account = seat.ID, seat.Account
	credential, err := d.credentials.Mint(DefaultRuntime)
	if err != nil {
		d.logf("codex: a session's credential could not be made: %s", logtext.Text(bareCause(err), logMax))
		err = d.fail(fleet.ErrorUnreachable, true, "create: the session's credential could not be made")
	} else {
		err = d.start(ctx, s, seat, a, opening{token: credential.Path(), bind: credential.Bind})
	}
	if err != nil {
		credential.Drop()
		var refused *gateError
		if errors.As(err, &refused) {
			err = &fleet.Error{Kind: refused.kind, Machine: d.machine, Reason: refused.reason, Retryable: refused.again, Message: "create: " + refused.text}
		} else if ctx.Err() != nil {
			err = &driver.StepTimeout{Step: "starting the codex server and proving its guard", Err: ctx.Err()}
		}
		s.mu.Lock()
		l := s.link
		s.mu.Unlock()
		if l != nil {
			l.close()
		}
		if _, terr := d.tearDown(s.key, s.record(), refused != nil && refused.lost); terr != nil {
			d.logf("codex: what a refused create started could not be confirmed stopped; the next start of the service tries again")
		}
		return nil, err
	}
	credential.Keep()
	// The prompt is the first message: nobody can find the session before it holds it.
	release, _ := s.hold(context.Background())
	d.mu.Lock()
	d.sessions[s.record().ID] = s
	d.wg.Add(1)
	d.mu.Unlock()
	d.announce(s.record(), fleet.EventSessionCreated, d.describe(s))
	d.wantLimits(s.account)
	go d.watchServer(s)
	if spec.Prompt == "" {
		release()
		return s, nil
	}
	d.wg.Add(1) // the create itself is counted until it returns
	go func() {
		defer d.wg.Done()
		d.openWith(s, spec.Prompt, release)
	}()
	return s, nil
}

// openWith gives the session the prompt of its create, and tells what became of it. The
// create does not wait for that.
func (d *Driver) openWith(s *session, prompt string, release func()) {
	receipt, err := d.deliver(d.ctx, s, outgoing{text: prompt}, release)
	switch {
	case err != nil:
		receipt = refusal("%s", err.Error())
	case receipt.Reason == "":
		receipt.Reason = "the prompt's own id came back: the session has it"
	}
	if err := d.change(s, false, func(r *record) { r.Prompt = fleet.PromptDelivered(receipt.Outcome, receipt.Reason) }); err != nil && !errors.Is(err, errClosed) {
		d.logf("codex: what became of a create's prompt could not be written down: %s", logtext.Text(bareCause(err), logMax))
	}
	if d.prompts != nil && s.openedBy != "" {
		d.prompts.PromptSettled(s.openedBy, receipt.Outcome)
	}
}

func (a admission) startRecord(spec fleet.SessionSpec) *startRecord {
	r := &startRecord{Cwd: a.grants.cwd, Read: a.grants.askedRead, Write: a.grants.askedWrite, EnvNames: []string{},
		Marker: spec.Marker, ContextRef: string(spec.ContextRef), Model: spec.Model, Effort: spec.Effort}
	for name := range spec.Env {
		r.EnvNames = append(r.EnvNames, name)
	}
	slices.Sort(r.EnvNames)
	if spec.AgentSpec != nil {
		r.McpServers = slices.Clone(spec.AgentSpec.McpServers)
		if r.Agent = spec.AgentSpec.Name; r.ContextRef == "" {
			r.ContextRef = definitionOnly
		}
	}
	// The operator's instruction files alone leave no contextRef, but their text is kept
	// and sent again like the definition's (muster #1037): mark it so a resume finds it.
	if r.ContextRef == "" && a.developer != "" {
		r.ContextRef = instructionsOnly
	}
	if r.ContextRef != "" {
		sum := sha256.Sum256([]byte(a.developer))
		r.ContextDigest = hex.EncodeToString(sum[:])
	}
	return r
}

func (d *Driver) storeFailed(err error) error {
	d.logf("codex: a session's record or folder could not be written: %s", logtext.Text(bareCause(err), logMax))
	return d.fail(fleet.ErrorUnreachable, true, "create: the session's record could not be written")
}

// opening is what a start of a new session and one of a session that is started again
// differ in.
type opening struct {
	// token is the file of the session's own credential, "" for none, and bind gives the
	// credential to the thread.
	token string
	bind  func(id string) error
	// again is set for a session that has been. held is then the lock of its keeper's
	// folder, which is given up at the last moment before the next keeper takes it.
	again bool
	held  *keeper.Held
}

// folders makes the session's folder, or what of it is made anew for every start, and
// the seat: nothing in one is trusted but its sign-in, because a tool of a session wrote
// there. It returns the guard's program in the session's copy.
func (d *Driver) folders(ctx context.Context, s *session, seat string, a admission, o opening) (program string, err error) {
	seatDir, dir := d.seats.seatDir(seat), d.sessionDir(s.key)
	guardDir, keeperDir := filepath.Join(dir, guardName), filepath.Join(dir, keeperName)
	if err := emptySeat(ctx, seatDir, d.seats.remove); err != nil {
		return "", err
	}
	if err := writeSettings(seatDir, a.grants.cwd, d.candidate); err != nil {
		return "", err
	}
	if o.again {
		if err := privfs.RemoveAll(guardDir); err != nil {
			return "", err
		}
	} else if err := os.Mkdir(dir, 0o700); err != nil {
		return "", err
	}
	if program, err = d.guard.CopyTo(guardDir, 0o500); err != nil {
		return "", err
	}
	if o.again {
		if err := privfs.MkdirAll(keeperDir); err != nil {
			return "", err
		}
		return program, d.putRollout(ctx, s, seat)
	}
	if err := os.Mkdir(keeperDir, 0o700); err != nil {
		return "", err
	}
	if s.rec.Start.ContextRef != "" {
		err = privfs.WriteFile(filepath.Join(dir, contextName), []byte(a.developer))
	}
	return program, err
}

// start rebuilds the seat, starts the server in the sandbox under a keeper and takes
// it through the gate. It is the only way a server of a session starts, the first time
// and every other. The caller tears down after an error.
func (d *Driver) start(ctx context.Context, s *session, seat seatRecord, a admission, o opening) error {
	was := s.record()
	seatDir, dir := d.seats.seatDir(seat.ID), d.sessionDir(s.key)
	if err := d.change(s, false, func(r *record) { r.Seat, r.Unproved = seat.ID, o.again }); err != nil {
		return d.storeFailed(err)
	}
	program, err := d.folders(ctx, s, seat.ID, a, o)
	if err != nil {
		return d.storeFailed(err)
	}
	if err := d.at("seat filled"); err != nil {
		return err
	}
	// Always the same one on this seat: what a keeper started that comes late carries it too.
	label := seat.Label
	if d.labels && label == "" {
		label = sandbox.NewLabel()
	}
	// From what the session has now, and never from what the last server was given.
	plan := a.grants.plan(a.mechanism, seatDir, filepath.Dir(program), o.token, label)
	argv, err := plan.WrapInline([]string{filepath.Join(d.pkg, filepath.FromSlash(serverProgram)), "--listen", "stdio://"})
	if err != nil {
		return d.refuse(fleet.ErrorUnsupported, "the sandbox could not be prepared: %s", err.Error())
	}
	env := sessionEnviron(seatDir, filepath.Dir(program))
	for k, v := range a.env {
		env[k] = v
	}
	exemptLoopback(env)
	d.candidate.addEnv(env)
	if o.token != "" {
		env[sessioncred.EnvName] = o.token
	}
	tool := d.messagingFor(o.token)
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
	if o.held != nil {
		if err := o.held.Release(); err != nil {
			return d.storeFailed(err)
		}
	}
	if err := d.at("folder given up"); err != nil {
		return err
	}
	opt := d.keeperOptions(keeperDir)
	opt.Argv, opt.Env, opt.WorkDir, opt.Mask = argv, envList(env), a.grants.cwd, append(masks(a.env, *account, seat), tool.masks()...)
	h, err := keeper.Start(opt)
	if o.again && errors.Is(err, keeper.ErrHeld) {
		return err // one that was started before came first
	}
	if err != nil {
		d.logf("codex: a session's server could not be started: %s", logtext.Text(err.Error(), logMax))
		return gateRefusal("the codex server could not be started in the sandbox")
	}
	if err := d.change(s, false, func(r *record) {
		r.Server, r.Run, r.Sandbox, r.Messaging = h.Run.Agent, h.Run.Run, plan.State(), &tool.record
	}); err != nil {
		return d.storeFailed(err)
	}
	if err := d.at("keeper started"); err != nil {
		return err
	}
	if o.again {
		// The keeper's folder is locked now: none that was started earlier gets to run.
		d.seats.settleLeft(ctx, s.key)
		if err := d.at("old seat settled"); err != nil {
			return err
		}
	}
	cl, err := attach(keeperDir, "", 0)
	if err != nil {
		return gateRefusal("the codex server's keeper did not answer")
	}
	a.servers = a.servers.withSeatEnv(seatDir)
	box := newInbox()
	thread, err := d.pass(ctx, d.connect(s, cl, box.put), box, gateRequest{seat: seat.ID, account: seat.Account, thread: was.ID, cwd: a.grants.cwd, policy: policies[a.mode],
		developer: a.developer, program: program, home: filepath.Join(seatDir, homeName),
		model: was.Start.Model, effort: was.Start.Effort, messaging: tool, servers: a.servers})
	if err != nil {
		return err
	}
	if err := d.at("guard proved"); err != nil {
		return err
	}
	if !o.again {
		d.mu.Lock()
		_, taken := d.sessions[thread.id]
		d.mu.Unlock()
		if taken {
			return gateRefusal("the codex server gave the thread the id of another session")
		}
		if err := o.bind(thread.id); err != nil {
			return d.storeFailed(err)
		}
	}
	if err := d.change(s, false, func(r *record) {
		s.view.Thread, s.told = thread.id, true
		d.plans.save() // before what it was read from is passed over
		r.ID, r.Unproved = thread.id, false
		if r.Cursor = 0; s.view.quiet() { // else the one of the last run stays, and the journal is read whole
			r.Cursor, r.View = s.view.Seq, s.view.atRest()
		}
		if file := d.inSeat(seat.ID, thread.file); file != "" || !o.again {
			start := *r.Start
			start.Rollout = file
			r.Start = &start
		}
	}); err != nil {
		return d.storeFailed(err)
	}
	return nil
}

// keeperOptions is how a session's keeper is started, but for what it runs. The folder
// is the driver's: a keeper that starts late, on a seat that was given on, finds none and
// starts nothing.
func (d *Driver) keeperOptions(dir string) keeper.StartOptions {
	return keeper.StartOptions{Dir: dir, Socket: keeper.SocketPath(d.stateDir, dir), Slice: d.slice,
		Exe: sandbox.Launcher(), Reap: !d.labels, CallersDir: true}
}

// inSeat is the path of a conversation's file relative to its seat, "" for one that is
// not where Codex keeps them.
func (d *Driver) inSeat(seat, file string) string {
	rel, err := filepath.Rel(d.seats.seatDir(seat), file)
	if err != nil || !filepath.IsLocal(rel) || !strings.HasPrefix(filepath.ToSlash(rel), codexName+"/sessions/") {
		return ""
	}
	return rel
}

// watchServer looks after a session until it is closed, cannot go on or the service
// stops: it watches the server, and starts it again when it has ended.
func (d *Driver) watchServer(s *session) {
	defer d.wg.Done()
	for {
		how, goOn := d.watch(s)
		if !goOn || !d.bringBack(s, how) {
			return
		}
	}
}

// watch watches a session's server until it ends or has to be ended, and says how that
// came about. It answers false when the session is closed or the service stops. A
// connection to the keeper that breaks is made again.
func (d *Driver) watch(s *session) (how string, ended bool) {
	dir := filepath.Join(d.sessionDir(s.key), keeperName)
	var said string
	for {
		s.mu.Lock()
		l, gone, unproved := s.link, s.gone, s.rec.Unproved
		s.mu.Unlock()
		if gone {
			return "", false
		}
		if unproved {
			return "the service ended while its Codex server was started again", true
		}
		if l != nil {
			switch d.lookAfter(s, l) {
			case serviceStops:
				l.close() // the keeper and its server go on without this service
				return "", false
			case seatIsLost:
				return "its signed-in home has lost its sign-in", true
			}
			if e := l.ended(); e != nil {
				return "its Codex server ended (" + exitText(e) + ")", true
			}
			s.mu.Lock()
			gone = s.gone
			s.mu.Unlock()
			if gone {
				return "", false // a close ended the link, and must be the only one to speak to the keeper
			}
		}
		state, exit, err := keeper.Inspect(dir)
		var next *keeper.Client
		switch {
		case err != nil:
		case state != keeper.Alive:
			if exit != nil {
				return "its Codex server ended (" + exitText(exit) + ")", true
			}
			return "the process that kept its Codex server is gone, and the server with it", true
		default:
			s.mu.Lock()
			run, seq := s.view.Run, s.view.Seq
			s.mu.Unlock()
			next, err = attach(dir, run, seq)
		}
		if err != nil && said == "" {
			said = logtext.Text(bareCause(err), logMax)
			d.logf("codex: a session's server cannot be reached and is tried again: %s", said)
		}
		s.mu.Lock()
		gone = s.gone
		if !gone && err != nil {
			s.link = nil
		}
		s.mu.Unlock()
		if gone { // closed meanwhile
			if err == nil {
				_ = next.Close()
			}
			return "", false
		}
		if err == nil {
			said = ""
			d.connect(s, next, func(message) {})
			// Its keeper runs, so no earlier one can start there. This can take long.
			d.wg.Add(1)
			go func() {
				defer d.wg.Done()
				d.seats.settleLeft(d.ctx, s.key)
			}()
			continue
		}
		s.setState(fleet.UnknownState(fleet.ConfidenceObserved, "the session's server cannot be reached; it is tried again"))
		select {
		case <-time.After(d.limits.relink):
		case <-d.ctx.Done():
			return "", false
		}
	}
}

// whyLeft is why lookAfter is done with a link.
type whyLeft int

const (
	linkEnded whyLeft = iota
	serviceStops
	// seatIsLost: the seat has lost its sign-in, and the session can go to another one.
	seatIsLost
)

// lookAfter looks after a session while its link lasts: what was left open is settled, what
// was learned is saved.
func (d *Driver) lookAfter(s *session, l *link) whyLeft {
	for {
		var again <-chan time.Time
		if wait := d.tend(s, l); wait > 0 {
			again = time.After(wait)
		}
		if d.canLeave(s) {
			return seatIsLost
		}
		select {
		case <-l.done:
			return linkEnded
		case <-d.ctx.Done():
			return serviceStops
		case <-s.kick:
		case <-again:
		}
	}
}

// tend does what the view asks for, and says when to look again if nothing changes.
func (d *Driver) tend(s *session, l *link) (again time.Duration) {
	s.mu.Lock()
	ready, blind, first := s.live && s.link == l && !s.gone, s.view.Blind, false
	if ready {
		first = s.restored // a keeper stays for a while after its server, so an answer of it is not enough
		s.restored = false
	}
	s.mu.Unlock()
	if !ready {
		return 0
	}
	if first {
		d.wantLimits(s.account)
	}
	if blind && !d.lookAgain(s, l) {
		again = d.limits.retry
	}
	if !d.lookForSubs(s, l) {
		again = d.limits.retry
	}
	if !d.lookForSignIn(s, l) {
		again = d.limits.answer
	}
	rewrite, later := d.judge(s)
	if rewrite {
		d.rewriteLost(s, l)
		_, later = d.judge(s)
	}
	if later > 0 && (again == 0 || later < again) {
		again = later
	}
	d.saveAtRest(s, l)

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.live && s.link == l && !s.gone && !s.told {
		s.told = true
		d.announceNow(s)
	}
	return again
}

// lookAgain asks the server what its thread does, because records of it are gone.
func (d *Driver) lookAgain(s *session, l *link) bool {
	ctx, cancel := context.WithTimeout(d.ctx, d.limits.answer)
	defer cancel()
	thread := s.record().ID
	var got struct {
		Thread struct {
			Status struct {
				Type string `json:"type"`
			} `json:"status"`
		} `json:"thread"`
	}
	if err := l.call(ctx, "thread/read", map[string]any{"threadId": thread}, &got); err != nil {
		return false
	}
	turn := ""
	switch got.Thread.Status.Type {
	case "idle", "systemError":
	case "active":
		var err error
		if turn, err = runningTurn(ctx, l, thread); err != nil || turn == "" {
			return false
		}
	default:
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.view.found(turn, d.now())
	return true
}

// lookForSubs asks the server which sub-agents work, when the journal cannot say it. It
// answers false when that is to be asked again.
func (d *Driver) lookForSubs(s *session, l *link) bool {
	s.mu.Lock()
	unlisted, thread, gaps := s.view.unlisted, s.rec.ID, s.view.gaps
	s.mu.Unlock()
	if !unlisted {
		return true
	}
	ctx, cancel := context.WithTimeout(d.ctx, d.limits.answer)
	defer cancel()
	running, complete, err := workingSubs(ctx, l, thread)
	if err != nil {
		return false
	}
	d.amend(s, func(v *view) { v.listed(running, complete, gaps, d.now()) })
	return complete
}

// workingSubs asks the server which sub-agents of the thread, at any depth, have a turn
// running. complete is false when one reads active with no turn in progress: its turn is
// about to start, or has just ended.
func workingSubs(ctx context.Context, l *link, thread string) (running []turnRef, complete bool, err error) {
	params := map[string]any{"ancestorThreadId": thread}
	var active []string
	for {
		var page struct {
			Data []struct {
				ID     string `json:"id"`
				Status struct {
					Type string `json:"type"`
				} `json:"status"`
			} `json:"data"`
			Next *string `json:"nextCursor"`
		}
		if err := l.call(ctx, "thread/list", params, &page); err != nil {
			return nil, false, err
		}
		for _, t := range page.Data {
			if t.Status.Type == "active" && t.ID != thread {
				active = append(active, t.ID)
			}
		}
		if page.Next == nil || *page.Next == "" {
			break
		}
		params["cursor"] = *page.Next
	}
	complete = true
	for _, id := range active {
		turn, err := runningTurn(ctx, l, id)
		if err != nil {
			return nil, false, err
		}
		if turn == "" {
			complete = false
			continue
		}
		running = append(running, turnRef{id, turn})
	}
	return running, complete, nil
}

// runningTurn is the id of the thread's turn in progress, "" for none.
func runningTurn(ctx context.Context, l *link, thread string) (string, error) {
	var turns struct {
		Data []struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		} `json:"data"`
	}
	err := l.call(ctx, "thread/turns/list", map[string]any{"threadId": thread, "limit": 1, "sortDirection": "desc", "itemsView": "notLoaded"}, &turns)
	if err != nil || len(turns.Data) == 0 || turns.Data[0].Status != "inProgress" {
		return "", err
	}
	return turns.Data[0].ID, nil
}

// amend changes what the view says by something else than a frame of the journal, and says
// the new state.
func (d *Driver) amend(s *session, change func(*view)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	before := d.current(s)
	change(&s.view)
	if s.live && s.told && !s.gone && d.current(s).MateriallyDiffers(before) {
		d.announceNow(s)
	}
	close(s.changed)
	s.changed = make(chan struct{})
}

// saveAtRest saves the view once a turn has ended and nothing is outstanding, so that a
// restart reads the journal from there, when what it says of a gap has changed, and once
// after a gap it has met. It also drops the messages nobody asks about.
func (d *Driver) saveAtRest(s *session, l *link) {
	s.mu.Lock()
	s.view.sent = slices.DeleteFunc(s.view.sent, func(m *sent) bool { return m.settled() && !s.followed[m.id] })
	last, saved, start := s.view.Last, s.rec.View, s.rec.Start
	due := s.view.quiet() && (last != nil && (saved == nil || saved.Run != s.view.Run || saved.Last == nil || saved.Last.ID != last.ID) ||
		// An interrupt is not in the journal. And a save from before a gap says nothing of it,
		// also where an interrupt has ended what the gap made it say before a save was due.
		saved != nil && saved.Run == s.view.Run && (saved.Torn != s.view.Torn || saved.gaps != s.view.gaps))
	seat, thread := s.rec.Seat, s.rec.ID
	s.mu.Unlock()
	if !due {
		return
	}
	file := ""
	if start != nil && start.Rollout == "" {
		ctx, cancel := context.WithTimeout(d.ctx, d.limits.answer)
		defer cancel()
		var got struct {
			Thread struct {
				Path string `json:"path"`
			} `json:"thread"`
		}
		if l.call(ctx, "thread/read", map[string]any{"threadId": thread}, &got) == nil {
			file = d.inSeat(seat, got.Thread.Path)
		}
	}
	save := func(r *record) {
		if s.view.quiet() { // else the next turn's end is time enough
			d.plans.save() // first: what the view has read is not read again
			r.Run, r.Cursor, r.View = s.view.Run, s.view.Seq, s.view.atRest()
		}
		if file != "" {
			start := *r.Start
			start.Rollout = file
			r.Start = &start
		}
	}
	err := d.change(s, false, save)
	if errors.Is(err, fs.ErrPermission) { // a tool of the session can have closed the folder
		repairModes(d.stateDir)
		err = d.change(s, false, save)
	}
	if err != nil && !errors.Is(err, errClosed) {
		d.logf("codex: a session's record could not be written; after a restart more of its journal is read: %s", logtext.Text(bareCause(err), logMax))
	}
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
	defer s.closing()()
	s.ending.Lock()
	defer s.ending.Unlock()
	if d.find(ref.ID) != s {
		return fleet.Ack{}, d.noSession(ref) // another close was first
	}
	rec := s.record()
	if want := req.Expect.StartedAt; want != nil && !rec.StartedAt.Equal(*want) {
		return fleet.Ack{}, fmt.Errorf("%w: id %q holds a session started at %s; the caller meant the one started at %s",
			fleet.ErrAmbiguousTarget, ref.ID, rec.StartedAt.Format(time.RFC3339Nano), want.Format(time.RFC3339Nano))
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return fleet.Ack{}, d.fail(fleet.ErrorUnreachable, true, "the service is stopping")
	}
	d.wg.Add(1)
	d.mu.Unlock()
	defer d.wg.Done()

	end := d.enderOf(s.key, rec)
	if err := end.try(func() error {
		return d.change(s, true, func(r *record) {
			// What it spent goes along, for a start of the service that has to finish this.
			d.plans.save()
			r.Ending, r.View = true, s.view.atRest()
		})
	}); err != nil {
		said := "nothing was stopped"
		if end.killed() {
			said = "its server was stopped, because something closes this service's folders; close it again"
		}
		return fleet.Ack{}, d.fail(fleet.ErrorUnreachable, true, "close: the session's record could not be written; "+said)
	}
	s.mu.Lock()
	s.gone = true
	l, lost := s.link, s.lost
	s.link = nil
	s.mu.Unlock()
	s.wake() // whoever waits to start it again
	if l != nil {
		l.close()
	}
	var spent *fleet.ClosedUsage
	end.stopped = func() {
		s.mu.Lock()
		v := s.view.atRest()
		s.mu.Unlock()
		d.readRest(v, s.key, rec.Run, s.account)
		spent = v.lastUsage()
	}
	note, err := d.tearDownBy(end, lost)
	if err != nil {
		s.setState(fleet.UnknownState(fleet.ConfidenceObserved, "a close did not finish, and the session's server may still run; close it again"))
		d.announceState(s)
		return fleet.Ack{}, d.fail(fleet.ErrorUnreachable, true, "close: not everything of the session could be stopped and removed; it is kept, close it again")
	}
	d.mu.Lock()
	delete(d.sessions, rec.ID)
	d.mu.Unlock()
	d.keepFinal(rec.ID, spent)
	d.announce(rec, fleet.EventSessionClosed, fleet.SessionStatePayload{Ref: d.ref(s),
		State: fleet.ObservedState(fleet.StatusDead, "the session was closed", nil), FinalUsage: spent})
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
	if end.stopped != nil {
		end.stopped()
	}
	if seat != "" {
		// On disk before the folder goes, which is what said it: a pass that finds no
		// folder must not have to guess.
		clear, err := d.judgeSeat(key, *doc.seat(seat), keeperDir)
		if err != nil {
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
	d.seats.settleLeft(d.seats.ctx, key)
	d.forgetRecord(key)
	return note, nil
}

// judgeSeat writes in the register whether nothing that was started on the session's seat
// still runs, and returns it. Its keeper has ended, and none can start.
func (d *Driver) judgeSeat(key string, seat seatRecord, keeperDir string) (clear bool, err error) {
	if clear, err = d.treeEnded(seat, keeperDir); err != nil {
		return false, err
	}
	if err := d.seats.askLeft(key); err != nil {
		return false, err
	}
	tree := treeClear
	if !clear {
		tree = treeKept
		if err := d.seats.keepLeft(key); err != nil {
			return false, err
		}
	}
	return clear, d.seats.mark(seat.ID, key, tree)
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
// Where the seat has a label, what carries it is stopped, and the system is asked whatever
// the seat's mark says: one that was kept back is asked about again each time.
func (d *Driver) treeEnded(seat seatRecord, keeperDir string) (bool, error) {
	clear, err := d.seats.shownClear(seat)
	if err != nil || clear || d.labels {
		return clear, err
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
	doc := d.seats.view()
	accountOf := func(rec record) string {
		if seat := doc.seat(rec.Seat); seat != nil {
			return seat.Account
		}
		return ""
	}
	known := map[string]bool{}
	unfinished := map[string]record{}
	for _, e := range entries {
		// muster #989: a save that a kill cut short. The entries were listed before
		// this run saved any record, so none of them is a save under way.
		if e.Type().IsRegular() && state.IsTemp(e.Name()) {
			if err := os.Remove(filepath.Join(d.records.Dir(), e.Name())); err != nil {
				d.logf("codex: a half-saved session record could not be removed; the next start tries again: %s",
					logtext.Text(bareCause(err), logMax))
			}
			continue
		}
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
			if rec.ID != "" {
				// Before this returns, and not where the rest of the close is done: the closed
				// session is written down by the first listing, with the figure or without.
				s := newSession(key, rec)
				d.readRest(&s.view, key, rec.Run, accountOf(rec))
				d.keepFinal(rec.ID, s.view.lastUsage())
			}
			continue
		}
		if rec.Prompt != nil && rec.Prompt.Outcome == nil {
			rec.Prompt = fleet.PromptDelivered(fleet.OutcomeUnknown, "the service was restarted before it was known what became of the prompt")
		}
		s := newSession(key, rec)
		s.restored, s.account = true, accountOf(rec)
		if r := s.view.Refused; r != nil && r.Limit == "" {
			d.plans.take(s.account, learned{at: r.At, refused: r}) // where the file was lost
		}
		s.setState(fleet.UnknownState(fleet.ConfidenceObserved, "the service has started and has not reached the session's server yet"))
		if rec.Start != nil && len(rec.Start.EnvNames) > 0 {
			// A keeper stays for a while after its server, to tell how that ended.
			state, exit, err := keeper.Inspect(filepath.Join(d.sessionDir(key), keeperName))
			if s.wanted = rec.Unproved || (err == nil && (state != keeper.Alive || exit != nil)); s.wanted {
				d.left++
			}
		}
		d.mu.Lock()
		d.sessions[rec.ID] = s
		d.mu.Unlock()
		d.wg.Add(1)
		go d.watchServer(s)
	}
	for _, b := range d.plans.blocks() {
		d.quotaChanged(b.Credential, nil) // its reset time can pass from now on
	}
	settle, err := d.seats.settleAtStart(known)
	if err != nil {
		return err
	}
	d.wg.Add(1)
	go func() { // it empties seats, which can take long
		defer d.wg.Done()
		settle(d.ctx)
	}()
	for _, seat := range doc.Seats {
		// A read of the models that the last run did not finish (#998). It started no tool,
		// so its seat is emptied here, before this run looks for one to read on.
		if seat.Holder == reader {
			if err := d.seats.giveBack(seat.ID, reader); err != nil {
				d.logf("codex: the signed-in home a read of the models had could not be emptied: %s", logtext.Text(bareCause(err), logMax))
			}
			continue
		}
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
		if (f.ID != "" && f.ID != got.ID) || (f.Status != "" && f.Status != got.State.Status) || (f.Agent != "" && f.Agent != got.Agent) ||
			!strings.HasPrefix(string(got.Cwd), f.CwdPrefix) {
			continue
		}
		out = append(out, got)
	}
	slices.SortFunc(out, func(a, b fleet.Session) int { return a.StartedAt.Compare(*b.StartedAt) })
	n := len(out)
	return fleet.NewCollection(out, []fleet.SourceStatus{{Machine: d.machine, Status: fleet.SourceOK, Count: &n, ObservedAt: d.now().UTC(),
		Quotas: d.plans.blocks()}})
}
