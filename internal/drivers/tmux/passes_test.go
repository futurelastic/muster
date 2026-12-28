package tmux

// What one listing pass reads, and who it is counted for (muster #730, #727,
// #729).

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/service"
	"github.com/futurelastic/muster/internal/state"
	"github.com/futurelastic/muster/internal/telemetry"
)

// batchedCaptures counts the invocations that are a pass's own batched capture:
// they open with a pane's marker. A verb's capture of one pane it already holds
// opens with capture-pane and is not one.
func batchedCaptures(calls [][]string) int {
	n := 0
	for _, args := range calls {
		if len(args) > 0 && args[0] == "display-message" && slices.Contains(args, "capture-pane") {
			n++
		}
	}
	return n
}

func listings(calls [][]string) int {
	n := 0
	for _, args := range calls {
		if len(args) > 0 && args[0] == "list-panes" {
			n++
		}
	}
	return n
}

type passFigures struct{ passes, panes int64 }

// passesOf reads the registry back: per reason, and the total they must add up to.
func passesOf(t *testing.T, r *telemetry.Registry) (byReason map[string]passFigures, total passFigures) {
	t.Helper()
	byReason = map[string]passFigures{}
	for _, row := range r.Snapshot().Rows {
		if row.Name != loopPass && row.Name != loopPassReason {
			continue
		}
		if row.Hour.Panes == nil {
			t.Fatalf("row %s/%s carries no pane count", row.Name, row.Principal)
		}
		f := passFigures{passes: row.Hour.Count, panes: *row.Hour.Panes}
		if row.Name == loopPass {
			total = f
		} else {
			byReason[row.Principal] = f
		}
	}
	return byReason, total
}

func assertReasonsAddUp(t *testing.T, byReason map[string]passFigures, total passFigures) {
	t.Helper()
	var sum passFigures
	for _, f := range byReason {
		sum.passes += f.passes
		sum.panes += f.panes
	}
	if sum != total {
		t.Errorf("the reasons add up to %+v, the total says %+v (by reason: %+v)", sum, total, byReason)
	}
}

func countedDriver(f *fakeMux, reg *telemetry.Registry, opts ...Option) *Driver {
	return New("testbox", append([]Option{
		withExec(f.exec),
		withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return time.Unix(1785760000, 0) }),
		withMetrics(reg),
	}, opts...)...)
}

// #730: a list, a state read and a stream pass are each found under their own
// reason, with the panes they captured.
func TestPassesAreCountedByReason(t *testing.T) {
	reg := telemetry.New()
	ctls := &ctlRegistry{}
	d := countedDriver(twoSessions(), reg, withCtlDialer(ctls.dial))
	ctx := context.Background()

	if _, err := d.List(ctx, testCaller, driver.ListFilter{}); err != nil {
		t.Fatalf("List: %v", err)
	}
	if _, err := d.State(ctx, testCaller, fleet.SessionRef{Machine: "testbox", ID: "beta"}); err != nil {
		t.Fatalf("State: %v", err)
	}
	byReason, total := passesOf(t, reg)
	want := map[string]passFigures{"list": {1, 2}, "state": {1, 1}}
	if !reflect.DeepEqual(byReason, want) {
		t.Errorf("after a list and a state read: %+v, want %+v", byReason, want)
	}
	assertReasonsAddUp(t, byReason, total)

	stream, err := d.Subscribe(ctx, testCaller, driver.SubscribeFilter{})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	if err := stream.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	byReason, total = passesOf(t, reg)
	// The rows-only look for something to attach to, and the seed listing.
	if got := byReason["stream"]; got.passes < 2 || got.panes != 2 {
		t.Errorf("stream = %+v, want at least 2 passes and 2 panes", got)
	}
	if byReason["list"] != want["list"] || byReason["state"] != want["state"] {
		t.Errorf("the stream's passes were counted as someone else's: %+v", byReason)
	}
	assertReasonsAddUp(t, byReason, total)
}

