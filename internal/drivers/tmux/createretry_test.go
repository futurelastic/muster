package tmux

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/state"
)

// muster #757: a create whose start call gave no answer keeps its idempotency
// key. These run the real driver over a multiplexer that keeps each session's
// start command, refuses a duplicate name, and can lose an answer.

// How one start call of the fake multiplexer ends.
type startPlan int

const (
	startOK startPlan = iota
	// startLostKilled: the session starts and the caller's context ends before
	// the answer.
	startLostKilled
	// startLostServer: the session starts and the client loses the server.
	startLostServer
	// startNever: the answer is lost and no session appears (yet).
	startNever
	// startRefused: the multiplexer refuses, with words of its own.
	startRefused
)

type retryEnv struct {
	*sandboxEnv
	def   fleet.AgentSpec
	extra []Option

	nonces atomic.Int64

	fmu      sync.Mutex
	cmds     map[string]string // start command by session name
	panes    map[string]bool   // pane ids handed out: none is ever given twice
	created  map[string]int64
	starts   [][]string // every new-session asked
	plans    []startPlan
	cancel   context.CancelFunc
	before   func(n int, args []string) // runs ahead of each new-session
	lookErr  error
	namesErr error
	rowsErr  error
}

func newRetryEnv(t *testing.T, extra ...Option) *retryEnv {
	t.Helper()
	def, _ := defWithMemory(t, "remember this\n")
	r := &retryEnv{def: def, cmds: map[string]string{}, created: map[string]int64{}, panes: map[string]bool{}}
	r.extra = append([]Option{
		WithStatusLineRelay("/opt/muster/muster", true), liveDeadline(),
		withNonce(func() string { return "n" + strconv.FormatInt(1000+r.nonces.Add(1), 10) }),
	}, extra...)
	r.sandboxEnv = newSandboxEnv(t, r.extra...)
	r.setMux(r.mux)
	return r
}

func (r *retryEnv) setMux(f func(ctx context.Context, args []string) ([]byte, error, bool)) {
	r.mu.Lock()
	r.sandboxEnv.mux = f
	r.mu.Unlock()
}

// restart is a new driver over the same state and the same multiplexer.
func (r *retryEnv) restart() {
	r.t.Helper()
	st, err := state.Open(filepath.Dir(r.root))
	if err != nil {
		r.t.Fatal(err)
	}
	opts := []Option{
		withExec(r.exec),
		withClock(func() time.Time { r.mu.Lock(); defer r.mu.Unlock(); return r.now }),
		WithLoginShell(testShell),
		WithState(st),
		WithRecordRoot(filepath.Join(r.cfg, agentProjectsDir)),
		WithSandbox(SandboxOptions{Home: r.home}),
	}
	old := r.d
	r.d = New("testbox", append(opts, r.extra...)...)
	r.d.sandboxGo = old.sandboxGo
	r.d.sandboxHost = old.sandboxHost
}

// addStarted puts a session on the multiplexer as the start call args would.
func (r *retryEnv) addStarted(args []string) bool {
	name := sessionNameOf(args)
	r.f.mu.Lock()
	for _, s := range r.f.sessions {
		if s.name == name {
			r.f.mu.Unlock()
			return false
		}
	}
	r.f.mu.Unlock()
	r.mu.Lock()
	at := r.now.Unix()
	r.mu.Unlock()
	r.fmu.Lock()
	pane := "%" + name
	for r.panes[pane] {
		pane += "'"
	}
	r.panes[pane] = true
	r.fmu.Unlock()
	r.f.addSession(fakeSession{name: name, paneID: pane, cwd: r.cwd, pid: 900, created: at, title: "2_1_220"}, idleFixtureFor(name))
	r.fmu.Lock()
	r.cmds[name], r.created[name] = strings.Join(args, " "), at
	r.fmu.Unlock()
	return true
}

func (r *retryEnv) mux(ctx context.Context, args []string) ([]byte, error, bool) {
	switch args[0] {
	case "new-session":
		r.fmu.Lock()
		r.starts = append(r.starts, args)
		n := len(r.starts)
		plan := startOK
		if n <= len(r.plans) {
			plan = r.plans[n-1]
		}
		before, cancel := r.before, r.cancel
		r.fmu.Unlock()
		if before != nil {
			before(n, args)
		}
		if plan == startRefused {
			return nil, errors.New("cannot create session"), true
		}
		if plan == startNever {
			return nil, &exec.ExitError{Stderr: []byte("lost server\n")}, true
		}
		if !r.addStarted(args) {
			return nil, &exec.ExitError{Stderr: []byte("duplicate session: " + sessionNameOf(args) + "\n")}, true
		}
		switch plan {
		case startLostKilled:
			cancel()
			return nil, errors.New("signal: killed"), true
		case startLostServer:
			return nil, &exec.ExitError{Stderr: []byte("server exited unexpectedly\n")}, true
		}
		return nil, nil, true

	case "list-sessions":
		if r.namesErr != nil {
			return nil, r.namesErr, true
		}
		return nil, nil, false

	case "list-panes":
		format := args[len(args)-1]
		if strings.Contains(format, "#{pane_start_command}") {
			if r.lookErr != nil {
				return nil, r.lookErr, true
			}
			_, rest, _ := strings.Cut(format, "#{session_name}")
			sep, _, _ := strings.Cut(rest, "#{session_created}")
			_, end, _ := strings.Cut(format, "#{pane_start_command}")
			var b strings.Builder
			r.f.mu.Lock()
			defer r.f.mu.Unlock()
			r.fmu.Lock()
			defer r.fmu.Unlock()
			for _, s := range r.f.sessions {
				b.WriteString(s.name + sep + strconv.FormatInt(s.created, 10) + sep + r.cmds[s.name] + end + "\n")
			}
			return []byte(b.String()), nil, true
		}
		if r.rowsErr != nil {
			return nil, r.rowsErr, true
		}
		// The fake answers the enumeration with the fixed test nonce; this
		// driver's counts.
		out, err := r.f.exec(ctx, "tmux", args...)
		if _, rest, ok := strings.Cut(format, "#{session_name}"); ok {
			sep, _, _ := strings.Cut(rest, "#{")
			out = []byte(strings.ReplaceAll(string(out), testNonce+"F", sep))
		}
		return out, err, true
	}
	return nil, nil, false
}

func (r *retryEnv) spec(name string) fleet.SessionSpec {
	def := r.def
	return fleet.SessionSpec{
		Machine: "testbox", Cwd: fleet.AbsolutePath(r.cwd), Name: name,
		Sandbox: &fleet.SandboxSpec{}, AgentSpec: &def,
	}
}

func plainSpec(r *retryEnv, name string) fleet.SessionSpec {
	return fleet.SessionSpec{Machine: "testbox", Cwd: fleet.AbsolutePath(r.cwd), Name: name}
}

func (r *retryEnv) create(key string, spec fleet.SessionSpec) (fleet.Session, error) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.fmu.Lock()
	r.cancel = cancel
	r.fmu.Unlock()
	return r.d.Create(ctx, testCaller, key, spec)
}

func (r *retryEnv) started() int {
	r.fmu.Lock()
	defer r.fmu.Unlock()
	return len(r.starts)
}

func (r *retryEnv) startArgs(n int) []string {
	r.fmu.Lock()
	defer r.fmu.Unlock()
	return r.starts[n]
}

// sessions are the names the multiplexer holds beyond the fixture's two.
func (r *retryEnv) sessions() []string {
	r.f.mu.Lock()
	defer r.f.mu.Unlock()
	var names []string
	for _, s := range r.f.sessions {
		if s.name != "alpha💬" && s.name != "beta" {
			names = append(names, s.name)
		}
	}
	return names
}

