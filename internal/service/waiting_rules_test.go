package service

// muster #749: the rules a waiting message keeps that the first tests did not
// hold, and the ones the review of them added.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// asleep stops the loop's own passes until something kicks it, so that a test
// can put a result in place that only the call under test may read.
func (m *chatMachine) asleep() {
	m.svc.setHoldPoll(time.Hour)
	time.Sleep(50 * time.Millisecond)
}

// cannotSee makes every look at a session fail, so that nothing is staged.
func (d *chatDriver) cannotSee(on bool) {
	d.turns.set(func() {
		d.turns.pollErr = nil
		if on {
			d.turns.pollErr = errors.New("the listing failed")
		}
	})
}

func stateIs(t *testing.T, m *chatMachine, session, id, want string) {
	t.Helper()
	holdWait(t, id+" to read "+want, func() bool { return m.holdState(t, "op-token", m, session, id) == want })
}

// A caller that may speak as a person does not lend that to a message that joins
// somebody else's turn: it is labelled like any other.
func TestNextTurn_HumanRelayIsNotLentToAWaitingMessage(t *testing.T) {
	one, _ := chatPair(t, false, func(o, _ *Config) {
		o.Principals = append(o.Principals, Principal{Name: "desk", Token: "desk-token",
			Grants: []Grant{GrantSend, GrantHumanRelay}})
	})
	one.d.takeTurns(t)
	one.join(t, "bob")
	one.waitFor(t, "desk-token", one, "bob", "from the desk")
	holdWait(t, "staged", staged(one.d, "bob", 1))
	texts := one.d.turn(t, "bob")
	if len(texts) != 1 || !strings.HasPrefix(texts[0], "[from") {
		t.Fatalf("the turn read %q, with no line naming its sender", texts)
	}
}

func TestNextTurn_AListShowsOnlyTheCallersOwnAndNumbersThemAmongThemselves(t *testing.T) {
	one, _ := waitingRig(t)
	alice := one.join(t, "alice")
	carol := one.join(t, "carol")
	one.join(t, "bob")
	one.waitFor(t, alice, one, "bob", "a1")
	mine := one.waitFor(t, carol, one, "bob", "c1")
	list := one.holdList(t, carol, one, "bob")
	if len(list) != 1 || list[0].HoldID != mine.HoldID || list[0].Position != 1 {
		t.Fatalf("carol reads %+v", list)
	}
}

// boundedRig is a machine with sessions to send waiting messages to, and two
// check functions.
func boundedRig(t *testing.T, sessions ...string) (one *chatMachine, kept func(token, to, text string), refused func(token, to, text string, limit int)) {
	t.Helper()
	one, _ = waitingRig(t)
	for _, s := range sessions {
		one.join(t, s)
	}
	kept = func(token, to, text string) {
		t.Helper()
		if r := one.waitFor(t, token, one, to, text); r.Outcome != fleet.OutcomeDeferred {
			t.Fatalf("%.20s to %s: %+v", text, to, r)
		}
	}
	refused = func(token, to, text string, limit int) {
		t.Helper()
		r := one.waitFor(t, token, one, to, text)
		if r.Outcome != fleet.OutcomeRefused || r.HoldID != "" || !strings.Contains(r.Reason, fmt.Sprint(limit)) {
			t.Fatalf("receipt = %+v, want a refusal naming %d", r, limit)
		}
	}
	return one, kept, refused
}

// One sender has half of what may wait for a session, so it cannot shut the
// others out.
func TestNextTurn_TheQueueIsBounded(t *testing.T) {
	one, kept, refused := boundedRig(t, "bob", "carl", "dora", "erin", "fred")
	alice := one.join(t, "alice")
	carol := one.join(t, "carol")
	for i := range waitingMaxShare {
		kept("op-token", "bob", fmt.Sprintf("n%d", i))
	}
	refused("op-token", "bob", "one too many", waitingMaxShare)
	// Another sender still gets in, up to what the session takes in all.
	for i := range waitingMaxPerSession - waitingMaxShare {
		kept(alice, "bob", fmt.Sprintf("a%d", i))
	}
	refused(carol, "bob", "one too many", waitingMaxPerSession)
	// Per sender, across sessions.
	n := waitingMaxShare
	for _, to := range []string{"carl", "dora", "erin"} {
		for i := range waitingMaxShare {
			kept("op-token", to, fmt.Sprintf("m%d", i))
			n++
		}
	}
	if n != waitingMaxPerSender {
		t.Fatalf("setup: %d messages", n)
	}
	refused("op-token", "fred", "one too many", waitingMaxPerSender)
}