// The outermost caller names the pass: a state read made for the hold loop, or
// for a send, is that caller's.
func TestTheOutermostCallerNamesThePass(t *testing.T) {
	ref := fleet.SessionRef{Machine: "testbox", ID: "alpha💬"}

	reg := telemetry.New()
	d := countedDriver(twoSessions(), reg)
	ctx := driver.WithPassReason(context.Background(), driver.PassHold)
	if _, err := d.State(ctx, testCaller, ref); err != nil {
		t.Fatalf("State: %v", err)
	}
	byReason, _ := passesOf(t, reg)
	if len(byReason) != 1 || byReason["hold"].passes != 1 {
		t.Errorf("a state read by the hold loop was counted as %+v", byReason)
	}

	reg = telemetry.New()
	d = countedDriver(twoSessions(), reg)
	if _, err := d.Send(context.Background(), testCaller, ref, "hello", driver.SendOptions{Submit: true}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	byReason, total := passesOf(t, reg)
	if len(byReason) != 1 || byReason["send"].passes == 0 {
		t.Errorf("a send's passes were counted as %+v, want all under send", byReason)
	}
	assertReasonsAddUp(t, byReason, total)
}

// A reason outside the closed set is counted, under other.
func TestAnUnknownPassReasonIsOther(t *testing.T) {
	ctx := driver.WithPassReason(context.Background(), driver.PassReason("made-up"))
	if got := driver.PassReasonOf(ctx, driver.PassList); got != driver.PassOther {
		t.Errorf("PassReasonOf = %q, want %q", got, driver.PassOther)
	}
}

// #727: every caller that only needs the rows lists them and captures nothing.
func TestRowsOnlyCallersRunNoCapture(t *testing.T) {
	ref := fleet.SessionRef{Machine: "testbox", ID: "alpha💬"}
	cases := map[string]struct {
		call func(ctx context.Context, d *Driver)
		// captured is how many batched captures the call is entitled to, for a
		// listing of its own that does read screens.
		captured int
	}{
		"process identity":  {call: func(ctx context.Context, d *Driver) { _, _ = d.ResolveProcessIdentity(ctx, ref) }},
		"identity coverage": {call: func(ctx context.Context, d *Driver) { _, _, _ = d.ProcessIdentityCoverage(ctx) }},
		"create replay":     {call: func(ctx context.Context, d *Driver) { _, _ = d.sessionLive(ctx, ref.ID) }},
		"interrupted create": {call: func(ctx context.Context, d *Driver) {
			_, _ = d.lookForStarted(ctx, idemRecord{Name: "nobody"})
		}},
		"lane pass":         {call: func(ctx context.Context, d *Driver) { _, _ = (&moduleHost{d: d}).paneRows(ctx) }},
		"lane transcript":   {call: func(ctx context.Context, d *Driver) { _, _ = d.laneTranscript(ctx, ref) }},
		"working directory": {call: func(ctx context.Context, d *Driver) { _, _, _ = d.sessionCwd(ctx, ref.ID) }},
		"ended check":       {call: func(ctx context.Context, d *Driver) { _, _ = d.endedReceipt(ctx, ref) }},
		"stranded text":     {call: func(ctx context.Context, d *Driver) { _, _ = d.provenStrandedText(ctx, ref) }},
		"conversation record": {call: func(ctx context.Context, d *Driver) {
			_, _, _ = d.sessionRecordSource(ctx, testCaller, ref)
		}},
		"interrupt":    {call: func(ctx context.Context, d *Driver) { _, _ = d.Interrupt(ctx, testCaller, ref) }},
		"close":        {call: func(ctx context.Context, d *Driver) { _, _ = d.Close(ctx, testCaller, ref) }},
		"rename":       {call: func(ctx context.Context, d *Driver) { _, _ = d.Rename(ctx, testCaller, ref, "gamma") }},
		"compat probe": {call: func(ctx context.Context, d *Driver) { _, _ = (&compatWorld{d: d}).paneOf(ctx, ref) }},
		"stream reattach": {call: func(ctx context.Context, d *Driver) {
			_, _ = (&eventStream{d: d}).reattachLifecycle(ctx)
		}},
		// The reconcile's listing classifies; its second read, for start times,
		// does not.
		"reconcile": {call: func(ctx context.Context, d *Driver) { _, _ = d.Reconcile(ctx) }, captured: 1},
		// The stream's first look is rows only; its seed listing classifies.
		"stream subscribe": {call: func(ctx context.Context, d *Driver) {
			if s, err := d.Subscribe(ctx, testCaller, driver.SubscribeFilter{}); err == nil {
				_ = s.Close()
			}
		}, captured: 1},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := twoSessions()
			ctls := &ctlRegistry{}
			d := countedDriver(f, telemetry.New(), withCtlDialer(ctls.dial),
				withPSExec(func(context.Context, string, ...string) ([]byte, error) {
					return []byte("Thu Jul 30 12:00:00 2026\n"), nil
				}))
			c.call(context.Background(), d)
			calls := f.callsSnapshot()
			if listings(calls) == 0 {
				t.Fatal("the caller listed nothing, so this proves nothing")
			}
			if got := batchedCaptures(calls); got != c.captured {
				t.Errorf("%d batched capture(s), want %d: %v", got, c.captured, calls)
			}
		})
	}
}

