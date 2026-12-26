package service

import (
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/state"
)

func TestStopNoticeText(t *testing.T) {
	cases := []struct {
		name    string
		number  int
		id      string
		machine fleet.MachineId
		reason  string
		want    string
	}{
		{
			name: "finished", number: 3, id: "alice", machine: "one", reason: stopReasonFinished,
			want: "request #3: session alice on one stopped: finished",
		},
		{
			name: "a doubtful id falls back", number: 12, id: "\x00\x01", machine: "peer-2", reason: stopReasonClosed,
			want: "request #12: session unidentified on peer-2 stopped: session closed",
		},
		{
			name: "an id holding a bracket cannot forge a label", number: 1, id: "a[b]c", machine: "m", reason: stopReasonWaiting,
			want: "request #1: session abc on m stopped: waiting for an answer",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := stopNoticeText(tc.number, tc.id, tc.machine, tc.reason); got != tc.want {
				t.Errorf("stopNoticeText = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestStopReasonState(t *testing.T) {
	cases := []struct {
		state  driver.StopState
		reason string
		closed bool
		ok     bool
	}{
		{driver.StopFinished, stopReasonFinished, true, true},
		{driver.StopFailed, stopReasonFailed, true, true},
		{driver.StopUsageLimit, stopReasonUsageLimit, false, true},
		{driver.StopWaiting, stopReasonWaiting, false, true},
		{driver.StopRunning, "", false, false},
		{driver.StopUnknown, "", false, false},
	}
	for _, tc := range cases {
		reason, closed, ok := stopReasonState(tc.state)
		if reason != tc.reason || closed != tc.closed || ok != tc.ok {
			t.Errorf("stopReasonState(%q) = (%q, %v, %v), want (%q, %v, %v)",
				tc.state, reason, closed, ok, tc.reason, tc.closed, tc.ok)
		}
	}
}

func TestStopReasonFinal(t *testing.T) {
	final := map[string]bool{
		stopReasonFinished:   true,
		stopReasonFailed:     true,
		stopReasonClosed:     false,
		stopReasonWaiting:    false,
		stopReasonUsageLimit: false,
	}
	for reason, want := range final {
		if got := stopReasonFinal(reason); got != want {
			t.Errorf("stopReasonFinal(%q) = %v, want %v", reason, got, want)
		}
	}
}

// watching is the shape the send path arms: one inbound request on a session.
func watching(handle string, origin fleet.MachineId, request string, number int) stopWatch {
	return stopWatch{
		Handle: handle, Origin: origin, Request: request, Number: number,
		Runtime: "tmux", Instance: "run-1",
	}
}

func TestStopStore_ArmNoteSentDisarm(t *testing.T) {
	ss := newStopStore()
	ss.now = func() time.Time { return time.Unix(100, 0).UTC() }

	if _, ok := ss.get("bob", "alice-machine", "req-1"); ok {
		t.Fatal("a watch appeared before it was armed")
	}
	ss.arm(watching("bob", "alice-machine", "req-1", 4))
	if w, ok := ss.get("bob", "alice-machine", "req-1"); !ok || !w.Armed || w.Number != 4 {
		t.Fatalf("get after arm = %+v, %v", w, ok)
	}

	if added := ss.note("bob", "alice-machine", "req-1", stopReasonFinished, "scan-2", &storedStopAnswer{Text: "hi"}); !added {
		t.Fatal("a first reason must be added")
	}
	if w, _ := ss.get("bob", "alice-machine", "req-1"); len(w.Pending) != 1 || w.Pending[0] != stopReasonFinished || w.Scan != "scan-2" || w.Answer == nil {
		t.Fatalf("after note = %+v", w)
	}
	// At most once: the same reason is not added again.
	if added := ss.note("bob", "alice-machine", "req-1", stopReasonFinished, "scan-3", nil); added {
		t.Fatal("the same reason was added twice")
	}

	ss.sent("bob", "alice-machine", "req-1", stopReasonFinished)
	w, _ := ss.get("bob", "alice-machine", "req-1")
	if len(w.Pending) != 0 || len(w.Reasons) != 1 || w.Reasons[0] != stopReasonFinished {
		t.Fatalf("after sent = %+v", w)
	}
	// Confirmed reasons are never repeated.
	if added := ss.note("bob", "alice-machine", "req-1", stopReasonFinished, "scan-4", nil); added {
		t.Fatal("a confirmed reason was added again")
	}
	if !w.final() {
		t.Fatal("a sent finished must read as final")
	}

	if !ss.disarm("bob", "alice-machine", "req-1") {
		t.Fatal("disarm reported no watch")
	}
	if _, ok := ss.get("bob", "alice-machine", "req-1"); ok {
		t.Fatal("the watch survived disarm")
	}
	if ss.disarm("bob", "alice-machine", "req-1") {
		t.Fatal("disarm reported a watch twice")
	}
}

// A reason on a watch that was never armed records nothing: a refused send has
// nothing to be told about.
func TestStopStore_NoteOnUnarmedWatchDoesNothing(t *testing.T) {
	ss := newStopStore()
	ss.arm(stopWatch{Handle: "bob", Origin: "alice-machine", Request: "req-1", Number: 1})
	// Force the unarmed state the send path would leave on a refusal.
	w, _ := ss.get("bob", "alice-machine", "req-1")
	w.Armed = false
	ss.watches[stopKey("bob", "alice-machine", "req-1")] = &w

	if added := ss.note("bob", "alice-machine", "req-1", stopReasonFinished, "s", nil); added {
		t.Fatal("an unarmed watch recorded a reason")
	}
}

// "Waiting" keeps the request open: a waiting watch is not final.
func TestStopStore_WaitingIsNotFinal(t *testing.T) {
	ss := newStopStore()
	ss.arm(watching("bob", "alice-machine", "req-1", 1))
	ss.note("bob", "alice-machine", "req-1", stopReasonWaiting, "s", nil)
	ss.sent("bob", "alice-machine", "req-1", stopReasonWaiting)
	w, _ := ss.get("bob", "alice-machine", "req-1")
	if w.final() {
		t.Fatal("waiting must not close the request")
	}
}

// A saved-but-unconfirmed reason survives a restart and is offered again; a
// confirmed one is not.
func TestStopStore_SurvivesARestart(t *testing.T) {
	dir := t.TempDir()
	st, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	a := newStopStore()
	a.now = func() time.Time { return time.Unix(200, 0).UTC() }
	if err := a.load(st); err != nil {
		t.Fatal(err)
	}
	a.arm(watching("bob", "alice-machine", "req-1", 1))
	a.arm(watching("bob", "alice-machine", "req-2", 2))
	a.note("bob", "alice-machine", "req-1", stopReasonUsageLimit, "s1", nil) // stays open, unconfirmed
	a.note("bob", "alice-machine", "req-2", stopReasonFinished, "s2", nil)
	a.sent("bob", "alice-machine", "req-2", stopReasonFinished) // confirmed

	b := newStopStore()
	if err := b.load(st); err != nil {
		t.Fatal(err)
	}
	// Both watches came back armed.
	if got := b.armedNow(); len(got) != 2 {
		t.Fatalf("armedAfterRestart = %d watches, want 2", len(got))
	}
	// Only the unconfirmed reason is pending.
	pending := b.pendingRelays()
	if len(pending) != 1 || pending[0].Reason != stopReasonUsageLimit || pending[0].Request != "req-1" {
		t.Fatalf("pendingRelays = %+v", pending)
	}
	w2, _ := b.get("bob", "alice-machine", "req-2")
	if len(w2.Reasons) != 1 || w2.Reasons[0] != stopReasonFinished {
		t.Fatalf("the confirmed reason did not survive: %+v", w2)
	}
}
