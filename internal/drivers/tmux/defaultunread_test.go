package tmux

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/state"
)

// muster #857: the default server is read beside the service's own until it is
// seen empty. A server that runs with no session answers a listing with "no
// current target", and any other failure of that one listing must not take the
// service's own sessions with it.

const (
	emptyServerAnswer  = "no current target"
	brokenServerAnswer = "error connecting to /tmp/tmux-501/default (Permission denied)"
)

// twoServerMux is the service's own server ("-L name") beside the default one.
type twoServerMux struct {
	t        *testing.T
	own, def *fakeMux

	mu sync.Mutex
	// defSays, when set, is what every listing of the default server fails with.
	defSays string
	// defHangs holds its listing until the call's context ends.
	defHangs bool
	// defListings counts the listings the default server was asked for.
	defListings int
}

func newTwoServerMux(t *testing.T) *twoServerMux {
	return &twoServerMux{
		t:   t,
		own: twoSessions(),
		def: &fakeMux{
			sessions: []fakeSession{
				{name: "legacy", paneID: "%1", cwd: "/work/legacy", pid: 300, created: 1785600002, title: "2_1_220"},
			},
			captures: map[string]string{"%1": idleFixtureFor("legacy")},
		},
	}
}

func (m *twoServerMux) say(s string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.defSays = s
}

