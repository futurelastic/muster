package service

// muster #766: a paced relaunch (muster #714) moves a session's open request
// records to the session that replaces it, and (muster #978) the list of what it
// sent. The rig is mcp_test.go's two
// machines, the first of which also has a runtime a run can act on.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// rlChat is a relaunchable runtime that also takes ordinary sends.
type rlChat struct {
	*rlDriver
	mu   sync.Mutex
	sent []chatSend
}

func (d *rlChat) Send(_ context.Context, req fleet.Request, ref fleet.SessionRef, text string, opts driver.SendOptions) (fleet.DeliveryReceipt, error) {
	d.rlDriver.mu.Lock()
	s, ok := d.rlDriver.sessions[ref.ID]
	other := ok && req.Expect.StartedAt != nil && !s.s.StartedAt.Equal(*req.Expect.StartedAt)
	d.rlDriver.mu.Unlock()
	if !ok {
		return fleet.DeliveryReceipt{}, fleet.ErrNoSuchSession
	}
	if other {
		return fleet.DeliveryReceipt{}, driver.ErrAnotherSession
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.sent = append(d.sent, chatSend{to: ref.ID, text: text, opts: opts})
	return fleet.DeliveryReceipt{Outcome: fleet.OutcomeQueued}, nil
}

// reached reports how many sends to id carried text.
func (d *rlChat) reached(id, text string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := 0
	for _, s := range d.sent {
		if s.to == id && strings.Contains(s.text, text) {
			n++
		}
	}
	return n
}

type rlReq struct {
	t        *testing.T
	one, two *chatMachine
	d        *rlChat
	clock    *rlClock
	cwd      string
	idem     int

	mu sync.Mutex
	// tokens holds the credential of the newest run of each session name.
	tokens map[string]string
	// started, when set, runs after a create has given the session its
	// credential.
	started func(name string)
}

func newRlReq(t *testing.T) *rlReq {
	t.Helper()
	one, two := chatPair(t, false)
	clock := &rlClock{t: time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)}
	r := &rlReq{t: t, one: one, two: two, clock: clock, cwd: t.TempDir(),
		d: &rlChat{rlDriver: newRlDriver(clock)}, tokens: map[string]string{}}
	r.d.afterCreate = func(name string) {
		p, err := r.one.store.Mint(rlKind)
		if err != nil {
			t.Error(err)
			return
		}
		if err := p.Bind(name); err != nil {
			t.Error(err)
			return
		}
		p.Keep()
		token := readTokenFile(t, p.Path())
		r.mu.Lock()
		r.tokens[name] = token
		r.mu.Unlock()
		if r.started != nil {
			r.started(name)
		}
	}
	one.prepare = func(t *testing.T, svc *Service) {
		svc.relaunch.manual = true
		svc.relaunch.now = clock.now
		if err := svc.RegisterLocalDriver(rlKind, r.d); err != nil {
			t.Fatal(err)
		}
	}
	one.restart(t)
	return r
}

// open creates a session of the relaunchable runtime through the API, so that its
// launch is recorded.
func (r *rlReq) open(name string) {
	r.t.Helper()
	r.idem++
	code, raw := labelCall(r.t, http.MethodPost, r.one.srv.URL+"/v1/machines/one/sessions", "op-token",
		map[string]any{"runtime": "rl", "cwd": r.cwd, "name": name},
		map[string]string{"Idempotency-Key": fmt.Sprintf("mk-%d", r.idem)})
	if code != http.StatusCreated {
		r.t.Fatalf("create %s = %d %s", name, code, raw)
	}
}

func (r *rlReq) token(name string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.tokens[name]
}

// ask sends text to a session and returns the number it was given.
func (r *rlReq) ask(token string, to *chatMachine, session, text string) int {
	r.t.Helper()
	got := r.one.send(r.t, token, to, session, text)
	if got.isError || got.Reply == nil || got.Reply.Number == 0 {
		r.t.Fatalf("send to %s = %+v", session, got)
	}
	return got.Reply.Number
}

