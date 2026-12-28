package service

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/drivers/remote"
	"github.com/futurelastic/muster/internal/drivers/stub"
	"github.com/futurelastic/muster/internal/peerkey"
	"github.com/futurelastic/muster/internal/state"
)

// muster #638: what a held message, a relayed request, a reply number and a
// stored id are bound to. The rig is mcp_test.go's.

// manualHolds keeps the release loop from starting, so a test says when a pass
// runs. Call it before the first hold.
func (m *chatMachine) manualHolds() {
	m.svc.holds.mu.Lock()
	m.svc.holds.running = true
	m.svc.holds.mu.Unlock()
}

// post is a plain send by the operator.
func (m *chatMachine) post(t *testing.T, session, text string) string {
	t.Helper()
	code, raw := labelCall(t, http.MethodPost, m.srv.URL+"/v1/machines/"+string(m.name)+"/sessions/"+session+"/input",
		"op-token", map[string]any{"text": text}, nil)
	if code != http.StatusOK {
		t.Fatalf("send = %d %s", code, raw)
	}
	return string(raw)
}

func TestSend_AnOverLongSessionIDIsRefusedBeforeAnythingIsStored(t *testing.T) {
	one, two := chatPair(t, false)
	alice := one.join(t, "alice")
	long := strings.Repeat("s", 250_000)

	code, raw := labelCall(t, http.MethodPost, one.srv.URL+"/v1/machines/two/sessions/"+long+"/input", alice,
		map[string]any{"text": "hello"}, nil)
	if code != http.StatusBadRequest {
		t.Fatalf("plain send = %d %.200s", code, raw)
	}
	if a := one.send(t, alice, two, long, "hello"); !a.isError {
		t.Fatalf("tool send = %+v", a)
	}
	for _, m := range []*chatMachine{one, two} {
		err := filepath.WalkDir(m.dir, func(path string, e os.DirEntry, err error) error {
			if err != nil || e.IsDir() {
				return err
			}
			b, err := os.ReadFile(path)
			if err == nil && strings.Contains(string(b), long[:maxSessionIDBytes+1]) {
				t.Errorf("%s holds the refused id", e.Name())
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	// The limit itself passes: the send goes on to look for the session.
	code, raw = labelCall(t, http.MethodPost, one.srv.URL+"/v1/machines/one/sessions/"+long[:maxSessionIDBytes]+"/input", "op-token",
		map[string]any{"text": "hello"}, nil)
	if code == http.StatusBadRequest {
		t.Fatalf("an id at the limit = %d %.200s", code, raw)
	}
}

func TestHolds_ANumberedSendStaysWithItsSession(t *testing.T) {
	// The session is replaced while the message waits: nothing reaches the new one.
	for _, how := range []string{"created through the service", "started outside it"} {
		t.Run("replaced, "+how, func(t *testing.T) {
			both(t, false, func(t *testing.T, one, to *chatMachine) {
				to.manualHolds()
				alice := one.join(t, "alice")
				to.join(t, "bob")
				to.d.setMode("bob", "busy")
				if a := one.send(t, alice, to, "bob", "for the first one"); a.Outcome != fleet.OutcomeDeferred {
					t.Fatalf("send = %+v", a)
				}
				to.d.drop("bob")
				if how == "started outside it" {
					to.d.put("bob")
				} else {
					to.join(t, "bob")
				}
				to.d.setMode("bob", "")
				to.svc.releaseHolds()
				if got := to.d.got("bob"); len(got) != 0 || to.svc.holds.openFor("bob") {
					t.Fatalf("the new session got %d messages, hold open: %v", len(got), to.svc.holds.openFor("bob"))
				}
			})
		})
	}

	t.Run("renamed outside the service", func(t *testing.T) {
		both(t, false, func(t *testing.T, one, to *chatMachine) {
			to.manualHolds()
			alice := one.join(t, "alice")
			to.join(t, "bob")
			to.d.setMode("bob", "busy")
			one.send(t, alice, to, "bob", "ping")
			if _, err := to.d.Rename(context.Background(), fleet.Request{}, fleet.SessionRef{ID: "bob"}, "bob2"); err != nil {
				t.Fatal(err)
			}
			to.svc.releaseHolds() // moves it
			to.svc.releaseHolds() // delivers it
			if got := to.d.got("bob2"); len(got) != 1 || got[0].opts.ReplyNumber != 1 {
				t.Fatalf("got = %+v", got)
			}
		})
	})

	t.Run("a repeat to the new session is a new send", func(t *testing.T) {
		one, _ := chatPair(t, false)
		one.manualHolds()
		alice := one.join(t, "alice")
		one.join(t, "bob")
		one.d.setMode("bob", "busy")
		first := one.send(t, alice, one, "bob", "ping")
		one.d.drop("bob")
		one.join(t, "bob")
		if again := one.send(t, alice, one, "bob", "ping"); again.HoldID == first.HoldID {
			t.Fatalf("the repeat was answered with the first session's hold: %+v", again)
		}
		one.d.setMode("bob", "")
		one.svc.releaseHolds()
		if got := one.d.got("bob"); len(got) != 1 {
			t.Fatalf("got = %+v", got)
		}
	})

	t.Run("credentials switched off", func(t *testing.T) {
		one, _ := chatPair(t, false)
		one.manualHolds()
		alice := one.join(t, "alice")
		one.join(t, "bob")
		one.d.setMode("bob", "busy")
		one.send(t, alice, one, "bob", "ping")
		one.svc.SetSessionCredentials(nil)
		one.d.setMode("bob", "")
		one.svc.releaseHolds()
		if got := one.d.got("bob"); len(got) != 1 || got[0].opts.ReplyNumber != 0 {
			t.Fatalf("got = %+v", got)
		}
	})
}

func TestRelay_TheOriginIsThePeerThatSent(t *testing.T) {
	_, two := chatPair(t, false)
	if err := two.svc.RegisterPeerDriver("three", remote.New("three", two.srv.URL, remote.WithIdentity("two-token"))); err != nil {
		t.Fatal(err)
	}
	two.join(t, "bob")
	code, raw := labelCall(t, http.MethodPost, two.srv.URL+"/v1/machines/two/sessions/bob/input", "one-token",
		map[string]any{"text": "hello", "from": map[string]any{"machine": "three", "session": "carol"}},
		map[string]string{onBehalfOfHeader: "session:three/carol", peerkey.ReplyRequestHeader: peerkey.EncodeExtension([]byte(strings.Repeat("ab", 16)))})
	if code != http.StatusOK || !strings.Contains(string(raw), `"queued"`) {
		t.Fatalf("send = %d %s", code, raw)
	}
	if got := two.d.got("bob"); len(got) != 1 || got[0].opts.ReplyNumber != 0 || two.inbound() != 0 {
		t.Fatalf("a number was given for another peer's request: %+v, %d records", got, two.inbound())
	}
}

func TestHolds_ARenameDoesNotEndThem(t *testing.T) {
	setup := func(t *testing.T) *chatMachine {
		one, _ := chatPair(t, false)
		one.manualHolds()
		one.join(t, "alice")
		one.d.setMode("alice", "busy")
		return one
	}
	arrives := func(t *testing.T, one *chatMachine) {
		t.Helper()
		if !one.svc.holds.openFor("alice2") {
			t.Fatal("the hold did not survive the rename")
		}
		one.svc.releaseHolds()
		if got := one.d.got("alice2"); len(got) != 1 || got[0].text != "ordinary" {
			t.Fatalf("got = %+v", got)
		}
	}

	t.Run("a pass while the rename is in progress", func(t *testing.T) {
		one := setup(t)
		one.post(t, "alice", "ordinary")
		one.d.onRename = func() { one.svc.releaseHolds() }
		one.rename(t, "alice", "alice2")
		arrives(t, one)
	})

	t.Run("an attempt that read the queue before it", func(t *testing.T) {
		one := setup(t)
		one.post(t, "alice", "ordinary")
		stale := one.svc.holds.queueOf("alice")[0]
		one.rename(t, "alice", "alice2")
		one.svc.attemptRelease(stale)
		arrives(t, one)
	})

	t.Run("a send that was in progress across it", func(t *testing.T) {
		one := setup(t)
		renamed := false
		one.d.onSend = func(id string) {
			if id == "alice" && !renamed {
				renamed = true
				one.rename(t, "alice", "alice2")
			}
		}
		one.post(t, "alice", "ordinary")
		arrives(t, one)
	})
}

func TestRequest_ANumberIsNeverReused(t *testing.T) {
	one, _ := chatPair(t, false)
	alice := one.join(t, "alice")
	one.join(t, "bob")
	one.join(t, "carol")
	if a := one.send(t, alice, one, "bob", "ping"); a.Reply == nil || a.Reply.Number != 1 {
		t.Fatalf("send = %+v %+v", a, a.Reply)
	}
	if a := one.send(t, alice, one, "carol", "ping"); a.Reply == nil || a.Reply.Number != 2 {
		t.Fatalf("another session's number = %+v", a.Reply)
	}
	// The conversation is resumed: the same name, a new credential.
	one.close(t, "bob")
	bob := one.join(t, "bob")
	if a := one.send(t, alice, one, "bob", "again"); a.Reply == nil || a.Reply.Number != 3 {
		t.Fatalf("after a resume = %+v", a.Reply)
	}
	if a := one.replyTool(t, bob, 1, "to the old message"); !a.isError {
		t.Fatalf("an old number reached a request: %+v", a)
	}
	one.restart(t)
	if a := one.send(t, alice, one, "bob", "once more"); a.Reply == nil || a.Reply.Number != 4 {
		t.Fatalf("after a restart = %+v", a.Reply)
	}
}

// cannotList is a second local runtime whose listing fails.
type cannotList struct{ stub.Driver }

func (cannotList) List(context.Context, fleet.Request, driver.ListFilter) (fleet.Collection[fleet.Session], error) {
	return fleet.Collection[fleet.Session]{}, fleet.ErrNoSuchSession
}

func (cannotList) State(context.Context, fleet.Request, fleet.SessionRef) (fleet.SessionState, error) {
	return fleet.SessionState{}, fleet.ErrNoSuchSession
}

func TestReply_AnotherRuntimeThatCannotListDoesNotBlockIt(t *testing.T) {
	one, _ := chatPair(t, false)
	alice := one.join(t, "alice")
	bob := one.join(t, "bob")
	one.send(t, alice, one, "bob", "ping")
	if err := one.svc.RegisterLocalDriver("other", &cannotList{stub.Driver{DeadlineMs: 2000}}); err != nil {
		t.Fatal(err)
	}
	if a := one.replyTool(t, bob, 1, "pong"); a.isError || a.Outcome != fleet.OutcomeQueued {
		t.Fatalf("reply = %+v", a)
	}
}

// One sender that fills a session's records pushes out its own, not another's.
func TestRequest_TheCapDropsTheSameSendersFirst(t *testing.T) {
	rs := newRequestStore()
	assign := func(origin fleet.MachineId, sender, request string) int {
		t.Helper()
		n, err := rs.assign("bob", origin, sender, request)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	alice := assign("one", "alice", "from-alice")
	peer := assign("two", "", "from-the-peer")
	for i := range requestsPerSession + 20 {
		assign("one", "carol", strings.Repeat("c", i+1))
	}
	for _, n := range []int{alice, peer} {
		if _, ok := rs.byNumber("bob", n); !ok {
			t.Fatalf("number %d was pushed out by another sender", n)
		}
	}
	if len(rs.in) != requestsPerSession {
		t.Fatalf("records = %d", len(rs.in))
	}
}

// A listing that is not complete still proves the session whose own row it has.
func TestReply_AnIncompleteListingThatHasTheSessionIsEnough(t *testing.T) {
	setup := func(t *testing.T) (*chatMachine, string) {
		one, _ := chatPair(t, false)
		one.manualHolds()
		alice := one.join(t, "alice")
		bob := one.join(t, "bob")
		one.d.setMode("bob", "busy")
		if a := one.send(t, alice, one, "bob", "ping"); a.Outcome != fleet.OutcomeDeferred {
			t.Fatalf("send = %+v", a)
		}
		one.d.setMode("bob", "")
		return one, bob
	}

	t.Run("the row is there", func(t *testing.T) {
		one, bob := setup(t)
		one.d.setPartial(true, "")
		one.svc.releaseHolds()
		if got := one.d.got("bob"); len(got) != 1 {
			t.Fatalf("the hold did not go through: %+v", got)
		}
		if a := one.replyTool(t, bob, 1, "pong"); a.isError || a.Outcome != fleet.OutcomeQueued {
			t.Fatalf("reply = %+v", a)
		}
	})

	t.Run("the hold's row is missing", func(t *testing.T) {
		one, _ := setup(t)
		one.d.setPartial(true, "bob")
		one.svc.releaseHolds()
		if got := one.d.got("bob"); len(got) != 0 || !one.svc.holds.openFor("bob") {
			t.Fatalf("the hold did not wait: %+v", got)
		}
		one.d.setPartial(false, "")
		one.svc.releaseHolds()
		if got := one.d.got("bob"); len(got) != 1 {
			t.Fatalf("got = %+v", got)
		}
	})

	t.Run("the sender's row is missing", func(t *testing.T) {
		one, bob := setup(t)
		one.svc.releaseHolds()
		one.d.setPartial(true, "alice")
		if a := one.replyTool(t, bob, 1, "pong"); !a.isError || a.Kind != fleet.ErrorUnreachable {
			t.Fatalf("reply = %+v", a)
		}
	})
}

func TestHolds_NothingIsListedBeforeTheStartupBaseline(t *testing.T) {
	one, _ := chatPair(t, false)
	alice := one.join(t, "alice")
	one.join(t, "bob")
	one.d.setMode("bob", "busy")
	if a := one.send(t, alice, one, "bob", "ping"); a.Outcome != fleet.OutcomeDeferred {
		t.Fatalf("send = %+v", a)
	}
	one.holdsLater = true
	one.restart(t)
	before := one.d.lists.Load()
	one.d.setMode("bob", "")

	running := func() bool {
		one.svc.holds.mu.Lock()
		defer one.svc.holds.mu.Unlock()
		return one.svc.holds.running
	}
	// Finishing a restored stranded send wakes the loop on its own.
	one.svc.kickHolds()
	if running() {
		t.Fatal("the release loop started before the baseline")
	}
	// The baseline is held and the window open: the loop runs and still waits.
	one.svc.SetReconciling(true)
	one.svc.StartHolds()
	one.svc.releaseHolds()
	if n := one.d.lists.Load() - before; n != 0 || len(one.d.got("bob")) != 0 {
		t.Fatalf("%d listings, %d messages before the reconcile finished", n, len(one.d.got("bob")))
	}
	one.svc.SetReconciling(false)
	eventually(t, "the stored hold to arrive", func() bool { return len(one.d.got("bob")) == 1 })
}

// muster #766: both sides of a session's records move in one write, and only
// they do.
func TestRequests_MoveTakesBothSidesInOneSave(t *testing.T) {
	dir := t.TempDir()
	st, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	rs := newRequestStore()
	if err := rs.load(st); err != nil {
		t.Fatal(err)
	}
	sent, _, err := rs.open("old", "one", "bob", "sha", true)
	if err != nil {
		t.Fatal(err)
	}
	other, _, err := rs.open("bystander", "one", "bob", "sha", true)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := rs.assign("old", "two", "", "from a peer")
	gave, _ := rs.assign("bystander", "one", "old", sent.ID)
	rs.noteNotified(sent.ID, "finished")
	last := rs.last

	if err := rs.move("old", "new"); err != nil {
		t.Fatal(err)
	}
	if r, _ := rs.outbound(sent.ID); r.Handle != "new" || len(r.Notified) != 1 {
		t.Fatalf("sent = %+v", r)
	}
	if r, _ := rs.outbound(other.ID); r.Handle != "bystander" {
		t.Fatalf("another session's = %+v", r)
	}
	if r, ok := rs.byNumber("new", got); !ok || r.Sender != "" {
		t.Fatalf("received = %+v %v", r, ok)
	}
	if r, ok := rs.byNumber("bystander", gave); !ok || r.Sender != "new" {
		t.Fatalf("what it sent = %+v %v", r, ok)
	}
	if rs.names("old") || rs.last != last {
		t.Fatalf("the old handle is still named, or the count changed from %d to %d", last, rs.last)
	}
	reread := newRequestStore()
	if err := reread.load(st); err != nil {
		t.Fatal(err)
	}
	if reread.names("old") || !reread.names("new") {
		t.Fatal("the move is not on disk")
	}

	// A repeat finds nothing and writes nothing; an empty handle names nobody.
	path := filepath.Join(dir, requestStateName+".json")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	for _, from := range []string{"old", ""} {
		if err := rs.move(from, "newer"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("a move of nothing wrote the document: %v", err)
	}
}