func (r *retryEnv) remove(name string) {
	r.f.mu.Lock()
	defer r.f.mu.Unlock()
	r.f.sessions = slices.DeleteFunc(r.f.sessions, func(s fakeSession) bool { return s.name == name })
}

func (r *retryEnv) rename(from, to string) {
	r.f.mu.Lock()
	for i := range r.f.sessions {
		if r.f.sessions[i].name == from {
			r.f.sessions[i].name = to
		}
	}
	r.f.mu.Unlock()
	r.fmu.Lock()
	r.cmds[to] = r.cmds[from]
	r.fmu.Unlock()
}

func (r *retryEnv) attempts(key string) []idemAttempt {
	_, rec, _ := r.d.idem.lookup(key)
	return rec.Attempts
}

// unknownOutcome asserts err is the retryable answer for a create whose session
// is neither known to be there nor known to be absent.
func unknownOutcome(t *testing.T, err error) *fleet.Error {
	t.Helper()
	var fe *fleet.Error
	if !errors.As(err, &fe) || fe.Kind != fleet.ErrorUnreachable || fe.Reason != fleet.ReasonCreateOutcomeUnknown || !fe.Retryable {
		t.Fatalf("err = %v, want a retryable unreachable with reason %q", err, fleet.ReasonCreateOutcomeUnknown)
	}
	return fe
}

const pastQuiet = createSettleQuiet + time.Second

// ---- the answer was lost and the session is there -------------------------

func TestRetryAfterALostAnswerAdoptsTheSession(t *testing.T) {
	r := newRetryEnv(t)
	r.plans = []startPlan{startLostKilled}
	_, err := r.create("k", r.spec("gamma"))
	unknownOutcome(t, err)

	got, err := r.create("k", r.spec("gamma"))
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != "gamma" || !got.Replayed || got.Adopted == nil || got.StartedAt == nil {
		t.Errorf("retry = %+v, want gamma, replayed and adopted with its start", got)
	}
	if r.started() != 1 {
		t.Errorf("new-session ran %d times, want 1", r.started())
	}
	again, err := r.create("k", r.spec("gamma"))
	if err != nil || again.ID != "gamma" || !again.Replayed || again.Adopted != nil {
		t.Errorf("second repeat = %+v, %v; want the plain replay", again, err)
	}
}

func TestLostAnswerIsAdoptedAfterARestart(t *testing.T) {
	r := newRetryEnv(t)
	r.plans = []startPlan{startLostKilled}
	_, err := r.create("k", r.spec("gamma"))
	unknownOutcome(t, err)
	r.restart()

	got, err := r.create("k", r.spec("gamma"))
	if err != nil || got.ID != "gamma" || !got.Replayed || r.started() != 1 {
		t.Errorf("after a restart = %+v, %v, %d starts; want the session adopted", got, err, r.started())
	}
}

func TestAdoptionFindsARenamedSession(t *testing.T) {
	r := newRetryEnv(t)
	r.plans = []startPlan{startLostKilled}
	_, err := r.create("k", r.spec("gamma"))
	unknownOutcome(t, err)
	r.rename("gamma", "delta")

	got, err := r.create("k", r.spec("gamma"))
	if err != nil || got.ID != "delta" || r.started() != 1 {
		t.Fatalf("retry = %+v, %v, %d starts; want the renamed session", got, err, r.started())
	}
	for _, c := range r.f.callsSnapshot() {
		if len(c) > 0 && c[0] == "rename-session" {
			t.Errorf("adoption renamed the session: %v", c)
		}
	}
}

func TestAdoptionRefusesASessionItDidNotStart(t *testing.T) {
	r := newRetryEnv(t)
	r.plans = []startPlan{startNever}
	_, err := r.create("k", plainSpec(r, "gamma"))
	unknownOutcome(t, err)
	// Somebody else's session: the same name and directory, no mark.
	r.f.addSession(fakeSession{name: "gamma", paneID: "%gamma", cwd: r.cwd, pid: 1, created: r.now.Unix(), title: "2_1_220"}, idleFixtureFor("gamma"))
	r.advance(pastQuiet)

	got, err := r.create("k", plainSpec(r, "gamma"))
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != "gamma-2" || got.Replayed {
		t.Errorf("retry = %q replayed=%v, want a new session numbered around the stranger", got.ID, got.Replayed)
	}
	for _, c := range r.f.callsSnapshot() {
		if len(c) > 3 && c[0] == "set-option" && c[2] == "gamma" {
			t.Errorf("an option was set on a session this create did not start: %v", c)
		}
	}
}

// ---- a second attempt under the same key ----------------------------------

func TestAnAbsentSessionIsStartedAgainOnlyAfterTheQuietPeriod(t *testing.T) {
	t.Run("retryable before, a new attempt after", func(t *testing.T) {
		r := newRetryEnv(t)
		r.plans = []startPlan{startNever}
		_, err := r.create("k", plainSpec(r, "gamma"))
		unknownOutcome(t, err)
		r.advance(10 * time.Second)
		_, err = r.create("k", plainSpec(r, "gamma"))
		fe := unknownOutcome(t, err)
		if fe.RetryAfter != createSettleQuiet-10*time.Second || !fe.AskedNothing {
			t.Errorf("RetryAfter = %v askedNothing=%v, want what is left of the quiet period", fe.RetryAfter, fe.AskedNothing)
		}
		if r.started() != 1 {
			t.Fatalf("new-session ran inside the quiet period")
		}
		r.advance(pastQuiet)
		got, err := r.create("k", plainSpec(r, "gamma"))
		if err != nil || got.ID != "gamma" || got.Replayed || r.started() != 2 {
			t.Errorf("after the quiet period = %+v, %v, %d starts; want a new attempt", got, err, r.started())
		}
	})
	t.Run("a session appearing meanwhile is adopted", func(t *testing.T) {
		r := newRetryEnv(t)
		r.plans = []startPlan{startNever}
		_, err := r.create("k", plainSpec(r, "gamma"))
		unknownOutcome(t, err)
		r.addStarted(r.startArgs(0))
		got, err := r.create("k", plainSpec(r, "gamma"))
		if err != nil || got.ID != "gamma" || !got.Replayed || r.started() != 1 {
			t.Errorf("retry = %+v, %v; want the late session adopted", got, err)
		}
	})
}

func TestAnUnnamedCreateWhoseStartArrivesLateMakesOneSession(t *testing.T) {
	for _, before := range []bool{true, false} {
		name := "after the second new-session"
		if before {
			name = "before the second new-session"
		}
		t.Run(name, func(t *testing.T) {
			r := newRetryEnv(t)
			r.plans = []startPlan{startNever}
			_, err := r.create("k", plainSpec(r, ""))
			unknownOutcome(t, err)
			r.advance(pastQuiet)
			if before {
				r.before = func(n int, _ []string) {
					if n == 2 {
						r.addStarted(r.startArgs(0))
					}
				}
			}
			got, err := r.create("k", plainSpec(r, ""))
			if err != nil {
				t.Fatal(err)
			}
			if !before && r.addStarted(r.startArgs(0)) {
				t.Error("the late first start was not refused: the second attempt did not reuse the name")
			}
			if s := r.sessions(); len(s) != 1 || s[0] != got.ID {
				t.Errorf("sessions = %v, answered %q; want exactly one", s, got.ID)
			}
			if got.Replayed != before {
				t.Errorf("replayed = %v", got.Replayed)
			}
		})
	}
}

