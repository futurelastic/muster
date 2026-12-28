package service

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/peerkey"
	"github.com/futurelastic/muster/internal/state"
)

// muster #739: what a session sent, with each send's outcome and answer. The rig
// is mcp_test.go's: two whole machines that are each other's peer.

// sentList reads what session, one of m's, sent.
func (m *chatMachine) sentList(t *testing.T, session string) []fleet.SentMessage {
	t.Helper()
	code, raw := labelCall(t, http.MethodGet, m.srv.URL+"/v1/machines/"+string(m.name)+"/sessions/"+session+"/sent",
		"op-token", nil, nil)
	var page fleet.SentPage
	if code != http.StatusOK || json.Unmarshal(raw, &page) != nil {
		t.Fatalf("sent of %s = %d %s", session, code, raw)
	}
	return page.Messages
}

// oneSent is the only message session sent.
func (m *chatMachine) oneSent(t *testing.T, session string) fleet.SentMessage {
	t.Helper()
	got := m.sentList(t, session)
	if len(got) != 1 {
		t.Fatalf("%s sent %+v, want one message", session, got)
	}
	return got[0]
}

func (m *chatMachine) becomes(t *testing.T, session string, want fleet.SentOutcome) fleet.SentMessage {
	t.Helper()
	var last fleet.SentMessage
	eventually(t, "the message of "+session+" to read "+string(want), func() bool {
		got := m.sentList(t, session)
		if len(got) == 0 {
			return false
		}
		last = got[len(got)-1]
		return last.Outcome == want
	})
	return last
}

func TestSent_TheFourOutcomes(t *testing.T) {
	for _, c := range []struct {
		mode string
		want fleet.SentOutcome
	}{
		{"", fleet.SentDelivered},
		{"busy", fleet.SentHeld},
		{"refused", fleet.SentRefused},
		{"stalled", fleet.SentRefused},
		{"ended", fleet.SentUndelivered},
		{"unknown", fleet.SentUnconfirmed},
		{"error", fleet.SentUnconfirmed},
	} {
		t.Run("mode "+c.mode, func(t *testing.T) {
			both(t, false, func(t *testing.T, one, to *chatMachine) {
				alice := one.join(t, "alice")
				to.join(t, "bob")
				to.d.setMode("bob", c.mode)
				one.send(t, alice, to, "bob", "ping")
				got := one.oneSent(t, "alice")
				if got.Outcome != c.want || got.Text != "ping" || got.Bytes != 4 || got.ID == "" || got.At.IsZero() ||
					got.SettledAt == nil || got.NoUpdate != "" {
					t.Fatalf("sent = %+v", got)
				}
				// A peer that answered with no receipt did not say what the session
				// is called.
				if got.Target.Machine != to.name || got.Target.ID != "bob" ||
					(got.Target.Name == "" && (c.mode != "error" || to == one)) {
					t.Fatalf("target = %+v", got.Target)
				}
				if c.want != fleet.SentDelivered && got.Reason == "" {
					t.Fatalf("no reason on %+v", got)
				}
				// A message that never arrived expects no answer.
				lost := c.want == fleet.SentRefused || c.want == fleet.SentUndelivered
				if c.mode != "error" && lost != (got.Reply == nil) {
					t.Fatalf("reply state of a %s send = %+v", c.want, got.Reply)
				}
				if c.want == fleet.SentHeld {
					if got.HoldID == "" {
						t.Fatalf("held with no hold: %+v", got)
					}
					to.d.setMode("bob", "")
					after := one.becomes(t, "alice", fleet.SentDelivered)
					if after.ID != got.ID || after.HoldID != got.HoldID || after.Reply == nil ||
						after.Reply.State != fleet.SentWaiting {
						t.Fatalf("after the release = %+v", after)
					}
				}
			})
		})
	}
}

