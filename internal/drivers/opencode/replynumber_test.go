package opencode

import (
	"context"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// muster #638 on the second runtime.

var replyFrom = &fleet.MessageFrom{Agent: "planner", Session: "s-1", Machine: "m"}

func sendOne(t *testing.T, d *Driver, ref fleet.SessionRef, text string, opts driver.SendOptions) fleet.DeliveryReceipt {
	t.Helper()
	opts.Submit = true
	got, err := d.Send(context.Background(), fleet.RequestFrom(ledgerCaller), fleet.SessionRef{ID: ref.ID}, text, opts)
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	return got
}

func TestSend_LabelCarriesTheNumber(t *testing.T) {
	f := newFakeServer(t)
	d := newTestDriver(t, f)
	ref := createOne(t, d, "/work/x", "k-638-1")
	sendOne(t, d, ref, "numbered", driver.SendOptions{From: replyFrom, ReplyNumber: 3})
	sendOne(t, d, ref, "plain", driver.SendOptions{From: replyFrom})
	sendOne(t, d, ref, "unnamed", driver.SendOptions{})
	got := f.promptsFor(ref.ID)
	want := []string{"[from #3: planner · s-1 · m]\nnumbered", "[from: planner · s-1 · m]\nplain", "unnamed"}
	if len(got) != len(want) {
		t.Fatalf("prompts = %+v", got)
	}
	for i, w := range want {
		if got[i].text != w {
			t.Errorf("prompt %d = %q, want %q", i, got[i].text, w)
		}
	}
}

func TestSend_ARepeatWithANumberPostsOnce(t *testing.T) {
	f := newFakeServer(t)
	f.promptHold = make(chan struct{})
	d := newTestDriver(t, f)
	ref := createOne(t, d, "/work/x", "k-638-2")
	opts := driver.SendOptions{Submit: true, From: replyFrom, ReplyNumber: 3}
	for i := range 2 {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan fleet.DeliveryReceipt, 1)
		go func() {
			rec, _ := d.Send(ctx, fleet.RequestFrom(ledgerCaller), fleet.SessionRef{ID: ref.ID}, "the same words", opts)
			done <- rec
		}()
		waitFor(t, "the prompt to reach the runtime", func() bool { return len(f.promptsFor(ref.ID)) >= 1 })
		cancel()
		if rec := <-done; rec.Outcome != fleet.OutcomeUnknown {
			t.Errorf("attempt %d: %+v", i+1, rec)
		}
	}
	close(f.promptHold)
	if got := len(f.promptsFor(ref.ID)); got != 1 {
		t.Fatalf("the runtime received %d prompts, want 1", got)
	}
}

// The same words to two requests are two messages, and a reply is never answered
// from a create's opening prompt with those words.
func TestSend_SameWordsToTwoRequestsPostTwice(t *testing.T) {
	f := newFakeServer(t)
	f.promptHold = make(chan struct{})
	d := newTestDriver(t, f)
	ref := createOne(t, d, "/work/x", "k-638-3")
	// An opening prompt left unresolved, with the words a reply will use.
	ctx, cancel := context.WithCancel(context.Background())
	opened := make(chan struct{})
	go func() {
		defer close(opened)
		_, _ = d.sends.opening(ctx, ledgerCaller, ref.ID, "done", nil)
	}()
	waitFor(t, "the opening prompt to reach the runtime", func() bool { return len(f.promptsFor(ref.ID)) == 1 })
	cancel()
	<-opened

	for i, request := range []string{"request-a", "request-b"} {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = d.Send(ctx, fleet.RequestFrom(ledgerCaller), fleet.SessionRef{ID: ref.ID}, "done",
				driver.SendOptions{Submit: true, ReplyTo: request})
		}()
		waitFor(t, "the reply to reach the runtime", func() bool { return len(f.promptsFor(ref.ID)) == i+2 })
		cancel()
		<-done
	}
	close(f.promptHold)
	for _, p := range f.promptsFor(ref.ID) {
		if !strings.HasSuffix(p.text, "done") {
			t.Errorf("prompt = %q", p.text)
		}
	}
}

// muster #760: a long agent name leaves the session and the machine on the line
// this runtime posts.
func TestSend_ALongNameKeepsItsOriginInTheLabel(t *testing.T) {
	f := newFakeServer(t)
	d := newTestDriver(t, f)
	ref := createOne(t, d, "/work/x", "k-760-1")
	from := &fleet.MessageFrom{Agent: strings.Repeat("a", 80), Session: "s-1", Machine: "m"}
	sendOne(t, d, ref, "hello", driver.SendOptions{From: from})
	got := f.promptsFor(ref.ID)
	want := "[from: " + strings.Repeat("a", 53) + "… · s-1 · m]\nhello"
	if len(got) != 1 || got[0].text != want {
		t.Errorf("prompts = %+v, want one: %q", got, want)
	}
}

// muster #787: a sender whose session or agent does not print still opens with a
// label line on this runtime.
func TestSend_AnUnprintableSenderIsStillLabelled(t *testing.T) {
	f := newFakeServer(t)
	d := newTestDriver(t, f)
	ref := createOne(t, d, "/work/x", "k-787-1")
	for _, tc := range []struct {
		text string
		from fleet.MessageFrom
	}{
		{"one", fleet.MessageFrom{Session: "x\u0378", Machine: "m"}},
		{"two", fleet.MessageFrom{Agent: "x\u0378", Session: "x\u0378", Machine: "m"}},
		{"three", fleet.MessageFrom{Agent: "worker", Session: "x\u0378", Machine: "m"}},
	} {
		labelled := driver.Labelable(tc.from)
		sendOne(t, d, ref, tc.text, driver.SendOptions{From: &labelled})
	}
	got := f.promptsFor(ref.ID)
	want := []string{"[from: unidentified · m]\none", "[from: unidentified · m]\ntwo", "[from: worker · m]\nthree"}
	if len(got) != len(want) {
		t.Fatalf("prompts = %+v", got)
	}
	for i, w := range want {
		if got[i].text != w {
			t.Errorf("prompt %d = %q, want %q", i, got[i].text, w)
		}
	}
}