func TestAStartLandingBeforeTheSecondNewSessionIsAdopted(t *testing.T) {
	r := newRetryEnv(t)
	r.plans = []startPlan{startNever}
	_, err := r.create("k", r.spec("gamma"))
	unknownOutcome(t, err)
	r.advance(pastQuiet)
	r.before = func(n int, _ []string) {
		if n == 2 {
			r.addStarted(r.startArgs(0))
		}
	}
	got, err := r.create("k", r.spec("gamma"))
	if err != nil || got.ID != "gamma" || !got.Replayed {
		t.Fatalf("retry = %+v, %v; want the first attempt's session", got, err)
	}
	if s := r.sessions(); !slices.Equal(s, []string{"gamma"}) {
		t.Errorf("sessions = %v, want only gamma", s)
	}
	for _, dir := range (&cleanupEnv{sandboxEnv: r.sandboxEnv}).dirs("gamma") {
		if _, err := os.Stat(dir); err != nil {
			t.Errorf("a directory of the adopted session is gone: %v", err)
		}
	}
	if _, rec, _ := r.d.idem.lookup("k"); rec.Phase != idemComplete {
		t.Errorf("key = %+v, want it complete", rec)
	}
}

func TestADuplicateNameHeldByAStrangerIsNotAdopted(t *testing.T) {
	stranger := func(r *retryEnv) {
		r.f.addSession(fakeSession{name: "gamma", paneID: "%gamma", cwd: r.cwd, pid: 1, created: 1785760000, title: "2_1_220"}, idleFixtureFor("gamma"))
	}
	t.Run("with an earlier attempt the key stays", func(t *testing.T) {
		r := newRetryEnv(t)
		r.plans = []startPlan{startNever}
		_, err := r.create("k", plainSpec(r, "gamma"))
		unknownOutcome(t, err)
		r.advance(pastQuiet)
		r.before = func(n int, _ []string) {
			if n == 2 {
				stranger(r)
			}
		}
		_, err = r.create("k", plainSpec(r, "gamma"))
		unknownOutcome(t, err)
		if n := len(r.attempts("k")); n != 1 {
			t.Errorf("attempts = %d, want the first one alone", n)
		}
	})
	t.Run("without one the key is freed", func(t *testing.T) {
		r := newRetryEnv(t)
		r.before = func(int, []string) { stranger(r) }
		_, err := r.create("k", plainSpec(r, "gamma"))
		if err == nil || !strings.Contains(err.Error(), "create:") {
			t.Fatalf("err = %v, want the refusal", err)
		}
		if _, _, found := r.d.idem.lookup("k"); found {
			t.Error("the key was not freed")
		}
	})
}

func TestAnUnconfinedAttemptIsNotReportedConfinedByAnotherKeysLeftovers(t *testing.T) {
	r := newRetryEnv(t)
	r.plans = []startPlan{startNever}
	_, err := r.create("a", plainSpec(r, "gamma"))
	unknownOutcome(t, err)
	// Another key takes the name, confined, and its session ends.
	if _, err := r.create("b", r.spec("gamma")); err != nil {
		t.Fatal(err)
	}
	r.remove("gamma")
	r.advance(pastQuiet)

	got, err := r.create("a", plainSpec(r, "gamma"))
	if err != nil || got.ID != "gamma" {
		t.Fatalf("retry = %+v, %v", got, err)
	}
	if st := sandboxOf(t, r.d, "gamma"); st != nil {
		t.Errorf("the unconfined session is reported as sandboxed: %s", st.Mechanism)
	}
	// The status line folder is the second attempt's own; the other two are not.
	for _, dir := range (&cleanupEnv{sandboxEnv: r.sandboxEnv}).dirs("gamma")[:2] {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Errorf("%s was left from another key's session: %v", dir, err)
		}
	}
}

func TestASecondAttemptWithUnreadableNamesTouchesNothing(t *testing.T) {
	r := newRetryEnv(t)
	r.plans = []startPlan{startNever}
	_, err := r.create("k", r.spec("gamma"))
	unknownOutcome(t, err)
	files := (&cleanupEnv{sandboxEnv: r.sandboxEnv}).files("gamma")
	if len(files) == 0 {
		t.Fatal("setup: the first attempt left no files")
	}
	r.advance(pastQuiet)
	r.namesErr, r.rowsErr = errors.New("server exited unexpectedly"), errors.New("server exited unexpectedly")

	_, err = r.create("k", r.spec("gamma"))
	unknownOutcome(t, err)
	after := (&cleanupEnv{sandboxEnv: r.sandboxEnv}).files("gamma")
	for p, content := range files {
		if after[p] != content {
			t.Errorf("%s was touched", p)
		}
	}
	if n := len(r.attempts("k")); n != 1 || r.started() != 1 {
		t.Errorf("attempts = %d, starts = %d; want neither added", n, r.started())
	}
}

// ---- which failures free the key ------------------------------------------

func TestRetryAfterARefusedStartCreates(t *testing.T) {
	r := newRetryEnv(t)
	r.plans = []startPlan{startRefused}
	if _, err := r.create("k", plainSpec(r, "gamma")); err == nil {
		t.Fatal("setup: expected a refusal")
	}
	got, err := r.create("k", plainSpec(r, "gamma"))
	if err != nil || got.Replayed || r.started() != 2 {
		t.Errorf("retry = %+v, %v; want a new create at once", got, err)
	}
}

func TestRefusedStartIsFreeAfterARestart(t *testing.T) {
	r := newRetryEnv(t)
	r.plans = []startPlan{startRefused}
	if _, err := r.create("k", plainSpec(r, "gamma")); err == nil {
		t.Fatal("setup: expected a refusal")
	}
	r.restart()
	got, err := r.create("k", plainSpec(r, "gamma"))
	if err != nil || got.Replayed || r.started() != 2 {
		t.Errorf("retry = %+v, %v; want a new create at once", got, err)
	}
}

// killedBySignal is the error of a client a signal ended, as the runner reports it.
func killedBySignal(t *testing.T) error {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("no signals")
	}
	err := exec.Command("sh", "-c", "kill -9 $$").Run()
	if err == nil {
		t.Fatal("setup: the shell was not killed")
	}
	return err
}

func TestAKilledClientKeepsTheKey(t *testing.T) {
	for name, fail := range map[string]func(t *testing.T) error{
		"killed by a signal": killedBySignal,
		"lost server": func(*testing.T) error {
			return &exec.ExitError{Stderr: []byte("lost server\n")}
		},
		"server exited": func(*testing.T) error {
			return &exec.ExitError{Stderr: []byte("server exited unexpectedly\n")}
		},
	} {
		t.Run(name, func(t *testing.T) {
			failure := fail(t)
			r := newRetryEnv(t)
			r.setMux(func(ctx context.Context, args []string) ([]byte, error, bool) {
				if args[0] == "new-session" {
					return nil, failure, true
				}
				return r.mux(ctx, args)
			})
			_, err := r.create("k", plainSpec(r, "gamma"))
			unknownOutcome(t, err)
			if len(r.attempts("k")) != 1 {
				t.Error("the key was released")
			}
		})
	}
}

func TestAFailedListingDoesNotFreeTheKey(t *testing.T) {
	r := newRetryEnv(t)
	r.plans = []startPlan{startLostServer}
	_, err := r.create("k", plainSpec(r, "gamma"))
	unknownOutcome(t, err)
	r.advance(pastQuiet)
	r.lookErr = errors.New("server exited unexpectedly")

	_, err = r.create("k", plainSpec(r, "gamma"))
	if fe := unknownOutcome(t, err); !fe.AskedNothing {
		t.Error("a repeat that could not look asked the runtime for nothing")
	}
	if len(r.attempts("k")) != 1 || r.started() != 1 {
		t.Errorf("attempts = %d, starts = %d; want the record kept and no new-session", len(r.attempts("k")), r.started())
	}
}