// The title sync lists for the rows and then delivers, which reads screens of
// its own: the check is on its first listing.
func TestTitleSyncFirstListingRunsNoCapture(t *testing.T) {
	f := twoSessions()
	d := countedDriver(f, telemetry.New())
	_ = d.SyncTitle(context.Background(), testCaller, fleet.SessionRef{Machine: "testbox", ID: "alpha💬"})
	calls := f.callsSnapshot()
	if len(calls) < 2 || calls[0][0] != "list-panes" {
		t.Fatalf("expected a listing first, got %v", calls)
	}
	if batchedCaptures(calls[1:2]) != 0 {
		t.Errorf("the title sync's own listing captured screens: %v", calls[1])
	}
}

// threeSessions is alpha💬 and beta plus a third idle one.
func threeSessions() *fakeMux {
	f := twoSessions()
	f.sessions = append(f.sessions, fakeSession{name: "gamma", paneID: "%3", cwd: "/work/gamma", pid: 300, created: 1785600002, title: "2_1_220"})
	f.captures["%3"] = idleFixtureFor("gamma")
	return f
}

// #729: reading one session captures its pane only, through List and through
// State; an unfiltered listing reads them all.
func TestReadingOneSessionCapturesOnlyItsPane(t *testing.T) {
	ref := fleet.SessionRef{Machine: "testbox", ID: "beta"}
	reads := map[string]func(d *Driver) error{
		"list by id": func(d *Driver) error {
			col, err := d.List(context.Background(), testCaller, driver.ListFilter{ID: ref.ID})
			if err == nil {
				if items := col.Items(); len(items) != 1 || items[0].ID != ref.ID || items[0].State.ScreenDigest == "" {
					t.Errorf("list by id answered %+v, want beta with its screen read", items)
				}
				if !col.Complete() {
					t.Errorf("a pane nobody asked for made the source incomplete: %+v", col.Sources())
				}
			}
			return err
		},
		"state": func(d *Driver) error {
			st, err := d.State(context.Background(), testCaller, ref)
			if err == nil && st.ScreenDigest == "" {
				t.Errorf("state = %+v, want beta's screen read", st)
			}
			return err
		},
	}
	for name, read := range reads {
		t.Run(name, func(t *testing.T) {
			f := threeSessions()
			d := countedDriver(f, telemetry.New())
			if err := read(d); err != nil {
				t.Fatalf("read: %v", err)
			}
			if got := panesRead(f.callsSnapshot()); !slices.Equal(got, []string{"%2"}) {
				t.Errorf("read panes %v, want only %%2", got)
			}
		})
	}

	f := threeSessions()
	d := countedDriver(f, telemetry.New())
	if _, err := d.List(context.Background(), testCaller, driver.ListFilter{}); err != nil {
		t.Fatalf("List: %v", err)
	}
	if got := panesRead(f.callsSnapshot()); !slices.Equal(got, []string{"%1", "%2", "%3"}) {
		t.Errorf("an unfiltered listing read %v, want all three", got)
	}
}