// begin starts a run over the named sessions.
func (r *rlReq) begin(names ...string) string {
	r.t.Helper()
	r.idem++
	code, raw := labelCall(r.t, http.MethodPost, r.one.srv.URL+"/v1/runtimes/rl/relaunch", "op-token",
		map[string]any{"sessions": names},
		map[string]string{"Idempotency-Key": fmt.Sprintf("run-%d", r.idem)})
	if code != http.StatusAccepted {
		r.t.Fatalf("start = %d %s", code, raw)
	}
	return decodeRun(r.t, raw).ID
}

func (r *rlReq) get(run string) (fleet.RelaunchRun, string) {
	r.t.Helper()
	code, raw := labelCall(r.t, http.MethodGet, r.one.srv.URL+"/v1/runtimes/rl/relaunch/"+run, "op-token", nil, nil)
	if code != http.StatusOK {
		r.t.Fatalf("get = %d %s", code, raw)
	}
	return decodeRun(r.t, raw), string(raw)
}

func (r *rlReq) step() {
	r.one.svc.relaunchStep(context.Background())
	r.clock.advance(time.Second)
}

// until steps the run until the named row is in state.
func (r *rlReq) until(run, name string, state fleet.RelaunchRowState) fleet.RelaunchRow {
	r.t.Helper()
	for range 400 {
		got, _ := r.get(run)
		if row := rowOf(r.t, got, name); row.State == state {
			return row
		}
		r.step()
	}
	got, _ := r.get(run)
	r.t.Fatalf("%s never reached %s: %+v", name, state, got.Sessions)
	return fleet.RelaunchRow{}
}

// finish steps until the run has ended.
func (r *rlReq) finish(run string) fleet.RelaunchRun {
	r.t.Helper()
	for range 4000 {
		r.step()
		if got, _ := r.get(run); got.Status != fleet.RelaunchRunning {
			return got
		}
	}
	got, _ := r.get(run)
	r.t.Fatalf("run did not end: %+v", got)
	return fleet.RelaunchRun{}
}

func (r *rlReq) relaunch(names ...string) {
	r.t.Helper()
	run := r.finish(r.begin(names...))
	for _, name := range names {
		if row := rowOf(r.t, run, name); row.State != fleet.RelaunchRowResumed || row.Error != "" {
			r.t.Fatalf("row = %+v", row)
		}
	}
}

// records is every request record machine one holds: who holds what under which
// number. What a session was told of its requests is left out, since a session
// that ended is told so.
func (r *rlReq) records() string {
	r.t.Helper()
	r.one.svc.requests.mu.Lock()
	defer r.one.svc.requests.mu.Unlock()
	out := make([]outboundRequest, 0, len(r.one.svc.requests.out))
	for _, rec := range r.one.svc.requests.out {
		c := *rec
		c.Notified = nil
		out = append(out, c)
	}
	raw, err := json.Marshal(struct {
		Outbound []outboundRequest
		Inbound  []*inboundRequest
	}{out, r.one.svc.requests.in})
	if err != nil {
		r.t.Fatal(err)
	}
	return string(raw)
}

// sentHandles is which session holds each sent entry of machine one.
func (r *rlReq) sentHandles() string { return r.one.svc.sent.held() }

// sentRead is the sent list of a session of machine one, as it is served.
func (r *rlReq) sentRead(name string) string {
	r.t.Helper()
	raw, err := json.Marshal(r.one.sentList(r.t, name))
	if err != nil {
		r.t.Fatal(err)
	}
	return string(raw)
}

// texts is the text of each entry of the sent list of a session of machine one.
func (r *rlReq) texts(name string) []string {
	r.t.Helper()
	out := []string{}
	for _, m := range r.one.sentList(r.t, name) {
		out = append(out, m.Text)
	}
	return out
}

// say sends bob a message that expects no answer, so no request record is kept.
func (r *rlReq) say(token, text string) {
	r.t.Helper()
	got := r.one.tool(r.t, token, "send_message",
		map[string]any{"session": "bob", "text": text, "expectsReply": false})
	if got.isError {
		r.t.Fatalf("send = %+v", got)
	}
}