// ---- the prompt ------------------------------------------------------------

func (r *retryEnv) pasted() int { return countCalls(r.f, "load-buffer") }

func promptOutcomeIs(p *fleet.PromptDelivery, want fleet.Outcome) bool {
	return p != nil && p.Outcome != nil && *p.Outcome == want
}

func assertPromptRefused(t *testing.T, what string, s fleet.Session, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
	if !promptOutcomeIs(s.PromptDelivery, fleet.OutcomeRefused) {
		t.Errorf("%s: promptDelivery = %+v, want refused", what, s.PromptDelivery)
	}
}

func TestAnAdoptedCreateSaysItsPromptWasNotDelivered(t *testing.T) {
	r := newRetryEnv(t)
	r.plans = []startPlan{startLostKilled}
	spec := plainSpec(r, "gamma")
	spec.Prompt = "do the thing"
	_, err := r.create("k", spec)
	unknownOutcome(t, err)

	got, err := r.create("k", spec)
	assertPromptRefused(t, "adoption", got, err)
	got, err = r.create("k", spec)
	assertPromptRefused(t, "second repeat", got, err)
	r.restart()
	got, err = r.create("k", spec)
	assertPromptRefused(t, "after a restart", got, err)

	listed, err := r.d.List(context.Background(), testCaller, driver.ListFilter{})
	if err != nil {
		t.Fatal(err)
	}
	items := listed.Items()
	i := slices.IndexFunc(items, func(s fleet.Session) bool { return s.ID == "gamma" })
	if i < 0 {
		t.Fatalf("gamma is not listed: %+v", items)
	}
	assertPromptRefused(t, "listing", items[i], nil)
	if n := r.pasted(); n != 0 {
		t.Errorf("%d pastes into the adopted session, want none", n)
	}
}

func TestAReplayNeverDropsACarriedPrompt(t *testing.T) {
	assertUnknown := func(t *testing.T, s fleet.Session, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if !promptOutcomeIs(s.PromptDelivery, fleet.OutcomeUnknown) {
			t.Errorf("promptDelivery = %+v, want unknown, never absent", s.PromptDelivery)
		}
	}
	t.Run("the create record is gone", func(t *testing.T) {
		r := newRetryEnv(t)
		r.plans = []startPlan{startLostKilled}
		spec := plainSpec(r, "gamma")
		spec.Prompt = "do the thing"
		_, err := r.create("k", spec)
		unknownOutcome(t, err)
		if _, err := r.create("k", spec); err != nil {
			t.Fatal(err)
		}
		r.d.mu.Lock()
		r.d.createRecords = map[string]createRecord{}
		r.d.mu.Unlock()
		spec.Prompt = "" // the key's record says one was carried, not the repeat
		s, err := r.create("k", spec)
		assertUnknown(t, s, err)
	})
	t.Run("a record an older build wrote", func(t *testing.T) {
		r := newRetryEnv(t)
		if err := r.d.idem.reserve("k", "alpha💬", "/work/alpha"); err != nil {
			t.Fatal(err)
		}
		r.restart()
		spec := fleet.SessionSpec{Machine: "testbox", Cwd: "/work/alpha", Name: "alpha💬", Prompt: "do the thing"}
		s, err := r.create("k", spec)
		assertUnknown(t, s, err)
		s, err = r.create("k", spec)
		assertUnknown(t, s, err)
		if r.pasted() != 0 || r.started() != 0 {
			t.Errorf("pastes = %d, starts = %d; want none", r.pasted(), r.started())
		}
	})
}

func TestAPromptPendingAtARestartReadsUnknown(t *testing.T) {
	r := newRetryEnv(t)
	r.d.noteCreateRecord("gamma", r.cwd, fleet.SessionSpec{Prompt: "do the thing"})
	r.restart()
	cr, ok := r.d.createRecordFor("gamma", r.cwd)
	if p := promptDeliveryFor(cr); !ok || !promptOutcomeIs(p, fleet.OutcomeUnknown) {
		t.Errorf("promptDelivery = %+v (found %v), want unknown", p, ok)
	}
}

func TestAFailedKeySaveReadsNotDelivered(t *testing.T) {
	r := newRetryEnv(t)
	file := filepath.Join(filepath.Dir(r.root), idemFileName+".json")
	r.before = func(int, []string) {
		// The intent is written; the completion cannot be.
		if err := os.Remove(file); err != nil {
			t.Error(err)
		}
		if err := os.MkdirAll(filepath.Join(file, "in-the-way"), 0o700); err != nil {
			t.Error(err)
		}
	}
	spec := plainSpec(r, "gamma")
	spec.Prompt = "do the thing"
	if _, err := r.create("k", spec); err == nil {
		t.Fatal("setup: the save was expected to fail")
	}
	got, err := r.create("k", spec)
	assertPromptRefused(t, "repeat", got, err)
}

// ---- what adoption repeats -------------------------------------------------

func TestAdoptionFinishesTheSession(t *testing.T) {
	r := newRetryEnv(t)
	r.plans = []startPlan{startLostKilled}
	spec := plainSpec(r, "gamma")
	spec.Prompt, spec.Model, spec.TrustCwd = "do the thing", "some-model", true
	spec.Labels = map[string]string{"job": "first"}
	_, err := r.create("k", spec)
	unknownOutcome(t, err)
	r.f.setCapture("%gamma", fixtureTrustPrompt)

	// The repeat differs in all that adoption must take from the first create.
	repeat := spec
	repeat.Model, repeat.TrustCwd = "another-model", false
	repeat.Labels = map[string]string{"job": "repeat"}
	got, err := r.create("k", repeat)
	if err != nil {
		t.Fatal(err)
	}
	if got.Pins == nil || got.Pins.Model == nil || got.Pins.Model.Requested != "some-model" {
		t.Errorf("pins = %+v, want the first create's model", got.Pins)
	}
	if got.Adopted == nil || got.Adopted.Labels["job"] != "first" {
		t.Errorf("adopted = %+v, want the first create's labels", got.Adopted)
	}
	if _, ok := r.d.createRecordFor("gamma", r.cwd); !ok {
		t.Error("no create record was written")
	}
	for _, option := range []string{"remain-on-exit", managedSessionOption, launchRemoteControlOption} {
		if !slices.ContainsFunc(r.f.callsSnapshot(), func(c []string) bool {
			return len(c) > 3 && c[0] == "set-option" && c[2] == "gamma" && c[3] == option
		}) {
			t.Errorf("%s was not set on the adopted session", option)
		}
	}
	answered := cmdWaitFor(5*time.Second, func() bool { return countCalls(r.f, "send-keys") > 0 })
	r.f.setCapture("%gamma", idleFixtureFor("gamma"))
	if !answered {
		t.Error("the consented boot question was not answered")
	}
	if r.pasted() != 0 {
		t.Error("the prompt was typed into the adopted session")
	}
}

