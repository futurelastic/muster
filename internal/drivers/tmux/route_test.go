package tmux

import (
	"context"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// #184: route auto | terminal on the driver's Send. What is pinned here is the
// driver's half of the contract — what it decides about the SESSION once the
// service has settled who is sending. The service's half is in
// internal/service.

func routeOpts(route fleet.Route) driver.SendOptions {
	return driver.SendOptions{Submit: true, Route: route}
}

// alphaRef is the session every route test sends to.
var alphaRef = fleet.SessionRef{Machine: "testbox", ID: "alpha💬"}

// newRoutedDriver builds a driver over twoSessions and returns the fake
// multiplexer so a test can see what reached the pane.
func newRoutedDriver(t *testing.T, extra ...Option) (*Driver, *fakeMux) {
	t.Helper()
	f := twoSessions()
	ps := &fakePS{}
	ps.set(100, time.Now())
	ps.set(200, time.Now())
	return newPaneTestDriver(f, ps, extra...), f
}

// paneTouched reports whether anything was delivered to a pane: a paste, or the
// buffer load that precedes one.
func paneTouched(f *fakeMux) bool {
	for _, c := range f.callsSnapshot() {
		if len(c) > 0 && (c[0] == "paste-buffer" || c[0] == "load-buffer") {
			return true
		}
	}
	return false
}

// pasteLogLen is how many payloads reached a pane.
func (f *fakeMux) pasteLogLen() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.pasteLog)
}

// A route value this driver does not accept is refused naming no path, with
// nothing written. The route "inbox" was removed (#600), so it is such a value
// like any other.
func TestSend_InvalidRouteRefusedNamingNoPath(t *testing.T) {
	for _, route := range []fleet.Route{"carrier-pigeon", "inbox"} {
		t.Run(string(route), func(t *testing.T) {
			d, f := newRoutedDriver(t)
			got, err := d.Send(context.Background(), testCaller, alphaRef, "hello", routeOpts(route))
			if err != nil {
				t.Fatal(err)
			}
			if got.Outcome != fleet.OutcomeRefused {
				t.Fatalf("outcome = %q, want refused", got.Outcome)
			}
			if got.Delivery != nil {
				t.Errorf("delivery = %+v; a refusal made before any path was chosen names none", got.Delivery)
			}
			if !strings.Contains(got.Reason, "is not one this driver accepts") {
				t.Errorf("reason = %q, want the unknown-route refusal", got.Reason)
			}
			if paneTouched(f) {
				t.Error("an unrecognised route touched the pane")
			}
		})
	}
}

// A forced terminal route from a human relay arrives unlabelled, as the user's
// own words.
func TestSend_RouteTerminalFromAHumanRelayIsUnlabelled(t *testing.T) {
	d, f := newRoutedDriver(t)

	got, err := d.Send(context.Background(), testCaller, alphaRef, "a person's message",
		driver.SendOptions{Submit: true, Route: fleet.RouteTerminal, HumanRelay: true})
	if err != nil {
		t.Fatal(err)
	}
	if got.Outcome != fleet.OutcomeQueued || got.RouteOf() != fleet.RouteTerminal {
		t.Fatalf("got %+v, want a queued terminal delivery", got)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.pasteLog) != 1 || strings.HasPrefix(f.pasteLog[0], panePrefix) {
		t.Errorf("pasteLog = %q, want one unlabelled paste — a human relay arrives as the user", f.pasteLog)
	}
}

// #257: auto goes to the session's live lane or the terminal (no live lane
// here), and the retired route.auto_fallback counter never appears.
func TestSend_AutoReachesTheTerminalWhenThereIsNoLane(t *testing.T) {
	d, f := newRoutedDriver(t)

	for _, opts := range []driver.SendOptions{routeOpts(fleet.RouteAuto), func() driver.SendOptions {
		o := routeOpts(fleet.RouteAuto)
		o.HumanRelay = true
		return o
	}()} {
		got, err := d.Send(context.Background(), testCaller, alphaRef, "hello", opts)
		if err != nil {
			t.Fatal(err)
		}
		if got.Outcome != fleet.OutcomeQueued || got.RouteOf() != fleet.RouteTerminal {
			t.Fatalf("got %+v, want queued via the terminal", got)
		}
	}
	if !paneTouched(f) {
		t.Error("auto did not reach the pane")
	}
	c := d.Counters()
	if _, ok := c["route.auto_fallback"]; ok {
		t.Errorf("route.auto_fallback is present: %v", c)
	}
	if c["route.decided.auto.terminal"] != 2 {
		t.Errorf("route.decided.auto.terminal = %d, want 2", c["route.decided.auto.terminal"])
	}
}

// Every Send is counted under route.* exactly once, whichever path it took —
// including the ones refused before any path was chosen.
func TestSend_RouteCountersExactlyOncePerSend(t *testing.T) {
	d, _ := newRoutedDriver(t)

	send := func(text string, opts driver.SendOptions) fleet.DeliveryReceipt {
		t.Helper()
		got, err := d.Send(context.Background(), testCaller, alphaRef, text, opts)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	send("one", routeOpts(fleet.RouteAuto))     // auto → terminal
	send("two", routeOpts(fleet.RouteTerminal)) // terminal
	send("!ls", routeOpts(fleet.RouteAuto))     // refused by the syntax guard: no path
	send("three", routeOpts("inbox"))           // an unknown route: refused, no path

	c := d.Counters()
	want := map[string]int64{
		"route.decided.auto.terminal":     1,
		"route.decided.terminal.terminal": 1,
		"route.decided.auto.none":         1,
		"route.decided.inbox.none":        1,
		"route.outcome.terminal.queued":   2,
	}
	var decided int64
	for name, n := range c {
		if strings.HasPrefix(name, "route.decided.") {
			decided += n
		}
	}
	if decided != 4 {
		t.Errorf("route.decided.* sums to %d for 4 sends: %v", decided, c)
	}
	for name, n := range want {
		if c[name] != n {
			t.Errorf("%s = %d, want %d", name, c[name], n)
		}
	}
	if c["delivery.tmux.unclassified"] != 0 {
		t.Errorf("delivery.tmux.unclassified = %d, want 0: every terminal result says what it amounted to", c["delivery.tmux.unclassified"])
	}
}

// The create-time prompt is the creator's launch instruction. Since #368 its
// first attempt is `auto` (a live delivery lane carries it; with none, the
// terminal does).
func TestDeliverInitialPrompt_IsAutoAndReachesTheTerminalWithNoLane(t *testing.T) {
	d, f := newRoutedDriver(t)

	d.deliverInitialPrompt(context.Background(), testCaller, alphaRef, "start working")

	if !paneTouched(f) {
		t.Fatal("the create-time prompt never reached the terminal")
	}
	if c := d.Counters(); c["route.decided.auto.terminal"] < 1 {
		t.Errorf("the prompt was not sent as auto and carried by the terminal (no lane here): %v", c)
	}
}

// muster #1026: this runtime cannot stop an idle engine and start it again, so
// it declares `sleep` false. A session here may still be given a sleep time —
// the driver just never acts on it (§3 of docs/adr/engine-sleep.md).
func TestCapabilities_DoesNotDeclareSleep(t *testing.T) {
	d, _ := newRoutedDriver(t)
	if got := d.Capabilities().Sleep; got == nil || *got {
		t.Errorf("Sleep = %v, want declared false: tmux cannot sleep an engine", got)
	}
}