// block stops machine one from writing a state document until the returned
// function is called: a directory with something in it is where the document
// goes, so no write replaces it.
func (r *rlReq) block(document string) (unblock func()) {
	r.t.Helper()
	path := filepath.Join(r.one.dir, document+".json")
	if err := os.Remove(path); err != nil {
		r.t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(path, "in the way"), 0o700); err != nil {
		r.t.Fatal(err)
	}
	return func() {
		r.t.Helper()
		if err := os.RemoveAll(path); err != nil {
			r.t.Fatal(err)
		}
	}
}

// setConversation changes what the listing says about a session's conversation;
// an empty id is one it cannot name.
func (r *rlReq) setConversation(name, id string) {
	r.d.rlDriver.mu.Lock()
	defer r.d.rlDriver.mu.Unlock()
	s := r.d.sessions[name]
	s.s.Conversation = &fleet.ConversationRef{Known: id != "", ID: id, Source: fleet.ConversationCaptured, Evidence: "fixture"}
	s.s.ResumeOutcome = nil
}

func (r *rlReq) conversation(name string) string {
	r.d.rlDriver.mu.Lock()
	defer r.d.rlDriver.mu.Unlock()
	return conversationID(r.d.sessions[name].s)
}

// unnamed makes every session started from here on one whose conversation the
// listing cannot name yet, and returns how to name it.
func (r *rlReq) unnamed() (reveal func(name string)) {
	var mu sync.Mutex
	held := map[string]string{}
	r.started = func(name string) {
		mu.Lock()
		held[name] = r.conversation(name)
		mu.Unlock()
		r.setConversation(name, "")
	}
	return func(name string) {
		mu.Lock()
		id := held[name]
		mu.Unlock()
		r.setConversation(name, id)
	}
}

// answersBoth checks that alice's question is answered by bob, and bob's by
// alice, each by the number given before.
func (r *rlReq) answersBoth(to *chatMachine, bob string, toBob, toAlice int) {
	r.t.Helper()
	if got := to.replyTool(r.t, bob, toBob, "for alice"); got.isError || got.Outcome != fleet.OutcomeQueued {
		r.t.Fatalf("reply to alice = %+v", got)
	}
	if n := r.d.reached("alice", "for alice"); n != 1 {
		r.t.Fatalf("the reply reached alice %d times", n)
	}
	if got := r.one.replyTool(r.t, r.token("alice"), toAlice, "for bob"); got.isError {
		r.t.Fatalf("alice's reply = %+v", got)
	}
	eventually(r.t, "the reply to reach bob", func() bool {
		return slices.ContainsFunc(to.d.got("bob"), func(s chatSend) bool { return strings.Contains(s.text, "for bob") })
	})
}

// onBoth runs a case with the other session on the relaunched one's machine and
// on a peer. toBob is what alice asked bob, toAlice what bob asked alice.
func onBoth(t *testing.T, run func(t *testing.T, r *rlReq, to *chatMachine, bob string, toBob, toAlice int)) {
	t.Helper()
	for _, where := range []string{"local", "peer"} {
		t.Run(where, func(t *testing.T) {
			r := newRlReq(t)
			to := r.one
			if where == "peer" {
				to = r.two
			}
			r.open("alice")
			bob := to.join(t, "bob")
			toBob := r.ask(r.token("alice"), to, "bob", "from alice")
			toAlice := r.ask2(to, bob, "alice", "from bob")
			run(t, r, to, bob, toBob, toAlice)
		})
	}
}

// ask2 is ask by a session of from, to a session of machine one.
func (r *rlReq) ask2(from *chatMachine, token, session, text string) int {
	r.t.Helper()
	got := from.send(r.t, token, r.one, session, text)
	if got.isError || got.Reply == nil || got.Reply.Number == 0 {
		r.t.Fatalf("send to %s = %+v", session, got)
	}
	return got.Reply.Number
}

func TestRelaunchRequests_BothDirectionsKeepTheirNumbers(t *testing.T) {
	onBoth(t, func(t *testing.T, r *rlReq, to *chatMachine, bob string, toBob, toAlice int) {
		before, sent := r.token("alice"), r.sentRead("alice")
		r.relaunch("alice")
		if r.token("alice") == before {
			t.Fatal("the session was not started again")
		}
		if after := r.sentRead("alice"); after != sent {
			t.Fatalf("the sent list changed:\n%s\n%s", sent, after)
		}
		r.answersBoth(to, bob, toBob, toAlice)
	})
}

