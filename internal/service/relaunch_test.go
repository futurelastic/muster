package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/createpolicy"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/drivers/stub"
	"github.com/futurelastic/muster/internal/sessionenv"
	"github.com/futurelastic/muster/internal/state"
)

// muster #714: the paced relaunch. A fake runtime and an injected clock drive the
// run's loop by hand, so no test waits in real time.

const rlKind fleet.RuntimeId = "rl"

type rlClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *rlClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *rlClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type rlSession struct {
	s     fleet.Session
	state fleet.SessionState
}

type rlCreate struct {
	spec fleet.SessionSpec
	key  string
	at   time.Time
}

type rlRespond struct {
	id     string
	choice int
	nonce  string
	at     time.Time
}

// rlDriver stands in for a runtime a relaunch can act on. Its session ids are
// their names, as the terminal driver's are, and it appends a marker to a name the
// same way.
type rlDriver struct {
	stub.Driver
	clock *rlClock
	// replayed makes every create answer as a repeat of an earlier one.
	replayed bool

	mu       sync.Mutex
	sessions map[string]*rlSession
	records  map[string]int // conversation -> entries in its record
	nextConv int
	nextName int

	creates  []rlCreate
	closes   []string
	responds []rlRespond
	keys     int

	partial    bool
	noRelaunch bool
	// envMarker is a marker this machine's environment is scoped to.
	envMarker   string
	createFails func(fleet.SessionSpec) error
	// failClaimed fails a create after its name is chosen.
	failClaimed func(name string) error
	// checkAccount, when set, is what CheckAccount answers (muster #795).
	checkAccount func(fleet.SessionSpec) error
	// closeFails, when set, is what a close answers, with nothing closed.
	closeFails error
	// onStart sets the state a new session is read in.
	onStart func(name string, st *fleet.SessionState)
	// onRespond, when set, decides what an answer does; by default the prompt
	// goes away and the session is idle.
	onRespond func(s *rlSession)
	// hooks run at the effect of a call, with the driver unlocked, so a test can
	// take a picture of what is on disk at that moment.
	beforeClose, afterClose, beforeCreate, afterCreate func(name string)
	// reasons collects the pass reason of every call made to the driver.
	reasons map[driver.PassReason]int
	// stateRead runs after each state read, so a test can change a session
	// between two of them.
	stateRead func(name string)
	// tasks are the open background tasks of a session (muster #973): no entry
	// is none, a nil one is not known. Only the single-session read carries
	// them, as in the terminal driver.
	tasks map[string][]fleet.OpenTask
	// cannotTellTasks declares a runtime that never tells them.
	cannotTellTasks bool
	// canSleep declares `sleep` true (muster #1026), so a create naming a sleep
	// time is accepted and the session reports it. The default false is every
	// present runtime's answer.
	canSleep bool
	// taskReadFails, when set, is what a single-session read answers.
	taskReadFails error
	// taskRead runs after each single-session read, and taskReads counts them.
	taskRead  func(name string)
	taskReads int
}

func newRlDriver(c *rlClock) *rlDriver {
	return &rlDriver{Driver: stub.Driver{DeadlineMs: 2000}, clock: c,
		sessions: map[string]*rlSession{}, records: map[string]int{}}
}

func (d *rlDriver) Capabilities() fleet.DriverCapabilities {
	c := d.Driver.Capabilities()
	c.Source = fleet.CapabilitiesObserved
	c.SupportsResume = true
	c.Relaunches = fleet.Declared(!d.noRelaunch)
	c.Sleep = fleet.Declared(d.canSleep)
	c.ReportsOpenTasks = !d.cannotTellTasks
	c.IsolatesEnvironment = true
	c.IsolatesConfiguration = true
	c.CreatePermissionModes = []string{string(fleet.PermissionModeDefault), fleet.PermissionModeBypass}
	c.Sandbox = &fleet.SandboxSupport{
		Mechanism:       "test",
		Denies:          []fleet.SandboxDeny{fleet.SandboxDenyFiles},
		Network:         []fleet.SandboxNetwork{fleet.SandboxNetworkOpen, fleet.SandboxNetworkClosed},
		PackageCache:    []fleet.PackageCacheMode{fleet.PackageCachePrivate},
		PackageManagers: []fleet.PackageManager{fleet.PackageManagerGo},
	}
	return c
}

// idleState is an idle session showing the ordinary permission mode, as a
// runtime that observes its mode reads it.
func (d *rlDriver) EnvironmentNeedsMarker(spec fleet.SessionSpec) bool {
	return d.envMarker != "" && spec.Marker == d.envMarker
}

// saw notes the pass reason ctx carries; a call that names none counts as "".
func (d *rlDriver) saw(ctx context.Context) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.reasons == nil {
		d.reasons = map[driver.PassReason]int{}
	}
	d.reasons[driver.PassReasonOf(ctx, "")]++
}

func idleState() fleet.SessionState {
	st := fleet.ObservedState(fleet.StatusIdle, "fake", nil)
	st.PermissionMode = fleet.PermissionModeDefault
	return st
}

func (d *rlDriver) CheckAccount(spec fleet.SessionSpec) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.checkAccount == nil {
		return nil
	}
	return d.checkAccount(spec)
}

func (d *rlDriver) Create(ctx context.Context, _ fleet.Request, key string, spec fleet.SessionSpec) (fleet.Session, error) {
	d.saw(ctx)
	if d.beforeCreate != nil {
		d.beforeCreate(spec.Name)
	}
	d.mu.Lock()
	d.creates = append(d.creates, rlCreate{spec: spec, key: key, at: d.clock.now()})
	if d.createFails != nil {
		if err := d.createFails(spec); err != nil {
			d.mu.Unlock()
			return fleet.Session{}, err
		}
	}
	name := spec.Name
	if name == "" {
		d.nextName++
		name = fmt.Sprintf("n%d", d.nextName)
	}
	if spec.Marker != "" && !strings.HasSuffix(name, spec.Marker) {
		name += spec.Marker
	}
	// Numbered around its own sessions and around what the service holds
	// (muster #926), as the terminal driver does.
	for n, asked := 1, name; n <= driver.MaxNameAttempts; n++ {
		name = driver.NumberedName(asked, n)
		if _, taken := d.sessions[name]; !taken && driver.ClaimName(ctx, name) {
			break
		}
	}
	if d.failClaimed != nil {
		if err := d.failClaimed(name); err != nil {
			d.mu.Unlock()
			return fleet.Session{}, err
		}
	}
	conv := spec.Resume
	if conv == "" {
		conv = spec.ConversationId
	}
	if conv == "" {
		d.nextConv++
		conv = fmt.Sprintf("conv-%d", d.nextConv)
	}
	if _, ok := d.records[conv]; !ok {
		d.records[conv] = 1
	}
	started := d.clock.now().Truncate(time.Second)
	sess := fleet.Session{
		SessionRef:   fleet.SessionRef{Machine: spec.Machine, ID: name, Name: name},
		Account:      spec.Account,
		Runtime:      rlKind,
		Cwd:          spec.Cwd,
		Agent:        spec.Agent,
		StartedAt:    &started,
		SleepAfter:   spec.SleepAfter, // muster #1026: kept with the session, so a listing reports it
		Conversation: &fleet.ConversationRef{Known: true, ID: conv, Source: fleet.ConversationCaptured, Evidence: "rlDriver fixture"},
	}
	if spec.Resume != "" {
		yes := true
		sess.ResumeOutcome = &fleet.ResumeOutcome{Requested: spec.Resume, Honoured: &yes, Evidence: "rlDriver fixture"}
	}
	st := idleState()
	if d.onStart != nil {
		d.onStart(name, &st)
	}
	sess.State = st
	d.sessions[name] = &rlSession{s: sess, state: st}
	sess.Replayed = d.replayed
	d.mu.Unlock()
	if d.afterCreate != nil {
		d.afterCreate(name)
	}
	return sess, nil
}

func (d *rlDriver) List(ctx context.Context, _ fleet.Request, _ driver.ListFilter) (fleet.Collection[fleet.Session], error) {
	d.saw(ctx)
	d.mu.Lock()
	defer d.mu.Unlock()
	items := make([]fleet.Session, 0, len(d.sessions))
	for _, name := range slices.Sorted(maps.Keys(d.sessions)) {
		s := d.sessions[name]
		it := s.s
		it.State = s.state
		items = append(items, it)
	}
	src := fleet.SourceStatus{Machine: "testbox", Status: fleet.SourceOK, ObservedAt: time.Now()}
	if d.partial {
		src.Status, src.Error = fleet.SourceDegraded, "half read"
	}
	return fleet.NewCollection(items, []fleet.SourceStatus{src})
}