func TestSent_APeerThatDidNotAnswerIsUnconfirmed(t *testing.T) {
	t.Run("lost answer", func(t *testing.T) {
		one, two := chatPair(t, false)
		alice := one.join(t, "alice")
		two.join(t, "bob")
		lose(two)
		one.send(t, alice, two, "bob", "ping")
		if got := one.oneSent(t, "alice"); got.Outcome != fleet.SentUnconfirmed || got.Reply == nil ||
			got.Reply.State != fleet.SentWaiting {
			t.Fatalf("sent = %+v", got)
		}
	})
	t.Run("peer down", func(t *testing.T) {
		one, two := chatPair(t, false)
		alice := one.join(t, "alice")
		two.join(t, "bob")
		two.srv.Close()
		one.send(t, alice, two, "bob", "ping")
		if got := one.oneSent(t, "alice"); got.Outcome != fleet.SentUnconfirmed || got.Reason == "" {
			t.Fatalf("sent = %+v", got)
		}
	})
	t.Run("gateway error", func(t *testing.T) {
		one, two := chatPair(t, false)
		alice := one.join(t, "alice")
		two.join(t, "bob")
		two.intercept(func(w http.ResponseWriter, r *http.Request, mux http.Handler) {
			if r.Method == http.MethodPost {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			mux.ServeHTTP(w, r)
		})
		one.send(t, alice, two, "bob", "ping")
		if got := one.oneSent(t, "alice"); got.Outcome != fleet.SentUnconfirmed {
			t.Fatalf("sent = %+v", got)
		}
	})
}

// Each way a hold ends changes the entry, in both queues, for a session of the
// sender's machine and of a peer.
func TestSent_AHeldOneChangesWhenItsHoldEnds(t *testing.T) {
	for _, c := range []struct {
		name string
		end  func(t *testing.T, to *chatMachine, holdID string)
		want fleet.SentOutcome
	}{
		{"released", func(t *testing.T, to *chatMachine, _ string) { to.d.setMode("bob", "") }, fleet.SentDelivered},
		{"released unconfirmed", func(t *testing.T, to *chatMachine, _ string) { to.d.setMode("bob", "unknown") }, fleet.SentUnconfirmed},
		{"refused", func(t *testing.T, to *chatMachine, _ string) { to.d.setMode("bob", "refused") }, fleet.SentRefused},
		{"cancelled", func(t *testing.T, to *chatMachine, holdID string) {
			// What DELETE …/holds/{holdId} does for the principal that sent it.
			if _, found, busy := to.svc.holds.cancel(holdID, to.svc.cancelledBySender()); !found || busy {
				eventually(t, "the hold to be cancelled", func() bool {
					_, _, busy := to.svc.holds.cancel(holdID, to.svc.cancelledBySender())
					return !busy
				})
			}
		}, fleet.SentUndelivered},
		{"session closed", func(t *testing.T, to *chatMachine, _ string) { to.close(t, "bob") }, fleet.SentUndelivered},
	} {
		t.Run(c.name, func(t *testing.T) {
			both(t, false, func(t *testing.T, one, to *chatMachine) {
				alice := one.join(t, "alice")
				to.join(t, "bob")
				to.d.setMode("bob", "busy")
				one.send(t, alice, to, "bob", "ping")
				held := one.oneSent(t, "alice")
				if held.Outcome != fleet.SentHeld {
					t.Fatalf("sent = %+v", held)
				}
				c.end(t, to, held.HoldID)
				after := one.becomes(t, "alice", c.want)
				if after.ID != held.ID || after.HoldID != held.HoldID || (c.want != fleet.SentDelivered && after.Reason == "") {
					t.Fatalf("after = %+v", after)
				}
			})
		})
	}
	t.Run("expired", func(t *testing.T) {
		both(t, false, func(t *testing.T, one, to *chatMachine) {
			alice := one.join(t, "alice")
			to.join(t, "bob")
			to.d.setMode("bob", "busy")
			to.svc.SetHoldExpiry(50 * time.Millisecond)
			one.send(t, alice, to, "bob", "ping")
			one.becomes(t, "alice", fleet.SentUndelivered)
		})
	})
	t.Run("waiting for a next turn", func(t *testing.T) {
		both(t, false, func(t *testing.T, one, to *chatMachine) {
			to.d.takeTurns(t)
			alice := one.join(t, "alice")
			to.join(t, "bob")
			if r := one.waitFor(t, alice, to, "bob", "later"); r.Outcome != fleet.OutcomeDeferred || r.Message != nil {
				t.Fatalf("receipt = %+v", r)
			}
			held := one.oneSent(t, "alice")
			if held.Outcome != fleet.SentHeld {
				t.Fatalf("sent = %+v", held)
			}
			eventually(t, "bob to have the message", func() bool { return len(to.d.turn(t, "bob")) > 0 })
			one.becomes(t, "alice", fleet.SentDelivered)
		})
	})
}

// The report of a held message's end survives a restart of either machine and a
// link that is down when it is first made.
func TestSent_AHeldOutcomeReachesThePeerLater(t *testing.T) {
	for _, signed := range []bool{false, true} {
		one, two := chatPair(t, signed)
		alice := one.join(t, "alice")
		two.join(t, "bob")
		two.d.setMode("bob", "busy")
		var down atomic.Bool
		var refused atomic.Int64
		one.intercept(func(w http.ResponseWriter, r *http.Request, mux http.Handler) {
			if down.Load() && strings.HasSuffix(r.URL.Path, "/outcome") {
				refused.Add(1)
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			mux.ServeHTTP(w, r)
		})
		one.send(t, alice, two, "bob", "ping")
		down.Store(true)
		two.d.setMode("bob", "")
		eventually(t, "a report to be tried", func() bool { return refused.Load() > 0 })
		if got := one.oneSent(t, "alice"); got.Outcome != fleet.SentHeld {
			t.Fatalf("signed=%v: before the report = %+v", signed, got)
		}
		two.restart(t)
		one.restart(t)
		if got := one.oneSent(t, "alice"); got.Outcome != fleet.SentHeld {
			t.Fatalf("signed=%v: after a restart = %+v", signed, got)
		}
		down.Store(false)
		one.becomes(t, "alice", fleet.SentDelivered)
		eventually(t, "the report to be dropped", func() bool {
			two.svc.stops.mu.Lock()
			defer two.svc.stops.mu.Unlock()
			return len(two.svc.stops.reports) == 0
		})
	}
}

// A peer built before this neither gets a message id it would act on nor says
// which session it reached.
func TestSent_AnOlderPeer(t *testing.T) {
	one, two := chatPair(t, false)
	alice := one.join(t, "alice")
	two.join(t, "bob")
	two.intercept(func(w http.ResponseWriter, r *http.Request, mux http.Handler) {
		r.Header.Del(peerkey.DeliveryIDHeader)
		mux.ServeHTTP(w, r)
	})
	two.d.setMode("bob", "busy")
	one.send(t, alice, two, "bob", "ping")
	got := one.oneSent(t, "alice")
	if got.Outcome != fleet.SentHeld || !strings.Contains(got.NoUpdate, "version") || got.Target.ID != "bob" {
		t.Fatalf("sent = %+v", got)
	}
}

func TestSent_AnAnsweredRequestNamesTheAnswer(t *testing.T) {
	for _, signed := range []bool{false, true} {
		both(t, signed, func(t *testing.T, one, to *chatMachine) {
			alice := one.join(t, "alice")
			bob := to.join(t, "bob")
			one.send(t, alice, to, "bob", "ping")
			asked := one.oneSent(t, "alice")
			if asked.Request == "" || asked.Reply == nil || asked.Reply.State != fleet.SentWaiting {
				t.Fatalf("asked = %+v", asked)
			}
			if a := to.replyTool(t, bob, 1, "pong"); a.isError {
				t.Fatalf("reply = %+v", a)
			}
			reply := to.oneSent(t, "bob")
			if reply.Outcome != fleet.SentDelivered || reply.Reply != nil || reply.AnswersRequest == nil ||
				*reply.AnswersRequest != (fleet.RequestRef{Machine: one.name, Request: asked.Request}) ||
				reply.Target.Machine != one.name || reply.Target.ID != "alice" {
				t.Fatalf("the reply in bob's list = %+v", reply)
			}
			check := func(when string) {
				t.Helper()
				got := one.oneSent(t, "alice")
				if got.Reply == nil || got.Reply.State != fleet.SentAnswered || got.Reply.Answer == nil {
					t.Fatalf("%s: %+v", when, got.Reply)
				}
				if a := *got.Reply.Answer; a.ID != reply.ID || a.Machine != to.name || a.Session != "bob" || a.At.IsZero() {
					t.Fatalf("%s: answer = %+v, want id %q from bob", when, a, reply.ID)
				}
			}
			check("on arrival")
			one.restart(t)
			if to != one {
				to.restart(t)
			}
			check("after a restart")
		})
	}
}

// A reply that is itself held answers when it is released.
func TestSent_AHeldReplyAnswersWhenReleased(t *testing.T) {
	both(t, false, func(t *testing.T, one, to *chatMachine) {
		alice := one.join(t, "alice")
		bob := to.join(t, "bob")
		one.send(t, alice, to, "bob", "ping")
		one.d.setMode("alice", "busy")
		if a := to.replyTool(t, bob, 1, "pong"); a.Outcome != fleet.OutcomeDeferred {
			t.Fatalf("reply = %+v", a)
		}
		if got := one.oneSent(t, "alice"); got.Reply == nil || got.Reply.State != fleet.SentWaiting {
			t.Fatalf("while held = %+v", got.Reply)
		}
		held := to.oneSent(t, "bob")
		if held.Outcome != fleet.SentHeld {
			t.Fatalf("the held reply = %+v", held)
		}
		one.d.setMode("alice", "")
		to.becomes(t, "bob", fleet.SentDelivered)
		eventually(t, "the request to read answered", func() bool {
			got := one.oneSent(t, "alice")
			return got.Reply != nil && got.Reply.State == fleet.SentAnswered && got.Reply.Answer != nil &&
				got.Reply.Answer.ID == held.ID
		})
	})
}

func TestSent_StoppedThenALateReply(t *testing.T) {
	one, two := chatPair(t, false)
	alice := one.join(t, "alice")
	bob := two.join(t, "bob")
	one.send(t, alice, two, "bob", "ping")
	request := one.oneSent(t, "alice").Request
	if ferr := one.svc.noticeStop(one.svc.stops.ctx, request, stopReasonWaiting, "two"); ferr != nil {
		t.Fatal(ferr)
	}
	if got := one.sentList(t, "alice")[0]; got.Reply.State != fleet.SentWaiting {
		t.Fatalf("a stop for a while ended the wait: %+v", got.Reply)
	}
	if ferr := one.svc.noticeStop(one.svc.stops.ctx, request, stopReasonFailed, "two"); ferr != nil {
		t.Fatal(ferr)
	}
	if got := one.sentList(t, "alice")[0]; got.Reply.State != fleet.SentStopped || got.Reply.StopReason != stopReasonFailed {
		t.Fatalf("after the stop = %+v", got.Reply)
	}
	two.replyTool(t, bob, 1, "late")
	if got := one.sentList(t, "alice")[0]; got.Reply.State != fleet.SentAnswered || got.Reply.StopReason != "" {
		t.Fatalf("after a late reply = %+v", got.Reply)
	}
}

func TestSent_WhatExpectsNoAnswerIsListedToo(t *testing.T) {
	both(t, false, func(t *testing.T, one, to *chatMachine) {
		alice := one.join(t, "alice")
		to.join(t, "bob")
		one.tool(t, alice, "send_message", map[string]any{"session": "bob", "machine": string(to.name), "text": "fyi", "expectsReply": false})
		if got := one.oneSent(t, "alice"); got.Outcome != fleet.SentDelivered || got.Reply != nil || got.Request != "" || got.Text != "fyi" {
			t.Fatalf("sent = %+v", got)
		}
	})
}

// A repeat answered with the hold that is already open is the same send.
func TestSent_ARepeatOfAHeldSendIsOneEntry(t *testing.T) {
	both(t, false, func(t *testing.T, one, to *chatMachine) {
		alice := one.join(t, "alice")
		to.join(t, "bob")
		to.d.setMode("bob", "busy")
		one.send(t, alice, to, "bob", "ping")
		one.send(t, alice, to, "bob", "ping")
		got := one.sentList(t, "alice")
		if to == one && len(got) != 1 {
			t.Fatalf("local repeat listed %+v", got)
		}
		// Across a peer the repeat is its own call, and both follow the hold.
		to.d.setMode("bob", "")
		eventually(t, "every entry to read delivered", func() bool {
			return !slices.ContainsFunc(one.sentList(t, "alice"), func(m fleet.SentMessage) bool {
				return m.Outcome != fleet.SentDelivered
			})
		})
	})
}

func TestSent_OnlyTheSessionsOwn(t *testing.T) {
	one, _ := chatPair(t, false)
	alice := one.join(t, "alice")
	one.join(t, "bob")
	// A shared credential that names the session is not the session.
	one.op(t, http.MethodPost, "/v1/machines/one/sessions/bob/input",
		map[string]any{"text": "as alice", "from": map[string]any{"session": "alice"}})
	one.send(t, alice, one, "bob", "mine")
	if got := one.oneSent(t, "alice"); got.Text != "mine" {
		t.Fatalf("alice sent %+v", got)
	}
	// A new session under the same name starts with nothing.
	one.close(t, "alice")
	one.join(t, "alice")
	if got := one.sentList(t, "alice"); len(got) != 0 {
		t.Fatalf("the next alice reads %+v", got)
	}
	// A rename keeps the list.
	carol := one.join(t, "carol")
	one.send(t, carol, one, "bob", "from carol")
	one.rename(t, "carol", "carol2")
	if got := one.oneSent(t, "carol2"); got.Text != "from carol" {
		t.Fatalf("carol2 sent %+v", got)
	}
}

func TestSent_Grants(t *testing.T) {
	one, two := chatPair(t, false, func(one, two *Config) {
		one.Principals = append(one.Principals, Principal{Name: "reader", Token: "reader-token",
			Grants: []Grant{GrantRead, GrantSend, GrantRelay}})
		// The peer lets this machine read its records.
		two.Principals[0].Grants = append(two.Principals[0].Grants, GrantRecord)
	})
	alice := one.join(t, "alice")
	one.join(t, "bob")
	carol := two.join(t, "carol")
	one.send(t, alice, one, "bob", "ping")
	two.send(t, carol, two, "carol", "to myself")
	url := one.srv.URL + "/v1/machines/one/sessions/alice/sent"
	for _, token := range []string{"reader-token", alice} {
		if code, raw := labelCall(t, http.MethodGet, url, token, nil, nil); code != http.StatusForbidden && code != http.StatusUnauthorized {
			t.Fatalf("a caller without the record grant = %d %s", code, raw)
		}
	}
	// A peer's session is read from its owner.
	code, raw := labelCall(t, http.MethodGet, one.srv.URL+"/v1/machines/two/sessions/carol/sent?limit=1", "op-token", nil, nil)
	var page fleet.SentPage
	if code != http.StatusOK || json.Unmarshal(raw, &page) != nil || len(page.Messages) != 1 || page.Messages[0].Text != "to myself" {
		t.Fatalf("relayed read = %d %s", code, raw)
	}
	for _, bad := range []string{"?limit=0", "?limit=201", "?startedAt=yesterday"} {
		if code, raw := labelCall(t, http.MethodGet, url+bad, "op-token", nil, nil); code != http.StatusBadRequest {
			t.Fatalf("%s = %d %s", bad, code, raw)
		}
	}
	if code, raw := labelCall(t, http.MethodGet, url+"?startedAt=2001-01-01T00:00:00Z", "op-token", nil, nil); code != http.StatusConflict {
		t.Fatalf("another run = %d %s", code, raw)
	}
}

// The operator's record switch covers this read, and while it is on no text is
// kept.
func TestSent_TheRecordSwitch(t *testing.T) {
	one, _ := chatPair(t, false, func(one, _ *Config) { one.RefuseRecord = true })
	alice := one.join(t, "alice")
	one.join(t, "bob")
	one.send(t, alice, one, "bob", "secret words")
	code, raw := labelCall(t, http.MethodGet, one.srv.URL+"/v1/machines/one/sessions/alice/sent", "op-token", nil, nil)
	if code != http.StatusNotImplemented || !strings.Contains(string(raw), "record-off") {
		t.Fatalf("read with the switch on = %d %s", code, raw)
	}
	one.svc.sent.mu.Lock()
	defer one.svc.sent.mu.Unlock()
	if len(one.svc.sent.recs) != 1 || one.svc.sent.recs[0].Text != "" || !one.svc.sent.recs[0].TextDropped {
		t.Fatalf("kept %+v", one.svc.sent.recs[0])
	}
}

func TestSent_TheOwnerAsksNoPeer(t *testing.T) {
	one, two := chatPair(t, false)
	alice := one.join(t, "alice")
	two.join(t, "bob")
	one.send(t, alice, two, "bob", "ping")
	var calls atomic.Int64
	two.intercept(func(w http.ResponseWriter, r *http.Request, mux http.Handler) {
		if strings.Contains(r.URL.Path, "/sent") || strings.Contains(r.URL.Path, "/requests/") {
			calls.Add(1)
		}
		mux.ServeHTTP(w, r)
	})
	two.srv.CloseClientConnections()
	if got := one.oneSent(t, "alice"); got.Text != "ping" || calls.Load() != 0 {
		t.Fatalf("sent = %+v, %d calls to the peer", got, calls.Load())
	}
}

func TestSentOutcome_OnlyTheTargetPeerMayReport(t *testing.T) {
	one, two := chatPair(t, false, func(one, _ *Config) {
		one.Principals = append(one.Principals, Principal{Name: "other", Token: "other-token",
			Grants: []Grant{GrantRead, GrantSend, GrantRelay}})
	})
	alice := one.join(t, "alice")
	two.join(t, "bob")
	two.d.setMode("bob", "busy")
	one.send(t, alice, two, "bob", "ping")
	held := one.oneSent(t, "alice")
	url := one.srv.URL + "/v1/machines/one/sent/" + held.ID + "/outcome"
	report := map[string]any{"state": "released", "outcome": "queued", "holdId": held.HoldID}
	for _, token := range []string{"other-token", "op-token", alice} {
		if code, raw := labelCall(t, http.MethodPost, url, token, report, nil); code == http.StatusOK {
			t.Fatalf("a report from the wrong caller = %d %s", code, raw)
		}
	}
	if code, raw := labelCall(t, http.MethodPost, url, "two-token", map[string]any{"state": "lost"}, nil); code != http.StatusBadRequest {
		t.Fatalf("a bad report = %d %s", code, raw)
	}
	if code, raw := labelCall(t, http.MethodPost, one.srv.URL+"/v1/machines/one/sent/nothing/outcome", "two-token",
		map[string]any{"state": "released"}, nil); code != http.StatusNotFound {
		t.Fatalf("a report of nothing = %d %s", code, raw)
	}
	if got := one.oneSent(t, "alice"); got.Outcome != fleet.SentHeld {
		t.Fatalf("sent = %+v", got)
	}
}

// The record entry a delivered text becomes says which request it opened or
// answers, and the input audit's own read does not.
func TestRecord_NamesTheRequestOfAnEntry(t *testing.T) {
	one, two := chatPair(t, false)
	alice := one.join(t, "alice")
	bob := two.join(t, "bob")
	one.send(t, alice, two, "bob", "ping")
	two.replyTool(t, bob, 1, "pong")
	want := fleet.RequestRef{Machine: "one", Request: one.oneSent(t, "alice").Request}

	name := func(m *chatMachine, session string) fleet.RecordMessage {
		page := fleet.RecordPage{Messages: []fleet.RecordMessage{{Delivery: m.d.got(session)[0].opts.DeliveryID}}}
		m.svc.nameSenders(&page)
		return page.Messages[0]
	}
	if got := name(two, "bob"); got.OpensRequest == nil || *got.OpensRequest != want || got.AnswersRequest != nil {
		t.Fatalf("bob's entry = %+v", got)
	}
	if got := name(one, "alice"); got.AnswersRequest == nil || *got.AnswersRequest != want || got.OpensRequest != nil {
		t.Fatalf("alice's entry = %+v", got)
	}
	for _, m := range []*chatMachine{one, two} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v1/machines/"+string(m.name)+"/input-audit?since=2000-01-01T00:00:00Z", nil)
		req.Header.Set("Authorization", "Bearer op-token")
		buildMux(m.svc, m.cfg).ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "Request") {
			t.Fatalf("input audit = %d %s", rec.Code, rec.Body)
		}
	}
}