func TestRelaunchRequests_BothSidesRelaunched(t *testing.T) {
	r := newRlReq(t)
	r.open("alice")
	r.open("bob")
	toBob := r.ask(r.token("alice"), r.one, "bob", "from alice")
	toAlice := r.ask(r.token("bob"), r.one, "alice", "from bob")
	r.relaunch("alice", "bob")
	if got := r.one.replyTool(t, r.token("bob"), toBob, "for alice"); got.isError {
		t.Fatalf("bob's reply = %+v", got)
	}
	if got := r.one.replyTool(t, r.token("alice"), toAlice, "for bob"); got.isError {
		t.Fatalf("alice's reply = %+v", got)
	}
	if a, b := r.d.reached("alice", "for alice"), r.d.reached("bob", "for bob"); a != 1 || b != 1 {
		t.Fatalf("reached alice %d times and bob %d", a, b)
	}
}

func TestRelaunchRequests_AHandMadeResumeMovesNothing(t *testing.T) {
	r := newRlReq(t)
	r.open("alice")
	bob := r.one.join(t, "bob")
	toBob := r.ask(r.token("alice"), r.one, "bob", "from alice")
	toAlice := r.ask2(r.one, bob, "alice", "from bob")
	before, sent, conv := r.records(), r.sentHandles(), r.conversation("alice")

	r.one.close(t, "alice")
	r.clock.advance(time.Minute)
	code, raw := labelCall(t, http.MethodPost, r.one.srv.URL+"/v1/machines/one/sessions", "op-token",
		map[string]any{"runtime": "rl", "cwd": r.cwd, "name": "alice", "resume": conv},
		map[string]string{"Idempotency-Key": "by-hand"})
	if code != http.StatusCreated {
		t.Fatalf("resume = %d %s", code, raw)
	}
	if got := r.one.replyTool(t, bob, toBob, "late"); got.Reason != fleet.ReasonSenderClosed {
		t.Fatalf("reply = %+v", got)
	}
	if got := r.one.replyTool(t, r.token("alice"), toAlice, "late"); got.Reason != fleet.ReasonNoSuchRequest {
		t.Fatalf("alice's reply = %+v", got)
	}
	if after := r.records(); after != before {
		t.Fatalf("records moved:\n%s\n%s", before, after)
	}
	if after := r.sentHandles(); after != sent {
		t.Fatalf("sent entries moved:\n%s\n%s", sent, after)
	}
	if got := r.texts("alice"); len(got) != 0 {
		t.Fatalf("a session resumed by hand reads %q", got)
	}
}