func (d *rlDriver) State(ctx context.Context, _ fleet.Request, ref fleet.SessionRef) (fleet.SessionState, error) {
	d.saw(ctx)
	d.mu.Lock()
	s, ok := d.sessions[ref.ID]
	var st fleet.SessionState
	if ok {
		st = s.state
	}
	d.mu.Unlock()
	if !ok {
		return fleet.SessionState{}, fmt.Errorf("%w: %q", fleet.ErrNoSuchSession, ref.ID)
	}
	if d.stateRead != nil {
		d.stateRead(ref.ID)
	}
	return st, nil
}

func (d *rlDriver) ReadSession(ctx context.Context, _ fleet.Request, ref fleet.SessionRef, _ []string) (driver.SessionRead, error) {
	d.saw(ctx)
	d.mu.Lock()
	d.taskReads++
	failed := d.taskReadFails
	var read driver.SessionRead
	s, ok := d.sessions[ref.ID]
	if ok {
		row := s.s
		row.State = s.state
		if !d.cannotTellTasks {
			tasks, set := d.tasks[ref.ID]
			if !set {
				tasks = []fleet.OpenTask{}
			}
			row.State.OpenTasks = tasks
		}
		read.Session = &row
	}
	d.mu.Unlock()
	if failed != nil {
		return driver.SessionRead{}, failed
	}
	if !ok {
		return driver.SessionRead{}, fmt.Errorf("%w: %q", fleet.ErrNoSuchSession, ref.ID)
	}
	if d.taskRead != nil {
		d.taskRead(ref.ID)
	}
	return read, nil
}

func (d *rlDriver) setTasks(name string, tasks []fleet.OpenTask) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.tasks == nil {
		d.tasks = map[string][]fleet.OpenTask{}
	}
	d.tasks[name] = tasks
}

func (d *rlDriver) taskReadCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.taskReads
}

func (d *rlDriver) Close(ctx context.Context, req fleet.Request, ref fleet.SessionRef) (fleet.Ack, error) {
	d.saw(ctx)
	if d.beforeClose != nil {
		d.beforeClose(ref.ID)
	}
	if d.closeFails != nil {
		return fleet.Ack{}, d.closeFails
	}
	d.mu.Lock()
	s, ok := d.sessions[ref.ID]
	if !ok {
		d.mu.Unlock()
		return fleet.Ack{}, fmt.Errorf("%w: %q", fleet.ErrNoSuchSession, ref.ID)
	}
	if want := req.Expect.StartedAt; want != nil && !s.s.StartedAt.Equal(*want) {
		d.mu.Unlock()
		return fleet.Ack{}, fleet.ErrAmbiguousTarget
	}
	d.closes = append(d.closes, ref.ID)
	delete(d.sessions, ref.ID)
	d.mu.Unlock()
	if d.afterClose != nil {
		d.afterClose(ref.ID)
	}
	return fleet.Ack{Accepted: true}, nil
}

func (d *rlDriver) Record(ctx context.Context, _ fleet.Request, ref fleet.SessionRef, q fleet.RecordQuery) (fleet.RecordPage, error) {
	d.saw(ctx)
	d.mu.Lock()
	defer d.mu.Unlock()
	s, ok := d.sessions[ref.ID]
	if !ok {
		return fleet.RecordPage{}, fmt.Errorf("%w: %q", fleet.ErrNoSuchSession, ref.ID)
	}
	n := min(d.records[s.s.Conversation.ID], q.Limit)
	return fleet.RecordPage{Messages: make([]fleet.RecordMessage, n)}, nil
}

func (d *rlDriver) Respond(ctx context.Context, _ fleet.Request, ref fleet.SessionRef, resp fleet.Response) (fleet.DeliveryReceipt, error) {
	d.saw(ctx)
	d.mu.Lock()
	defer d.mu.Unlock()
	d.responds = append(d.responds, rlRespond{id: ref.ID, choice: resp.Choice, nonce: resp.Nonce, at: d.clock.now()})
	if s, ok := d.sessions[ref.ID]; ok {
		if d.onRespond != nil {
			d.onRespond(s)
		} else {
			s.state = idleState()
		}
	}
	return fleet.DeliveryReceipt{Outcome: fleet.OutcomeSubmitted}, nil
}

func (d *rlDriver) setState(name string, st fleet.SessionState) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.sessions[name].state = st
}

func (d *rlDriver) names() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Sorted(maps.Keys(d.sessions))
}

func (d *rlDriver) closedNames() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.closes)
}

func (d *rlDriver) createdSpecs() []rlCreate {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.creates)
}

// reset forgets the calls so far: what follows is the run's own.
func (d *rlDriver) reset() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.creates, d.closes, d.responds = nil, nil, nil
}

// clone is the runtime as it stands, for a service started again over it.
func (d *rlDriver) clone() *rlDriver {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := newRlDriver(d.clock)
	out.canSleep = d.canSleep
	for k, v := range d.sessions {
		cp := *v
		out.sessions[k] = &cp
	}
	out.records = maps.Clone(d.records)
	out.tasks = maps.Clone(d.tasks)
	out.nextConv, out.nextName = d.nextConv, d.nextName
	return out
}

type rlRig struct {
	t     *testing.T
	dir   string
	svc   *Service
	d     *rlDriver
	clock *rlClock
	srv   *httptest.Server
	cwd   string
	idem  int
}

func newRlRig(t *testing.T, cfg Config) *rlRig {
	t.Helper()
	clock := &rlClock{t: time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)}
	return bootRlRig(t, t.TempDir(), newRlDriver(clock), clock, t.TempDir(), cfg)
}

func bootRlRig(t *testing.T, dir string, d *rlDriver, clock *rlClock, cwd string, cfg Config) *rlRig {
	t.Helper()
	st, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := NewWithState("testbox", st)
	if err != nil {
		t.Fatal(err)
	}
	svc.relaunch.manual = true
	svc.relaunch.now = clock.now
	if err := svc.RegisterLocalDriver(rlKind, d); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewMux(svc, cfg))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { _ = svc.Close() })
	return &rlRig{t: t, dir: dir, svc: svc, d: d, clock: clock, srv: srv, cwd: cwd}
}

func (r *rlRig) call(method, path, token, body string, header map[string]string) (int, []byte) {
	r.t.Helper()
	req, err := http.NewRequest(method, r.srv.URL+path, strings.NewReader(body))
	if err != nil {
		r.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		r.t.Fatal(err)
	}
	return resp.StatusCode, raw
}

// create starts a session through the API, so that its launch is recorded.
// extra is more JSON body fields.
func (r *rlRig) create(name, extra string) {
	r.t.Helper()
	r.idem++
	body := fmt.Sprintf(`{"runtime":"rl","cwd":%q,"name":%q`, r.cwd, name)
	if extra != "" {
		body += "," + extra
	}
	body += "}"
	code, raw := r.call(http.MethodPost, "/v1/machines/testbox/sessions", testToken, body,
		map[string]string{"Idempotency-Key": fmt.Sprintf("mk-%d", r.idem)})
	if code != http.StatusCreated {
		r.t.Fatalf("create %s = %d %s", name, code, raw)
	}
}

func (r *rlRig) sessions(n int) {
	r.t.Helper()
	for i := 1; i <= n; i++ {
		r.create(fmt.Sprintf("s%02d", i), "")
	}
	r.d.reset()
}

func (r *rlRig) start(body string) fleet.RelaunchRun {
	r.t.Helper()
	r.idem++
	code, raw := r.call(http.MethodPost, "/v1/runtimes/rl/relaunch", testToken, body,
		map[string]string{"Idempotency-Key": fmt.Sprintf("run-%d", r.idem)})
	if code != http.StatusAccepted {
		r.t.Fatalf("start = %d %s", code, raw)
	}
	return decodeRun(r.t, raw)
}

func decodeRun(t *testing.T, raw []byte) fleet.RelaunchRun {
	t.Helper()
	var run fleet.RelaunchRun
	if err := json.Unmarshal(raw, &run); err != nil {
		t.Fatalf("decoding run %s: %v", raw, err)
	}
	return run
}

func (r *rlRig) get(id string) fleet.RelaunchRun {
	r.t.Helper()
	code, raw := r.call(http.MethodGet, "/v1/runtimes/rl/relaunch/"+id, testToken, "", nil)
	if code != http.StatusOK {
		r.t.Fatalf("get = %d %s", code, raw)
	}
	return decodeRun(r.t, raw)
}

func (r *rlRig) step() {
	r.svc.relaunchStep(context.Background())
}

// steps moves the clock a second and steps, n times.
func (r *rlRig) steps(n int) {
	for range n {
		r.step()
		r.clock.advance(time.Second)
	}
}