func TestNextTurn_TheQueueIsBoundedInBytes(t *testing.T) {
	one, kept, refused := boundedRig(t, "bob", "carl", "dora", "erin", "fred")
	alice := one.join(t, "alice")
	carol := one.join(t, "carol")
	big := strings.Repeat("x", 30000)
	share := waitingMaxBytesShare / len(big)
	for i := range share {
		kept("op-token", "bob", fmt.Sprintf("%d%s", i, big))
	}
	refused("op-token", "bob", "share"+big, waitingMaxBytesShare)
	for i := range share {
		kept(alice, "bob", fmt.Sprintf("%d%s", i, big))
	}
	refused(carol, "bob", "session"+big, waitingMaxBytesPerSession)
	// Per sender, across sessions.
	sent := share
	for _, to := range []string{"carl", "dora", "erin", "fred"} {
		for i := range share {
			if (sent+1)*len(big) > waitingMaxBytesPerSender {
				refused("op-token", to, "sender"+big, waitingMaxBytesPerSender)
				return
			}
			kept("op-token", to, fmt.Sprintf("%d%s", i, big))
			sent++
		}
	}
	t.Fatal("the sender's bound was never met")
}

func TestNextTurn_AFailedStagingKeepsTheOrder(t *testing.T) {
	one, _ := waitingRig(t)
	one.join(t, "bob")
	one.d.turns.set(func() {
		one.d.turns.stageErr = func(text string) error {
			if strings.HasSuffix(text, "first") {
				return errors.New("the disk is full")
			}
			return nil
		}
	})
	one.waitFor(t, "op-token", one, "bob", "first")
	one.waitFor(t, "op-token", one, "bob", "second")
	time.Sleep(50 * time.Millisecond)
	if n := one.d.spool("bob").Waiting(); n != 0 {
		t.Fatalf("%d staged ahead of the message that could not be", n)
	}
	one.d.turns.set(func() { one.d.turns.stageErr = nil })
	holdWait(t, "both staged", staged(one.d, "bob", 2))
}

// A waiting message starts nothing, so it does not clear `done` when accepted;
// its delivery, which is a turn reading it, does.
func TestNextTurn_DoneIsClearedOnDeliveryAndNotOnAcceptance(t *testing.T) {
	one, _ := waitingRig(t)
	one.join(t, "bob")
	one.op(t, http.MethodPost, "/v1/machines/one/sessions/bob/labels", map[string]any{"labels": map[string]any{"done": ""}})
	done := func() bool {
		_, ok := one.svc.labels.get("fake", "bob", nil)[fleet.LabelDone]
		return ok
	}
	if !done() {
		t.Fatal("the label was not set")
	}
	r := one.waitFor(t, "op-token", one, "bob", "news")
	holdWait(t, "staged", staged(one.d, "bob", 1))
	if !done() {
		t.Fatal("accepting a waiting message cleared done")
	}
	one.d.turn(t, "bob")
	stateIs(t, one, "bob", r.HoldID, fleet.HoldReleased+"/delivered")
	// The label goes just after the hold reads released.
	holdWait(t, "done to go with the delivery", func() bool { return !done() })
}

func TestNextTurn_ACloseReportsWhatItFindsAlreadyHappened(t *testing.T) {
	one, _ := waitingRig(t)
	one.join(t, "bob")
	one.join(t, "carl")

	// Delivered since the last pass: reported as delivered, not as ended.
	read := one.waitFor(t, "op-token", one, "bob", "read")
	holdWait(t, "staged", staged(one.d, "bob", 1))
	one.asleep()
	one.d.turn(t, "bob")
	one.close(t, "bob")
	stateIs(t, one, "bob", read.HoldID, fleet.HoldReleased+"/delivered")

	// Taken and not yet proven: it may have been read, so it is not "never".
	one.svc.setHoldPoll(5 * time.Millisecond)
	one.svc.kickHolds()
	maybe := one.waitFor(t, "op-token", one, "carl", "maybe")
	holdWait(t, "staged", staged(one.d, "carl", 1))
	one.asleep()
	one.d.claim("carl")
	left := one.waitFor(t, "op-token", one, "carl", "left")
	one.close(t, "carl")
	stateIs(t, one, "carl", maybe.HoldID, fleet.HoldReleased+"/unknown")
	stateIs(t, one, "carl", left.HoldID, fleet.HoldEnded+"/")
}