// narrowedRun lists a fleet, lets alpha start working, and lists again much
// later. With narrowed, reads of beta alone are made in between, after alpha's
// screen has moved on. It returns what the driver remembers of alpha after them
// and what the last listing says.
func narrowedRun(t *testing.T, narrowed bool) (observation, fleet.Session) {
	t.Helper()
	f := threeSessions()
	f.captures["%1"] = fixtureWorking
	now := time.Unix(1785760000, 0)
	d := New("testbox", withExec(f.exec), withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return now }), WithStallAfter(time.Minute))
	ctx := context.Background()
	list := func(filter driver.ListFilter) fleet.Collection[fleet.Session] {
		col, err := d.List(ctx, testCaller, filter)
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		return col
	}
	list(driver.ListFilter{})
	before := d.observed["alpha💬"]

	// alpha's screen changes, and nobody asks about it until much later.
	now = now.Add(10 * time.Minute)
	if narrowed {
		f.setCapture("%1", idleFixtureFor("alpha moved on"))
		list(driver.ListFilter{ID: "beta"})
		if _, err := d.State(ctx, testCaller, fleet.SessionRef{Machine: "testbox", ID: "beta"}); err != nil {
			t.Fatalf("State: %v", err)
		}
		if got := d.observed["alpha💬"]; !reflect.DeepEqual(got, before) {
			t.Errorf("reads of beta changed what is remembered of alpha:\n got %+v\nwant %+v", got, before)
		}
		f.setCapture("%1", fixtureWorking)
	}
	after := d.observed["alpha💬"]
	for _, s := range list(driver.ListFilter{}).Items() {
		if s.ID == "alpha💬" {
			return after, s
		}
	}
	t.Fatal("alpha is missing from the last listing")
	return observation{}, fleet.Session{}
}

// #729: after a one-session read, another session's status, since and stall
// verdict are what they would have been without it.
func TestNarrowedReadLeavesOtherSessionsAlone(t *testing.T) {
	wantObs, want := narrowedRun(t, false)
	gotObs, got := narrowedRun(t, true)

	if want.State.Status != fleet.StatusWorking || want.State.Stalled == nil {
		t.Fatalf("setup: the control run should read alpha working and stalled, got %+v", want.State)
	}
	if !reflect.DeepEqual(gotObs, wantObs) {
		t.Errorf("observation memory:\n got %+v\nwant %+v", gotObs, wantObs)
	}
	if got.State.Status != want.State.Status {
		t.Errorf("status = %q, want %q", got.State.Status, want.State.Status)
	}
	if !got.State.Since.Equal(*want.State.Since) {
		t.Errorf("since = %v, want %v", got.State.Since, want.State.Since)
	}
	if !reflect.DeepEqual(got.State.Stalled, want.State.Stalled) {
		t.Errorf("stall verdict = %+v, want %+v", got.State.Stalled, want.State.Stalled)
	}
}