// finish steps until the run has ended.
func (r *rlRig) finish(id string) fleet.RelaunchRun {
	r.t.Helper()
	for range 4000 {
		r.steps(1)
		if run := r.get(id); run.Status != fleet.RelaunchRunning {
			return run
		}
	}
	r.t.Fatalf("run did not end: %+v", r.get(id))
	return fleet.RelaunchRun{}
}

func rowOf(t *testing.T, run fleet.RelaunchRun, id string) fleet.RelaunchRow {
	t.Helper()
	for _, row := range run.Sessions {
		if row.Session == id {
			return row
		}
	}
	t.Fatalf("no row %q in %+v", id, run.Sessions)
	return fleet.RelaunchRow{}
}

// menuState is the runtime's startup menu.
func menuState(nonce string) fleet.SessionState {
	st := fleet.ObservedState(fleet.StatusWaitingInput, "fake", nil)
	st.WaitingOn = fleet.WaitingPrompt
	st.Prompt = &fleet.SessionPrompt{Kind: fleet.PromptSignInRequired, Options: []string{"Retry now", "Sign in again"}, Nonce: nonce}
	return st
}

// startupLimit makes every start past limit within 20 s show the startup menu,
// and reports how many did.
func startupLimit(r *rlRig, limit int) func() int {
	var mu sync.Mutex
	var starts []time.Time
	menus := 0
	r.d.onStart = func(_ string, st *fleet.SessionState) {
		mu.Lock()
		defer mu.Unlock()
		now := r.clock.now()
		starts = append(starts, now)
		n := 0
		for _, at := range starts {
			if now.Sub(at) < 20*time.Second {
				n++
			}
		}
		if n > limit {
			menus++
			*st = menuState("nonce-1")
		}
	}
	return func() int {
		mu.Lock()
		defer mu.Unlock()
		return menus
	}
}

// batches groups the creates of a run by the time they were made: a batch is
// launched in one pass.
func batches(creates []rlCreate) (sizes []int, at []time.Time) {
	for _, c := range creates {
		if len(at) > 0 && at[len(at)-1].Equal(c.at) {
			sizes[len(sizes)-1]++
			continue
		}
		sizes, at = append(sizes, 1), append(at, c.at)
	}
	return sizes, at
}

func TestRelaunch_RampStaysUnderTheStartupLimit(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	r.sessions(64)
	menus := startupLimit(r, 8)
	run := r.finish(r.start(`{}`).ID)

	if run.Status != fleet.RelaunchFinished || run.Counts.Resumed != 64 || menus() != 0 || len(r.d.responds) != 0 {
		t.Fatalf("status=%s counts=%+v menus=%d", run.Status, run.Counts, menus())
	}
	sizes, at := batches(r.d.createdSpecs())
	if len(sizes) < 3 || sizes[0] != 4 || sizes[1] != 8 || sizes[2] != 8 {
		t.Fatalf("batch sizes = %v, want 4 then 8", sizes)
	}
	for _, n := range sizes[1:] {
		if n > 8 {
			t.Fatalf("batch sizes = %v, want none above 8", sizes)
		}
	}
	for i := 1; i < len(at); i++ {
		if gap := at[i].Sub(at[i-1]); gap < 25*time.Second {
			t.Errorf("batch %d started %s after the one before, want at least 25s", i+1, gap)
		}
	}
	if got := len(r.d.names()); got != 64 {
		t.Fatalf("%d sessions are live, want 64", got)
	}
}

func TestRelaunch_TheStartupMenuLatchesThePace(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	r.sessions(64)
	menus := startupLimit(r, 6)
	run := r.finish(r.start(`{}`).ID)

	if run.Status != fleet.RelaunchFinished || run.Counts.Resumed != 64 {
		t.Fatalf("status=%s counts=%+v", run.Status, run.Counts)
	}
	if menus() == 0 || len(r.d.responds) == 0 {
		t.Fatal("the limit was never hit: the test does not exercise the latch")
	}
	if !run.Pace.Latched || run.Pace.Batch != 4 {
		t.Fatalf("pace = %+v, want latched at 4", run.Pace)
	}
	for name, s := range r.d.sessions {
		if s.state.Prompt != nil {
			t.Errorf("%s is left on a menu", name)
		}
	}
}

func TestRelaunch_EveryBatchWithTheMenuDoublesTheGap(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	r.sessions(28)
	// Batches: 4, then 8 (menu), then 4 (menu), 4 (menu), 4, 4.
	hit := map[string]bool{"s05": true, "s13": true, "s17": true}
	r.d.onStart = func(name string, st *fleet.SessionState) {
		if hit[name] {
			delete(hit, name)
			*st = menuState("n-" + name)
		}
	}
	run := r.finish(r.start(`{}`).ID)
	if run.Status != fleet.RelaunchFinished || run.Counts.Resumed != 28 {
		t.Fatalf("status=%s counts=%+v", run.Status, run.Counts)
	}
	sizes, at := batches(r.d.createdSpecs())
	if !slices.Equal(sizes, []int{4, 8, 4, 4, 4, 4}) {
		t.Fatalf("batch sizes = %v", sizes)
	}
	for i, want := range []time.Duration{25, 50, 100, 120, 120} {
		gap := at[i+1].Sub(at[i])
		if want *= time.Second; gap < want || gap > want+6*time.Second {
			t.Errorf("gap before batch %d = %s, want about %s", i+2, gap, want)
		}
	}
	if run.Pace.GapSeconds != 120 {
		t.Errorf("gap = %d, want it to stay at 120", run.Pace.GapSeconds)
	}
}

func TestRelaunch_AMenuThatNeverClearsIsAnsweredThreeTimesThenHeld(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	r.sessions(1)
	r.d.onStart = func(_ string, st *fleet.SessionState) { *st = menuState("nonce-7") }
	r.d.onRespond = func(*rlSession) {}
	run := r.finish(r.start(`{}`).ID)

	row := rowOf(t, run, "s01")
	if row.State != fleet.RelaunchRowHeld || row.Reason != fleet.RelaunchStartupMenu || row.PromptKind != fleet.PromptSignInRequired {
		t.Fatalf("row = %+v", row)
	}
	if len(r.d.responds) != 3 || r.d.keys != 0 {
		t.Fatalf("responds=%d keys=%d, want 3 and 0", len(r.d.responds), r.d.keys)
	}
	for i, got := range r.d.responds {
		if got.choice != 1 || got.nonce != "nonce-7" {
			t.Errorf("answer %d = choice %d nonce %q", i, got.choice, got.nonce)
		}
		if i > 0 {
			if gap := got.at.Sub(r.d.responds[i-1].at); gap != 20*time.Second {
				t.Errorf("answer %d came %s after the one before, want 20s", i, gap)
			}
		}
	}
}

func TestRelaunch_OnlyTheStartupMenuIsAnswered(t *testing.T) {
	kinds := append(fleet.PromptKinds(), "")
	for _, kind := range kinds {
		for _, options := range [][]string{{"Retry now", "Sign in again"}, {"Yes", "No"}, {"Retry now", "Retry now"}} {
			t.Run(fmt.Sprintf("%q %v", kind, options), func(t *testing.T) {
				r := newRlRig(t, tokenCfg())
				r.sessions(1)
				r.d.onStart = func(_ string, st *fleet.SessionState) {
					*st = menuState("x")
					st.Prompt.Kind, st.Prompt.Options = kind, options
				}
				run := r.finish(r.start(`{}`).ID)
				row := rowOf(t, run, "s01")
				isMenu := options[0] == "Retry now" && (kind == fleet.PromptSignInRequired || kind == "" && options[1] != "Retry now")
				if isMenu {
					if len(r.d.responds) == 0 || row.State != fleet.RelaunchRowResumed {
						t.Fatalf("row = %+v responds=%d, want answered and resumed", row, len(r.d.responds))
					}
					return
				}
				if len(r.d.responds) != 0 || row.State != fleet.RelaunchRowHeld || row.Reason != fleet.RelaunchPrompt || row.PromptKind != kind {
					t.Fatalf("row = %+v responds=%d, want held, never answered", row, len(r.d.responds))
				}
			})
		}
	}
}

func TestRelaunch_AWorkingSessionIsSkippedNowAndWaitedForAtIdle(t *testing.T) {
	working := fleet.ObservedState(fleet.StatusWorking, "fake", nil)
	t.Run("now", func(t *testing.T) {
		r := newRlRig(t, tokenCfg())
		r.sessions(1)
		r.d.setState("s01", working)
		run := r.finish(r.start(`{}`).ID)
		if row := rowOf(t, run, "s01"); row.State != fleet.RelaunchRowSkipped || row.Reason != fleet.RelaunchWorking {
			t.Fatalf("row = %+v", row)
		}
		if len(r.d.closedNames()) != 0 {
			t.Fatal("a working session was closed")
		}
	})
	t.Run("at-idle", func(t *testing.T) {
		r := newRlRig(t, tokenCfg())
		r.sessions(1)
		r.d.setState("s01", working)
		id := r.start(`{"when":"at-idle"}`).ID
		r.steps(60)
		if len(r.d.closedNames()) != 0 {
			t.Fatal("closed while working")
		}
		r.d.setState("s01", idleState())
		run := r.finish(id)
		if row := rowOf(t, run, "s01"); row.State != fleet.RelaunchRowResumed {
			t.Fatalf("row = %+v", row)
		}
	})
}