// A later session under the same name is not the one a message was kept for.
func TestNextTurn_ANewSessionUnderTheNameIsGivenNothing(t *testing.T) {
	one, _ := waitingRig(t)
	one.join(t, "bob")
	one.d.cannotSee(true)
	old := one.waitFor(t, "op-token", one, "bob", "for the first bob")
	one.d.turns.set(func() { one.d.turns.runs["bob"] = "second" })
	// The same text is a new send to the new session, not a repeat.
	fresh := one.waitFor(t, "op-token", one, "bob", "for the first bob")
	if fresh.HoldID == old.HoldID {
		t.Fatalf("answered with the earlier session's message: %+v", fresh)
	}
	one.d.cannotSee(false)
	stateIs(t, one, "bob", old.HoldID, fleet.HoldEnded+"/")
	holdWait(t, "only the new one staged", staged(one.d, "bob", 1))
	if texts := one.d.turn(t, "bob"); len(texts) != 1 {
		t.Fatalf("the new session read %q", texts)
	}
}

func TestNextTurn_APacedRelaunchsMarkStagesNothing(t *testing.T) {
	one, _ := waitingRig(t)
	one.join(t, "bob")
	one.d.cannotSee(true)
	one.waitFor(t, "op-token", one, "bob", "later")
	if !one.svc.markRelaunch("fake", "bob") {
		t.Fatal("mark refused")
	}
	one.d.cannotSee(false)
	time.Sleep(50 * time.Millisecond)
	if n := one.d.spool("bob").Waiting(); n != 0 {
		t.Fatalf("%d staged into a session a relaunch holds", n)
	}
	one.svc.relaunch.unmark("fake", "bob")
	holdWait(t, "staged once the mark is gone", staged(one.d, "bob", 1))
}

// muster #922: a pass looks at the mark once and stages later. The mark cannot
// be set between the two.
func TestNextTurn_ARelaunchsMarkCannotLandInsideAPass(t *testing.T) {
	one, _ := waitingRig(t)
	one.join(t, "bob")
	one.d.cannotSee(true)
	one.waitFor(t, "op-token", one, "bob", "later")

	var (
		once         sync.Once
		stagedMarked atomic.Bool
		marked       = make(chan bool, 1)
	)
	// The poll comes after the pass's look at the mark and before its staging.
	// One set, so that no pass can stage before the hooks are in place.
	one.d.turns.set(func() {
		one.d.turns.pollErr = nil
		one.d.turns.onPoll = func(string) {
			once.Do(func() {
				done := make(chan struct{})
				go func() {
					defer close(done)
					marked <- one.svc.markRelaunch("fake", "bob")
				}()
				// Time for a mark that need not wait for this pass.
				select {
				case <-done:
				case <-time.After(200 * time.Millisecond):
				}
			})
		}
		one.d.turns.stageErr = func(string) error {
			if one.svc.relaunch.markedID("bob") {
				stagedMarked.Store(true)
			}
			return nil
		}
	})
	one.svc.kickHolds()
	select {
	case ok := <-marked:
		if !ok {
			t.Fatal("mark refused")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no pass let the mark be set")
	}
	// Wait out a pass still under way.
	one.svc.waitMu.Lock()
	defer one.svc.waitMu.Unlock()
	if stagedMarked.Load() {
		t.Fatal("staged into a session after a relaunch had marked it")
	}
}

// A numbered message stays with the session it was addressed to, also when that
// session is renamed outside the service.
func TestNextTurn_ANumberedOneFollowsItsSession(t *testing.T) {
	one, _ := waitingRig(t)
	alice := one.join(t, "alice")
	one.join(t, "bob")
	one.d.cannotSee(true)
	a := one.tool(t, alice, "send_message", map[string]any{"session": "bob", "text": "ping", "turn": "next"})
	if a.Reply == nil || a.Reply.Number == 0 {
		t.Fatalf("send = %+v", a)
	}
	if _, err := one.d.Rename(context.Background(), fleet.Request{}, fleet.SessionRef{ID: "bob"}, "bob2"); err != nil {
		t.Fatal(err)
	}
	one.d.cannotSee(false)
	holdWait(t, "staged under the new name", staged(one.d, "bob2", 1))
}

// A session reads its sends on a peer only from a peer that keeps the list to
// the session's own: an older one would hand it everybody's.
func TestNextTurn_ASessionsListIsNotRelayedToAnOlderPeer(t *testing.T) {
	one, two := waitingRig(t)
	alice := one.join(t, "alice")
	two.join(t, "bob")
	asked := 0
	two.intercept(func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		if strings.HasSuffix(r.URL.Path, "/holds") {
			asked++
		}
		if r.URL.Path != "/v1/health" {
			next.ServeHTTP(w, r)
			return
		}
		rec := httptest.NewRecorder()
		next.ServeHTTP(rec, r)
		w.WriteHeader(rec.Code)
		_, _ = w.Write([]byte(strings.Replace(rec.Body.String(), `"supportsNextTurn":true`, `"supportsNextTurn":false`, 1)))
	})
	code, raw := labelCall(t, http.MethodGet, one.srv.URL+"/v1/machines/two/sessions/bob/holds", alice, nil, nil)
	if code != http.StatusNotImplemented || asked != 0 {
		t.Fatalf("a session's list = %d %s, the peer was asked %d times", code, raw, asked)
	}
}