// #729: a dead session nobody asked about is not reaped by a one-session read,
// so the next full listing still captures its exit screen.
func TestNarrowedReadLeavesADeadSessionItsExitCapture(t *testing.T) {
	f := threeSessions()
	f.sessions[0].dead, f.sessions[0].deadStatus, f.sessions[0].managed = true, 7, true
	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	d := countedDriver(f, telemetry.New(), WithState(st))
	ctx := context.Background()

	if _, err := d.List(ctx, testCaller, driver.ListFilter{ID: "beta"}); err != nil {
		t.Fatalf("List: %v", err)
	}
	if _, err := d.State(ctx, testCaller, fleet.SessionRef{Machine: "testbox", ID: "beta"}); err != nil {
		t.Fatalf("State: %v", err)
	}
	if exits := d.DrainExits(); len(exits) != 0 {
		t.Fatalf("a read of beta reaped %+v", exits)
	}
	for _, call := range f.callsSnapshot() {
		if call[0] == "kill-session" {
			t.Fatalf("a read of beta killed a session: %v", call)
		}
	}

	if _, err := d.List(ctx, testCaller, driver.ListFilter{}); err != nil {
		t.Fatalf("List: %v", err)
	}
	exits := d.DrainExits()
	if len(exits) != 1 || exits[0].ID != "alpha💬" || exits[0].Exit.Status != 7 || exits[0].Exit.ScreenPath == "" {
		t.Errorf("the full listing's exits = %+v, want alpha's with its screen", exits)
	}
}

// #769: with another session dead beside the one asked about, a one-session read
// reaps the one it was asked about and leaves the other for a full listing.
func TestNarrowedReadReapsOnlyTheDeadSessionItAskedAbout(t *testing.T) {
	f := threeSessions()
	for i, status := range []int{7, 9} { // alpha💬 and beta
		f.sessions[i].dead, f.sessions[i].deadStatus, f.sessions[i].managed = true, status, true
	}
	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	d := countedDriver(f, telemetry.New(), WithState(st))
	ctx := context.Background()

	if _, err := d.List(ctx, testCaller, driver.ListFilter{ID: "beta"}); err != nil {
		t.Fatalf("List: %v", err)
	}
	exits := d.DrainExits()
	if len(exits) != 1 || exits[0].ID != "beta" || exits[0].Exit.ScreenPath == "" {
		t.Fatalf("a read of beta reaped %+v, want beta alone, with its screen", exits)
	}
	// The multiplexer no longer lists what was killed; the fake has to be told.
	f.sessions = slices.DeleteFunc(f.sessions, func(s fakeSession) bool { return s.name == "beta" })

	if _, err := d.List(ctx, testCaller, driver.ListFilter{}); err != nil {
		t.Fatalf("List: %v", err)
	}
	exits = d.DrainExits()
	if len(exits) != 1 || exits[0].ID != "alpha💬" || exits[0].Exit.Status != 7 || exits[0].Exit.ScreenPath == "" {
		t.Errorf("the full listing's exits = %+v, want alpha's with its screen", exits)
	}
}

// #729: with capture reuse on, a one-session read keeps the other panes' cached
// screens, so the next full listing does not read them again.
func TestNarrowedReadKeepsTheOtherCachedScreens(t *testing.T) {
	r := newReuseRig(t, idleAndBusy(), WithCaptureReuse(testIdleAfter, testMaxAge))
	r.list()
	r.advance(time.Second)

	col, err := r.d.List(context.Background(), testCaller, driver.ListFilter{ID: "busy"})
	if err != nil || len(col.Items()) != 1 {
		t.Fatalf("List by id: %v %v", col.Items(), err)
	}
	r.seen = len(r.f.callsSnapshot())
	r.advance(time.Second)
	if _, read := r.list(); !slices.Equal(read, []string{"%2"}) {
		t.Errorf("the full listing after a one-session read read %v, want only the busy pane", read)
	}
}