func TestRelaunch_NothingIsClosedThatWouldLoseSomething(t *testing.T) {
	type tc struct {
		reason  string
		arrange func(r *rlRig)
	}
	unsent := idleState()
	unsent.WaitingOn, unsent.ComposerDigest = fleet.WaitingUnsentInput, "abc"
	cases := map[string]tc{
		"working between the two reads": {fleet.RelaunchWorking, func(r *rlRig) {
			reads := 0
			r.d.stateRead = func(name string) {
				// The cheap read and the first marked read pass; then it starts a turn.
				if reads++; reads == 2 {
					r.d.setState(name, fleet.ObservedState(fleet.StatusWorking, "fake", nil))
				}
			}
		}},
		"text nobody submitted": {fleet.RelaunchUnsentInput, func(r *rlRig) { r.d.setState("s01", unsent) }},
		"a prompt":              {fleet.RelaunchPrompt, func(r *rlRig) { r.d.setState("s01", menuState("n")) }},
		"a held send": {fleet.RelaunchInputPending, func(r *rlRig) {
			r.svc.holds.add(holdRecord{ID: "h1", Session: "s01", Runtime: rlKind, ExpiresAt: time.Now().Add(time.Hour)}, time.Now())
		}},
		"a call in progress": {fleet.RelaunchInputPending, func(r *rlRig) {
			release, ok := r.svc.relaunch.admit("s01", rlKind)
			if !ok {
				r.t.Fatal("admit refused")
			}
			r.t.Cleanup(release)
		}},
		"another run under the same id": {fleet.RelaunchSessionReplaced, func(r *rlRig) {
			later := r.clock.now().Add(time.Hour)
			r.d.sessions["s01"].s.StartedAt = &later
		}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRlRig(t, tokenCfg())
			r.sessions(1)
			id := r.start(`{}`).ID
			c.arrange(r)
			run := r.finish(id)
			if row := rowOf(t, run, "s01"); row.State != fleet.RelaunchRowSkipped || row.Reason != c.reason || row.Closed {
				t.Fatalf("row = %+v, want skipped %s", row, c.reason)
			}
			if len(r.d.closedNames()) != 0 {
				t.Fatalf("closed %v", r.d.closedNames())
			}
		})
	}
}

func TestRelaunch_AMarkedSessionRefusesChangesAndTheCloser(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	r.sessions(1)
	id := r.start(`{}`).ID
	r.step() // arms s01: marked, first read taken

	code, raw := r.call(http.MethodPost, "/v1/machines/testbox/sessions/s01/input", testToken, `{"text":"hello"}`, nil)
	var env struct{ Error fleet.Error }
	_ = json.Unmarshal(raw, &env)
	if code != http.StatusConflict || env.Error.Reason != fleet.ReasonRelaunching || !env.Error.Retryable {
		t.Fatalf("input = %d %s, want 409 relaunching, retryable", code, raw)
	}
	veto := r.svc.closerVeto(closerCandidate{labelled: labelled{runtime: rlKind, id: "s01"}, reason: CloseReasonDone}, idleState(), activity{})
	if veto != "relaunching" {
		t.Errorf("closer veto = %q, want relaunching", veto)
	}
	r.finish(id)
	if code, raw := r.call(http.MethodPost, "/v1/machines/testbox/sessions/s01/input", testToken, `{"text":"hello"}`, nil); code == http.StatusConflict {
		t.Fatalf("after the run: input = %d %s", code, raw)
	}
}

func TestRelaunch_NeverClosesWhatItCannotBringBack(t *testing.T) {
	cases := map[string]struct {
		create  string
		start   string
		arrange func(r *rlRig)
		reason  string
	}{
		"a caller environment with none sent": {
			create: `"env":{"TOKEN":"secret"}`, start: `{}`, reason: fleet.RelaunchCallerEnvironment},
		"an environment that names something else": {
			create: `"env":{"TOKEN":"secret"}`, start: `{"env":{"s01":{"OTHER":"x"}}}`, reason: fleet.RelaunchEnvironmentMismatch},
		"a conversation nobody knows": {start: `{}`, reason: fleet.RelaunchConversationUnknown,
			arrange: func(r *rlRig) { r.d.sessions["s01"].s.Conversation = nil }},
		"an empty record": {start: `{}`, reason: fleet.RelaunchConversationEmpty,
			arrange: func(r *rlRig) { r.d.records[r.d.sessions["s01"].s.Conversation.ID] = 0 }},
		"a folder that is gone": {start: `{}`, reason: fleet.RelaunchFolderUnusable,
			arrange: func(r *rlRig) {
				if err := os.RemoveAll(r.cwd); err != nil {
					r.t.Fatal(err)
				}
			}},
		"a policy that no longer accepts it": {create: `"sandbox":{"network":"open"}`, start: `{}`, reason: fleet.RelaunchCreateRefused,
			arrange: func(r *rlRig) {
				if err := r.svc.SetCreatePolicy(createpolicy.Policy{
					sandboxRule(createpolicy.SandboxRequired, sessionenv.Scope{}, workProfile)}); err != nil {
					r.t.Fatal(err)
				}
			}},
		"a launch nobody recorded": {start: `{}`, reason: fleet.RelaunchLaunchUnrecorded,
			arrange: func(r *rlRig) { delete(r.svc.history.seen, labelKey{rlKind, "s01"}) }},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRlRig(t, tokenCfg())
			r.create("s01", c.create)
			r.d.reset()
			if c.arrange != nil {
				c.arrange(r)
			}
			run := r.finish(r.start(c.start).ID)
			if row := rowOf(t, run, "s01"); row.State != fleet.RelaunchRowSkipped || row.Reason != c.reason {
				t.Fatalf("row = %+v, want skipped %s", row, c.reason)
			}
			if len(r.d.closedNames()) != 0 {
				t.Fatalf("closed %v", r.d.closedNames())
			}
		})
	}

	t.Run("a missing tool-server file", func(t *testing.T) {
		r := newRlRig(t, tokenCfg())
		tools := filepath.Join(r.cwd, "tools.json")
		if err := os.WriteFile(tools, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		r.create("s01", fmt.Sprintf(`"mcpConfig":[%q]`, tools))
		r.d.reset()
		if err := os.Remove(tools); err != nil {
			t.Fatal(err)
		}
		run := r.finish(r.start(`{}`).ID)
		if row := rowOf(t, run, "s01"); row.Reason != fleet.RelaunchFileUnreadable || len(r.d.closedNames()) != 0 {
			t.Fatalf("row = %+v closes=%v", row, r.d.closedNames())
		}
	})
}

// The review's case: a caller environment, a matching sandbox rule, nothing
// captured, assumeOrdinaryLaunch and no env. The assumption stands in only for
// what was not recorded.
func TestRelaunch_AssumingAnOrdinaryLaunchDoesNotCoverAKnownEnvironment(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	if err := r.svc.SetCreatePolicy(createpolicy.Policy{sandboxRule(createpolicy.SandboxDefault, sessionenv.Scope{}, workProfile)}); err != nil {
		t.Fatal(err)
	}
	r.create("s01", `"env":{"TOKEN":"secret"}`)
	r.d.reset()
	rec := r.svc.history.seen[labelKey{rlKind, "s01"}].Launch.Recipe
	rec.Sandbox, rec.SandboxUnknown = nil, true

	run := r.finish(r.start(`{"assumeOrdinaryLaunch":true}`).ID)
	if row := rowOf(t, run, "s01"); row.State != fleet.RelaunchRowSkipped || row.Reason != fleet.RelaunchCallerEnvironment {
		t.Fatalf("row = %+v", row)
	}
	if len(r.d.closedNames()) != 0 {
		t.Fatal("closed")
	}
}

func TestRelaunch_AssumingAnOrdinaryLaunchRelaunchesAnUnrecordedSession(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	r.sessions(1)
	delete(r.svc.history.seen, labelKey{rlKind, "s01"})
	run := r.finish(r.start(`{"assumeOrdinaryLaunch":true}`).ID)
	if row := rowOf(t, run, "s01"); row.State != fleet.RelaunchRowResumed {
		t.Fatalf("row = %+v", row)
	}
	spec := r.d.createdSpecs()[0].spec
	if spec.Resume == "" || spec.Name != "s01" || spec.Sandbox != nil {
		t.Fatalf("spec = %+v", spec)
	}
}

