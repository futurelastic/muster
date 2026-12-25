package service

// muster #749: a message that waits for the receiver's next turn. The rig is
// mcp_test.go's two machines; its runtime keeps what waits in the same spool the
// real ones use, and a "turn" takes it.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/nextturn"
)

type turnBox struct {
	mu      sync.Mutex
	root    string
	refusal string
	max     int
	pollErr error
	// onPoll, when set, runs as a poll starts, before it looks.
	onPoll func(id string)
	// stageErr, when set, is asked about each message about to be staged.
	stageErr func(text string) error
	// runs is the run each name is on: a test changes it to stand for a new
	// session under an old name.
	runs map[string]string
	// live reports whether the runtime has a session of that id.
	live func(id string) bool
}

func newTurnBox(t *testing.T, live func(string) bool) *turnBox {
	return &turnBox{root: t.TempDir(), runs: map[string]string{}, live: live}
}

func (d *chatDriver) takeTurns(t *testing.T) {
	d.turns = newTurnBox(t, d.has)
}

// loseSpool throws away the runtime's own copy of everything waiting. Under the
// lock: the service's loop may be reading while it happens.
func (d *chatDriver) loseSpool(t *testing.T) {
	root := t.TempDir()
	d.turns.mu.Lock()
	defer d.turns.mu.Unlock()
	d.turns.root = root
}

func (d *chatDriver) Capabilities() fleet.DriverCapabilities {
	c := d.labelDriver.Capabilities()
	c.DeliversNextTurn = d.turns != nil
	return c
}

func (b *turnBox) set(f func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	f()
}

// alive asks the runtime whether it has the session. A test may replace how.
func (b *turnBox) alive(id string) bool {
	b.mu.Lock()
	live := b.live
	b.mu.Unlock()
	return live(id)
}

func (b *turnBox) run(id string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.runs[id]
}

func (b *turnBox) spoolOf(id, run string) nextturn.Spool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return nextturn.Spool{Dir: b.root + "/" + id + "@" + run}
}

func (d *chatDriver) spool(id string) nextturn.Spool { return d.turns.spoolOf(id, d.turns.run(id)) }

func (d *chatDriver) has(id string) bool {
	d.labelDriver.mu.Lock()
	defer d.labelDriver.mu.Unlock()
	_, ok := d.sessions[id]
	return ok
}