// #767: a call that acts on one session captures that session's pane only, on
// every pass it makes, the repeated ones included.
func TestActingOnOneSessionCapturesOnlyItsPane(t *testing.T) {
	ref := fleet.SessionRef{Machine: "testbox", ID: "beta"}
	ctx := context.Background()
	var keyDigest string
	cases := map[string]struct {
		// screen is what beta shows; repaint lets a key redraw it.
		screen  string
		repaint bool
		// prepare runs before the calls are counted.
		prepare func(t *testing.T, d *Driver)
		act     func(t *testing.T, d *Driver)
		// passes is the least number of screen passes the call must make for
		// the count to prove anything.
		passes int
		// closesAfter, when set, holds the clock still until that many passes
		// were made and then lets every confirmation window close.
		closesAfter int
	}{
		"delivering input": {screen: idleFixtureFor("beta"), passes: 1,
			act: func(t *testing.T, d *Driver) {
				if _, err := d.Send(ctx, testCaller, ref, "hello", driver.SendOptions{Submit: true}); err != nil {
					t.Fatalf("Send: %v", err)
				}
			}},
		"create readiness poll": {screen: idleFixtureFor("beta"), passes: 2,
			act: func(t *testing.T, d *Driver) {
				for range 2 {
					if r := d.promptReadiness(ctx, ref.ID); !r.ready {
						t.Fatalf("promptReadiness = %+v, want ready", r)
					}
				}
			}},
		"stalled check": {screen: fixtureWorking, passes: 1,
			// A state read remembers the working screen; backdating it makes the
			// session look stalled.
			prepare: func(t *testing.T, d *Driver) {
				digestOf(t, d, ref.ID)
				o := d.observed[ref.ID]
				o.digestSince = o.digestSince.Add(-time.Hour)
				o.statusSince = o.statusSince.Add(-time.Hour)
				d.observed[ref.ID] = o
			},
			act: func(t *testing.T, d *Driver) {
				if _, stalled := d.stalledOnSend(ctx, ref); !stalled {
					t.Fatal("stalledOnSend did not find beta stalled")
				}
			}},
		"module write refusal": {screen: idleFixtureFor("beta"), passes: 1,
			act: func(t *testing.T, d *Driver) {
				if r, err := d.laneWriteRefusal(ctx, ref, nil); r != nil || err != nil {
					t.Fatalf("laneWriteRefusal = %+v, %v, want none", r, err)
				}
			}},
		// The dialog does not redraw, so the confirmation loop reads again and
		// again until its window closes.
		"raw key": {screen: fixtureOpaqueDialog, passes: 4, closesAfter: 4,
			prepare: func(t *testing.T, d *Driver) { keyDigest = digestOf(t, d, ref.ID) },
			act: func(t *testing.T, d *Driver) {
				if _, err := d.Keys(ctx, testCaller, ref, fleet.KeyDown, keyDigest); err != nil {
					t.Fatalf("Keys: %v", err)
				}
			}},
		"dialog answer": {screen: fixturePermissionDialog, repaint: true, passes: 1, closesAfter: 1,
			act: func(t *testing.T, d *Driver) {
				p := parsePrompt(newScreen(fixturePermissionDialog))
				if p == nil {
					t.Fatal("setup: fixture is not a prompt")
				}
				got, err := d.Respond(ctx, testCaller, ref, fleet.Response{Choice: 3, Nonce: p.Nonce})
				if err != nil || got.Outcome == fleet.OutcomeRefused {
					t.Fatalf("Respond = %+v, %v", got, err)
				}
			}},
		// The read that fetches the digest is one pass, the discard another.
		"discard": {screen: fixtureUnsent, passes: 2,
			act: func(t *testing.T, d *Driver) {
				read, err := d.Composer(ctx, testCaller, ref)
				if err != nil {
					t.Fatalf("Composer: %v", err)
				}
				if _, err := d.Discard(ctx, testCaller, ref, read.ComposerDigest, driver.DiscardOptions{}); err != nil {
					t.Fatalf("Discard: %v", err)
				}
			}},
		"composer read": {screen: fixtureUnsent, passes: 1,
			act: func(t *testing.T, d *Driver) {
				read, err := d.Composer(ctx, testCaller, ref)
				if err != nil || read.ComposerDigest == "" {
					t.Fatalf("Composer = %+v, %v", read, err)
				}
			}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := threeSessions()
			f.captures["%2"] = c.screen
			f.keyRepaint = map[string]bool{"%2": c.repaint}
			// Time moves on every look at the clock, so a confirmation window
			// closes without the test waiting it out in full. It starts at
			// the real time: a call's deadline is counted from this clock, and
			// one in the past would cut every confirmation loop short.
			var mu sync.Mutex
			now := time.Now()
			before := 0
			d := New("testbox", withExec(f.exec), withNonce(func() string { return testNonce }),
				withClock(func() time.Time {
					mu.Lock()
					defer mu.Unlock()
					switch {
					case c.closesAfter == 0:
						now = now.Add(100 * time.Millisecond)
					case batchedCaptures(f.callsSnapshot()[before:]) >= c.closesAfter:
						now = now.Add(time.Hour)
					}
					return now
				}), WithStallAfter(time.Minute))
			if c.prepare != nil {
				c.prepare(t, d)
			}
			mu.Lock()
			before = len(f.callsSnapshot())
			mu.Unlock()
			c.act(t, d)

			passes := 0
			for _, call := range f.callsSnapshot()[before:] {
				read := panesRead([][]string{call})
				if batchedCaptures([][]string{call}) == 1 {
					passes++
					if !slices.Equal(read, []string{"%2"}) {
						t.Errorf("a pass read panes %v, want only %%2", read)
					}
				}
				for _, pane := range read {
					if pane != "%2" {
						t.Errorf("read pane %s, which is not the session's: %v", pane, call)
					}
				}
			}
			if passes < c.passes {
				t.Errorf("%d screen pass(es), want at least %d", passes, c.passes)
			}
		})
	}
}