func TestSentStore_Bounds(t *testing.T) {
	ss := newSentStore()
	long := strings.Repeat("é", 20<<10)
	ss.begin(sentRecord{ID: "a", Handle: "h"}, long, true)
	got := ss.page("h", 10).Messages[0]
	if !got.Truncated || len(got.Text) > 16<<10 || got.Bytes != len(long) || !strings.HasPrefix(long, got.Text) {
		t.Fatalf("a long text kept %d of %d, truncated %v", len(got.Text), got.Bytes, got.Truncated)
	}
	for i := range sentPerSession + 5 {
		ss.begin(sentRecord{ID: "n" + string(rune('A'+i%26)), Handle: "h"}, "x", true)
	}
	page := ss.page("h", sentPerSession)
	if len(page.Messages) != sentPerSession || page.Truncated {
		t.Fatalf("kept %d, truncated %v", len(page.Messages), page.Truncated)
	}
	if page = ss.page("h", 3); len(page.Messages) != 3 || !page.Truncated {
		t.Fatalf("a short page = %d, truncated %v", len(page.Messages), page.Truncated)
	}

	ss = newSentStore()
	big := strings.Repeat("x", 16<<10)
	for range sentTextTotal/len(big) + 3 {
		ss.begin(sentRecord{ID: "b", Handle: "h"}, big, true)
	}
	kept, dropped := 0, 0
	for _, r := range ss.recs {
		kept += len(r.Text)
		if r.TextDropped {
			dropped++
		}
	}
	if kept > sentTextTotal || dropped != 3 || !ss.recs[0].TextDropped || ss.recs[len(ss.recs)-1].TextDropped {
		t.Fatalf("kept %d bytes, dropped %d texts", kept, dropped)
	}

	ss = newSentStore()
	ss.now = func() time.Time { return time.Now().Add(-sentRetention - time.Hour) }
	ss.begin(sentRecord{ID: "old", Handle: "h"}, "x", true)
	ss.now = time.Now
	if got := ss.page("h", 10); len(got.Messages) != 0 {
		t.Fatalf("an expired entry is read: %+v", got)
	}
}

