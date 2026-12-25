package tmux

import (
	"context"
	"errors"
	"os/exec"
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
	m.mu.Lock()
	says, hangs := m.defSays, m.defHangs
	m.mu.Unlock()
	if len(args) > 0 && (args[0] == "list-panes" || args[0] == "list-sessions") {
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
		withClock(func() time.Time { return time.Unix(1785760000, 0) }),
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
		if len(closed) > 0 && sawSource {
			break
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