// shippedIdleAfter is the idle bound the service starts with (cmd/muster,
// defaultCaptureIdleAfter).
const shippedIdleAfter = 2 * time.Second

// workingNoLink is the working screen without its remote-control footer: with it
// the link reads as still coming up, and the stream follows such a session up with
// reads of its own.
var workingNoLink = strings.Replace(fixtureWorking, "/rc", "", 1)

// mixedFleet is n sessions of which the first three are printing in the second of
// the driver's clock and the rest printed ten seconds ago: quiet, and well inside
// the two minutes that used to have them read on every pass.
func mixedFleet(n int) *fakeMux {
	at := int64(1785760000)
	f := &fakeMux{captures: map[string]string{}}
	for i := 1; i <= n; i++ {
		name := "s" + intToStr(i)
		id := "%" + intToStr(i)
		s := fakeSession{name: name, paneID: id, cwd: "/work/" + name, pid: 100 + i,
			created: at - 160000, title: "2_1_220", activity: at - 10}
		screen := idleFixtureFor(name)
		if i <= 3 {
			s.activity, screen = at, workingNoLink
		}
		f.sessions = append(f.sessions, s)
		f.captures[id] = screen
	}
	return f
}

// #877: what the event stream reads follows the sessions whose screen changed —
// not how many sessions the machine holds, and not how many are listening. Both
// are counted here, through the service and its one subscription to the driver.
func TestStreamReadsFollowChangedScreensNotSessionsOrSubscribers(t *testing.T) {
	for _, tc := range []struct{ sessions, subscribers int }{{45, 1}, {45, 5}, {60, 1}, {60, 5}} {
		t.Run(fmt.Sprintf("%d sessions, %d subscribers", tc.sessions, tc.subscribers), func(t *testing.T) {
			f, reg, ctls := mixedFleet(tc.sessions), telemetry.New(), &ctlRegistry{}
			d := countedDriver(f, reg, withCtlDialer(ctls.dial), WithCaptureReuse(shippedIdleAfter, time.Hour))
			svc := service.New("testbox")
			defer svc.Close()
			if err := svc.RegisterLocalDriver("claude-code-tmux", d); err != nil {
				t.Fatalf("RegisterLocalDriver: %v", err)
			}
			for range tc.subscribers {
				events, _, _, cancel := svc.Events(context.Background(), service.ScopeLocal, driver.SubscribeFilter{}, 0, "")
				defer cancel()
				go func() {
					for range events {
					}
				}()
			}
			stream := func() passFigures {
				byReason, _ := passesOf(t, reg)
				return byReason["stream"]
			}
			// The subscription is up once the seed listing has read the whole fleet
			// and every client it opens is there.
			waitFor(t, "the subscription", func() bool {
				return stream().panes >= int64(tc.sessions) && ctls.count() > maxContentClients
			})

			// pass fires one notification and returns what the pass after it cost.
			pass := func() passFigures {
				before := stream()
				fire(ctls.at(1), "output")
				waitFor(t, "a stream pass", func() bool { return stream().passes > before.passes })
				time.Sleep(3 * coalesceWindow) // a second pass, if one notification bought two
				after := stream()
				return passFigures{after.passes - before.passes, after.panes - before.panes}
			}
			pass() // the first after the seed
			if got := pass(); got != (passFigures{1, 3}) {
				t.Errorf("a pass cost %+v, want one pass reading the 3 printing sessions", got)
			}

			f.mu.Lock()
			f.sessions[9].activity = 1785760000
			f.captures["%10"] = fixtureUnsent
			f.mu.Unlock()
			if got := pass(); got != (passFigures{1, 4}) {
				t.Errorf("after one more screen changed a pass cost %+v, want one pass reading 4", got)
			}
			if ctls.count() > maxContentClients+1 {
				t.Errorf("more than one subscription to the driver: %d subscribers opened more than %d clients",
					tc.subscribers, maxContentClients+1)
			}
		})
	}
}