func TestRelaunch_ARuntimeThatCannotRelaunchClosesNothing(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	r.sessions(1)
	r.d.noRelaunch = true
	code, raw := r.call(http.MethodPost, "/v1/runtimes/rl/relaunch", testToken, `{}`, map[string]string{"Idempotency-Key": "k"})
	if code != http.StatusNotImplemented {
		t.Fatalf("start = %d %s, want 501", code, raw)
	}
	if code, raw := r.call(http.MethodPost, "/v1/runtimes/nothing/relaunch", testToken, `{}`, map[string]string{"Idempotency-Key": "k"}); code != http.StatusNotFound {
		t.Fatalf("unknown runtime = %d %s, want 404", code, raw)
	}
	r.steps(5)
	if len(r.d.closedNames()) != 0 {
		t.Fatal("closed")
	}
}

func TestRelaunch_APartialListingStartsNothing(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	r.sessions(2)
	r.d.partial = true
	code, raw := r.call(http.MethodPost, "/v1/runtimes/rl/relaunch", testToken, `{}`, map[string]string{"Idempotency-Key": "k"})
	if code != http.StatusGatewayTimeout {
		t.Fatalf("start = %d %s", code, raw)
	}
}

func TestRelaunch_ARelaunchedSessionKeepsWhatItWasStartedWith(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	r.create("work", `"marker":"+","agent":"builder","model":"m1","effort":"high","labels":{"job":"x"},"trustCwd":true`)
	if got := r.d.names(); !slices.Equal(got, []string{"work+"}) {
		t.Fatalf("names = %v", got)
	}
	before := r.d.sessions["work+"].s.Conversation.ID
	r.d.reset()
	// A confirmed switch wins over the recipe (muster #611).
	r.svc.history.switched(rlKind, "work+", r.d.sessions["work+"].s.StartedAt, switchModel, "m2", r.svc.history.now())

	run := r.finish(r.start(`{}`).ID)
	if row := rowOf(t, run, "work+"); row.State != fleet.RelaunchRowResumed || row.NewSession != "work+" {
		t.Fatalf("row = %+v", row)
	}
	spec := r.d.createdSpecs()[0].spec
	if spec.Name != "work+" || spec.Marker != "+" || spec.Agent != "builder" || spec.Model != "m2" ||
		spec.Effort != "high" || spec.Resume != before || !spec.TrustCwd || spec.Labels["job"] != "x" {
		t.Fatalf("spec = %+v", spec)
	}
	if got := r.svc.labels.get(rlKind, "work+", r.d.sessions["work+"].s.StartedAt); got["job"] != "x" {
		t.Fatalf("labels = %v", got)
	}
	// And it can be relaunched again from what the second create recorded.
	r.d.reset()
	again := r.finish(r.start(`{}`).ID)
	if row := rowOf(t, again, "work+"); row.State != fleet.RelaunchRowResumed {
		t.Fatalf("second run row = %+v", row)
	}
}

// muster #611: a confirmed switch is on the service's record, so it survives a
// restart between the switch and the relaunch.
func TestRelaunch_KeepsASwitchOverARestart(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	r.create("work", `"model":"m1","effort":"high"`)
	r.d.reset()
	r.svc.history.switched(rlKind, "work", r.d.sessions["work"].s.StartedAt, switchModel, "m2", r.svc.history.now())

	r = bootRlRig(t, r.dir, r.d.clone(), r.clock, r.cwd, tokenCfg())
	run := r.finish(r.start(`{}`).ID)
	if row := rowOf(t, run, "work"); row.State != fleet.RelaunchRowResumed {
		t.Fatalf("row = %+v", row)
	}
	if spec := r.d.createdSpecs()[0].spec; spec.Model != "m2" || spec.Effort != "high" {
		t.Fatalf("spec = %+v, want the switched model and the create's effort", spec)
	}
}

func TestRelaunch_ANameThatDroppedItsMarkerIsAskedForAsItIs(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	r.create("work", `"marker":"+"`)
	r.d.reset()
	if code, raw := r.call(http.MethodPost, "/v1/machines/testbox/sessions/work+/rename", testToken, `{"name":"plain"}`, nil); code != http.StatusOK {
		// The fake has no rename of its own: move it as the runtime would.
		t.Logf("rename route = %d %s", code, raw)
	}
	r.d.mu.Lock()
	s := r.d.sessions["work+"]
	delete(r.d.sessions, "work+")
	s.s.ID, s.s.Name = "plain", "plain"
	r.d.sessions["plain"] = s
	r.d.mu.Unlock()
	r.svc.history.renamed(rlKind, "work+", "plain", r.svc.history.now())

	run := r.finish(r.start(`{}`).ID)
	if row := rowOf(t, run, "plain"); row.State != fleet.RelaunchRowResumed || row.NewSession != "plain" {
		t.Fatalf("row = %+v", row)
	}
	if spec := r.d.createdSpecs()[0].spec; spec.Name != "plain" || spec.Marker != "" {
		t.Fatalf("spec name=%q marker=%q", spec.Name, spec.Marker)
	}
}

// renameIn moves a session to another name, as the runtime would.
func (r *rlRig) renameIn(from, to string) {
	r.d.mu.Lock()
	defer r.d.mu.Unlock()
	s := r.d.sessions[from]
	delete(r.d.sessions, from)
	s.s.ID, s.s.Name = to, to
	r.d.sessions[to] = s
}

func TestRelaunch_ARenameWhileWaitingIsFollowed(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart=%v", restart), func(t *testing.T) {
			r := newRlRig(t, tokenCfg())
			r.sessions(1)
			r.d.setState("s01", fleet.ObservedState(fleet.StatusWorking, "fake", nil))
			id := r.start(`{"when":"at-idle"}`).ID
			r.steps(3)
			r.renameIn("s01", "renamed")
			if restart {
				r = bootRlRig(t, r.dir, r.d.clone(), r.clock, r.cwd, tokenCfg())
			}
			r.d.setState("renamed", idleState())
			run := r.finish(id)
			if row := rowOf(t, run, "renamed"); row.State != fleet.RelaunchRowResumed || row.NewSession != "renamed" {
				t.Fatalf("row = %+v", row)
			}
			if got := r.d.names(); !slices.Equal(got, []string{"renamed"}) {
				t.Fatalf("names = %v", got)
			}
		})
	}
}