// muster #843: adoption keeps what is on file about the adopted run, its saved
// status age among it.
func TestAdoptionKeepsTheSavedStatusAgeOfItsOwnRun(t *testing.T) {
	r := newRetryEnv(t)
	r.plans = []startPlan{startLostKilled}
	spec := plainSpec(r, "gamma")
	spec.Marker = "💬"
	_, err := r.create("k", spec)
	unknownOutcome(t, err)
	first := r.listed("gamma💬")
	if first.State.Since == nil {
		t.Fatalf("setup: no since: %+v", first.State)
	}

	r.advance(5 * time.Minute)
	r.restart()
	got, err := r.create("k", spec)
	if err != nil || got.ID != "gamma💬" || got.Adopted == nil {
		t.Fatalf("retry = %+v, %v; want gamma💬 adopted", got, err)
	}
	s := r.listed("gamma💬")
	if s.State.Since == nil || !s.State.Since.Equal(*first.State.Since) {
		t.Errorf("since = %v, want the saved %v (evidence: %s)", s.State.Since, first.State.Since, s.State.Evidence)
	}
	if s.Marker != "💬" {
		t.Errorf("marker = %q, want 💬", s.Marker)
	}
}

// muster #843: adoption takes nothing from the record of an earlier run of the
// name, so the adopted session's facts survive the first listing.
func TestAdoptionDoesNotInheritAnEarlierRunsRecord(t *testing.T) {
	r := newRetryEnv(t)
	r.plans = []startPlan{startOK, startLostKilled}
	spec := plainSpec(r, "gamma")
	spec.Marker = "💬"
	if _, err := r.create("old", spec); err != nil {
		t.Fatal(err)
	}
	r.listed("gamma💬")
	r.remove("gamma💬")
	r.advance(5 * time.Minute)

	_, err := r.create("k", spec)
	unknownOutcome(t, err)
	got, err := r.create("k", spec)
	if err != nil || got.ID != "gamma💬" || got.Adopted == nil {
		t.Fatalf("retry = %+v, %v; want gamma💬 adopted", got, err)
	}
	s := r.listed("gamma💬")
	if s.Marker != "💬" {
		t.Errorf("marker = %q, want 💬", s.Marker)
	}
	if a := s.IdentityAssertion; a == nil || a.Asserted != "gamma💬" {
		t.Errorf("identity assertion = %+v, want gamma💬 asserted", a)
	}
}

// listed is the session named id as a listing reports it.
func (r *retryEnv) listed(id string) fleet.Session {
	r.t.Helper()
	col, err := r.d.List(context.Background(), testCaller, listAll())
	if err != nil {
		r.t.Fatal(err)
	}
	s, ok := sessionByID(col, id)
	if !ok {
		r.t.Fatalf("session %q missing: %v", id, idsOf(col))
	}
	return s
}

// ---- the staged environment file ------------------------------------------

func stagedFiles(t *testing.T, dir string) []string {
	t.Helper()
	got, err := filepath.Glob(filepath.Join(dir, stagedEnvPrefix+"*"))
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func gone(path string) func() bool {
	return func() bool { _, err := os.Stat(path); return os.IsNotExist(err) }
}

func envSpec(r *retryEnv, name string) fleet.SessionSpec {
	s := plainSpec(r, name)
	s.Env = map[string]string{"SOME_VARIABLE": "a value"}
	return s
}

const shortWindow = 50 * time.Millisecond

func TestAStartAfterTheCaptureWindowStillGetsItsEnvironment(t *testing.T) {
	r := newRetryEnv(t, withEnvWindow(shortWindow))
	r.plans = []startPlan{startNever}
	_, err := r.create("k", envSpec(r, "gamma"))
	unknownOutcome(t, err)
	path := r.attempts("k")[0].EnvPath
	time.Sleep(4 * shortWindow)
	r.addStarted(r.startArgs(0))
	raw, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(raw), "SOME_VARIABLE=a value") {
		t.Errorf("the staged environment of a late start = %q, %v", raw, err)
	}
}

func TestTheStagedFileGoesWhenTheKeyDoes(t *testing.T) {
	lost := func(t *testing.T, r *retryEnv) string {
		t.Helper()
		r.plans = []startPlan{startNever}
		_, err := r.create("k", envSpec(r, "gamma"))
		unknownOutcome(t, err)
		path := r.attempts("k")[0].EnvPath
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("setup: %v", err)
		}
		return path
	}
	t.Run("after adoption and the window", func(t *testing.T) {
		r := newRetryEnv(t, withEnvWindow(shortWindow))
		path := lost(t, r)
		r.addStarted(r.startArgs(0))
		if _, err := r.create("k", envSpec(r, "gamma")); err != nil {
			t.Fatal(err)
		}
		if !cmdWaitFor(5*time.Second, gone(path)) {
			t.Error("still there")
		}
	})
	t.Run("when the key expires", func(t *testing.T) {
		r := newRetryEnv(t)
		path := lost(t, r)
		r.advance(defaultIdempotencyRetention + time.Second)
		if _, err := r.d.List(context.Background(), testCaller, driver.ListFilter{}); err != nil {
			t.Fatal(err)
		}
		if !gone(path)() {
			t.Error("still there after a listing past the retention")
		}
	})
	t.Run("when a new attempt succeeds", func(t *testing.T) {
		r := newRetryEnv(t)
		path := lost(t, r)
		r.advance(pastQuiet)
		if _, err := r.create("k", envSpec(r, "gamma")); err != nil {
			t.Fatal(err)
		}
		if !gone(path)() {
			t.Error("the earlier attempt's file is still there")
		}
	})
	t.Run("at start-up without a key", func(t *testing.T) {
		r := newRetryEnv(t)
		named := lost(t, r)
		dir := filepath.Dir(named)
		orphan := filepath.Join(dir, stagedEnvPrefix+"orphan")
		if err := os.WriteFile(orphan, []byte("A=b\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		old := time.Now().Add(-time.Hour)
		if err := os.Chtimes(orphan, old, old); err != nil {
			t.Fatal(err)
		}
		r.restart()
		if got := stagedFiles(t, dir); !slices.Equal(got, []string{named}) {
			t.Errorf("staged files after a start = %v, want only the pending key's", got)
		}
	})
	t.Run("with no state directory, after the window", func(t *testing.T) {
		f := twoSessions()
		var staged atomic.Value
		d := New("testbox", withNonce(randomNonce), liveDeadline(), withEnvWindow(shortWindow),
			withExec(func(ctx context.Context, name string, args ...string) ([]byte, error) {
				if args[0] == "new-session" {
					a := agentArgv(args)
					staged.Store(a[5])
					return nil, &exec.ExitError{Stderr: []byte("lost server\n")}
				}
				return f.exec(ctx, name, args...)
			}))
		_, err := d.Create(context.Background(), testCaller, "k", fleet.SessionSpec{
			Cwd: "/w", Name: "gamma", Env: map[string]string{"SOME_VARIABLE": "v"},
		})
		unknownOutcome(t, err)
		path, _ := staged.Load().(string)
		if !strings.Contains(path, stagedEnvPrefix) {
			t.Fatalf("setup: staged = %q", path)
		}
		if !cmdWaitFor(5*time.Second, gone(path)) {
			t.Error("still there")
		}
	})
}

func TestAQuietPeriodAfterARestartCountsFromStartUp(t *testing.T) {
	r := newRetryEnv(t)
	if err := r.d.idem.reserve("k", "never-started", r.cwd); err != nil {
		t.Fatal(err)
	}
	r.advance(10 * time.Minute)
	r.restart()
	_, err := r.create("k", plainSpec(r, "never-started"))
	if fe := unknownOutcome(t, err); fe.RetryAfter != createSettleQuiet {
		t.Errorf("RetryAfter = %v, want the whole quiet period", fe.RetryAfter)
	}
	if r.started() != 0 {
		t.Error("new-session ran right after start-up")
	}
}

// muster #757 point 6, the guard #717 added: a name let go while another create
// is listing the live names stays taken for that listing, which may be from
// before the name's session started.
func TestAReleasedNameStaysTakenForAListingUnderWay(t *testing.T) {
	f := &fakeMux{captures: map[string]string{}}
	entered, resume := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	d := New("testbox", withExec(func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if args[0] == "list-sessions" && calls.Add(1) == 2 {
			close(entered)
			<-resume
			return nil, nil
		}
		return f.exec(ctx, name, args...)
	}))
	first, release, ok := d.claimName(context.Background(), "gamma", "")
	if !ok || first.name != "gamma" {
		t.Fatalf("setup: %+v %v", first, ok)
	}
	second := make(chan string, 1)
	go func() {
		claim, releaseSecond, ok := d.claimName(context.Background(), "gamma", "")
		if ok {
			defer releaseSecond()
		}
		second <- claim.name
	}()
	<-entered
	release()
	close(resume)
	if got := <-second; got != "gamma-2" {
		t.Errorf("the second claim got %q, want gamma-2", got)
	}
}