func (b *turnBox) NextTurnCheck(_ context.Context, ref fleet.SessionRef) (driver.NextTurnTarget, string, error) {
	if !b.alive(ref.ID) {
		return driver.NextTurnTarget{}, "", fleet.ErrNoSuchSession
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return driver.NextTurnTarget{MaxChars: b.max, Instance: b.runs[ref.ID]}, b.refusal, nil
}

func (b *turnBox) StageNextTurn(_ context.Context, ref fleet.SessionRef, msg driver.NextTurnMessage) error {
	b.mu.Lock()
	fail := b.stageErr
	b.mu.Unlock()
	if fail != nil {
		if err := fail(msg.Text); err != nil {
			return err
		}
	}
	if msg.Instance != b.run(ref.ID) {
		return fleet.ErrNoSuchSession
	}
	return b.spoolOf(ref.ID, msg.Instance).Stage(nextturn.Message{ID: msg.ID, Seq: msg.Seq, Text: msg.Text, ExpiresAt: msg.ExpiresAt})
}

func (b *turnBox) WithdrawNextTurn(ref fleet.SessionRef, instance, id string) bool {
	s := b.spoolOf(ref.ID, instance)
	return s.Withdraw(id)
}

func (b *turnBox) NextTurnPoll(_ context.Context, ref fleet.SessionRef, instance string) ([]driver.NextTurnResult, error) {
	b.mu.Lock()
	hook := b.onPoll
	b.mu.Unlock()
	if hook != nil {
		hook(ref.ID)
	}
	var out []driver.NextTurnResult
	for _, r := range b.spoolOf(ref.ID, instance).Results() {
		out = append(out, driver.NextTurnResult{ID: r.ID, Outcome: r.Outcome, Reason: r.Reason})
	}
	b.mu.Lock()
	err := b.pollErr
	current := b.runs[ref.ID] == instance
	b.mu.Unlock()
	if err == nil && (!current || !b.alive(ref.ID)) {
		err = fleet.ErrNoSuchSession
	}
	return out, err
}

func (b *turnBox) ForgetNextTurn(ref fleet.SessionRef, instance, id string) {
	b.spoolOf(ref.ID, instance).Forget(id)
}

func (d *chatDriver) NextTurnCheck(ctx context.Context, ref fleet.SessionRef) (driver.NextTurnTarget, string, error) {
	return d.turns.NextTurnCheck(ctx, ref)
}

func (d *chatDriver) StageNextTurn(ctx context.Context, ref fleet.SessionRef, msg driver.NextTurnMessage) error {
	return d.turns.StageNextTurn(ctx, ref, msg)
}

func (d *chatDriver) WithdrawNextTurn(ref fleet.SessionRef, instance, id string) bool {
	return d.turns.WithdrawNextTurn(ref, instance, id)
}

func (d *chatDriver) NextTurnPoll(ctx context.Context, ref fleet.SessionRef, instance string) ([]driver.NextTurnResult, error) {
	return d.turns.NextTurnPoll(ctx, ref, instance)
}

func (d *chatDriver) ForgetNextTurn(ref fleet.SessionRef, instance, id string) {
	// The staged spool may be gone with the runtime's state; nothing to drop then.
	d.turns.ForgetNextTurn(ref, instance, id)
}

// claim takes what waits, as a turn does, and reports nothing yet.
func (d *chatDriver) claim(id string) []nextturn.Message {
	return d.spool(id).Take(time.Now(), nextturn.Taken{}, nil)
}

// turn is a turn something else started: it reads what waits.
func (d *chatDriver) turn(t *testing.T, id string) []string {
	t.Helper()
	var texts []string
	for _, m := range d.claim(id) {
		texts = append(texts, m.Text)
		if err := d.spool(id).Finish(m.ID, fleet.OutcomeDelivered, ""); err != nil {
			t.Fatal(err)
		}
	}
	return texts
}

func waitingRig(t *testing.T) (*chatMachine, *chatMachine) {
	t.Helper()
	one, two := chatPair(t, false)
	one.d.takeTurns(t)
	two.d.takeTurns(t)
	return one, two
}

func (m *chatMachine) postTo(t *testing.T, token string, to *chatMachine, session string, body map[string]any) (int, []byte) {
	t.Helper()
	return labelCall(t, http.MethodPost, m.srv.URL+"/v1/machines/"+string(to.name)+"/sessions/"+session+"/input", token, body, nil)
}

func (m *chatMachine) waitFor(t *testing.T, token string, to *chatMachine, session, text string) fleet.DeliveryReceipt {
	t.Helper()
	code, raw := m.postTo(t, token, to, session, map[string]any{"text": text, "turn": "next"})
	var r fleet.DeliveryReceipt
	if code != http.StatusOK || json.Unmarshal(raw, &r) != nil {
		t.Fatalf("send %q = %d %s", text, code, raw)
	}
	return r
}

func (m *chatMachine) holdList(t *testing.T, token string, to *chatMachine, session string) []fleet.Hold {
	t.Helper()
	code, raw := labelCall(t, http.MethodGet, m.srv.URL+"/v1/machines/"+string(to.name)+"/sessions/"+session+"/holds", token, nil, nil)
	var l fleet.HoldList
	if code != http.StatusOK || json.Unmarshal(raw, &l) != nil {
		t.Fatalf("holds = %d %s", code, raw)
	}
	return l.Holds
}

func (m *chatMachine) holdState(t *testing.T, token string, to *chatMachine, session, id string) string {
	t.Helper()
	for _, h := range m.holdList(t, token, to, session) {
		if h.HoldID == id {
			return h.State + "/" + string(h.Outcome)
		}
	}
	return ""
}

func staged(d *chatDriver, id string, n int) func() bool {
	return func() bool { return d.spool(id).Waiting() == n }
}

func TestNextTurn_AnIdleSessionIsNotWrittenToAndTheNextTurnReadsIt(t *testing.T) {
	one, _ := waitingRig(t)
	alice := one.join(t, "alice")
	one.join(t, "bob")

	a := one.tool(t, alice, "send_message", map[string]any{"session": "bob", "text": "build is green", "turn": "next"})
	if a.isError || a.Outcome != fleet.OutcomeDeferred || a.HoldID == "" || a.Reply == nil || a.Reply.Number == 0 {
		t.Fatalf("send = %+v", a)
	}
	holdWait(t, "the message to be staged", staged(one.d, "bob", 1))
	if got := one.d.got("bob"); len(got) != 0 {
		t.Fatalf("an idle session was written to: %+v", got)
	}
	list := one.holdList(t, alice, one, "bob")
	if len(list) != 1 || list[0].Turn != "next" || list[0].State != fleet.HoldOpen || list[0].Position != 1 {
		t.Fatalf("holds = %+v", list)
	}

	texts := one.d.turn(t, "bob")
	if len(texts) != 1 || !strings.HasPrefix(texts[0], "[from #") || !strings.HasSuffix(texts[0], "build is green") ||
		!strings.Contains(strings.SplitN(texts[0], "\n", 2)[0], "alice") {
		t.Fatalf("the turn read %q", texts)
	}
	holdWait(t, "the delivery to be reported", func() bool {
		return one.holdState(t, alice, one, "bob", a.HoldID) == fleet.HoldReleased+"/delivered"
	})
	// The ending is recorded before the event goes out.
	holdWait(t, "the delivery event", func() bool { return len(holdEvents(one.svc, fleet.EventDeliveryReleased)) > 0 })
	released := holdEvents(one.svc, fleet.EventDeliveryReleased)
	if len(released) != 1 || released[0].Turn != "next" || released[0].HoldID != a.HoldID {
		t.Fatalf("events = %+v", released)
	}
}

func TestNextTurn_HoldsNothingBackAndArrivesInOrderAcrossARestart(t *testing.T) {
	one, _ := waitingRig(t)
	alice := one.join(t, "alice")
	carol := one.join(t, "carol")
	one.join(t, "bob")

	first := one.waitFor(t, alice, one, "bob", "first")
	one.waitFor(t, carol, one, "bob", "second")
	if repeat := one.waitFor(t, alice, one, "bob", "first"); repeat.HoldID != first.HoldID {
		t.Fatalf("a repeat was queued again: %+v", repeat)
	}
	// The same sender's ordinary send, made after, goes at once.
	code, raw := one.postTo(t, alice, one, "bob", map[string]any{"text": "now"})
	if code != http.StatusOK || !strings.Contains(string(raw), `"queued"`) {
		t.Fatalf("the ordinary send = %d %s", code, raw)
	}
	if got := one.d.got("bob"); len(got) != 1 || !strings.HasSuffix(got[0].text, "now") {
		t.Fatalf("delivered = %+v", got)
	}

	// The runtime's own copy is lost with the restart: the service's is what counts.
	one.d.loseSpool(t)
	one.restart(t)
	holdWait(t, "both to be staged again", staged(one.d, "bob", 2))
	texts := one.d.turn(t, "bob")
	if len(texts) != 2 || !strings.HasSuffix(texts[0], "first") || !strings.HasSuffix(texts[1], "second") ||
		!strings.Contains(texts[0], "alice") || !strings.Contains(texts[1], "carol") {
		t.Fatalf("the turn read %q", texts)
	}
}

func TestNextTurn_AnExpiredOneWasNeverWritten(t *testing.T) {
	one, _ := waitingRig(t)
	alice := one.join(t, "alice")
	one.join(t, "bob")
	one.svc.SetHoldExpiry(200 * time.Millisecond)

	r := one.waitFor(t, alice, one, "bob", "soon stale")
	holdWait(t, "the message to expire", func() bool {
		return one.holdState(t, alice, one, "bob", r.HoldID) == fleet.HoldExpired+"/"
	})
	if texts := one.d.turn(t, "bob"); len(texts) != 0 {
		t.Fatalf("an expired message was read: %q", texts)
	}
	if got := one.d.got("bob"); len(got) != 0 {
		t.Fatalf("an expired message was written: %+v", got)
	}
}

func TestNextTurn_Cancel(t *testing.T) {
	one, _ := waitingRig(t)
	one.join(t, "bob")
	cancel := func(token, id string) int {
		code, _ := labelCall(t, http.MethodDelete, one.srv.URL+"/v1/machines/one/sessions/bob/holds/"+id, token, nil, nil)
		return code
	}

	r := one.waitFor(t, "op-token", one, "bob", "never mind")
	holdWait(t, "staged", staged(one.d, "bob", 1))
	if code := cancel("two-token", r.HoldID); code != http.StatusNotFound {
		t.Fatalf("another principal's cancel = %d", code)
	}
	if code := cancel("op-token", r.HoldID); code != http.StatusOK {
		t.Fatalf("cancel = %d", code)
	}
	if texts := one.d.turn(t, "bob"); len(texts) != 0 {
		t.Fatalf("a cancelled message was read: %q", texts)
	}
	if st := one.holdState(t, "op-token", one, "bob", r.HoldID); st != fleet.HoldCancelled+"/" {
		t.Fatalf("state = %q", st)
	}

	// One a turn has already taken cannot be taken back.
	r = one.waitFor(t, "op-token", one, "bob", "too late")
	holdWait(t, "staged", staged(one.d, "bob", 1))
	one.d.claim("bob")
	if code := cancel("op-token", r.HoldID); code != http.StatusConflict {
		t.Fatalf("cancel of a taken message = %d", code)
	}
}

func TestNextTurn_RefusedAndNeverSentAsAnOrdinaryMessage(t *testing.T) {
	one, _ := waitingRig(t)
	one.join(t, "bob")
	send := func(body map[string]any) (int, string) {
		code, raw := one.postTo(t, "op-token", one, "bob", body)
		return code, string(raw)
	}
	for name, body := range map[string]map[string]any{
		"an unknown value": {"text": "x", "turn": "later"},
		"submit:false":     {"text": "x", "turn": "next", "submit": false},
		"a resume flag":    {"text": "x", "turn": "next", "resumeIfStranded": true},
		"expect":           {"text": "x", "turn": "next", "expect": "d"},
		"a route":          {"text": "x", "turn": "next", "route": "terminal"},
	} {
		if code, raw := send(body); code != http.StatusBadRequest {
			t.Errorf("%s = %d %s", name, code, raw)
		}
	}

	one.d.turns.set(func() { one.d.turns.refusal = "this session was started without the hook" })
	if code, raw := send(map[string]any{"text": "x", "turn": "next"}); code != http.StatusOK ||
		!strings.Contains(raw, `"refused"`) || !strings.Contains(raw, "without the hook") {
		t.Errorf("a session that cannot = %d %s", code, raw)
	}
	one.d.turns.set(func() { one.d.turns.refusal, one.d.turns.max = "", 40 })
	if code, raw := send(map[string]any{"text": strings.Repeat("y", 100), "turn": "next"}); code != http.StatusOK ||
		!strings.Contains(raw, `"refused"`) || !strings.Contains(raw, "at most 40") {
		t.Errorf("too long = %d %s", code, raw)
	}
	one.d.turns = nil // a runtime that cannot
	if code, raw := send(map[string]any{"text": "x", "turn": "next"}); code != http.StatusNotImplemented {
		t.Errorf("a runtime that cannot = %d %s", code, raw)
	}
	if got := one.d.got("bob"); len(got) != 0 {
		t.Errorf("a refused message was sent: %+v", got)
	}
	if list := one.holdList(t, "op-token", one, "bob"); len(list) != 0 {
		t.Errorf("a refused message was kept: %+v", list)
	}
}

func TestNextTurn_FollowsARenameAndEndsWithItsSession(t *testing.T) {
	one, _ := waitingRig(t)
	one.join(t, "bob")
	r := one.waitFor(t, "op-token", one, "bob", "follow me")
	holdWait(t, "staged", staged(one.d, "bob", 1))
	one.rename(t, "bob", "robert")
	holdWait(t, "staged under the new name", staged(one.d, "robert", 1))
	if st := one.holdState(t, "op-token", one, "robert", r.HoldID); st != fleet.HoldOpen+"/" {
		t.Fatalf("after a rename: %q", st)
	}
	one.close(t, "robert")
	if st := one.holdState(t, "op-token", one, "robert", r.HoldID); st != fleet.HoldEnded+"/" {
		t.Fatalf("after a close: %q", st)
	}
}

func TestNextTurn_ASessionThatIsGoneOrCannotBeSeen(t *testing.T) {
	one, _ := waitingRig(t)
	one.join(t, "bob")
	one.join(t, "carl")

	// Not seen is not gone: nothing is staged and nothing ends.
	one.d.turns.mu.Lock()
	one.d.turns.pollErr = errors.New("the listing failed")
	one.d.turns.mu.Unlock()
	r := one.waitFor(t, "op-token", one, "bob", "wait")
	time.Sleep(50 * time.Millisecond)
	if n := one.d.spool("bob").Waiting(); n != 0 {
		t.Fatalf("staged %d into a session that could not be looked at", n)
	}
	if st := one.holdState(t, "op-token", one, "bob", r.HoldID); st != fleet.HoldOpen+"/" {
		t.Fatalf("state = %q", st)
	}
	one.d.turns.mu.Lock()
	one.d.turns.pollErr = nil
	one.d.turns.mu.Unlock()
	holdWait(t, "staged once it can be seen", staged(one.d, "bob", 1))

	one.d.drop("bob")
	holdWait(t, "the message to end with its session", func() bool {
		return one.holdState(t, "op-token", one, "bob", r.HoldID) == fleet.HoldEnded+"/"
	})

	// One already being written when the session went may have arrived.
	r = one.waitFor(t, "op-token", one, "carl", "maybe")
	holdWait(t, "staged", staged(one.d, "carl", 1))
	one.d.claim("carl")
	one.d.drop("carl")
	holdWait(t, "unknown", func() bool {
		return one.holdState(t, "op-token", one, "carl", r.HoldID) == fleet.HoldReleased+"/unknown"
	})
}

func TestNextTurn_AcrossAPeerTheOwningMachineKeepsIt(t *testing.T) {
	one, two := waitingRig(t)
	alice := one.join(t, "alice")
	two.join(t, "bob")

	a := one.tool(t, alice, "send_message", map[string]any{"session": "bob", "machine": "two", "text": "over there", "turn": "next"})
	if a.isError || a.Outcome != fleet.OutcomeDeferred || a.HoldID == "" {
		t.Fatalf("send = %+v", a)
	}
	holdWait(t, "staged on the owning machine", staged(two.d, "bob", 1))
	if one.svc.openWaiting() {
		t.Error("the relaying machine kept a message for a session it does not own")
	}
	if got := two.d.got("bob"); len(got) != 0 {
		t.Fatalf("written: %+v", got)
	}
	texts := two.d.turn(t, "bob")
	if len(texts) != 1 || !strings.HasSuffix(texts[0], "over there") || !strings.Contains(texts[0], "alice") {
		t.Fatalf("the turn read %q", texts)
	}
	holdWait(t, "the sender to read how it ended", func() bool {
		return one.holdState(t, alice, two, "bob", a.HoldID) == fleet.HoldReleased+"/delivered"
	})
	// Another session's list on the same relay does not show it.
	carol := one.join(t, "carol")
	if list := one.holdList(t, carol, two, "bob"); len(list) != 0 {
		t.Errorf("another session reads %+v", list)
	}
}

func TestNextTurn_APeerThatPredatesItIsNotSentTheMessage(t *testing.T) {
	one, two := waitingRig(t)
	two.join(t, "bob")
	posted := 0
	two.intercept(func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		if r.Method == http.MethodPost {
			posted++
		}
		if r.URL.Path != "/v1/health" {
			next.ServeHTTP(w, r)
			return
		}
		rec := httptest.NewRecorder()
		next.ServeHTTP(rec, r)
		var h map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &h)
		delete(h, "supportsNextTurn")
		w.WriteHeader(rec.Code)
		_ = json.NewEncoder(w).Encode(h)
	})
	code, raw := one.postTo(t, "op-token", two, "bob", map[string]any{"text": "x", "turn": "next"})
	if code != http.StatusNotImplemented || !strings.Contains(string(raw), "older build") {
		t.Fatalf("send to an old peer = %d %s", code, raw)
	}
	if posted != 0 || len(two.d.got("bob")) != 0 || two.d.spool("bob").Waiting() != 0 || two.svc.openWaiting() {
		t.Fatalf("something reached the old peer: posts=%d got=%+v", posted, two.d.got("bob"))
	}
}
