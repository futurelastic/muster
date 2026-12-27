package service

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/peerkey"
)

// muster #638: a session is answered by request number. The rig is mcp_test.go's.

// held waits for every hold of the session on m to have ended.
func (m *chatMachine) holdsEnded(t *testing.T, id string) {
	t.Helper()
	eventually(t, "the holds of "+id+" to end", func() bool { return !m.svc.holds.openFor(id) })
}

// answered reports, for each request m sent, whether a reply to it was accepted.
func (m *chatMachine) answered() []bool {
	m.svc.requests.mu.Lock()
	defer m.svc.requests.mu.Unlock()
	var out []bool
	for _, r := range m.svc.requests.out {
		out = append(out, r.AnsweredAt != nil)
	}
	return out
}

func (m *chatMachine) inbound() int {
	m.svc.requests.mu.Lock()
	defer m.svc.requests.mu.Unlock()
	return len(m.svc.requests.in)
}

// both runs a case with the receiver on the sender's machine and on a peer.
func both(t *testing.T, signed bool, run func(t *testing.T, one, peer *chatMachine)) {
	t.Helper()
	for _, where := range []string{"local", "peer"} {
		t.Run(where, func(t *testing.T) {
			one, two := chatPair(t, signed)
			to := one
			if where == "peer" {
				to = two
			}
			run(t, one, to)
		})
	}
}

// ---- 4 ----

func TestReply_ReachesTheSender(t *testing.T) {
	for _, what := range []string{"rename", "restart", "both"} {
		t.Run(what, func(t *testing.T) {
			both(t, false, func(t *testing.T, one, to *chatMachine) {
				alice := one.join(t, "alice")
				bob := to.join(t, "bob")
				if a := one.send(t, alice, to, "bob", "ping"); a.isError || a.Reply == nil || a.Reply.Number != 1 {
					t.Fatalf("send = %+v %+v", a, a.Reply)
				}
				sender := "alice"
				if what != "restart" {
					one.rename(t, "alice", "alice2")
					sender = "alice2"
				}
				if what != "rename" {
					one.restart(t)
					if to != one {
						to.restart(t)
					}
				}
				a := to.replyTool(t, bob, 1, "pong")
				if a.isError || a.Outcome != fleet.OutcomeQueued || a.Reply != nil {
					t.Fatalf("reply = %+v", a)
				}
				got := one.d.got(sender)
				if len(got) != 1 || got[0].text != "pong" || got[0].opts.From == nil || got[0].opts.From.Session != "bob" ||
					got[0].opts.From.Machine != to.name || got[0].opts.ReplyNumber != 0 {
					t.Fatalf("%s received %+v", sender, got)
				}
				if answered := one.answered(); len(answered) != 1 || !answered[0] {
					t.Fatalf("the request is not marked answered: %v", answered)
				}
			})
		})
	}
}

// ---- 5 ----

func TestReply_AClosedSenderIsRefused(t *testing.T) {
	for _, how := range []string{"closed by the API", "ended outside"} {
		for _, again := range []bool{false, true} {
			name := how
			if again {
				name += ", name reused"
			}
			t.Run(name, func(t *testing.T) {
				both(t, false, func(t *testing.T, one, to *chatMachine) {
					alice := one.join(t, "alice")
					bob := to.join(t, "bob")
					one.send(t, alice, to, "bob", "ping")
					if how == "ended outside" {
						one.d.drop("alice")
					} else {
						one.close(t, "alice")
					}
					if again {
						one.join(t, "alice")
					}
					a := to.replyTool(t, bob, 1, "pong")
					if !a.isError || a.Kind != fleet.ErrorNotFound || a.Reason != fleet.ReasonSenderClosed {
						t.Fatalf("reply to a closed sender = %+v", a)
					}
					if got := one.d.got("alice"); len(got) != 0 {
						t.Fatalf("the reply reached somebody: %+v", got)
					}
				})
			})
		}
		t.Run(how+", a held reply", func(t *testing.T) {
			both(t, false, func(t *testing.T, one, to *chatMachine) {
				alice := one.join(t, "alice")
				bob := to.join(t, "bob")
				one.send(t, alice, to, "bob", "ping")
				one.d.setMode("alice", "busy")
				if a := to.replyTool(t, bob, 1, "pong"); a.Outcome != fleet.OutcomeDeferred {
					t.Fatalf("reply to a busy sender = %+v", a)
				}
				if how == "ended outside" {
					one.d.drop("alice")
				} else {
					one.close(t, "alice")
				}
				one.join(t, "alice")
				one.d.setMode("alice", "")
				one.holdsEnded(t, "alice")
				if got := one.d.got("alice"); len(got) != 0 {
					t.Fatalf("the held reply reached somebody: %+v", got)
				}
			})
		})
	}
}

