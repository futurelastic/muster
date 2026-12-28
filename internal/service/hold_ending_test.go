package service

// The order of what happens as a message leaves a queue — muster #923, #967.
// Nothing here pauses or repeats: each test looks at the queue at the moment
// the old order got wrong.

import (
	"context"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// endingWatch reports whether a goroutine is ending the watch of a message that
// never reached its session.
func endingWatch() bool {
	buf := make([]byte, 1<<20)
	return slices.ContainsFunc(strings.Split(string(buf[:runtime.Stack(buf, true)]), "\n\n"), func(g string) bool {
		return strings.Contains(g, ".(*Service).stopUndelivered(") && strings.Contains(g, ".(*stopStore).end(")
	})
}

// readsGone reports whether a reader of hs can find the message gone from the
// queue. A store that stays locked lets no reader in.
func readsGone(hs *holdStore, id string) bool {
	for end := time.Now().Add(200 * time.Millisecond); time.Now().Before(end); time.Sleep(time.Millisecond) {
		if hs.mu.TryLock() {
			_, open := hs.recs[id]
			hs.mu.Unlock()
			return !open
		}
	}
	return false
}

// A message that never reached its session stays in the queue, for every reader,
// until its watch is ended: a turn that ends afterwards is not told as the end
// of that request.
func TestHoldEnding_TheWatchIsEndedBeforeTheMessageReadsAsGone(t *testing.T) {
	refused := func(_ *testing.T, m *chatMachine, _ *holdStore, _ string) { m.d.setMode("bob", "refused") }
	expired := func(_ *testing.T, m *chatMachine, hs *holdStore, id string) {
		hs.mu.Lock()
		hs.recs[id].ExpiresAt = hs.now().Add(-time.Second)
		hs.mu.Unlock()
		// Not on this goroutine: the loop may already have taken the message and
		// hold the queue while it waits for the watch store, which the test holds.
		go m.svc.kickHolds()
	}
	// What the cancel route does for each queue. A session's own credential may
	// not call that route, and only a session's message is watched. Not on this
	// goroutine: each returns only once the watch is ended.
	cancelled := func(t *testing.T, m *chatMachine, hs *holdStore, id string) {
		go func() {
			var found, busy bool
			if hs == m.svc.waiting {
				_, found, busy = m.svc.cancelWaiting(context.Background(), id)
			} else {
				// Busy while the release loop has an attempt in flight.
				for busy = true; busy; time.Sleep(time.Millisecond) {
					_, found, busy = hs.cancel(id, m.svc.cancelledBySender())
				}
			}
			if !found || busy {
				t.Errorf("cancel: found=%v busy=%v", found, busy)
			}
		}()
	}
	for _, tc := range []struct {
		name string
		turn string
		end  func(*testing.T, *chatMachine, *holdStore, string)
	}{
		{"held, then refused", turnStart, refused},
		{"held, then expired", turnStart, expired},
		{"held, then cancelled", turnStart, cancelled},
		{"waiting, then expired", turnNext, expired},
		{"waiting, then cancelled", turnNext, cancelled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, _ := stopPair(t)
			m.d.takeTurns(t)
			alice := m.join(t, "alice")
			m.join(t, "bob")
			m.d.setMode("bob", "busy")
			hs, args := m.svc.holds, map[string]any{"session": "bob", "text": "do this"}
			if tc.turn == turnNext {
				hs, args["turn"] = m.svc.waiting, turnNext
			}
			sent := m.tool(t, alice, "send_message", args)
			if sent.isError || sent.HoldID == "" || sent.Reply == nil || !sent.Reply.Notice {
				t.Fatalf("send = %+v %+v", sent, sent.Reply)
			}
			key := stopKey{m.name, onlyRequest(t, m).ID}

			// The watch cannot be ended while the watch store is held.
			ss := m.svc.stops
			ss.mu.Lock()
			release := func() {
				if ss != nil {
					ss.mu.Unlock()
					ss = nil
				}
			}
			defer release()
			tc.end(t, m, hs, sent.HoldID)
			holdWait(t, "the watch to be on its way out", endingWatch)
			if readsGone(hs, sent.HoldID) {
				t.Fatal("the message reads as gone while its watch is still armed")
			}
			release()
			holdWait(t, "the message to leave the queue", func() bool { return readsGone(hs, sent.HoldID) })
			if w, ok := m.svc.stops.get(key); !ok || w.State != stopEnded || len(w.Pending)+len(w.Reasons) != 0 {
				t.Fatalf("watch = %+v", w)
			}
		})
	}
}