// A relay this machine does not trust has every session behind it under one
// name, so a session there is shown none.
func TestNextTurn_ASessionBehindAnUntrustedRelayIsShownNone(t *testing.T) {
	one, _ := chatPair(t, false, func(o, _ *Config) {
		o.Principals = append(o.Principals, Principal{Name: "stranger", Token: "stranger-token",
			Grants: []Grant{GrantRead, GrantSend, GrantRelay}})
	})
	one.d.takeTurns(t)
	one.join(t, "bob")
	one.waitFor(t, "stranger-token", one, "bob", "theirs")
	code, raw := labelCall(t, http.MethodGet, one.srv.URL+"/v1/machines/one/sessions/bob/holds", "stranger-token", nil,
		map[string]string{onBehalfOfHeader: sessionPrincipalPrefix + "far/x"})
	if code != http.StatusOK || !strings.Contains(string(raw), `"holds":[]`) {
		t.Fatalf("list = %d %s", code, raw)
	}
}

// A message that waits for a next turn starts no turn, so it does not count
// against the receiver's message bound (muster #750).
func TestNextTurn_DoesNotCountAgainstTheMessageBound(t *testing.T) {
	one, _ := waitingRig(t)
	one.svc.SetSessionMessagesPerHour(testMessageBound)
	alice := one.join(t, "alice")
	one.join(t, "bob")
	for i := 0; i < testMessageBound*2; i++ {
		r := one.waitFor(t, alice, one, "bob", "waiting")
		if r.Outcome != fleet.OutcomeDeferred || r.Limited {
			t.Fatalf("a waiting message %d = %+v", i+1, r)
		}
	}
	if got := one.send(t, alice, one, "bob", "an ordinary message"); got.isError || got.Outcome == fleet.OutcomeRefused || got.Outcome == fleet.OutcomeDeferred {
		t.Fatalf("an ordinary message after waiting ones = %+v", got)
	}
}