// takenAtTheWrite arms m so that the next write to id finds another session
// under that name: the sender ends outside the service, and a new session takes
// the name, after every check the service made and before the text is written
// (muster #938). The hook is set here, before anything else runs, and does
// nothing until it is armed.
func (m *chatMachine) takenAtTheWrite(t *testing.T, id string) (arm func(replace func())) {
	t.Helper()
	var pending atomic.Pointer[func()]
	m.d.onSend = func(to string) {
		if to != id {
			return
		}
		if replace := pending.Swap(nil); replace != nil {
			(*replace)()
		}
	}
	return func(replace func()) { pending.Store(&replace) }
}

func TestReply_ANameTakenAtTheWriteGetsNothing(t *testing.T) {
	t.Run("a reply", func(t *testing.T) {
		both(t, false, func(t *testing.T, one, to *chatMachine) {
			arm := one.takenAtTheWrite(t, "alice")
			alice := one.join(t, "alice")
			bob := to.join(t, "bob")
			one.send(t, alice, to, "bob", "ping")
			arm(func() { one.d.drop("alice"); one.join(t, "alice") })
			a := to.replyTool(t, bob, 1, "pong")
			if !a.isError || a.Kind != fleet.ErrorNotFound || a.Reason != fleet.ReasonSenderClosed {
				t.Fatalf("reply to a closed sender = %+v", a)
			}
			if got := one.d.got("alice"); len(got) != 0 {
				t.Fatalf("the reply reached somebody: %+v", got)
			}
		})
	})
	t.Run("a held reply", func(t *testing.T) {
		both(t, false, func(t *testing.T, one, to *chatMachine) {
			arm := one.takenAtTheWrite(t, "alice")
			sub, _, _ := one.svc.events.add(ScopeLocal, driver.SubscribeFilter{}, 0, "")
			defer one.svc.events.remove(sub.id)
			alice := one.join(t, "alice")
			bob := to.join(t, "bob")
			one.send(t, alice, to, "bob", "ping")
			one.d.setMode("alice", "busy")
			if a := to.replyTool(t, bob, 1, "pong"); a.Outcome != fleet.OutcomeDeferred {
				t.Fatalf("reply to a busy sender = %+v", a)
			}
			arm(func() {
				one.d.drop("alice")
				one.join(t, "alice")
				one.d.setMode("alice", "")
			})
			one.holdsEnded(t, "alice")
			if got := one.d.got("alice"); len(got) != 0 {
				t.Fatalf("the held reply reached somebody: %+v", got)
			}
			if why := endingReason(t, sub.ch); why != "the session being answered has closed" {
				t.Fatalf("the hold ended as %q", why)
			}
		})
	})
	// The sender is still open under another name: the reply follows it there.
	t.Run("renamed and the name taken", func(t *testing.T) {
		both(t, false, func(t *testing.T, one, to *chatMachine) {
			arm := one.takenAtTheWrite(t, "alice")
			alice := one.join(t, "alice")
			bob := to.join(t, "bob")
			one.send(t, alice, to, "bob", "ping")
			arm(func() {
				one.rename(t, "alice", "alice2")
				one.join(t, "alice")
			})
			if a := to.replyTool(t, bob, 1, "pong"); a.isError || a.Outcome != fleet.OutcomeDeferred {
				t.Fatalf("reply to a sender renamed at the write = %+v", a)
			}
			eventually(t, "the reply to reach the renamed sender", func() bool { return len(one.d.got("alice2")) == 1 })
			if got := one.d.got("alice"); len(got) != 0 {
				t.Fatalf("the new session of the old name received %+v", got)
			}
		})
	})
}