// ---- adoption's side effects -----------------------------------------------

func (r *retryEnv) optionSet(name, option string) bool {
	return slices.ContainsFunc(r.f.callsSnapshot(), func(c []string) bool {
		return len(c) > 3 && c[0] == "set-option" && c[2] == name && c[3] == option
	})
}

func TestAdoptionRecordsTheCredentialAndTheEnvironment(t *testing.T) {
	r := newRetryEnv(t)
	r.plans = []startPlan{startLostKilled}
	spec := plainSpec(r, "gamma")
	spec.Env = map[string]string{credentialVars[0]: "a-credential"}
	_, err := r.create("k", spec)
	unknownOutcome(t, err)
	// What the session's shell writes as it starts.
	record := r.attempts("k")[0].RecordPath
	if err := os.WriteFile(record, []byte("/usr/bin\nSOME_VARIABLE\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := r.create("k", spec); err != nil {
		t.Fatal(err)
	}
	if !r.optionSet("gamma", credentialOption) {
		t.Error("the credential was not recorded on the adopted session")
	}
	if !cmdWaitFor(5*time.Second, func() bool {
		r.d.mu.Lock()
		defer r.d.mu.Unlock()
		return r.d.environments["gamma"].Known
	}) {
		t.Error("the environment of the adopted session was not captured")
	}
}

// muster #792 with #757: an adopted session on an account folder is named for
// it too, so the account list counts it.
func TestAdoptionRecordsTheAccountFolder(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs a privilege on Windows")
	}
	r := newRetryEnv(t, func(d *Driver) {
		cfg := filepath.Dir(d.conversations.root)
		WithProcessSessionsRoot(filepath.Join(cfg, "sessions"))(d)
		WithAccountFolders(AccountFolderOptions{})(d)
	})
	r.plans = []startPlan{startLostKilled}
	spec := plainSpec(r, "gamma")
	spec.Env = map[string]string{configDirVar: filepath.Join(filepath.Dir(r.root), "accounts", "work")}
	_, err := r.create("k", spec)
	unknownOutcome(t, err)
	if r.optionSet("gamma", accountOption) {
		t.Fatal("setup: the option was set by the call that got no answer")
	}
	if _, err := r.create("k", spec); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(r.f.callsSnapshot(), func(c []string) bool {
		return slices.Equal(c, []string{"set-option", "-t", "gamma", accountOption, "work"})
	}) {
		t.Error("the account folder was not recorded on the adopted session")
	}
}

// lanes puts a module host holding one lane, under gamma, on the driver. Its
// context has ended, so launched marks the lane and starts nothing.
func (r *retryEnv) lanes(rec laneRecord) *moduleHost {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	h := &moduleHost{d: r.d, ctx: ctx, lanes: map[string]*laneRecord{"gamma": &rec}}
	r.d.mods = h
	return h
}

func TestAdoptionSettlesTheInputLane(t *testing.T) {
	lane := func(h *moduleHost) (there, attaching bool) {
		h.mu.Lock()
		defer h.mu.Unlock()
		rec := h.lanes["gamma"]
		return rec != nil && !rec.Closing, rec != nil && rec.attaching
	}
	lost := func(t *testing.T, r *retryEnv) {
		t.Helper()
		_, err := r.create("k", plainSpec(r, "gamma"))
		unknownOutcome(t, err)
	}
	t.Run("the latest attempt's lane is attached", func(t *testing.T) {
		r := newRetryEnv(t)
		r.plans = []startPlan{startLostKilled}
		lost(t, r)
		h := r.lanes(laneRecord{Module: "m", LaneKey: "k"})
		if _, err := r.create("k", plainSpec(r, "gamma")); err != nil {
			t.Fatal(err)
		}
		if there, attaching := lane(h); !there || !attaching {
			t.Errorf("lane there=%v attaching=%v, want it attached", there, attaching)
		}
	})
	t.Run("a renamed session's lane is closed", func(t *testing.T) {
		r := newRetryEnv(t)
		r.plans = []startPlan{startLostKilled}
		lost(t, r)
		r.rename("gamma", "delta")
		h := r.lanes(laneRecord{})
		if _, err := r.create("k", plainSpec(r, "gamma")); err != nil {
			t.Fatal(err)
		}
		if there, _ := lane(h); there {
			t.Error("the lane under the old name is still open")
		}
	})
	t.Run("an earlier attempt's replaced lane is closed", func(t *testing.T) {
		r := newRetryEnv(t)
		r.plans = []startPlan{startNever, startNever}
		lost(t, r)
		r.advance(pastQuiet)
		lost(t, r)
		r.addStarted(r.startArgs(0))
		h := r.lanes(laneRecord{Module: "m", LaneKey: "k"})
		if _, err := r.create("k", plainSpec(r, "gamma")); err != nil {
			t.Fatal(err)
		}
		if there, attaching := lane(h); there || attaching {
			t.Errorf("lane there=%v attaching=%v, want it closed", there, attaching)
		}
	})
}

// The options of a session that started are set even when the caller is gone by
// the time the answer is read.
func TestAStartedSessionIsFinishedAfterItsCallerHasGone(t *testing.T) {
	r := newRetryEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mu sync.Mutex
	var cancelled []string
	options := 0
	r.setMux(func(c context.Context, args []string) ([]byte, error, bool) {
		if args[0] == "set-option" {
			mu.Lock()
			options++
			if c.Err() != nil {
				cancelled = append(cancelled, args[3])
			}
			mu.Unlock()
		}
		out, err, handled := r.mux(c, args)
		if args[0] == "new-session" {
			cancel()
		}
		return out, err, handled
	})
	if _, err := r.d.Create(ctx, testCaller, "k", plainSpec(r, "gamma")); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if options == 0 || len(cancelled) != 0 {
		t.Errorf("options set = %d, asked on an ended context: %v", options, cancelled)
	}
}

// ---- what a later attempt may not do ---------------------------------------

func TestARefusedSecondAttemptKeepsTheKeyAndTheFirstAttemptsFiles(t *testing.T) {
	r := newRetryEnv(t)
	r.plans = []startPlan{startNever, startRefused}
	_, err := r.create("k", r.spec("gamma"))
	unknownOutcome(t, err)
	r.advance(pastQuiet)
	if _, err := r.create("k", r.spec("gamma")); err == nil {
		t.Fatal("setup: the second start was to be refused")
	}
	if n := len(r.attempts("k")); n != 1 {
		t.Fatalf("attempts = %d, want the first one, still open", n)
	}
	for _, dir := range (&cleanupEnv{sandboxEnv: r.sandboxEnv}).dirs("gamma") {
		if _, err := os.Stat(dir); err != nil {
			t.Errorf("the first attempt may still start and its files are gone: %v", err)
		}
	}
	r.addStarted(r.startArgs(0))
	got, err := r.create("k", r.spec("gamma"))
	if err != nil || got.ID != "gamma" || !got.Replayed {
		t.Errorf("late first session = %+v, %v; want it adopted", got, err)
	}
}