// Every other end of a row moves nothing.
func TestRelaunchRequests_OtherEndsMoveNothing(t *testing.T) {
	other := func(r *rlReq, name, conv string) {
		started := r.clock.now().Add(time.Hour)
		r.d.rlDriver.mu.Lock()
		defer r.d.rlDriver.mu.Unlock()
		sess := fleet.Session{SessionRef: fleet.SessionRef{Machine: "one", ID: name, Name: name},
			Runtime: rlKind, Cwd: "/elsewhere", StartedAt: &started, State: idleState()}
		if conv != "" {
			sess.Conversation = &fleet.ConversationRef{Known: true, ID: conv, Source: fleet.ConversationCaptured}
		}
		r.d.sessions[name] = &rlSession{state: idleState(), s: sess}
	}
	for _, c := range []struct {
		name   string
		state  fleet.RelaunchRowState
		reason string
		set    func(r *rlReq, conv string)
	}{
		{"unconfirmed", fleet.RelaunchRowFailed, fleet.RelaunchUnconfirmed, func(r *rlReq, _ string) {
			r.d.onStart = func(_ string, st *fleet.SessionState) {
				*st = fleet.ObservedState(fleet.StatusUnknown, "fake", nil)
			}
		}},
		{"create failed", fleet.RelaunchRowFailed, fleet.RelaunchCreateFailed, func(r *rlReq, _ string) {
			r.d.createFails = func(fleet.SessionSpec) error { return errors.New("no room") }
		}},
		{"exited", fleet.RelaunchRowFailed, fleet.RelaunchExited, func(r *rlReq, _ string) {
			r.d.onStart = func(_ string, st *fleet.SessionState) {
				*st = fleet.ObservedState(fleet.StatusDead, "fake", nil)
			}
		}},
		{"conversation not resumed", fleet.RelaunchRowFailed, fleet.RelaunchNotResumed, func(r *rlReq, _ string) {
			r.started = func(name string) {
				no := false
				r.d.rlDriver.mu.Lock()
				defer r.d.rlDriver.mu.Unlock()
				r.d.sessions[name].s.ResumeOutcome = &fleet.ResumeOutcome{Honoured: &no, Evidence: "fixture"}
			}
		}},
		{"name taken", fleet.RelaunchRowFailed, fleet.RelaunchNameTaken, func(r *rlReq, _ string) {
			r.d.beforeCreate = func(string) { other(r, "alice", "") }
		}},
		{"conversation live", fleet.RelaunchRowFailed, fleet.RelaunchConversationLive, func(r *rlReq, conv string) {
			r.d.afterClose = func(string) { other(r, "carol", conv) }
		}},
		{"skipped", fleet.RelaunchRowSkipped, fleet.RelaunchWorking, func(r *rlReq, _ string) {
			r.d.setState("alice", fleet.ObservedState(fleet.StatusWorking, "fake", nil))
		}},
		{"held, conversation not named", fleet.RelaunchRowHeld, fleet.RelaunchPrompt, func(r *rlReq, _ string) {
			r.unnamed()
			r.d.onStart = func(_ string, st *fleet.SessionState) {
				*st = fleet.ObservedState(fleet.StatusWaitingInput, "fake", nil)
				st.Prompt = &fleet.SessionPrompt{Kind: fleet.PromptKind("permission"), Options: []string{"Yes", "No"}, Nonce: "n"}
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRlReq(t)
			r.open("alice")
			bob := r.one.join(t, "bob")
			r.ask(r.token("alice"), r.one, "bob", "from alice")
			r.ask2(r.one, bob, "alice", "from bob")
			before, sent := r.records(), r.sentHandles()
			c.set(r, r.conversation("alice"))

			row := rowOf(t, r.finish(r.begin("alice")), "alice")
			if row.State != c.state || row.Reason != c.reason {
				t.Fatalf("row = %+v", row)
			}
			if after := r.records(); after != before {
				t.Fatalf("records moved:\n%s\n%s", before, after)
			}
			if after := r.sentHandles(); after != sent {
				t.Fatalf("sent entries moved:\n%s\n%s", sent, after)
			}
		})
	}
}

func TestRelaunchRequests_AHeldRowMovesOnceConfirmed(t *testing.T) {
	r := newRlReq(t)
	r.open("alice")
	bob := r.one.join(t, "bob")
	toBob := r.ask(r.token("alice"), r.one, "bob", "from alice")
	r.d.onStart = func(_ string, st *fleet.SessionState) {
		*st = fleet.ObservedState(fleet.StatusWaitingInput, "fake", nil)
		st.Prompt = &fleet.SessionPrompt{Kind: fleet.PromptKind("permission"), Options: []string{"Yes", "No"}, Nonce: "n"}
	}
	row := rowOf(t, r.finish(r.begin("alice")), "alice")
	if row.State != fleet.RelaunchRowHeld || row.Error != "" {
		t.Fatalf("row = %+v", row)
	}
	if got := r.texts("alice"); !slices.Equal(got, []string{"from alice"}) {
		t.Fatalf("alice reads %q", got)
	}
	if got := r.one.replyTool(t, bob, toBob, "for alice"); got.isError {
		t.Fatalf("reply = %+v", got)
	}
}

// A resumed session whose conversation the listing does not name is waited for,
// and after that ends resumed with nothing moved.
func TestRelaunchRequests_NoPositiveMatchMovesNothing(t *testing.T) {
	t.Run("never named", func(t *testing.T) {
		r := newRlReq(t)
		r.open("alice")
		bob := r.one.join(t, "bob")
		toBob := r.ask(r.token("alice"), r.one, "bob", "from alice")
		before := r.records()
		r.unnamed()
		run := r.begin("alice")
		r.until(run, "alice", fleet.RelaunchRowSettling)
		since := r.clock.now()
		row := rowOf(t, r.finish(run), "alice")
		if row.State != fleet.RelaunchRowResumed || !strings.Contains(row.Error, "not moved") {
			t.Fatalf("row = %+v", row)
		}
		if waited := r.clock.now().Sub(since); waited < relaunchSettleWait-2*time.Second {
			t.Fatalf("waited %s", waited)
		}
		if after := r.records(); after != before {
			t.Fatalf("records moved:\n%s\n%s", before, after)
		}
		if got := r.texts("alice"); len(got) != 0 {
			t.Fatalf("alice reads %q", got)
		}
		if got := r.one.replyTool(t, bob, toBob, "late"); got.Reason != fleet.ReasonSenderClosed {
			t.Fatalf("reply = %+v", got)
		}
	})
	t.Run("named after a while", func(t *testing.T) {
		r := newRlReq(t)
		r.open("alice")
		bob := r.one.join(t, "bob")
		toBob := r.ask(r.token("alice"), r.one, "bob", "from alice")
		reveal := r.unnamed()
		run := r.begin("alice")
		r.until(run, "alice", fleet.RelaunchRowSettling)
		for range 10 {
			r.step()
		}
		if got, _ := r.get(run); rowOf(t, got, "alice").State != fleet.RelaunchRowSettling {
			t.Fatalf("row = %+v", rowOf(t, got, "alice"))
		}
		reveal("alice")
		if row := rowOf(t, r.finish(run), "alice"); row.State != fleet.RelaunchRowResumed || row.Error != "" {
			t.Fatalf("row = %+v", row)
		}
		if got := r.one.replyTool(t, bob, toBob, "for alice"); got.isError {
			t.Fatalf("reply = %+v", got)
		}
	})
	t.Run("nothing to move", func(t *testing.T) {
		r := newRlReq(t)
		r.open("alice")
		r.unnamed()
		run := r.begin("alice")
		r.until(run, "alice", fleet.RelaunchRowSettling)
		r.step()
		got, _ := r.get(run)
		if row := rowOf(t, got, "alice"); row.State != fleet.RelaunchRowResumed || row.Error != "" {
			t.Fatalf("row = %+v", row)
		}
	})
}

// copyState is machine one's state directory as it stands.
func (r *rlReq) copyState() string {
	r.t.Helper()
	dir := r.t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(r.one.dir)); err != nil {
		r.t.Fatal(err)
	}
	return dir
}