// A held message that carries a number is for the session it was addressed to.
func TestHold_ANumberedMessageIsNotWrittenToTheNextSessionOfTheName(t *testing.T) {
	both(t, false, func(t *testing.T, one, to *chatMachine) {
		arm := to.takenAtTheWrite(t, "bob")
		alice := one.join(t, "alice")
		to.join(t, "bob")
		to.d.setMode("bob", "busy")
		if a := one.send(t, alice, to, "bob", "ping"); a.Outcome != fleet.OutcomeDeferred {
			t.Fatalf("send to a busy session = %+v", a)
		}
		arm(func() {
			to.d.drop("bob")
			to.join(t, "bob")
			to.d.setMode("bob", "")
		})
		to.holdsEnded(t, "bob")
		if got := to.d.got("bob"); len(got) != 0 {
			t.Fatalf("the held message reached somebody: %+v", got)
		}
	})
}

// A reply over the receiver's message bound is kept for the sender's next turn.
// Which run that is, is read by name, so the sender is verified again after it.
func TestReply_KeptOverTheBoundIsNotKeptForTheNextSessionOfTheName(t *testing.T) {
	both(t, false, func(t *testing.T, one, to *chatMachine) {
		one.d.takeTurns(t)
		alice := one.join(t, "alice")
		bob := to.join(t, "bob")
		one.send(t, alice, to, "bob", "ping")
		one.svc.SetSessionMessagesPerHour(1)
		to.svc.SetSessionMessagesPerHour(1)
		if a := to.replyTool(t, bob, 1, "takes the hour's one place"); a.isError || a.Outcome != fleet.OutcomeQueued {
			t.Fatalf("the first reply = %+v", a)
		}
		var armed atomic.Bool
		one.d.turns.set(func() {
			one.d.turns.live = func(id string) bool {
				if id == "alice" && armed.CompareAndSwap(true, false) {
					one.d.drop("alice")
					one.join(t, "alice")
				}
				return one.d.has(id)
			}
		})
		armed.Store(true)
		a := to.replyTool(t, bob, 1, "pong")
		if !a.isError || a.Kind != fleet.ErrorNotFound || a.Reason != fleet.ReasonSenderClosed {
			t.Fatalf("reply to a sender that closed while it was being kept = %+v", a)
		}
		if q := one.svc.waiting.queueOf("alice"); len(q) != 0 {
			t.Fatalf("the reply is waiting for the new session: %+v", q)
		}
	})
}