func TestNothingIsAskedWhenTheIntentCannotBeSaved(t *testing.T) {
	r := newRetryEnv(t)
	file := filepath.Join(filepath.Dir(r.root), idemFileName+".json")
	_ = os.Remove(file)
	if err := os.MkdirAll(filepath.Join(file, "in-the-way"), 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := r.create("k", plainSpec(r, "gamma"))
	if err == nil || !strings.Contains(err.Error(), "recording intent") || r.started() != 0 {
		t.Errorf("err = %v, new-session ran %d times; want no start", err, r.started())
	}
	if _, _, found := r.d.idem.lookup("k"); found {
		t.Error("the key holds an attempt that was never made")
	}
}

func TestAClockSetBackDoesNotHoldTheKey(t *testing.T) {
	r := newRetryEnv(t)
	r.plans = []startPlan{startNever}
	_, err := r.create("k", plainSpec(r, "gamma"))
	unknownOutcome(t, err)
	r.advance(-6 * time.Hour)
	r.restart()
	_, err = r.create("k", plainSpec(r, "gamma"))
	if fe := unknownOutcome(t, err); fe.RetryAfter != createSettleQuiet {
		t.Errorf("RetryAfter = %v, want the quiet period again", fe.RetryAfter)
	}
	r.advance(pastQuiet)
	if _, err := r.create("k", plainSpec(r, "gamma")); err != nil || r.started() != 2 {
		t.Errorf("after the quiet period: %v, %d starts; want a new attempt", err, r.started())
	}
}

func TestAGroupedViewIsNotAdoptedInTheSessionsPlace(t *testing.T) {
	r := newRetryEnv(t)
	r.plans = []startPlan{startLostKilled}
	_, err := r.create("k", plainSpec(r, "gamma"))
	unknownOutcome(t, err)
	// A view of the same session: the same start command, listed first.
	r.f.mu.Lock()
	r.f.sessions = append([]fakeSession{{name: "a-view", paneID: "%gamma", cwd: r.cwd, pid: 900, created: 1785760000}}, r.f.sessions...)
	r.f.mu.Unlock()
	r.fmu.Lock()
	r.cmds["a-view"] = r.cmds["gamma"]
	r.fmu.Unlock()

	got, err := r.create("k", plainSpec(r, "gamma"))
	if err != nil || got.ID != "gamma" {
		t.Errorf("adopted %q, %v; want gamma", got.ID, err)
	}
}

// ---- what is kept under a name must describe the session that holds it ------

// stranger puts a session this driver did not start under name.
func (r *retryEnv) stranger(name string) {
	r.fmu.Lock()
	delete(r.cmds, name)
	r.fmu.Unlock()
	r.f.addSession(fakeSession{name: name, paneID: "%" + name, cwd: r.cwd, pid: 1, created: 1785760000, title: "2_1_220"}, idleFixtureFor(name))
}

// notConfined asserts name is not listed as running under a sandbox.
func (r *retryEnv) notConfined(t *testing.T, name string) {
	t.Helper()
	if st := sandboxOf(t, r.d, name); st != nil {
		t.Errorf("%s runs unconfined and is reported as %s", name, st.Mechanism)
	}
}

func TestKeptFilesNeverSayAnUnconfinedSessionIsConfined(t *testing.T) {
	lost := func(t *testing.T, plans []startPlan, spec func(*retryEnv) fleet.SessionSpec) *retryEnv {
		t.Helper()
		r := newRetryEnv(t)
		r.plans = plans
		_, err := r.create("k", spec(r))
		unknownOutcome(t, err)
		r.advance(pastQuiet)
		return r
	}
	plain := func(r *retryEnv) fleet.SessionSpec { return plainSpec(r, "gamma") }
	confined := func(r *retryEnv) fleet.SessionSpec { return r.spec("gamma") }
	// atSecondStart runs do just ahead of the second new-session.
	atSecondStart := func(r *retryEnv, do func()) {
		r.before = func(n int, _ []string) {
			if n == 2 {
				do()
			}
		}
	}

	t.Run("a confined attempt is refused and the unconfined one arrives late", func(t *testing.T) {
		r := lost(t, []startPlan{startNever, startRefused}, plain)
		if _, err := r.create("k", confined(r)); err == nil {
			t.Fatal("setup: the second start was to be refused")
		}
		r.addStarted(r.startArgs(0))
		// Before any repeat adopts it, a listing already reads this.
		r.notConfined(t, "gamma")
		if got, err := r.create("k", plain(r)); err != nil || got.ID != "gamma" {
			t.Fatalf("adoption = %+v, %v", got, err)
		}
		r.notConfined(t, "gamma")
	})
	t.Run("a stranger takes the name before the second new-session", func(t *testing.T) {
		r := lost(t, []startPlan{startNever}, confined)
		atSecondStart(r, func() { r.stranger("gamma") })
		_, err := r.create("k", confined(r))
		unknownOutcome(t, err)
		r.notConfined(t, "gamma")
		if _, err := r.create("k", confined(r)); err != nil {
			t.Fatal(err)
		}
		r.notConfined(t, "gamma")
	})
	t.Run("a numbered attempt is refused and a stranger uses that name", func(t *testing.T) {
		r := lost(t, []startPlan{startNever, startRefused}, confined)
		r.stranger("gamma")
		if _, err := r.create("k", confined(r)); err == nil {
			t.Fatal("setup: the second start was to be refused")
		}
		if r.d.hasNameLeftovers("gamma-2") {
			t.Error("the refused attempt left files under a name no open attempt has")
		}
		r.stranger("gamma-2")
		r.notConfined(t, "gamma-2")
	})
	t.Run("the unconfined one lands just before the confined second", func(t *testing.T) {
		r := lost(t, []startPlan{startNever}, plain)
		atSecondStart(r, func() { r.addStarted(r.startArgs(0)) })
		if got, err := r.create("k", confined(r)); err != nil || got.ID != "gamma" {
			t.Fatalf("adoption = %+v, %v", got, err)
		}
		r.notConfined(t, "gamma")
	})
	t.Run("two unanswered attempts, and the unconfined one is adopted", func(t *testing.T) {
		r := lost(t, []startPlan{startNever, startNever}, plain)
		_, err := r.create("k", confined(r))
		unknownOutcome(t, err)
		r.addStarted(r.startArgs(0))
		if got, err := r.create("k", plain(r)); err != nil || got.ID != "gamma" {
			t.Fatalf("adoption = %+v, %v", got, err)
		}
		r.notConfined(t, "gamma")
	})
	t.Run("the session was renamed and a stranger has its old name", func(t *testing.T) {
		r := lost(t, []startPlan{startNever}, confined)
		atSecondStart(r, func() {
			r.addStarted(r.startArgs(0))
			r.rename("gamma", "delta")
			r.stranger("gamma")
		})
		if got, err := r.create("k", confined(r)); err != nil || got.ID != "delta" {
			t.Fatalf("adoption = %+v, %v", got, err)
		}
		r.notConfined(t, "gamma")
	})
	// muster #834, A: two unanswered attempts, the unconfined one arrives and
	// nobody repeats the call. A restart reads the report file, not the memory.
	t.Run("an unanswered confined attempt and the unconfined one arrives unrepeated", func(t *testing.T) {
		r := lost(t, []startPlan{startNever, startNever}, plain)
		_, err := r.create("k", confined(r))
		unknownOutcome(t, err)
		r.addStarted(r.startArgs(0))
		r.notConfined(t, "gamma")
		r.restart()
		r.notConfined(t, "gamma")
	})
	// muster #834, A: the same, and a third attempt is refused.
	t.Run("a third confined attempt is refused and the unconfined one arrives", func(t *testing.T) {
		r := lost(t, []startPlan{startNever, startNever, startRefused}, plain)
		_, err := r.create("k", confined(r))
		unknownOutcome(t, err)
		r.advance(pastQuiet)
		if _, err := r.create("k", confined(r)); err == nil {
			t.Fatal("setup: the third start was to be refused")
		}
		r.addStarted(r.startArgs(0))
		r.notConfined(t, "gamma")
		r.restart()
		r.notConfined(t, "gamma")
	})
	// muster #834, B: a session made by hand takes the name, and the repeat
	// moves on to a numbered one.
	t.Run("a stranger takes the name and the repeat moves on", func(t *testing.T) {
		r := lost(t, []startPlan{startNever}, confined)
		r.stranger("gamma")
		got, err := r.create("k", confined(r))
		if err != nil || got.ID != "gamma-2" {
			t.Fatalf("retry = %+v, %v", got, err)
		}
		r.notConfined(t, "gamma")
		r.restart()
		r.notConfined(t, "gamma")
	})
	t.Run("a stranger takes the name inside the quiet period", func(t *testing.T) {
		r := newRetryEnv(t)
		r.plans = []startPlan{startNever}
		_, err := r.create("k", confined(r))
		unknownOutcome(t, err)
		r.stranger("gamma")
		_, err = r.create("k", confined(r))
		unknownOutcome(t, err)
		r.notConfined(t, "gamma")
	})
	// The later attempt took a numbered name, and a stranger has that one.
	t.Run("a stranger takes a numbered attempt's name", func(t *testing.T) {
		r := lost(t, []startPlan{startNever, startNever}, confined)
		r.stranger("gamma")
		_, err := r.create("k", confined(r))
		unknownOutcome(t, err)
		r.remove("gamma")
		r.stranger("gamma-2")
		r.advance(pastQuiet)
		if _, err := r.create("k", confined(r)); err != nil {
			t.Fatal(err)
		}
		r.notConfined(t, "gamma-2")
	})
	// The repeat adopts under the new name, without starting anything.
	t.Run("the session was renamed and a stranger has its old name before the repeat", func(t *testing.T) {
		r := lost(t, []startPlan{startNever}, confined)
		r.addStarted(r.startArgs(0))
		r.rename("gamma", "delta")
		r.stranger("gamma")
		if got, err := r.create("k", confined(r)); err != nil || got.ID != "delta" {
			t.Fatalf("adoption = %+v, %v", got, err)
		}
		r.notConfined(t, "gamma")
	})
	t.Run("the name is taken and who holds it cannot be read", func(t *testing.T) {
		r := lost(t, []startPlan{startNever}, confined)
		atSecondStart(r, func() {
			r.stranger("gamma")
			r.lookErr = errors.New("server exited unexpectedly")
		})
		_, err := r.create("k", confined(r))
		unknownOutcome(t, err)
		r.notConfined(t, "gamma")
	})
}

// The other direction: a confined session that is adopted keeps its report.
func TestAnAdoptedConfinedSessionIsStillReportedConfined(t *testing.T) {
	for name, before := range map[string]bool{"found by a look": false, "found at a duplicate name": true} {
		t.Run(name, func(t *testing.T) {
			r := newRetryEnv(t)
			r.plans = []startPlan{startNever}
			_, err := r.create("k", r.spec("gamma"))
			unknownOutcome(t, err)
			if before {
				r.advance(pastQuiet)
				r.before = func(n int, _ []string) {
					if n == 2 {
						r.addStarted(r.startArgs(0))
					}
				}
			} else {
				r.addStarted(r.startArgs(0))
			}
			if got, err := r.create("k", r.spec("gamma")); err != nil || got.ID != "gamma" {
				t.Fatalf("adoption = %+v, %v", got, err)
			}
			if sandboxOf(t, r.d, "gamma") == nil {
				t.Error("the confined session is reported as not confined")
			}
		})
	}
}

// muster #834: two attempts under one name, one of them unconfined. The report
// is not kept while either may be the session, and comes back once the confined
// one is known to be it.
func TestAConfinedSessionBesideAnUnconfinedAttemptIsReportedConfined(t *testing.T) {
	type starts struct {
		plans           []startPlan
		first, second   func(*retryEnv) fleet.SessionSpec
		arrives, repeat int // the attempt that arrives, and the spec repeated
	}
	plain := func(r *retryEnv) fleet.SessionSpec { return plainSpec(r, "gamma") }
	confined := func(r *retryEnv) fleet.SessionSpec { return r.spec("gamma") }
	for name, c := range map[string]starts{
		"the confined second arrives": {
			plans: []startPlan{startNever, startNever}, first: plain, second: confined, arrives: 1,
		},
		"the confined first arrives": {
			plans: []startPlan{startNever, startNever}, first: confined, second: plain, arrives: 0,
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRetryEnv(t)
			r.plans = c.plans
			_, err := r.create("k", c.first(r))
			unknownOutcome(t, err)
			r.advance(pastQuiet)
			_, err = r.create("k", c.second(r))
			unknownOutcome(t, err)
			r.addStarted(r.startArgs(c.arrives))
			r.restart()
			if got, err := r.create("k", confined(r)); err != nil || got.ID != "gamma" {
				t.Fatalf("adoption = %+v, %v", got, err)
			}
			if sandboxOf(t, r.d, "gamma") == nil {
				t.Error("the adopted confined session is reported as not confined")
			}
			r.restart()
			if sandboxOf(t, r.d, "gamma") == nil {
				t.Error("after a restart the adopted confined session is reported as not confined")
			}
		})
	}
	t.Run("the confined second is answered", func(t *testing.T) {
		r := newRetryEnv(t)
		r.plans = []startPlan{startNever}
		_, err := r.create("k", plain(r))
		unknownOutcome(t, err)
		r.advance(pastQuiet)
		got, err := r.create("k", confined(r))
		if err != nil || got.ID != "gamma" {
			t.Fatalf("retry = %+v, %v", got, err)
		}
		r.restart()
		if sandboxOf(t, r.d, "gamma") == nil {
			t.Error("the confined session is reported as not confined")
		}
	})
}

// muster #834: a repeat forgets only what its own key's attempts wrote. Another
// key's confined session under the name keeps its report.
func TestARepeatLeavesAnotherKeysConfinedReport(t *testing.T) {
	r := newRetryEnv(t)
	r.plans = []startPlan{startNever}
	_, err := r.create("a", r.spec("gamma"))
	unknownOutcome(t, err)
	r.advance(time.Second)
	if _, err := r.create("b", r.spec("gamma")); err != nil {
		t.Fatal(err)
	}
	r.advance(pastQuiet)
	if got, err := r.create("a", r.spec("gamma")); err != nil || got.ID != "gamma-2" {
		t.Fatalf("retry = %+v, %v", got, err)
	}
	if sandboxOf(t, r.d, "gamma") == nil {
		t.Error("another key's confined session is reported as not confined")
	}
}