// A restart at the move: before either document was written, between the two, and
// after both, with the row still settling each time (muster #766, #978).
func TestRelaunchRequests_ARestartAtTheMove(t *testing.T) {
	for _, c := range []struct {
		name    string
		written []string
	}{
		{"nothing written", nil},
		{"requests written", []string{requestStateName}},
		{"sent written", []string{sentStateName}},
		{"both written", []string{requestStateName, sentStateName}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRlReq(t)
			r.open("alice")
			bob := r.one.join(t, "bob")
			toBob := r.ask(r.token("alice"), r.one, "bob", "from alice")
			toAlice := r.ask2(r.one, bob, "alice", "from bob")
			sent := r.sentRead("alice")
			reveal := r.unnamed()
			run := r.begin("alice")
			r.until(run, "alice", fleet.RelaunchRowSettling)
			picture, left := r.copyState(), r.d.clone()

			reveal("alice")
			conv := r.conversation("alice")
			r.finish(run)
			for _, document := range c.written {
				raw, err := os.ReadFile(filepath.Join(r.one.dir, document+".json"))
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(picture, document+".json"), raw, 0o600); err != nil {
					t.Fatal(err)
				}
			}

			if err := r.one.svc.Close(); err != nil {
				t.Fatal(err)
			}
			r.one.dir, r.d = picture, &rlChat{rlDriver: left}
			r.setConversation("alice", conv)
			r.one.start(t)
			// Until the run goes on, the list shows what was written.
			if moved := slices.Contains(c.written, sentStateName); moved != (len(r.texts("alice")) == 1) {
				t.Fatalf("before the run goes on alice reads %q", r.texts("alice"))
			}
			if row := rowOf(t, r.finish(run), "alice"); row.State != fleet.RelaunchRowResumed || row.Error != "" {
				t.Fatalf("row = %+v", row)
			}
			r.one.svc.requests.mu.Lock()
			records := len(r.one.svc.requests.out) + len(r.one.svc.requests.in)
			r.one.svc.requests.mu.Unlock()
			if records != 4 {
				t.Fatalf("%d records", records)
			}
			if after := r.sentRead("alice"); after != sent {
				t.Fatalf("the sent list changed:\n%s\n%s", sent, after)
			}
			r.answersBoth(r.one, bob, toBob, toAlice)
		})
	}
}