// Only what takes a message out of its queue ends its watch: an ending that finds
// the message gone already leaves the watch as it is.
func TestHoldEnding_ALateEndingLeavesTheWatch(t *testing.T) {
	m, _ := stopPair(t)
	alice := m.join(t, "alice")
	m.join(t, "bob")
	m.d.setMode("bob", "busy")
	sent := m.tool(t, alice, "send_message", map[string]any{"session": "bob", "text": "do this"})
	if sent.HoldID == "" {
		t.Fatalf("send = %+v", sent)
	}
	stale := m.svc.holds.queueOf("bob")[0]
	m.svc.finishHold(stale, fleet.HoldReleased, fleet.OutcomeSubmitted, "")
	m.svc.endHold(stale, fleet.HoldExpired, "", "too late")
	if w, ok := m.svc.stops.get(stopKey{m.name, onlyRequest(t, m).ID}); !ok || w.State != stopArmed {
		t.Fatalf("watch = %+v", w)
	}
}

// A waiting message is, at every moment, still waiting or ended. The queue is
// looked at whenever its clock is read and nobody holds it, which is what a
// reader arriving then would find.
func TestHoldEnding_AWaitingMessageLeavingTheQueueIsAlwaysReadable(t *testing.T) {
	for _, tc := range []struct {
		name string
		want string
		end  func(*testing.T, *chatMachine, string)
	}{
		{"delivered", fleet.HoldReleased, func(t *testing.T, m *chatMachine, _ string) { m.d.turn(t, "bob") }},
		{"expired", fleet.HoldExpired, func(_ *testing.T, m *chatMachine, id string) {
			hs := m.svc.waiting
			hs.mu.Lock()
			hs.recs[id].ExpiresAt = hs.now().Add(-time.Second)
			hs.mu.Unlock()
			m.svc.kickHolds()
		}},
		{"cancelled", fleet.HoldCancelled, func(t *testing.T, m *chatMachine, id string) {
			code, raw := labelCall(t, http.MethodDelete, m.srv.URL+"/v1/machines/one/sessions/bob/holds/"+id, "op-token", nil, nil)
			if code != http.StatusOK {
				t.Fatalf("cancel = %d %s", code, raw)
			}
		}},
		{"session gone", fleet.HoldEnded, func(_ *testing.T, m *chatMachine, _ string) { m.d.drop("bob") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, _ := waitingRig(t)
			hs := m.svc.waiting
			var queued atomic.Bool
			var neither atomic.Int32
			clock := hs.now
			// Set before the first send starts the loop that reads it.
			hs.now = func() time.Time {
				if queued.Load() && hs.mu.TryLock() {
					if len(hs.recs) == 0 && len(hs.ended) == 0 {
						neither.Add(1)
					}
					hs.mu.Unlock()
				}
				return clock()
			}
			m.join(t, "bob")
			// A session that cannot be looked at is given nothing to read.
			if tc.name == "session gone" {
				m.d.cannotSee(true)
			}
			sent := m.waitFor(t, "op-token", m, "bob", "news")
			if tc.name != "session gone" {
				holdWait(t, "staged", staged(m.d, "bob", 1))
			}
			queued.Store(true)
			tc.end(t, m, sent.HoldID)
			if tc.name == "session gone" {
				m.d.cannotSee(false)
			}
			holdWait(t, "it to leave the queue", func() bool { return !m.svc.openWaiting() })
			holdWait(t, "its ending", func() bool {
				hs.mu.Lock()
				defer hs.mu.Unlock()
				return len(hs.ended) == 1
			})
			if n := neither.Load(); n != 0 {
				t.Fatalf("the message was neither waiting nor ended at %d readings", n)
			}
			hs.mu.Lock()
			defer hs.mu.Unlock()
			if got := hs.ended[0].Hold; got.HoldID != sent.HoldID || got.State != tc.want {
				t.Fatalf("ended = %+v, want %s", got, tc.want)
			}
		})
	}
}