// A rename that lands between the pass finding a session and polling it says
// nothing about the session: the message follows, and is not ended. Settled for
// a numbered message renamed anywhere and for any message renamed through this
// service, staged or not.
func TestNextTurn_ARenameBetweenTheFollowAndThePollEndsNothing(t *testing.T) {
	for _, staged_ := range []bool{false, true} {
		for _, numbered := range []bool{true, false} {
			t.Run(fmt.Sprintf("staged=%v numbered=%v", staged_, numbered), func(t *testing.T) {
				one, _ := waitingRig(t)
				alice := one.join(t, "alice")
				one.join(t, "bob")
				if !staged_ {
					one.d.turns.set(func() {
						one.d.turns.stageErr = func(string) error { return errors.New("not yet") }
					})
				}
				token := "op-token"
				if numbered {
					token = alice
				}
				sent := one.waitFor(t, token, one, "bob", "follow me")
				if staged_ {
					holdWait(t, "staged", staged(one.d, "bob", 1))
				}
				var once sync.Once
				one.d.turns.set(func() {
					one.d.turns.onPoll = func(id string) {
						if id != "bob" {
							return
						}
						once.Do(func() {
							if _, err := one.d.Rename(context.Background(), fleet.Request{}, fleet.SessionRef{ID: "bob"}, "bob2"); err != nil {
								t.Error(err)
							}
							// The service's own rename moves the record too.
							if !numbered {
								one.svc.waiting.rekey("fake", "bob", "bob2")
							}
						})
					}
				})
				holdWait(t, "the rename", func() bool { return one.d.has("bob2") })
				time.Sleep(50 * time.Millisecond)
				one.d.turns.set(func() { one.d.turns.onPoll, one.d.turns.stageErr = nil, nil })
				holdWait(t, "waiting under the new name", staged(one.d, "bob2", 1))
				if st := one.holdState(t, token, one, "bob2", sent.HoldID); st != fleet.HoldOpen+"/" {
					t.Fatalf("state = %q", st)
				}
			})
		}
	}
}

// A message for a runtime that is no longer configured still expires, and gives
// up its sender's place.
func TestNextTurn_AMessageNobodyCanBeAskedAboutStillExpires(t *testing.T) {
	for _, was := range []bool{false, true} {
		t.Run(fmt.Sprintf("staged=%v", was), func(t *testing.T) {
			one, _ := waitingRig(t)
			one.join(t, "bob")
			if !was {
				one.d.cannotSee(true)
			}
			sent := one.waitFor(t, "op-token", one, "bob", "orphan")
			if was {
				holdWait(t, "staged", staged(one.d, "bob", 1))
			}
			hs := one.svc.waiting
			hs.mu.Lock()
			hs.recs[sent.HoldID].Runtime = "removed"
			hs.recs[sent.HoldID].ExpiresAt = hs.now().Add(100 * time.Millisecond)
			hs.mu.Unlock()
			holdWait(t, "it to leave the queue", func() bool { return !one.svc.openWaiting() })
			hs.mu.Lock()
			defer hs.mu.Unlock()
			want := fleet.HoldExpired
			if was {
				want = fleet.HoldReleased // it may have been read
			}
			if n := len(hs.ended); n != 1 || hs.ended[0].Hold.State != want {
				t.Fatalf("ended = %+v, want %s", hs.ended, want)
			}
		})
	}
}

func (d *chatDriver) Close(ctx context.Context, req fleet.Request, ref fleet.SessionRef) (fleet.Ack, error) {
	if d.closeErr != nil {
		return fleet.Ack{}, d.closeErr
	}
	return d.labelDriver.Close(ctx, req, ref)
}

// A close that does not happen leaves the messages waiting, and nothing is
// staged while one is under way.
func TestNextTurn_AFailedCloseKeepsWhatWaits(t *testing.T) {
	one, _ := waitingRig(t)
	one.join(t, "bob")
	sent := one.waitFor(t, "op-token", one, "bob", "still here")
	holdWait(t, "staged", staged(one.d, "bob", 1))
	one.d.closeErr = errors.New("the runtime would not close it")
	code, raw := labelCall(t, http.MethodDelete, one.srv.URL+"/v1/machines/one/sessions/bob", "op-token", nil, nil)
	if code < 300 {
		t.Fatalf("close = %d %s", code, raw)
	}
	holdWait(t, "staged again", staged(one.d, "bob", 1))
	stateIs(t, one, "bob", sent.HoldID, fleet.HoldOpen+"/")
}

func TestNextTurn_NothingIsStagedWhileACloseIsUnderWay(t *testing.T) {
	one, _ := waitingRig(t)
	one.join(t, "bob")
	closing := one.svc.closeWaiting(context.Background(), one.d, "bob")
	one.waitFor(t, "op-token", one, "bob", "while closing")
	time.Sleep(50 * time.Millisecond)
	if n := one.d.spool("bob").Waiting(); n != 0 {
		t.Fatalf("%d staged into a session being closed", n)
	}
	closing.abort()
	holdWait(t, "staged once the close is off", staged(one.d, "bob", 1))
}