// A session with nothing but sent messages is waited for too (muster #978).
func TestRelaunchSent_WithNoRequestRecords(t *testing.T) {
	r := newRlReq(t)
	r.open("alice")
	r.one.join(t, "bob")
	r.say(r.token("alice"), "fyi")
	sent := r.sentRead("alice")
	reveal := r.unnamed()
	run := r.begin("alice")
	r.until(run, "alice", fleet.RelaunchRowSettling)
	for range 5 {
		r.step()
	}
	if got, _ := r.get(run); rowOf(t, got, "alice").State != fleet.RelaunchRowSettling {
		t.Fatalf("row = %+v", rowOf(t, got, "alice"))
	}
	if got := r.texts("alice"); len(got) != 0 {
		t.Fatalf("moved before the proof: %q", got)
	}
	// What the new session sends meanwhile is listed after what moves.
	r.say(r.token("alice"), "while settling")
	reveal("alice")
	if row := rowOf(t, r.finish(run), "alice"); row.State != fleet.RelaunchRowResumed || row.Error != "" {
		t.Fatalf("row = %+v", row)
	}
	if got := r.texts("alice"); !slices.Equal(got, []string{"fyi", "while settling"}) {
		t.Fatalf("alice reads %q", got)
	}
	if first := r.sentRead("alice"); !strings.HasPrefix(first, strings.TrimSuffix(sent, "]")) {
		t.Fatalf("the moved entry changed:\n%s\n%s", sent, first)
	}
	// A second relaunch keeps all of it.
	r.started = nil
	reveal("alice")
	r.relaunch("alice")
	if got := r.texts("alice"); !slices.Equal(got, []string{"fyi", "while settling"}) {
		t.Fatalf("after a second relaunch alice reads %q", got)
	}
}

// A write of the sent list that fails is tried again, and a row that ends without
// it says that the sent messages stayed behind (muster #978).
func TestRelaunchSent_AFailedSave(t *testing.T) {
	for _, recovers := range []bool{true, false} {
		t.Run("recovers "+strconv.FormatBool(recovers), func(t *testing.T) {
			r := newRlReq(t)
			r.open("alice")
			bob := r.one.join(t, "bob")
			toBob := r.ask(r.token("alice"), r.one, "bob", "from alice")
			unblock := r.block(sentStateName)
			run := r.begin("alice")
			r.until(run, "alice", fleet.RelaunchRowSettling)
			for range 5 {
				r.step()
			}
			if got, _ := r.get(run); rowOf(t, got, "alice").State != fleet.RelaunchRowSettling {
				t.Fatalf("row = %+v", rowOf(t, got, "alice"))
			}
			if got := r.texts("alice"); len(got) != 0 {
				t.Fatalf("moved in memory: %q", got)
			}
			if recovers {
				unblock()
			}
			row := rowOf(t, r.finish(run), "alice")
			if row.State != fleet.RelaunchRowResumed {
				t.Fatalf("row = %+v", row)
			}
			want := []string{}
			if recovers {
				want = []string{"from alice"}
				if row.Error != "" {
					t.Fatalf("row = %+v", row)
				}
			} else if !strings.Contains(row.Error, "sent messages were not moved") || strings.Contains(row.Error, "request numbers") {
				t.Fatalf("row = %+v", row)
			}
			if got := r.texts("alice"); !slices.Equal(got, want) {
				t.Fatalf("alice reads %q", got)
			}
			// The request records did not wait for it.
			if got := r.one.replyTool(t, bob, toBob, "for alice"); got.isError {
				t.Fatalf("reply = %+v", got)
			}
		})
	}
}