// endingReason is why the first hold to end ended.
func endingReason(t *testing.T, events <-chan fleet.Event) string {
	t.Helper()
	for {
		select {
		case e := <-events:
			if e.Kind == fleet.EventDeliveryEnded {
				return e.Payload.(fleet.DeliveryHoldPayload).Reason
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no hold ended")
		}
	}
}

// ---- 6 ----

func TestReply_NoNumberSaysWhy(t *testing.T) {
	delivered := func(t *testing.T, to *chatMachine, a toolAnswer, why string) {
		t.Helper()
		if a.isError || a.Outcome != fleet.OutcomeQueued || a.Reply == nil || a.Reply.Number != 0 || !strings.Contains(a.Reply.Reason, why) {
			t.Fatalf("send = %+v reply=%+v, want a reason containing %q", a, a.Reply, why)
		}
		got := to.d.got("bob")
		if len(got) != 1 || got[0].opts.ReplyNumber != 0 || to.inbound() != 0 {
			t.Fatalf("bob received %+v with %d inbound records", got, to.inbound())
		}
	}
	t.Run("this machine lets the target send nothing", func(t *testing.T) {
		one, two := chatPair(t, false, func(one, _ *Config) { one.Principals[0].Grants = []Grant{GrantRead, GrantRelay} })
		alice := one.join(t, "alice")
		two.join(t, "bob")
		delivered(t, two, one.send(t, alice, two, "bob", "ping"), "does not let")
	})
	t.Run("the receiver has no credential", func(t *testing.T) {
		both(t, false, func(t *testing.T, one, to *chatMachine) {
			alice := one.join(t, "alice")
			to.d.put("bob")
			delivered(t, to, one.send(t, alice, to, "bob", "ping"), "no credential")
		})
	})
	t.Run("the peer ignores the header", func(t *testing.T) {
		one, two := chatPair(t, false)
		alice := one.join(t, "alice")
		two.join(t, "bob")
		two.intercept(func(w http.ResponseWriter, r *http.Request, mux http.Handler) {
			r.Header.Del(peerkey.ReplyRequestHeader)
			mux.ServeHTTP(w, r)
		})
		delivered(t, two, one.send(t, alice, two, "bob", "ping"), "gave no reply number")
	})
}

// ---- 6b ----

func TestReply_SameWordsToTwoRequestsAreTwoReplies(t *testing.T) {
	both(t, false, func(t *testing.T, one, to *chatMachine) {
		alice := one.join(t, "alice")
		bob := to.join(t, "bob")
		one.send(t, alice, to, "bob", "question three")
		one.send(t, alice, to, "bob", "question four")
		one.d.setMode("alice", "busy")

		first := to.replyTool(t, bob, 1, "done")
		second := to.replyTool(t, bob, 2, "done")
		repeat := to.replyTool(t, bob, 2, "done")
		if first.Outcome != fleet.OutcomeDeferred || second.Outcome != fleet.OutcomeDeferred || first.HoldID == second.HoldID {
			t.Fatalf("two replies = %+v and %+v, want two holds", first, second)
		}
		if repeat.HoldID != second.HoldID {
			t.Fatalf("a repeated reply = %+v, want the hold %s", repeat, second.HoldID)
		}
		one.d.setMode("alice", "")
		one.svc.kickHolds()
		one.holdsEnded(t, "alice")
		got := one.d.got("alice")
		if len(got) != 2 || got[0].opts.ReplyTo == got[1].opts.ReplyTo || got[0].text != "done" || got[1].text != "done" {
			t.Fatalf("alice received %+v, want one reply to each request in order", got)
		}
		eventually(t, "both requests to be marked answered", func() bool {
			a := one.answered()
			return len(a) == 2 && a[0] && a[1]
		})
	})
}

// ---- 7 ----

// lose serves the peer's next request and then drops the answer.
func lose(m *chatMachine) {
	var once sync.Once
	m.intercept(func(w http.ResponseWriter, r *http.Request, mux http.Handler) {
		lost := false
		if r.Method == http.MethodPost {
			once.Do(func() { lost = true })
		}
		if lost {
			mux.ServeHTTP(httptest.NewRecorder(), r)
			panic(http.ErrAbortHandler)
		}
		mux.ServeHTTP(w, r)
	})
}

func TestReply_AfterThePeersAnswerWasLost(t *testing.T) {
	one, two := chatPair(t, false)
	alice := one.join(t, "alice")
	bob := two.join(t, "bob")
	lose(two)
	if a := one.send(t, alice, two, "bob", "ping"); !a.isError && a.Outcome != fleet.OutcomeUnknown {
		t.Fatalf("a send whose answer was lost = %+v", a)
	}
	if got := two.d.got("bob"); len(got) != 1 || got[0].opts.ReplyNumber != 1 {
		t.Fatalf("bob received %+v", got)
	}
	if a := two.replyTool(t, bob, 1, "pong"); a.isError || len(one.d.got("alice")) != 1 {
		t.Fatalf("reply after a lost answer = %+v, alice got %+v", a, one.d.got("alice"))
	}
}

// ---- 8 and 9 ----

func TestReply_AfterUnknownThenARefusedRetry(t *testing.T) {
	both(t, false, func(t *testing.T, one, to *chatMachine) {
		alice := one.join(t, "alice")
		bob := to.join(t, "bob")
		to.d.setMode("bob", "unknown")
		if a := one.send(t, alice, to, "bob", "ping"); a.Outcome != fleet.OutcomeUnknown {
			t.Fatalf("send = %+v", a)
		}
		to.d.setMode("bob", "refused")
		if a := one.send(t, alice, to, "bob", "ping"); a.Outcome != fleet.OutcomeRefused {
			t.Fatalf("retry = %+v", a)
		}
		if a := to.replyTool(t, bob, 1, "pong"); a.isError || len(one.d.got("alice")) != 1 {
			t.Fatalf("reply = %+v, alice got %+v", a, one.d.got("alice"))
		}
	})
}

func TestRequest_ARepeatKeepsItsNumber(t *testing.T) {
	both(t, false, func(t *testing.T, one, to *chatMachine) {
		alice := one.join(t, "alice")
		to.join(t, "bob")
		to.d.setMode("bob", "unknown")
		first := one.send(t, alice, to, "bob", "ping")
		to.d.setMode("bob", "")
		second := one.send(t, alice, to, "bob", "ping")
		third := one.send(t, alice, to, "bob", "ping")
		if first.Reply == nil || second.Reply == nil || third.Reply == nil {
			t.Fatalf("replies = %+v %+v %+v", first.Reply, second.Reply, third.Reply)
		}
		if second.Reply.Number != first.Reply.Number || second.Reply.Request != first.Reply.Request {
			t.Fatalf("a repeat of an unconfirmed send got %+v, want %+v", second.Reply, first.Reply)
		}
		if third.Reply.Number == second.Reply.Number || third.Reply.Request == second.Reply.Request {
			t.Fatalf("a repeat after a confirmed send reused %+v", third.Reply)
		}
	})
}

// ---- 10 ----

func TestRequest_WhenNoneIsRecorded(t *testing.T) {
	one, _ := chatPair(t, false)
	alice := one.join(t, "alice")
	bob := one.join(t, "bob")
	carol := one.join(t, "carol")

	a := one.tool(t, alice, "send_message", map[string]any{"session": "bob", "text": "no answer wanted", "expectsReply": false})
	if a.Outcome != fleet.OutcomeQueued || a.Reply != nil || one.inbound() != 0 || len(one.answered()) != 0 {
		t.Fatalf("expectsReply false = %+v, %d inbound, %d outbound", a, one.inbound(), len(one.answered()))
	}

	one.send(t, alice, one, "bob", "ping")
	one.replyTool(t, bob, 1, "pong")
	if one.inbound() != 1 || len(one.answered()) != 1 {
		t.Fatalf("a reply recorded a request: %d inbound, %d outbound", one.inbound(), len(one.answered()))
	}

	if a := one.replyTool(t, carol, 1, "me too"); !a.isError || a.Reason != fleet.ReasonNoSuchRequest {
		t.Fatalf("another session used a number not its own: %+v", a)
	}
	// Nor can it name the request on the reply route.
	request := one.svc.requests.in[0].Request
	code, raw := labelCall(t, http.MethodPost, one.srv.URL+"/v1/machines/one/requests/"+request+"/input", carol,
		map[string]any{"text": "me too"}, nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("another session answered a request it did not receive: %d %s", code, raw)
	}

	// A held reply that expires was not accepted: the request stays unanswered.
	one.svc.SetHoldExpiry(20 * time.Millisecond)
	one.send(t, alice, one, "bob", "again")
	one.d.setMode("alice", "busy")
	if a := one.replyTool(t, bob, 2, "later"); a.Outcome != fleet.OutcomeDeferred {
		t.Fatalf("reply = %+v", a)
	}
	one.holdsEnded(t, "alice")
	if got := one.answered(); got[len(got)-1] {
		t.Fatalf("an expired reply marked its request answered: %v", got)
	}
}

// ---- 11 ----

func TestRequest_TheCapDropsAnsweredThenOldest(t *testing.T) {
	rs := newRequestStore()
	open := func(text string) string {
		t.Helper()
		r, ok, err := rs.open("h", "m", "s", text, true)
		if err != nil || !ok {
			t.Fatal(ok, err)
		}
		return r.ID
	}
	has := func(id string) bool { _, ok := rs.outbound(id); return ok }

	var ids []string
	for i := range requestsPerSession {
		ids = append(ids, open(strings.Repeat("x", i+1)))
	}
	delivered := open("delivered")
	rs.confirm(delivered)
	if has(ids[0]) || !has(delivered) {
		t.Fatal("the oldest record was not the one dropped")
	}
	open("next")
	if !has(delivered) || has(ids[1]) {
		t.Fatal("a new delivered request did not survive the next one")
	}
	rs.answeredOutbound(ids[50])
	open("one more")
	if has(ids[50]) || !has(ids[2]) {
		t.Fatal("an answered record was not dropped first")
	}
	other, _, _ := rs.open("other", "m", "s", "y", true)
	if !has(other.ID) || len(rs.out) != requestsPerSession+1 {
		t.Fatalf("the cap is not per session: %d records", len(rs.out))
	}
}

// ---- 12 ----

func TestHolds_FollowARename(t *testing.T) {
	one, _ := chatPair(t, false)
	alice := one.join(t, "alice")
	bob := one.join(t, "bob")
	one.send(t, alice, one, "bob", "ping")

	one.d.setMode("alice", "busy")
	code, raw := labelCall(t, http.MethodPost, one.srv.URL+"/v1/machines/one/sessions/alice/input", "op-token",
		map[string]any{"text": "ordinary"}, nil)
	if code != http.StatusOK || !strings.Contains(string(raw), `"deferred"`) {
		t.Fatalf("send = %d %s", code, raw)
	}
	if a := one.replyTool(t, bob, 1, "pong"); a.Outcome != fleet.OutcomeDeferred {
		t.Fatalf("reply = %+v", a)
	}
	one.d.setMode("alice2", "busy")
	one.rename(t, "alice", "alice2")
	one.d.setMode("alice2", "")
	one.svc.kickHolds()
	eventually(t, "both to arrive under the new name", func() bool {
		got := one.d.got("alice2")
		return len(got) == 2 && got[0].text == "ordinary" && got[1].text == "pong"
	})
}

// ---- 13 and 14 ----

// header records the reply-request header the machine's peer sends it, and lets
// alter change it on the way in.
type header struct {
	mu    sync.Mutex
	seen  []string
	alter func(string) string
}

func (h *header) on(m *chatMachine) {
	m.intercept(func(w http.ResponseWriter, r *http.Request, mux http.Handler) {
		if r.Method == http.MethodPost {
			h.mu.Lock()
			got := r.Header.Get(peerkey.ReplyRequestHeader)
			h.seen = append(h.seen, got)
			if h.alter != nil {
				if next := h.alter(got); next != "" {
					r.Header.Set(peerkey.ReplyRequestHeader, next)
				}
			}
			h.mu.Unlock()
		}
		mux.ServeHTTP(w, r)
	})
}

func TestSigned_AnAlteredReplyRequestIsNotHonoured(t *testing.T) {
	one, two := chatPair(t, true)
	alice := one.join(t, "alice")
	two.join(t, "bob")
	h := &header{}
	h.on(two)

	if a := one.send(t, alice, two, "bob", "unaltered"); a.Reply == nil || a.Reply.Number != 1 || two.inbound() != 1 {
		t.Fatalf("an unaltered request = %+v %+v", a, a.Reply)
	}
	genuine := h.seen[0]
	value, signature, ok := strings.Cut(genuine, "; ")
	if !ok {
		t.Fatalf("a signed peer sent %q", genuine)
	}
	otherValue := peerkey.EncodeExtension([]byte(strings.Repeat("ab", 16)))
	for i, c := range []struct {
		name  string
		alter func(string) string
	}{
		{"a changed value", func(string) string {
			_, sig, _ := strings.Cut(h.seen[len(h.seen)-1], "; ")
			return otherValue + "; " + sig
		}},
		{"another request's signature", func(string) string { return value + "; " + signature }},
		{"no signature", func(got string) string { v, _, _ := strings.Cut(got, "; "); return v }},
	} {
		h.alter = c.alter
		text := "altered: " + c.name
		a := one.send(t, alice, two, "bob", text)
		h.alter = nil
		got := two.d.got("bob")
		if a.Outcome != fleet.OutcomeQueued || a.Reply == nil || a.Reply.Number != 0 || !strings.Contains(a.Reply.Reason, "did not verify") {
			t.Fatalf("%s: %+v %+v", c.name, a, a.Reply)
		}
		if len(got) != i+2 || got[i+1].text != text || got[i+1].opts.ReplyNumber != 0 || two.inbound() != 1 {
			t.Fatalf("%s: bob received %+v, %d inbound", c.name, got, two.inbound())
		}
	}

	// Added to a request that carried none.
	h.alter = func(string) string { return genuine }
	a := one.tool(t, alice, "send_message", map[string]any{"session": "bob", "machine": "two", "text": "added", "expectsReply": false})
	h.alter = nil
	got := two.d.got("bob")
	if a.Outcome != fleet.OutcomeQueued || got[len(got)-1].opts.ReplyNumber != 0 || two.inbound() != 1 {
		t.Fatalf("an added header = %+v, %d inbound", a, two.inbound())
	}
	if a.Reply == nil || !strings.Contains(a.Reply.Reason, "did not verify") {
		t.Fatalf("an added header: the receipt does not say why: %+v", a.Reply)
	}
}

func TestSigned_ATokenPeerSendsItsReplyRequestUnsigned(t *testing.T) {
	one, two := chatPair(t, false)
	alice := one.join(t, "alice")
	two.join(t, "bob")
	h := &header{}
	h.on(two)
	if a := one.send(t, alice, two, "bob", "ping"); a.Reply == nil || a.Reply.Number != 1 {
		t.Fatalf("send = %+v", a.Reply)
	}
	if len(h.seen) != 1 || h.seen[0] == "" || strings.Contains(h.seen[0], "sig=") {
		t.Fatalf("a token peer sent %q", h.seen)
	}
}