// held is which session holds each entry, in the store's order.
func (ss *sentStore) held() string {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	out := make([]string, 0, len(ss.recs))
	for _, r := range ss.recs {
		out = append(out, r.ID+"="+r.Handle)
	}
	return strings.Join(out, " ")
}

func sentStoreOnDisk(t *testing.T, dir string) *sentStore {
	t.Helper()
	st, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	ss := newSentStore()
	if err := ss.load(st); err != nil {
		t.Fatal(err)
	}
	return ss
}

// muster #978: what a paced relaunch moves.
func TestSentStore_Move(t *testing.T) {
	dir := t.TempDir()
	ss := sentStoreOnDisk(t, dir)
	for _, e := range [][2]string{{"1", "old"}, {"2", "bystander"}, {"3", "new"}, {"4", "old"}, {"5", "new"}} {
		ss.begin(sentRecord{ID: e[0], Handle: e[1], Machine: "one", Request: "r" + e[0]}, "text "+e[0], true)
	}
	read := func(ss *sentStore, handle string) []fleet.SentMessage {
		return ss.page(handle, sentPerSession).Messages
	}
	ids := func(got []fleet.SentMessage) (out string) {
		for _, m := range got {
			out += m.ID
		}
		return out
	}
	asJSON := func(v any) string {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	old, own, other := read(ss, "old"), read(ss, "new"), asJSON(read(ss, "bystander"))
	want := asJSON([]fleet.SentMessage{old[0], own[0], old[1], own[1]})

	if err := ss.move("old", "new"); err != nil {
		t.Fatal(err)
	}
	for _, got := range []*sentStore{ss, sentStoreOnDisk(t, dir)} {
		if list := read(got, "new"); ids(list) != "1345" || asJSON(list) != want {
			t.Fatalf("new reads %s", asJSON(list))
		}
		if list := read(got, "old"); len(list) != 0 || asJSON(read(got, "bystander")) != other {
			t.Fatalf("old reads %+v, bystander %+v", list, read(got, "bystander"))
		}
	}

	// A repeat, and a move that names nothing, writes nothing.
	path := filepath.Join(dir, sentStateName+".json")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	for _, m := range [][2]string{{"old", "new"}, {"", "new"}, {"new", ""}, {"new", "new"}} {
		if err := ss.move(m[0], m[1]); err != nil {
			t.Fatalf("move %q to %q: %v", m[0], m[1], err)
		}
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("the document was written: %v", err)
	}

	// What happens later still finds a moved entry.
	ss.settle("1", sentUpdate{outcome: fleet.SentDelivered})
	ss.answered("r1", fleet.SentAnswer{Session: "bob"})
	ss.stopped("r4", "gone")
	got := read(ss, "new")
	if got[0].Outcome != fleet.SentDelivered || got[0].Reply == nil || got[0].Reply.State != fleet.SentAnswered ||
		got[2].Reply == nil || got[2].Reply.State != fleet.SentStopped {
		t.Fatalf("after the move: %s", asJSON(got))
	}
}

// The limit holds for the merged list, and a write that fails leaves both lists
// as they were.
func TestSentStore_MoveAtTheLimit(t *testing.T) {
	dir := t.TempDir()
	ss := sentStoreOnDisk(t, dir)
	for i := range sentPerSession {
		ss.begin(sentRecord{ID: "o" + strconv.Itoa(i), Handle: "old"}, "x", true)
	}
	for i := range 3 {
		ss.begin(sentRecord{ID: "n" + strconv.Itoa(i), Handle: "new"}, "x", true)
	}
	before := ss.held()

	path := filepath.Join(dir, sentStateName+".json")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(path, "in the way"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := ss.move("old", "new"); err == nil {
		t.Fatal("a move that could not be saved succeeded")
	}
	if after := ss.held(); after != before {
		t.Fatalf("memory changed:\n%s\n%s", before, after)
	}

	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	if err := ss.move("old", "new"); err != nil {
		t.Fatal(err)
	}
	got := ss.page("new", sentPerSession)
	if len(got.Messages) != sentPerSession || got.Truncated || got.Messages[0].ID != "o3" ||
		got.Messages[sentPerSession-1].ID != "n2" || len(ss.recs) != sentPerSession {
		t.Fatalf("kept %d of %d, from %s", len(got.Messages), len(ss.recs), got.Messages[0].ID)
	}
}

// Every order of what a send, its hold and a report say ends in the same
// outcome.
func TestSentStore_SettleOrder(t *testing.T) {
	end := func(steps ...fleet.SentOutcome) fleet.SentOutcome {
		ss := newSentStore()
		ss.begin(sentRecord{ID: "a", Handle: "h"}, "x", true)
		for _, o := range steps {
			ss.settle("a", sentUpdate{outcome: o})
		}
		return ss.recs[0].Outcome
	}
	for _, final := range []fleet.SentOutcome{fleet.SentDelivered, fleet.SentRefused, fleet.SentUndelivered, fleet.SentUnconfirmed} {
		if a, b := end(fleet.SentHeld, final), end(final, fleet.SentHeld); a != final || b != final {
			t.Errorf("held and %s ended %s and %s", final, a, b)
		}
	}
	for _, later := range []fleet.SentOutcome{fleet.SentDelivered, fleet.SentRefused, fleet.SentUndelivered} {
		if a, b := end(fleet.SentUnconfirmed, later), end(later, fleet.SentUnconfirmed); a != later || b != later {
			t.Errorf("unconfirmed and %s ended %s and %s", later, a, b)
		}
	}
}

// A send under way when the process stops reads as held where a queue has it,
// and as unconfirmed otherwise.
func TestSent_InterruptedSends(t *testing.T) {
	one, _ := chatPair(t, false)
	alice := one.join(t, "alice")
	one.join(t, "bob")
	one.d.setMode("bob", "busy")
	one.send(t, alice, one, "bob", "ping")
	one.svc.sent.mu.Lock()
	one.svc.sent.recs[0].Outcome = fleet.SentSending
	lost := *one.svc.sent.recs[0]
	lost.ID, lost.HoldID = "lost", ""
	one.svc.sent.recs = append(one.svc.sent.recs, &lost)
	one.svc.sent.saveLocked()
	one.svc.sent.mu.Unlock()
	one.restart(t)
	got := one.sentList(t, "alice")
	if len(got) != 2 || got[0].Outcome != fleet.SentHeld || got[1].Outcome != fleet.SentUnconfirmed {
		t.Fatalf("after the restart = %+v", got)
	}
}