func TestRelaunchRequests_AFailedSaveMovesNothing(t *testing.T) {
	r := newRlReq(t)
	r.open("alice")
	bob := r.one.join(t, "bob")
	toBob := r.ask(r.token("alice"), r.one, "bob", "from alice")
	before := r.records()
	// A directory with something in it where the document goes: no write
	// replaces it.
	path := filepath.Join(r.one.dir, requestStateName+".json")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(path, "in the way"), 0o700); err != nil {
		t.Fatal(err)
	}
	run := r.begin("alice")
	r.until(run, "alice", fleet.RelaunchRowSettling)
	for range 5 {
		r.step()
	}
	if got, _ := r.get(run); rowOf(t, got, "alice").State != fleet.RelaunchRowSettling {
		t.Fatalf("row = %+v", rowOf(t, got, "alice"))
	}
	if after := r.records(); after != before {
		t.Fatalf("records moved in memory:\n%s\n%s", before, after)
	}
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	if row := rowOf(t, r.finish(run), "alice"); row.State != fleet.RelaunchRowResumed || row.Error != "" {
		t.Fatalf("row = %+v", row)
	}
	if got := r.one.replyTool(t, bob, toBob, "for alice"); got.isError {
		t.Fatalf("reply = %+v", got)
	}
}

// From the close to the move, what would end in "closed" or "no such request" is
// answered retryable.
func TestRelaunchRequests_TheWindowIsRetryable(t *testing.T) {
	onBoth(t, func(t *testing.T, r *rlReq, to *chatMachine, bob string, toBob, toAlice int) {
		refused := func(where string, got toolAnswer) {
			t.Helper()
			if got.Reason != fleet.ReasonRelaunching {
				t.Errorf("%s: %+v", where, got)
			}
		}
		asked := 0
		r.d.beforeCreate = func(string) {
			asked++
			refused("closed, not created: reply to it", to.replyTool(t, bob, toBob, "early"))
		}
		// The new session is up and has its credential; nothing has moved.
		reveal := r.unnamed()
		run := r.begin("alice")
		r.until(run, "alice", fleet.RelaunchRowSettling)
		if asked != 1 {
			t.Fatalf("%d creates", asked)
		}
		refused("settling: reply to it", to.replyTool(t, bob, toBob, "early"))
		refused("settling: its reply", r.one.replyTool(t, r.token("alice"), toAlice, "early"))
		refused("settling: its read", r.one.tool(t, r.token("alice"), "read_answer", map[string]any{"number": toBob}))
		if n := r.d.reached("alice", "early"); n != 0 {
			t.Fatalf("%d written while relaunching", n)
		}
		reveal("alice")
		r.finish(run)
		if got := r.one.tool(t, r.token("alice"), "read_answer", map[string]any{"number": toBob}); got.isError {
			t.Errorf("read_answer after = %+v", got)
		}
		r.answersBoth(to, bob, toBob, toAlice)
	})
}

func TestRelaunchRequests_TheHandleIsNotOnTheWire(t *testing.T) {
	r := newRlReq(t)
	r.open("alice")
	handle, ok := r.one.store.HandleOf(rlKind, "alice")
	if !ok {
		t.Fatal("no credential")
	}
	run := r.begin("alice")
	r.finish(run)
	saved, err := os.ReadFile(filepath.Join(r.one.dir, relaunchStateName+".json"))
	if err != nil || !strings.Contains(string(saved), `"handle": "`+handle+`"`) {
		t.Fatalf("the handle is not saved with the run: %v", err)
	}
	if _, raw := r.get(run); strings.Contains(raw, handle) || strings.Contains(raw, `"handle"`) {
		t.Fatalf("the run shows the handle: %s", raw)
	}
}