// A numbered message whose session cannot be verified is kept, and not for
// ever: it still expires.
func TestNextTurn_ANumberedOneThatCannotBeVerifiedStillExpires(t *testing.T) {
	one, _ := waitingRig(t)
	alice := one.join(t, "alice")
	one.join(t, "bob")
	one.d.cannotSee(true)
	sent := one.waitFor(t, alice, one, "bob", "for bob")
	one.d.setPartial(true, "bob")
	time.Sleep(50 * time.Millisecond)
	if !one.svc.openWaiting() {
		t.Fatal("a session that could not be seen was taken to be gone")
	}
	hs := one.svc.waiting
	hs.mu.Lock()
	hs.recs[sent.HoldID].ExpiresAt = hs.now().Add(100 * time.Millisecond)
	hs.mu.Unlock()
	holdWait(t, "it to leave the queue", func() bool { return !one.svc.openWaiting() })
	hs.mu.Lock()
	defer hs.mu.Unlock()
	if n := len(hs.ended); n != 1 || hs.ended[0].Hold.State != fleet.HoldExpired {
		t.Fatalf("ended = %+v", hs.ended)
	}
}

// The session is renamed between the poll and the staging, and the runtime
// answers that it has no session of the old name. The handle says it was a
// rename: nothing ends.
func TestNextTurn_NoSessionAtStagingAfterARenameEndsNothing(t *testing.T) {
	one, _ := waitingRig(t)
	alice := one.join(t, "alice")
	one.join(t, "bob")
	var once sync.Once
	one.d.turns.set(func() {
		one.d.turns.stageErr = func(string) error {
			var err error
			once.Do(func() {
				if _, rerr := one.d.Rename(context.Background(), fleet.Request{}, fleet.SessionRef{ID: "bob"}, "bob2"); rerr != nil {
					t.Error(rerr)
				}
				err = fleet.ErrNoSuchSession
			})
			return err
		}
	})
	sent := one.waitFor(t, alice, one, "bob", "follow me")
	holdWait(t, "staged under the new name", staged(one.d, "bob2", 1))
	if st := one.holdState(t, alice, one, "bob2", sent.HoldID); st != fleet.HoldOpen+"/" {
		t.Fatalf("state = %q", st)
	}
}

// A rename through this service is under way and has not moved the record yet:
// that the old name has no session is not an end, even for a message a turn has
// already taken.
func TestNextTurn_ARenameUnderWayEndsNothing(t *testing.T) {
	one, _ := waitingRig(t)
	one.join(t, "bob")
	sent := one.waitFor(t, "op-token", one, "bob", "taken")
	holdWait(t, "staged", staged(one.d, "bob", 1))
	done := one.svc.waiting.beginRename("bob")
	defer done()
	one.d.claim("bob")
	one.d.turns.set(func() { one.d.turns.pollErr = fleet.ErrNoSuchSession })
	time.Sleep(50 * time.Millisecond)
	stateIs(t, one, "bob", sent.HoldID, fleet.HoldOpen+"/")
}

// The runtime says it has no session of that name, and the handle cannot be
// resolved to say whether it was renamed: unknown is not an end.
func TestNextTurn_AHandleThatCannotBeResolvedIsNotAnEnd(t *testing.T) {
	one, _ := waitingRig(t)
	alice := one.join(t, "alice")
	one.join(t, "bob")
	one.d.turns.set(func() { one.d.turns.stageErr = func(string) error { return errors.New("not yet") } })
	sent := one.waitFor(t, alice, one, "bob", "for bob")
	var once sync.Once
	var gone atomic.Bool
	one.d.turns.set(func() {
		one.d.turns.onPoll = func(string) {
			once.Do(func() {
				one.d.setPartial(true, "bob")
				one.d.turns.set(func() { one.d.turns.pollErr = fleet.ErrNoSuchSession })
				gone.Store(true)
			})
		}
	})
	holdWait(t, "a poll that says it is gone", gone.Load)
	time.Sleep(50 * time.Millisecond)
	if !one.svc.openWaiting() {
		t.Fatalf("message %s ended on a handle that could not be resolved", sent.HoldID)
	}
}