func (m *twoServerMux) exec(ctx context.Context, name string, args ...string) ([]byte, error) {
	if len(args) > 2 && args[0] == "-L" {
		return m.own.exec(ctx, name, args[2:]...)
	}
	listing := len(args) > 0 && (args[0] == "list-panes" || args[0] == "list-sessions")
	m.mu.Lock()
	says, hangs := m.defSays, m.defHangs
	if listing {
		m.defListings++
	}
	m.mu.Unlock()
	if listing {
		if hangs {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		if says != "" {
			// As runExec reports it: the multiplexer's own words in the message.
			var exit *exec.ExitError
			errors.As(exitError(m.t, says), &exit)
			return nil, &stderrExitError{ExitError: exit}
		}
	}
	return m.def.exec(ctx, name, args...)
}

func (m *twoServerMux) driver(opts ...Option) *Driver {
	all := append([]Option{
		withExec(m.exec),
		WithServer("muster-x"),
		withNonce(func() string { return testNonce }),
		// muster #868: the reads of the default server now go through a gate
		// that honours the call's deadline, so the fixture needs a usable one --
		// else d.bounded hands the gate a deadline already in the past and every
		// read answers unread at once. liveDeadline keeps that deadline far
		// ahead while the fixed clock behind it stays in the past.
		liveDeadline(),
	}, opts...)
	return New("testbox", all...)
}

func listedIDs(t *testing.T, d *Driver) ([]string, fleet.SourceStatus) {
	t.Helper()
	col, err := d.List(context.Background(), testCaller, driver.ListFilter{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	var ids []string
	for _, s := range col.Items() {
		ids = append(ids, s.ID)
	}
	slices.Sort(ids)
	if len(col.Sources()) != 1 {
		t.Fatalf("want one source, got %+v", col.Sources())
	}
	src := col.Sources()[0]
	if col.Complete() != (src.Status == fleet.SourceOK) {
		t.Errorf("complete=%v beside a %q source", col.Complete(), src.Status)
	}
	return ids, src
}

var ownIDs = []string{"alpha💬", "beta"}

// A service that starts beside a running, empty default server lists its own
// sessions, and says the answer is all of them.
func TestRestartBesideARunningEmptyDefaultServerStandIn(t *testing.T) {
	m := newTwoServerMux(t)
	m.say(emptyServerAnswer)
	d := m.driver()

	ids, src := listedIDs(t, d)
	if !slices.Equal(ids, ownIDs) || src.Status != fleet.SourceOK {
		t.Fatalf("listed %v with source %+v, want %v and ok", ids, src, ownIDs)
	}
	if !d.def.drained.Load() {
		t.Error("an empty default server holds no session and was not given up")
	}
	if names, listed := d.liveNames(context.Background()); !listed || !names["beta"] {
		t.Errorf("names = %v listed=%v", names, listed)
	}
}

// The same answer on the start commands is a server with no panes, not a read
// that failed: otherwise no private directory is ever swept beside one.
func TestEmptyDefaultServerHasNoStartCommands(t *testing.T) {
	m := newTwoServerMux(t)
	m.say(emptyServerAnswer)
	d := m.driver()
	panes, err := d.serverStartCommands(context.Background(), tagDefault)
	if err != nil || len(panes) != 0 {
		t.Fatalf("panes=%v err=%v", panes, err)
	}
}

// Any other failure of the default server's listing leaves the service's own
// sessions listed, read and written to, and the answer says it is incomplete.
func TestFailedDefaultListingKeepsOwnSessions(t *testing.T) {
	m := newTwoServerMux(t)
	m.say(brokenServerAnswer)
	d := m.driver()
	ctx := context.Background()

	ids, src := listedIDs(t, d)
	if !slices.Equal(ids, ownIDs) {
		t.Fatalf("listed %v, want the service's own %v", ids, ownIDs)
	}
	if src.Status != fleet.SourceDegraded || !strings.Contains(src.Error, "Permission denied") {
		t.Fatalf("source = %+v, want degraded and saying why", src)
	}
	if src.Count == nil || *src.Count != 2 {
		t.Errorf("count = %v, want 2", src.Count)
	}
	if d.def.drained.Load() {
		t.Error("a default server that was not read was given up")
	}

	ref := fleet.SessionRef{Machine: "testbox", ID: "beta", Name: "beta"}
	if _, err := d.State(ctx, testCaller, ref); err != nil {
		t.Errorf("state by id: %v", err)
	}
	if _, err := d.Composer(ctx, testCaller, ref); err != nil {
		t.Errorf("composer by id: %v", err)
	}
	if _, err := d.Interrupt(ctx, testCaller, ref); err != nil {
		t.Errorf("interrupt by id: %v", err)
	}
	receipt, err := d.Send(ctx, testCaller, fleet.SessionRef{Machine: "testbox", ID: "alpha💬"}, "hello", driver.SendOptions{Submit: true})
	if err != nil || receipt.Outcome == fleet.OutcomeRefused {
		t.Errorf("send by id: %+v %v", receipt, err)
	}

	// A session that is not on the service's own server may be on the unread
	// one: unknown, never "no such session".
	gone := fleet.SessionRef{Machine: "testbox", ID: "legacy", Name: "legacy"}
	if _, err := d.State(ctx, testCaller, gone); err == nil || !isDefaultUnread(err) {
		t.Errorf("state of an unread session: %v", err)
	}
	if _, err := d.Close(ctx, testCaller, gone); errors.Is(err, fleet.ErrNoSuchSession) || !isDefaultUnread(err) {
		t.Errorf("close of an unread session: %v", err)
	}
	// A new name cannot be shown free while one server is unread.
	if _, err := d.Rename(ctx, testCaller, ref, "legacy"); !isDefaultUnread(err) {
		t.Errorf("rename onto a name that may be taken: %v", err)
	}
}

// A default server that never answers must not take the whole call with it.
func TestHungDefaultListingKeepsOwnSessions(t *testing.T) {
	m := newTwoServerMux(t)
	m.defHangs = true
	d := m.driver()
	t.Cleanup(d.StopDefaultReads)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	rows, err := d.enumerateRows(ctx, driver.PassOther)
	if !isDefaultUnread(err) || len(rows) != 2 {
		t.Fatalf("rows=%d err=%v", len(rows), err)
	}
	if ctx.Err() != nil {
		t.Error("the default listing spent the whole deadline")
	}
}

func recordNames(d *Driver) []string {
	var names []string
	for name := range d.loadRecords() {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// The sessions of a server that was not read are unknown, not gone: their saved
// records stay, through a restart's reconcile and through ordinary listings. A
// session of the service's own server that really ended is still reported.
func TestFailedDefaultListingKeepsDefaultRecords(t *testing.T) {
	cases := []struct {
		name string
		// oldPanes saves the default server's session the way a service from
		// before the sessions moved to a server of their own did: a plain pane id.
		oldPanes bool
	}{
		{"records as this service writes them", false},
		{"a record from before the move", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, err := state.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			m := newTwoServerMux(t)
			before := m.driver(WithState(st))
			if ids, _ := listedIDs(t, before); !slices.Equal(ids, []string{"alpha💬", "beta", "legacy"}) {
				t.Fatalf("listed %v", ids)
			}
			if tc.oldPanes {
				recs := before.loadRecords()
				rec := recs["legacy"]
				rec.Pane = "%7"
				recs["legacy"] = rec
				before.saveRecords(recs)
			}
			want := before.loadRecords()["legacy"]

			// Restart. beta ended while the service was down.
			m.own.dropLastSession()
			m.say(brokenServerAnswer)
			d := m.driver(WithState(st))
			d.BeginReconcile()
			got, err := d.Reconcile(context.Background())
			if err != nil {
				t.Fatalf("reconcile: %v", err)
			}
			if len(got.Vanished) != 1 || got.Vanished[0].ID != "beta" {
				t.Errorf("vanished = %+v, want beta alone", got.Vanished)
			}
			if !strings.Contains(got.String(), "Permission denied") || got.Unjudged != 0 {
				t.Errorf("startup line %q does not say a server was not read", got)
			}
			listedIDs(t, d)
			listedIDs(t, d)
			if names := recordNames(d); !slices.Equal(names, []string{"alpha💬", "legacy"}) {
				t.Fatalf("records = %v", names)
			}
			if kept := d.loadRecords()["legacy"]; !kept.Created.Equal(want.Created) || !kept.FirstSeen.Equal(want.FirstSeen) {
				t.Errorf("record changed: %+v, was %+v", kept, want)
			}

			// The server answers again.
			m.say("")
			ids, src := listedIDs(t, d)
			if !slices.Equal(ids, []string{"alpha💬", "legacy"}) || src.Status != fleet.SourceOK {
				t.Fatalf("after recovery: %v %+v", ids, src)
			}
			if names := recordNames(d); !slices.Equal(names, []string{"alpha💬", "legacy"}) {
				t.Errorf("records after recovery = %v", names)
			}
		})
	}
}

// Module lanes are closed for sessions that are gone, never for ones on a server
// that was not read.
func TestFailedDefaultListingLeavesLanePaneReadPartial(t *testing.T) {
	m := newTwoServerMux(t)
	m.say(brokenServerAnswer)
	h := &moduleHost{d: m.driver()}
	rows, enumerated := h.paneRows(context.Background())
	if enumerated {
		t.Error("a partial listing may not judge a session gone")
	}
	if _, ok := rows["beta"]; !ok {
		t.Errorf("rows = %v, want the service's own", rows)
	}
}

// The event stream keeps reporting the service's own sessions, and does not
// announce a session of an unread server as closed.
func TestSubscribeWithTheDefaultListingFailing(t *testing.T) {
	m := newTwoServerMux(t)
	r := &ctlRegistry{}
	d := m.driver(withCtlDialer(r.dial))
	s, err := d.Subscribe(context.Background(), testCaller, driver.SubscribeFilter{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	m.say(brokenServerAnswer)
	m.own.dropLastSession() // beta ends
	fire(r.at(0), "sessions-changed")

	var closed []string
	sawSource := false
	for {
		// Until the stream is quiet: a close that should not be there may
		// follow the ones that should.
		ev, ok := nextWithin(t, s, 2*time.Second)
		if !ok {
			break
		}
		switch p := ev.Payload.(type) {
		case fleet.SourceStatus:
			sawSource = sawSource || p.Status == fleet.SourceDegraded
		case fleet.SessionStatePayload:
			if ev.Kind == fleet.EventSessionClosed {
				closed = append(closed, p.Ref.ID)
			}
		}
	}
	if !sawSource {
		t.Error("the stream did not say its read was incomplete")
	}
	if !slices.Equal(closed, []string{"beta"}) {
		t.Errorf("closed = %v, want beta alone", closed)
	}
}

// A new subscription is opened on the service's own sessions while the default
// server cannot be listed.
func TestSubscribeOpensWhileTheDefaultListingFails(t *testing.T) {
	m := newTwoServerMux(t)
	m.say(brokenServerAnswer)
	r := &ctlRegistry{}
	d := m.driver(withCtlDialer(r.dial))
	s, err := d.Subscribe(context.Background(), testCaller, driver.SubscribeFilter{})
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	defer s.Close()
}

// While the default server cannot be listed, the names last seen there stay
// taken: a new session of one of them would be one name on two servers, and a
// command by name would reach the old one. A restart remembers them by the
// saved records.
func TestUnreadDefaultNamesStayTaken(t *testing.T) {
	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m := newTwoServerMux(t)
	stayed := m.driver(WithState(st))
	listedIDs(t, stayed)
	m.say(brokenServerAnswer)

	for what, d := range map[string]*Driver{"the service that saw it": stayed, "a restarted one": m.driver(WithState(st))} {
		claim, release, ok := d.claimName(context.Background(), "legacy", "")
		if !ok {
			t.Fatalf("%s: no name", what)
		}
		if claim.name == "legacy" || claim.listed {
			t.Errorf("%s: claim = %+v, want another name, unlisted", what, claim)
		}
		release()
	}
}

// A default server that never answers takes no more than its half of a create's
// time when the names are read.
func TestHungDefaultNamesReadLeavesTime(t *testing.T) {
	m := newTwoServerMux(t)
	m.defHangs = true
	d := m.driver()
	t.Cleanup(d.StopDefaultReads)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	names, listed := d.liveNames(ctx)
	if listed || !names["beta"] {
		t.Errorf("names = %v listed=%v", names, listed)
	}
	if ctx.Err() != nil {
		t.Error("the default names read spent the whole deadline")
	}
}

// A reconcile asks a server it could not list once, not again for start times.
func TestReconcileAsksAnUnreadServerOnce(t *testing.T) {
	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m := newTwoServerMux(t)
	m.say(brokenServerAnswer)
	d := m.driver(WithState(st))
	d.BeginReconcile()
	got, err := d.Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if m.defListings != 1 {
		t.Errorf("the default server was listed %d times", m.defListings)
	}
	if !strings.Contains(got.Unread, "Permission denied") || got.Unjudged != 0 || len(got.Orphaned) != 2 {
		t.Errorf("reconcile = %+v", got)
	}
}

// Nothing is removed for being absent from a listing that does not cover every
// server: private directories, record indexes and remembered cut-offs stay, and
// go once every server has answered.
func TestNothingIsSweptWhileTheDefaultServerIsUnread(t *testing.T) {
	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1785760000, 0)
	m := newTwoServerMux(t)
	m.say(brokenServerAnswer)
	d := m.driver(WithState(st), withClock(func() time.Time { return now }))

	old := now.Add(-time.Hour)
	dir := filepath.Join(st.Dir(), agentSpecDirName, nameDirID("unseen"))
	index := recordIndexPathFor(d.recIndex.dir, "unseen")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(index), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(index, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{dir, index} {
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	d.mu.Lock()
	d.cutOffs = map[string]*quotaCutOff{"unseen": {}}
	d.mu.Unlock()

	left := func() (dirLeft, indexLeft, cutOffLeft bool) {
		_, dirErr := os.Stat(dir)
		_, indexErr := os.Stat(index)
		d.mu.Lock()
		defer d.mu.Unlock()
		return dirErr == nil, indexErr == nil, d.cutOffs["unseen"] != nil
	}
	listedIDs(t, d)
	if a, b, c := left(); !a || !b || !c {
		t.Fatalf("swept beside an unread server: directory left=%v index left=%v cut-off left=%v", a, b, c)
	}

	m.say(emptyServerAnswer)
	now = now.Add(2 * time.Minute)
	listedIDs(t, d)
	if a, b, c := left(); a || b || c {
		t.Errorf("not swept once every server answered: directory left=%v index left=%v cut-off left=%v", a, b, c)
	}
}

// Only a command that reads is given up on; one that changes something is waited
// for, so that one that worked cannot read as failed.
func TestOnlyReadsGiveUpOnOutput(t *testing.T) {
	cases := []struct {
		args []string
		want bool
	}{
		{[]string{"list-panes", "-a", "-F", "x"}, true},
		{[]string{"list-sessions"}, true},
		{[]string{"has-session", "-t", "=a"}, true},
		{[]string{"display-message", "-t", "%1", "-p", "x", ";", "capture-pane", "-p", "-t", "%1"}, true},
		{[]string{"capture-pane", "-t", "%1"}, false},
		{[]string{"send-keys", "-t", "%1", "Enter"}, false},
		{[]string{"new-session", "-d"}, false},
		{[]string{"kill-session", "-t", "=a"}, false},
		{[]string{"list-panes", ";", "kill-server"}, false},
	}
	for _, tc := range cases {
		if got := outputMayBeAbandoned(forDefaultServer(context.Background(), tc.args)); got != tc.want {
			t.Errorf("%v: %v, want %v", tc.args, got, tc.want)
		}
	}
}

// muster #868: the goroutine that runs a read of the default server marks the
// context it runs the client under for abandoned output, so runExec sets
// WaitDelay even when the caller did not mark it. A stopped server that keeps
// the killed client's pipe cannot then keep that goroutine -- and its gate
// slot -- for good. Without the mark a stopped server held the read in flight
// past StopDefaultReads, which is the failure this guards.
func TestReadOfTheDefaultServerMarksItsClientForAbandonedOutput(t *testing.T) {
	var mu sync.Mutex
	var marked []bool
	d := gateDriver(t, withExec(func(ctx context.Context, name string, args ...string) ([]byte, error) {
		mu.Lock()
		marked = append(marked, outputMayBeAbandoned(ctx))
		mu.Unlock()
		return []byte("ok"), nil
	}))

	// An unmarked caller, as a direct readDefault call is.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if out, err := d.readDefault(ctx, "tmux", "list-panes", "-a"); err != nil || string(out) != "ok" {
		t.Fatalf("read: %q %v", out, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(marked) != 1 || !marked[0] {
		t.Errorf("the read ran its client with abandon=%v, want exactly one marked run", marked)
	}
}

// gateDriver is a driver beside a named server, with a usable deadline and the
// reads of the default server replaced by the given stand-in. The gate's reads
// outlive their caller, so they are stopped when the test ends.
func gateDriver(t *testing.T, opts ...Option) *Driver {
	t.Helper()
	all := append([]Option{
		WithServer("muster-x"),
		withNonce(func() string { return testNonce }),
		liveDeadline(),
	}, opts...)
	d := New("testbox", all...)
	t.Cleanup(d.StopDefaultReads)
	return d
}

// muster #868: however many reads of a stopped default server are made, in turn
// or at once, no more than the cap are unfinished at any moment and every caller
// returns by its own deadline.
func TestUnansweredReadsAreCapped(t *testing.T) {
	var mu sync.Mutex
	cur, worst := 0, 0
	d := gateDriver(t, withExec(func(ctx context.Context, name string, args ...string) ([]byte, error) {
		mu.Lock()
		cur++
		if cur > worst {
			worst = cur
		}
		mu.Unlock()
		defer func() {
			mu.Lock()
			cur--
			mu.Unlock()
		}()
		// A stopped server: the client waits until the gate closes it.
		<-ctx.Done()
		return nil, ctx.Err()
	}))

	read := func(most time.Duration) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), most)
		defer cancel()
		begun := time.Now()
		_, err := d.readDefault(ctx, "tmux", "list-panes", "-a")
		if !isDefaultUnanswered(err) {
			t.Errorf("a read of a stopped server: %v", err)
		}
		if took := time.Since(begun); took > most+2*time.Second {
			t.Errorf("a read took %s with a limit of %s", took.Round(time.Millisecond), most)
		}
	}
	for i := 0; i < 20; i++ {
		read(20 * time.Millisecond) // in turn
	}
	var wg sync.WaitGroup
	for i := 0; i < 128; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			read(60 * time.Millisecond) // at once
		}()
	}
	wg.Wait()

	mu.Lock()
	top, left := worst, cur
	mu.Unlock()
	if top > defaultReadCap {
		t.Errorf("%d reads were unfinished at once, over the cap of %d", top, defaultReadCap)
	}
	if left > defaultReadCap {
		t.Errorf("%d reads are still unfinished, over the cap of %d", left, defaultReadCap)
	}
	if got := d.defaultReads.inflightCount(); got > defaultReadCap {
		t.Errorf("%d reads are in flight, over the cap of %d", got, defaultReadCap)
	}
}

// muster #868: a default server that answers slowly is not a stopped one. Every
// read of it gets its answer.
func TestSlowDefaultServerIsNotUnread(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	d := gateDriver(t, withExec(func(ctx context.Context, name string, args ...string) ([]byte, error) {
		select {
		case <-time.After(30 * time.Millisecond):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		mu.Lock()
		calls++
		mu.Unlock()
		return []byte("ok"), nil
	}))

	const n = 20
	var wg sync.WaitGroup
	outs := make([][]byte, n)
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			outs[i], errs[i] = d.readDefault(ctx, "tmux", "list-panes", "-a")
		}(i)
	}
	wg.Wait()
	for i := 0; i < n; i++ {
		if errs[i] != nil || string(outs[i]) != "ok" {
			t.Errorf("read %d of a slow but healthy server: %q %v", i, outs[i], errs[i])
		}
	}
	if got := d.defaultReads.inflightCount(); got != 0 {
		t.Errorf("%d reads are left in flight of a server that answered", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != n {
		t.Errorf("the server was read %d times, want %d", calls, n)
	}
}

// muster #868: once a caller has left, its read is held and the gate degrades;
// when that read finally answers, the answer is discarded and the gate reopens.
func TestLateAnswerReopensTheGate(t *testing.T) {
	var mu sync.Mutex
	now := time.Unix(1785760000, 0)
	calls := 0
	first := make(chan struct{})
	d := gateDriver(t,
		withClock(func() time.Time { mu.Lock(); defer mu.Unlock(); return now }),
		withExec(func(ctx context.Context, name string, args ...string) ([]byte, error) {
			mu.Lock()
			calls++
			n := calls
			mu.Unlock()
			if n == 1 {
				<-first // held until the caller has left
				return []byte("late"), nil
			}
			return []byte("ok"), nil
		}))

	// The caller leaves while the read is still in flight.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	_, err := d.readDefault(ctx, "tmux", "list-panes", "-a")
	cancel()
	if !isDefaultUnanswered(err) {
		t.Fatalf("a read whose caller left: %v", err)
	}

	// The abandoned read is old now: new reads refuse at once, starting no
	// client.
	mu.Lock()
	now = now.Add(2 * time.Second)
	mu.Unlock()
	ctx2, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
	_, err = d.readDefault(ctx2, "tmux", "list-panes", "-a")
	cancel2()
	if !isDefaultUnanswered(err) {
		t.Fatalf("an abandoned read did not degrade the gate: %v", err)
	}
	mu.Lock()
	got := calls
	mu.Unlock()
	if got != 1 {
		t.Fatalf("a degraded gate started a client: %d calls", got)
	}

	// The late answer arrives: it is discarded, and the next read asks afresh.
	close(first)
	if !cmdWaitFor(2*time.Second, func() bool { return d.defaultReads.inflightCount() == 0 }) {
		t.Fatal("the late read never left")
	}
	ctx3, cancel3 := context.WithTimeout(context.Background(), 2*time.Second)
	out, err := d.readDefault(ctx3, "tmux", "list-panes", "-a")
	cancel3()
	if err != nil || string(out) != "ok" {
		t.Fatalf("the gate did not reopen: %q %v", out, err)
	}
}

// muster #868: a caller that cancels does not take the gate with it. The next
// read is served.
func TestCancelledCallerDoesNotBlockReads(t *testing.T) {
	var mu sync.Mutex
	now := time.Unix(1785760000, 0)
	d := gateDriver(t,
		withClock(func() time.Time { mu.Lock(); defer mu.Unlock(); return now }),
		withExec(func(ctx context.Context, name string, args ...string) ([]byte, error) {
			select {
			case <-time.After(40 * time.Millisecond):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return []byte("ok"), nil
		}))

	gone, cancel := context.WithCancel(context.Background())
	answered := make(chan error, 1)
	go func() {
		_, err := d.readDefault(gone, "tmux", "list-panes", "-a")
		answered <- err
	}()
	time.Sleep(10 * time.Millisecond)
	cancel()
	if err := <-answered; !isDefaultUnanswered(err) {
		t.Fatalf("a cancelled call: %v", err)
	}

	ctx, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel2()
	out, err := d.readDefault(ctx, "tmux", "list-panes", "-a")
	if err != nil || string(out) != "ok" {
		t.Fatalf("a read after a cancelled one: %q %v", out, err)
	}
}

// nopListener is a net.Listener the socket-table test uses as the control: only
// its path is read.
type nopListener struct{ path string }

func (l nopListener) Accept() (net.Conn, error) { return nil, errors.New("nop") }
func (l nopListener) Close() error              { return nil }
func (l nopListener) Addr() net.Addr            { return &net.UnixAddr{Name: l.path, Net: "unix"} }

// socketTable stubs the kernel's unix-socket table: it shows the check's own
// control listener, and the paths given (muster #960).
func socketTable(bound ...string) Option {
	return func(d *Driver) {
		const control = "/c0ntrol-960"
		d.socketControl = func() (net.Listener, string, func(), error) {
			return nopListener{control}, control, nil, nil
		}
		text := control + "\n"
		for _, p := range bound {
			text += p + "\n"
		}
		d.socketTableRun = func(context.Context, string) ([]byte, error) { return []byte(text), nil }
	}
}

// withRefusalProven makes a refused server read as gone, so a fake's `no server
// running` is believed on every platform the tests run on.
func withRefusalProven() Option { return socketTable() }

// muster #868: a `no server running on <path>` refusal is believed only with
// evidence the server is gone. On macOS that evidence is the kernel's socket
// table no longer naming the path, and only when the same table shows a
// listener the check opened itself. On other platforms the refusal is believed.
func TestRefusalNeedsEvidence(t *testing.T) {
	const server = "/tmp/tmux-501/default"
	refusal := exitError(t, "no server running on "+server)

	// The table names $C where the check's own control listener is, and $S
	// where the server's path is. A $C-less table is one that cannot be trusted.
	rule := func(says string, fails bool) socketTableRunFunc {
		return func(ctx context.Context, control string) ([]byte, error) {
			if fails {
				return nil, errors.New("netstat: not found")
			}
			t := strings.ReplaceAll(says, "$C", control)
			return []byte(strings.ReplaceAll(t, "$S", server)), nil
		}
	}
	// The real control listener is a unix socket, whose path is capped near 104
	// bytes; a long TMPDIR would make binding it fail and hide this logic. Stand
	// in for it with a listener whose path the stub can name.
	const control = "/c0ntrol-868"

	cases := []struct {
		name     string
		goos     string
		says     string
		fails    bool
		wantGone bool
	}{
		{"macOS, the path is still bound", "darwin", "$C\n$S\n", false, false},
		{"macOS, the path is gone", "darwin", "$C\n", false, true},
		{"macOS, the control is missing", "darwin", "$S\n", false, false},
		{"macOS, the table cannot be read", "darwin", "", true, false},
		{"Linux, the refusal is believed", "linux", "", true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := New("testbox", WithServer("muster-x"), withGOOS(tc.goos))
			d.socketControl = func() (net.Listener, string, func(), error) {
				return nopListener{control}, control, nil, nil
			}
			d.socketTableRun = rule(tc.says, tc.fails)
			ctx := context.Background()
			if got := d.serverGone(ctx, server); got != tc.wantGone {
				t.Errorf("gone = %v, want %v", got, tc.wantGone)
			}
			_, err := d.judgeDefaultAnswer(ctx, defaultAnswer{err: refusal})
			if tc.wantGone {
				if err == nil || isDefaultUnanswered(err) {
					t.Errorf("a proven-gone refusal was not kept: %v", err)
				}
				return
			}
			if !isDefaultUnanswered(err) {
				t.Errorf("an unproven refusal was believed: %v", err)
			}
		})
	}
}

// muster #868: a read by name that the named server does not hold falls through
// to the default server (server.go). When that read does not answer, the session
// is unknown, not "no such session" -- the fallback site reports it unread.
func TestFallbackReportsUnread(t *testing.T) {
	m := newTwoServerMux(t)
	d := m.driver()
	t.Cleanup(d.StopDefaultReads)

	// The default server refuses with `no server running on <path>`, the
	// ambiguous refusal. On macOS it is believed gone only if the kernel's
	// socket table no longer shows the path; here the path is present, so the
	// refusal is unproven and the read is unread.
	d.goos = "darwin"
	d.socketControl = func() (net.Listener, string, func(), error) {
		return nopListener{"/c0ntrol-868"}, "/c0ntrol-868", nil, nil
	}
	d.socketTableRun = func(context.Context, string) ([]byte, error) {
		return []byte("/c0ntrol-868\n/tmp/tmux-501/default\n"), nil
	}
	m.say("no server running on /tmp/tmux-501/default")

	// A read by name: the named server has no such session, so the driver asks
	// the default server, whose refusal is not proven.
	_, err := d.run(context.Background(), d.bin, "list-panes", "-t", "=legacy", "-F", "#{session_name}")
	if !isDefaultUnread(err) {
		t.Fatalf("a read by name of a session on an unread server: %v", err)
	}
	if errors.Is(err, fleet.ErrNoSuchSession) {
		t.Errorf("an unread server's session reads as no such session: %v", err)
	}
}

// muster #884: a capture the default server gave no answer to is not logged as
// the multiplexer's own exit. The other causes keep their meaning.
func TestCaptureWithNoDefaultAnswerHasItsOwnCause(t *testing.T) {
	// A default-server pane: its qualified id is what routes the capture there.
	rows := []indexedPaneRow{{index: 0, paneRow: paneRow{paneID: defaultPanePrefix + "1"}}}
	cause := func(d *Driver) captureAttempt {
		_, att := d.captureChunk(withServerTag(context.Background(), tagDefault), rows, "mark-", 1)
		return att
	}

	t.Run("the read gate refused it", func(t *testing.T) {
		m := newTwoServerMux(t)
		d := m.driver()
		t.Cleanup(d.StopDefaultReads)
		d.defaultReads.init()
		st, ok := d.defaultReads.add()
		if !ok {
			t.Fatal("the gate took no read")
		}
		d.defaultReads.markAbandoned(st, d.now().Add(-time.Minute))
		t.Cleanup(func() { d.defaultReads.remove(st) })
		calls := len(m.def.calls)

		att := cause(d)
		if att.cause != captureDefaultUnanswered || !isDefaultUnanswered(att.err) {
			t.Errorf("cause %q with error %v, want %q", att.cause, att.err, captureDefaultUnanswered)
		}
		if len(m.def.calls) != calls {
			t.Errorf("a refused read started a client: %v", m.def.calls[calls:])
		}
	})

	answers := []struct {
		name string
		err  error
		want string
	}{
		{"the default server was not read", &defaultUnreadError{errDefaultNotReadAgain}, captureDefaultUnanswered},
		{"the multiplexer exited", exitError(t, brokenServerAnswer), captureMultiplexerExit},
		{"a clean exit with nothing", nil, captureNoOutput},
	}
	for _, tc := range answers {
		t.Run(tc.name, func(t *testing.T) {
			d := gateDriver(t, withExec(func(context.Context, string, ...string) ([]byte, error) {
				return nil, tc.err
			}))
			if att := cause(d); att.cause != tc.want {
				t.Errorf("cause %q with error %v, want %q", att.cause, att.err, tc.want)
			}
		})
	}
}