// pictureOf copies the state directory as it is now, with the runtime as it is
// now, so a test can start the service again from that moment.
func pictureOf(t *testing.T, r *rlRig) (string, *rlDriver) {
	dir := t.TempDir()
	entries, err := os.ReadDir(r.dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(r.dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, e.Name()), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir, r.d.clone()
}

// Somebody takes the name between the close and the create: that session is not
// this run's, however alike it looks, and the row says the name was taken.
func TestRelaunch_ASessionTheRunNeverCreatedIsNotAdopted(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	r.sessions(1)
	r.d.afterClose = func(name string) {
		started := r.clock.now().Truncate(time.Second).Add(time.Second)
		r.d.mu.Lock()
		defer r.d.mu.Unlock()
		r.d.sessions[name] = &rlSession{state: idleState(), s: fleet.Session{
			SessionRef: fleet.SessionRef{Machine: "testbox", ID: name, Name: name},
			Runtime:    rlKind, Cwd: fleet.AbsolutePath(r.cwd), StartedAt: &started,
		}}
	}
	run := r.finish(r.start(`{}`).ID)
	row := rowOf(t, run, "s01")
	if row.State != fleet.RelaunchRowFailed || row.Reason != fleet.RelaunchNameTaken || row.NewSession != "s01-2" {
		t.Fatalf("row = %+v", row)
	}
}

// A restart after each saved state: every session ends live exactly once, under
// its old name and with its labels.
func TestRelaunch_SurvivesARestartAtEveryStep(t *testing.T) {
	points := []string{"close, session still there", "close, session gone", "create, not started", "create, started", "settling"}
	for _, point := range points {
		t.Run(point, func(t *testing.T) {
			r := newRlRig(t, tokenCfg())
			for _, name := range []string{"a", "b", "c"} {
				r.create(name, `"labels":{"who":"`+name+`"}`)
			}
			r.d.reset()

			var dir string
			var left *rlDriver
			taken := false
			take := func(name string) {
				if !taken && name == "b" {
					taken = true
					dir, left = pictureOf(t, r)
				}
			}
			switch point {
			case "close, session still there":
				r.d.beforeClose = take
			case "close, session gone":
				r.d.afterClose = take
			case "create, not started":
				r.d.beforeCreate = take
			case "create, started":
				r.d.afterCreate = take
			case "settling":
				r.d.onStart = func(name string, st *fleet.SessionState) {
					if name == "b" {
						*st = fleet.ObservedState(fleet.StatusStarting, "fake", nil)
					}
				}
				r.d.stateRead = func(name string) {
					if s := r.d.sessions[name]; s != nil && s.state.Status == fleet.StatusStarting {
						take(name)
						s.state = idleState()
					}
				}
			}
			id := r.start(`{}`).ID
			r.finish(id)
			if !taken {
				t.Fatalf("the moment %q never came", point)
			}
			// A session still starting when the picture was taken reads idle now.
			for _, s := range left.sessions {
				if s.state.Status == fleet.StatusStarting {
					s.state = idleState()
				}
			}

			r2 := bootRlRig(t, dir, left, r.clock, r.cwd, tokenCfg())
			run := r2.finish(id)
			if run.Status != fleet.RelaunchFinished || run.Counts.Resumed != 3 {
				t.Fatalf("status=%s rows=%+v", run.Status, run.Sessions)
			}
			if got := left.names(); !slices.Equal(got, []string{"a", "b", "c"}) {
				t.Fatalf("live = %v, want each once under its old name", got)
			}
			for _, name := range []string{"a", "b", "c"} {
				s := left.sessions[name].s
				if got := r2.svc.labels.get(rlKind, name, s.StartedAt); got["who"] != name {
					t.Errorf("%s labels = %v", name, got)
				}
			}
			if point == "create, started" {
				for _, c := range left.createdSpecs() {
					if c.spec.Name == "b" {
						t.Errorf("b was created again: the started session was not adopted")
					}
				}
			}
		})
	}
}

func TestRelaunch_AFirstMomentRestartLeavesAWaitingEnvironmentSessionAlone(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	r.create("s01", `"env":{"TOKEN":"secret"}`)
	r.d.reset()
	id := r.start(`{"env":{"s01":{"TOKEN":"secret"}}}`).ID
	dir, left := pictureOf(t, r)
	r2 := bootRlRig(t, dir, left, r.clock, r.cwd, tokenCfg())
	run := r2.finish(id)
	if row := rowOf(t, run, "s01"); row.State != fleet.RelaunchRowSkipped || row.Reason != fleet.RelaunchEnvironmentLost || row.Closed {
		t.Fatalf("row = %+v", row)
	}
	if len(left.closedNames()) != 0 {
		t.Fatal("closed")
	}
}

// A settling session already runs with its environment: the values being gone
// after a restart does not matter to it.
func TestRelaunch_ASettlingEnvironmentSessionIsResumedAfterARestart(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	r.create("s01", `"env":{"TOKEN":"secret"}`)
	r.d.reset()
	var dir string
	var left *rlDriver
	r.d.onStart = func(_ string, st *fleet.SessionState) {
		*st = fleet.ObservedState(fleet.StatusStarting, "fake", nil)
	}
	r.d.stateRead = func(name string) {
		if s := r.d.sessions[name]; dir == "" && s != nil && s.state.Status == fleet.StatusStarting {
			dir, left = pictureOf(t, r)
			s.state = idleState()
		}
	}
	id := r.start(`{"env":{"s01":{"TOKEN":"secret"}}}`).ID
	r.finish(id)
	if dir == "" {
		t.Fatal("the session was never settling")
	}
	for _, s := range left.sessions {
		s.state = idleState()
	}
	r2 := bootRlRig(t, dir, left, r.clock, r.cwd, tokenCfg())
	run := r2.finish(id)
	if row := rowOf(t, run, "s01"); row.State != fleet.RelaunchRowResumed {
		t.Fatalf("row = %+v", row)
	}
}

func TestRelaunch_EnvironmentValuesNeverReachTheDisk(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	r.create("s01", `"env":{"TOKEN":"first-secret-value"}`)
	r.d.reset()
	id := r.start(`{"env":{"s01":{"TOKEN":"second-secret-value"}}}`).ID
	var seen []string
	r.d.beforeCreate = func(string) {
		entries, _ := os.ReadDir(r.dir)
		for _, e := range entries {
			data, _ := os.ReadFile(filepath.Join(r.dir, e.Name()))
			for _, v := range []string{"first-secret-value", "second-secret-value"} {
				if strings.Contains(string(data), v) {
					seen = append(seen, e.Name())
				}
			}
		}
	}
	run := r.finish(id)
	if row := rowOf(t, run, "s01"); row.State != fleet.RelaunchRowResumed {
		t.Fatalf("row = %+v", row)
	}
	if r.d.createdSpecs()[0].spec.Env["TOKEN"] != "second-secret-value" {
		t.Fatal("the environment was not handed to the create")
	}
	if len(seen) != 0 {
		t.Fatalf("values written to %v", seen)
	}
}

func TestRelaunch_AnEnvironmentLostAfterTheCloseIsReported(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	r.create("s01", `"env":{"TOKEN":"secret"}`)
	r.d.reset()
	var dir string
	var left *rlDriver
	r.d.afterClose = func(string) { dir, left = pictureOf(t, r) }
	id := r.start(`{"env":{"s01":{"TOKEN":"secret"}}}`).ID
	r.finish(id)

	r2 := bootRlRig(t, dir, left, r.clock, r.cwd, tokenCfg())
	run := r2.finish(id)
	row := rowOf(t, run, "s01")
	if row.State != fleet.RelaunchRowFailed || row.Reason != fleet.RelaunchEnvironmentLost || !row.Closed ||
		row.ConversationId == "" || !strings.Contains(row.Error, "TOKEN") {
		t.Fatalf("row = %+v", row)
	}
	if run.Status != fleet.RelaunchFinishedWithFailures || run.Counts.Lost != 1 {
		t.Fatalf("status=%s counts=%+v", run.Status, run.Counts)
	}
}

func TestRelaunch_ASessionThatCannotBeCreatedIsReportedAndStopsTheRun(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	r.sessions(12)
	r.d.createFails = func(fleet.SessionSpec) error { return errors.New("no room") }
	run := r.finish(r.start(`{}`).ID)

	if run.Status != fleet.RelaunchStopped {
		t.Fatalf("status = %s counts=%+v", run.Status, run.Counts)
	}
	row := rowOf(t, run, "s01")
	if row.State != fleet.RelaunchRowFailed || row.Reason != fleet.RelaunchCreateFailed || !row.Closed || row.ConversationId == "" || row.Error == "" {
		t.Fatalf("row = %+v", row)
	}
	// The first batch of 4 is closed; nothing after it is.
	if len(r.d.closedNames()) != 4 || run.Counts.Failed != 4 || run.Counts.Skipped != 8 || run.Counts.Lost != 4 {
		t.Fatalf("closes=%v counts=%+v", r.d.closedNames(), run.Counts)
	}
	keys := map[string]bool{}
	for _, c := range r.d.createdSpecs() {
		keys[c.key] = true
	}
	if len(r.d.createdSpecs()) != 12 || len(keys) != 12 {
		t.Fatalf("creates=%d keys=%d, want 3 tries each with a new key", len(r.d.createdSpecs()), len(keys))
	}
}

func TestRelaunch_QuotaBlockedSessionsAreAllRelaunched(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	r.sessions(12)
	blocked := fleet.ObservedState(fleet.StatusQuotaBlocked, "fake", nil)
	blocked.PermissionMode = fleet.PermissionModeDefault
	for _, name := range r.d.names() {
		r.d.setState(name, blocked)
	}
	r.d.onStart = func(_ string, st *fleet.SessionState) {
		*st = fleet.ObservedState(fleet.StatusQuotaBlocked, "fake", nil)
	}
	run := r.finish(r.start(`{}`).ID)
	if run.Status != fleet.RelaunchFinished || run.Counts.Resumed != 12 {
		t.Fatalf("status=%s counts=%+v", run.Status, run.Counts)
	}
}

func TestRelaunch_ASessionThatGivesNoAnswerIsUnconfirmed(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	r.sessions(1)
	r.d.onStart = func(_ string, st *fleet.SessionState) {
		*st = fleet.ObservedState(fleet.StatusStarting, "fake", nil)
	}
	run := r.finish(r.start(`{}`).ID)
	row := rowOf(t, run, "s01")
	if row.State != fleet.RelaunchRowFailed || row.Reason != fleet.RelaunchUnconfirmed || !row.Closed || row.NewSession != "s01" {
		t.Fatalf("row = %+v", row)
	}
	if run.Counts.Lost != 0 {
		t.Errorf("lost = %d: the session is there", run.Counts.Lost)
	}
}

func TestRelaunch_CancelAndExpiryLeaveTheRestAlone(t *testing.T) {
	t.Run("cancel", func(t *testing.T) {
		r := newRlRig(t, tokenCfg())
		r.sessions(12)
		id := r.start(`{}`).ID
		r.steps(4) // the first batch is closed
		if code, raw := r.call(http.MethodDelete, "/v1/runtimes/rl/relaunch/"+id, testToken, "", nil); code != http.StatusOK {
			t.Fatalf("cancel = %d %s", code, raw)
		}
		run := r.finish(id)
		if run.Status != fleet.RelaunchCancelled || run.Counts.Resumed != 4 || run.Counts.Skipped != 8 {
			t.Fatalf("status=%s counts=%+v", run.Status, run.Counts)
		}
		if len(r.d.names()) != 12 {
			t.Fatalf("names = %v", r.d.names())
		}
	})
	t.Run("expiry", func(t *testing.T) {
		r := newRlRig(t, tokenCfg())
		r.sessions(1)
		r.d.setState("s01", fleet.ObservedState(fleet.StatusWorking, "fake", nil))
		id := r.start(`{"when":"at-idle","expiresInHours":1}`).ID
		r.steps(3)
		r.clock.advance(time.Hour)
		run := r.finish(id)
		if row := rowOf(t, run, "s01"); run.Status != fleet.RelaunchExpired || row.Reason != fleet.RelaunchExpiredRow || len(r.d.closedNames()) != 0 {
			t.Fatalf("status=%s row=%+v", run.Status, row)
		}
	})
}

// A run whose runtime has not come back can still be cancelled, so it does not
// hold the runtime's one run for ever.
func TestRelaunch_CancelWorksWhileTheRuntimeIsGone(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	r.sessions(2)
	id := r.start(`{}`).ID
	st, err := state.Open(r.dir)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := NewWithState("testbox", st) // no runtime registered
	if err != nil {
		t.Fatal(err)
	}
	svc.relaunch.manual, svc.relaunch.now = true, r.clock.now
	srv := httptest.NewServer(NewMux(svc, tokenCfg()))
	t.Cleanup(srv.Close)
	r.svc, r.srv = svc, srv
	if code, raw := r.call(http.MethodDelete, "/v1/runtimes/rl/relaunch/"+id, testToken, "", nil); code != http.StatusOK {
		t.Fatalf("cancel = %d %s", code, raw)
	}
	r.step()
	if run := r.get(id); run.Status != fleet.RelaunchCancelled || run.Counts.Skipped != 2 {
		t.Fatalf("status=%s counts=%+v", run.Status, run.Counts)
	}
}

func TestRelaunch_OneRunPerRuntimeAndAKeyAnswersItsOwnRun(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	r.sessions(1)
	post := func(key string) (int, []byte) {
		return r.call(http.MethodPost, "/v1/runtimes/rl/relaunch", testToken, `{}`, map[string]string{"Idempotency-Key": key})
	}
	code, raw := post("one")
	first := decodeRun(t, raw)
	if code != http.StatusAccepted {
		t.Fatalf("start = %d %s", code, raw)
	}
	if code, raw := post("one"); code != http.StatusAccepted || decodeRun(t, raw).ID != first.ID {
		t.Fatalf("repeat = %d %s", code, raw)
	}
	if code, raw := post("two"); code != http.StatusConflict || !strings.Contains(string(raw), first.ID) {
		t.Fatalf("second = %d %s, want 409 naming %s", code, raw, first.ID)
	}
	if code, raw := post(""); code != http.StatusBadRequest {
		t.Fatalf("no key = %d %s", code, raw)
	}
	r.finish(first.ID)
	if code, raw := post("one"); code != http.StatusAccepted || decodeRun(t, raw).ID != first.ID {
		t.Fatalf("repeat after the end = %d %s", code, raw)
	}
}

func TestRelaunch_KnobsFallBackAndAreReported(t *testing.T) {
	defaults := fleet.RelaunchKnobs{FirstBatch: 4, BatchStep: 4, MaxBatch: 8, GapSeconds: 25, MaxGapSeconds: 120,
		RetryLimit: 3, RetryGapSeconds: 20, StopAfter: 4, ExpiresInHours: 24}
	cases := []struct {
		body     string
		change   func(k *fleet.RelaunchKnobs)
		warnings int
	}{
		{`{}`, func(*fleet.RelaunchKnobs) {}, 0},
		{`{"firstBatch":null}`, func(*fleet.RelaunchKnobs) {}, 0},
		{`{"firstBatch":2,"retryLimit":0,"gapSeconds":0}`, func(k *fleet.RelaunchKnobs) { k.FirstBatch, k.RetryLimit, k.GapSeconds = 2, 0, 0 }, 0},
		{`{"firstBatch":"four","maxBatch":1.5,"stopAfter":0,"expiresInHours":999,"gapSeconds":-1}`, func(*fleet.RelaunchKnobs) {}, 5},
		{`{"firstBatch":20}`, func(k *fleet.RelaunchKnobs) { k.FirstBatch, k.MaxBatch = 20, 20 }, 1},
		{`{"gapSeconds":200}`, func(k *fleet.RelaunchKnobs) { k.GapSeconds, k.MaxGapSeconds = 200, 200 }, 1},
	}
	for _, tc := range cases {
		var body relaunchStartBody
		if err := json.Unmarshal([]byte(tc.body), &body); err != nil {
			t.Fatal(err)
		}
		got, warnings := body.knobs()
		want := defaults
		tc.change(&want)
		if got != want || len(warnings) != tc.warnings {
			t.Errorf("%s: knobs = %+v (%d warnings %v), want %+v with %d", tc.body, got, len(warnings), warnings, want, tc.warnings)
		}
	}
}

// Every field of the published request is one the route reads: a field added to
// one and not the other would be refused as unknown.
func TestRelaunch_TheWireRequestIsWhatTheRouteReads(t *testing.T) {
	n := 2
	req := fleet.RelaunchRequest{Sessions: []string{"s01"}, Exclude: []string{"s02"}, When: fleet.RelaunchAtIdle,
		AssumeOrdinaryLaunch: true, IgnoreOpenTasks: true, Env: map[string]map[string]string{"s01": {"A": "b"}},
		FirstBatch: &n, BatchStep: &n, MaxBatch: &n, GapSeconds: &n, MaxGapSeconds: &n,
		RetryLimit: &n, RetryGapSeconds: &n, StopAfter: &n, ExpiresInHours: &n}
	data, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	r := newRlRig(t, tokenCfg())
	r.sessions(2)
	run := r.start(string(data))
	want := fleet.RelaunchKnobs{FirstBatch: 2, BatchStep: 2, MaxBatch: 2, GapSeconds: 2, MaxGapSeconds: 2,
		RetryLimit: 2, RetryGapSeconds: 2, StopAfter: 2, ExpiresInHours: 2}
	if run.Knobs != want || len(run.Warnings) != 0 || run.Counts.Total != 1 {
		t.Fatalf("run = %+v", run)
	}
	code, raw := r.call(http.MethodPost, "/v1/runtimes/rl/relaunch", testToken, `{"nope":1}`, map[string]string{"Idempotency-Key": "u"})
	if code != http.StatusBadRequest {
		t.Fatalf("unknown field = %d %s", code, raw)
	}
}

func TestRelaunch_NeedsCloseCreateAndSend(t *testing.T) {
	all := []Grant{GrantRead, GrantCreate, GrantClose, GrantSend}
	for _, missing := range []Grant{GrantCreate, GrantClose, GrantSend} {
		t.Run(string(missing), func(t *testing.T) {
			grants := slices.DeleteFunc(slices.Clone(all), func(g Grant) bool { return g == missing })
			r := newRlRig(t, Config{Principals: []Principal{{Name: "p", Token: "tok", Grants: grants}}})
			code, raw := r.call(http.MethodPost, "/v1/runtimes/rl/relaunch", "tok", `{}`, map[string]string{"Idempotency-Key": "k"})
			if code != http.StatusForbidden && code != http.StatusUnauthorized {
				t.Fatalf("start = %d %s", code, raw)
			}
			if !strings.Contains(string(raw), "the "+string(missing)+" grant") {
				t.Fatalf("refusal does not name %s: %s", missing, raw)
			}
		})
	}
	t.Run("a reader cannot cancel either", func(t *testing.T) {
		r := newRlRig(t, Config{Principals: []Principal{{Name: "p", Token: "tok", Grants: []Grant{GrantRead}}}})
		if code, raw := r.call(http.MethodDelete, "/v1/runtimes/rl/relaunch/x", "tok", "", nil); !strings.Contains(string(raw), "close") {
			t.Fatalf("cancel = %d %s", code, raw)
		}
		if code, _ := r.call(http.MethodGet, "/v1/runtimes/rl/relaunch/x", "tok", "", nil); code != http.StatusNotFound {
			t.Fatalf("get of no run = %d", code)
		}
	})
}

// A recycled id written by a label write, before any listing, must not keep the
// launch of the run that had the id before (muster #714).
func TestRelaunch_ARecycledIdKeepsNoLaunchFacts(t *testing.T) {
	svc := New("testbox")
	t1 := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	t2 := t1.Add(time.Hour)
	svc.history.created(rlKind, fleet.Session{SessionRef: fleet.SessionRef{ID: "a"}, StartedAt: &t1}, createdFacts{launch: &launchFacts{Mode: fleet.PermissionModeBypass, Recipe: &launchRecipe{Agent: "old"}}})
	if ans := svc.recipeFor(rlKind, "a", &t1); ans.Verdict != recipeExact {
		t.Fatalf("before = %+v", ans)
	}
	svc.history.relabel(rlKind, fleet.Session{SessionRef: fleet.SessionRef{ID: "a"}, StartedAt: &t2, Labels: map[string]string{"x": "y"}}, time.Now())
	if ans := svc.recipeFor(rlKind, "a", &t2); ans.Verdict != recipeUnrecorded || ans.Reason != recipeReasonNoRecipe {
		t.Fatalf("after = %+v, want unrecorded/no-recipe", ans)
	}
}

// The profile the machine requires today is what a relaunched session gets, not
// the one that applied when it was first created; a session created without a
// package cache keeps none.
func TestRelaunch_TodaysPolicyApplies(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	old := createpolicy.Policy{
		sandboxRule(createpolicy.SandboxRequired, sessionenv.Scope{}, workProfile),
		cacheRule(sessionenv.Scope{}, fleet.PackageManagerGo),
	}
	if err := r.svc.SetCreatePolicy(old); err != nil {
		t.Fatal(err)
	}
	r.create("s01", "")
	r.create("s02", `"posture":{"packageCache":{"none":true}}`)
	r.d.reset()

	moved := workProfile
	moved.WritePaths = []fleet.AbsolutePath{"/srv/elsewhere"}
	if err := r.svc.SetCreatePolicy(createpolicy.Policy{
		sandboxRule(createpolicy.SandboxRequired, sessionenv.Scope{}, moved),
		cacheRule(sessionenv.Scope{}, fleet.PackageManagerGo),
	}); err != nil {
		t.Fatal(err)
	}
	run := r.finish(r.start(`{}`).ID)
	if run.Counts.Resumed != 2 {
		t.Fatalf("rows = %+v", run.Sessions)
	}
	for _, c := range r.d.createdSpecs() {
		sb := c.spec.Sandbox
		if sb == nil || !slices.Equal(sb.WritePaths, moved.WritePaths) {
			t.Fatalf("%s sandbox = %+v, want today's profile", c.spec.Name, sb)
		}
		if wantCache := c.spec.Name == "s01"; (sb.PackageCache != nil) != wantCache {
			t.Errorf("%s package cache = %+v, want one: %v", c.spec.Name, sb.PackageCache, wantCache)
		}
	}
}

// The reply route names a request, not a session, so the mark is checked where
// the handler resolves who the reply goes to.
func TestRelaunch_AReplyToAMarkedSessionIsRefused(t *testing.T) {
	one, _ := chatPair(t, false)
	alice := one.join(t, "alice")
	bob := one.join(t, "bob")
	one.send(t, alice, one, "bob", "ping")

	if !one.svc.relaunch.mark("fake", "alice") {
		t.Fatal("mark refused")
	}
	if a := one.replyTool(t, bob, 1, "pong"); !a.isError {
		t.Fatalf("a reply to a marked session = %+v, want refused", a)
	}
	if got := one.d.got("alice"); len(got) != 0 {
		t.Fatalf("something was typed into a marked session: %+v", got)
	}
	one.svc.relaunch.unmark("fake", "alice")
	if a := one.replyTool(t, bob, 1, "pong"); a.isError {
		t.Fatalf("after the mark is gone: %+v", a)
	}
}

// muster #612: a relaunched session was opened by whoever opened the one it
// replaces, not by whoever asked for the relaunch — also when the run adopts it
// after a restart, and when preparing that adoption fails.
func TestRelaunch_KeepsOpenerAndParent(t *testing.T) {
	ops := Principal{Name: "ops", Token: testToken, Kind: PrincipalService, Grants: []Grant{
		GrantRead, GrantCreate, GrantSend, GrantInterrupt, GrantClose, GrantRename, GrantLabel,
		GrantModel, GrantEffort, GrantActingPerson}}
	cfg := Config{AllowLocalMutations: true, Principals: []Principal{ops}}
	moved := workProfile
	moved.WritePaths = []fleet.AbsolutePath{"/srv/elsewhere"}

	for _, point := range []string{"relaunched", "adopted after a restart", "adopted, preparation fails"} {
		t.Run(point, func(t *testing.T) {
			r := newRlRig(t, cfg)
			code, raw := r.call(http.MethodPost, "/v1/machines/testbox/sessions", testToken,
				fmt.Sprintf(`{"runtime":"rl","cwd":%q,"name":"work","sandbox":{"writePaths":["/srv/work"],"network":"closed"}}`, r.cwd),
				withHeaders(map[string]string{"Idempotency-Key": "opened"},
					withHeaders(actingHeaders("u-1", "idp"), actingSession("elsewhere", "lead"))))
			if code != http.StatusCreated {
				t.Fatalf("create: %d %s", code, raw)
			}
			r.d.reset()

			var dir string
			var left *rlDriver
			if point != "relaunched" {
				r.d.afterCreate = func(string) {
					if left == nil {
						dir, left = pictureOf(t, r)
					}
				}
			}
			id := r.start(`{}`).ID
			run := r.finish(id)
			if point != "relaunched" {
				r = bootRlRig(t, dir, left, r.clock, r.cwd, cfg)
				if point == "adopted, preparation fails" {
					if err := r.svc.SetCreatePolicy(createpolicy.Policy{
						sandboxRule(createpolicy.SandboxRequired, sessionenv.Scope{}, moved)}); err != nil {
						t.Fatal(err)
					}
				}
				run = r.finish(id)
				if n := len(left.createdSpecs()); n != 0 {
					t.Fatalf("created %d more: the started session was not adopted", n)
				}
			}
			if row := rowOf(t, run, "work"); row.State != fleet.RelaunchRowResumed {
				t.Fatalf("row = %+v", row)
			}
			code, raw = r.call(http.MethodGet, "/v1/machines/testbox/sessions/work", testToken, "", nil)
			if code != http.StatusOK {
				t.Fatalf("read: %d %q", code, raw)
			}
			s := decodeSession(t, raw)
			if got := opened(s.OpenedBy); got != "person u-1@idp on" {
				t.Errorf("openedBy = %s", got)
			}
			if got := parented(s.Parent); got != "elsewhere/lead" {
				t.Errorf("parent = %s", got)
			}
		})
	}
}

// A create repeated under its key records nothing about what was asked, but the
// launch is still there to relaunch from.
func TestRelaunch_ARepeatStillHasItsRecipe(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	r.d.replayed = true
	r.create("work", `"model":"m1"`)
	r.d.reset()
	if run := r.finish(r.start(`{}`).ID); rowOf(t, run, "work").State != fleet.RelaunchRowResumed {
		t.Fatalf("rows = %+v", run.Sessions)
	}
}

// muster #926: a name taken after the close is not taken twice; the session is
// started under the next one and the row says so.
func TestRelaunch_ANameHeldMeanwhileEndsNameTaken(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	other := newClaimingDriver(true)
	if err := r.svc.RegisterLocalDriver("ids", other); err != nil {
		t.Fatal(err)
	}
	r.sessions(1)
	r.d.afterClose = func(name string) {
		code, _ := postNamedCreate(t, r.srv.URL, "testbox", "ids", name, "taker")
		if code != http.StatusCreated {
			t.Errorf("create of %s on the other runtime = %d", name, code)
		}
	}
	run := r.finish(r.start(`{}`).ID)

	row := rowOf(t, run, "s01")
	if row.State != fleet.RelaunchRowFailed || row.Reason != fleet.RelaunchNameTaken || row.NewSession != "s01-2" {
		t.Fatalf("row = %+v", row)
	}
}

// A try whose outcome was never learned keeps the name for the next one, though
// each try has an idempotency key of its own.
func TestRelaunch_ARetryAfterAnUnknownOutcomeKeepsItsName(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	r.sessions(1)
	failed := false
	r.d.failClaimed = func(name string) error {
		if failed {
			return nil
		}
		failed = true
		return unknownOutcome(name)
	}
	run := r.finish(r.start(`{}`).ID)

	row := rowOf(t, run, "s01")
	if !failed || row.State != fleet.RelaunchRowResumed || row.NewSession != "s01" {
		t.Fatalf("failed=%v row = %+v", failed, row)
	}
}