// #877: a session that had been quiet for seconds is served from its last capture,
// and what happens to it is still reported by the next pass: a prompt that opens,
// a turn that ends, a session that dies.
func TestStreamReportsAQuietSessionsEventsOnTheNextPass(t *testing.T) {
	base := time.Unix(1785760000, 0)
	var mu sync.Mutex
	now := base
	advance := func() int64 {
		mu.Lock()
		defer mu.Unlock()
		now = now.Add(time.Second)
		return now.Unix()
	}
	f := mixedFleet(7)
	f.captures["%5"] = workingNoLink // a turn that will end
	ctls := &ctlRegistry{}
	reg := telemetry.New()
	d := countedDriver(f, reg, withCtlDialer(ctls.dial), WithCaptureReuse(shippedIdleAfter, time.Hour),
		withClock(func() time.Time { mu.Lock(); defer mu.Unlock(); return now }), liveDeadline())
	s, err := d.Subscribe(context.Background(), testCaller, driver.SubscribeFilter{})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer s.Close()

	// next waits for the event about one session, past those about the others.
	next := func(id string, kind fleet.EventKind, status fleet.Status) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
			ev, ok := nextWithin(t, s, time.Second)
			if !ok {
				continue
			}
			if p, ok := ev.Payload.(fleet.SessionStatePayload); ok && ev.Kind == kind &&
				p.Ref.ID == id && p.State.Status == status {
				return
			}
		}
		t.Fatalf("no %s event reading %s for %s", kind, status, id)
	}
	change := func(session string, edit func(*fakeSession, int64), pane, screen string) {
		at := advance()
		f.mu.Lock()
		for i := range f.sessions {
			if f.sessions[i].name == session {
				edit(&f.sessions[i], at)
			}
		}
		if screen != "" {
			f.captures[pane] = screen
		}
		f.mu.Unlock()
		fire(ctls.contentFor(session), "output")
	}
	printed := func(s *fakeSession, at int64) { s.activity = at }

	change("s4", printed, "%4", fixturePermissionDialog)
	next("s4", fleet.EventSessionState, fleet.StatusWaitingInput)

	change("s5", printed, "%5", idleFixtureFor("done"))
	next("s5", fleet.EventSessionState, fleet.StatusIdle)

	// The process ends and prints nothing: the listing's dead flag is all there is.
	change("s6", func(s *fakeSession, _ int64) { s.dead = true }, "%6", "")
	next("s6", fleet.EventSessionState, fleet.StatusDead)

	if byReason, _ := passesOf(t, reg); byReason["stream"].panes >= byReason["stream"].passes*7 {
		t.Errorf("every pass read every pane (%+v): nothing was served from a capture, so this proved nothing",
			byReason["stream"])
	}
}
