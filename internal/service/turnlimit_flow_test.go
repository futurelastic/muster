package service

// muster #750: the whole path — two sessions answering each other, a person's
// message, a restart, a rename, and a runtime that cannot keep the message.
// The rig is mcp_test.go's two machines, with real credentials and MCP tools.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/humanproof"
)

// sessionOf reads a session as the operator: a session credential cannot read
// another session's state.
func sessionOf(t *testing.T, m *chatMachine, id string) fleet.Session {
	t.Helper()
	code, raw := labelCall(t, http.MethodGet, m.srv.URL+"/v1/machines/"+string(m.name)+"/sessions/"+id, "op-token", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("read %s = %d %s", id, code, raw)
	}
	var s fleet.Session
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatalf("read %s: %v in %s", id, err, raw)
	}
	return s
}

func sessionLimitedEvents(svc *Service) []fleet.SessionLimitedPayload {
	svc.events.mu.Lock()
	defer svc.events.mu.Unlock()
	var out []fleet.SessionLimitedPayload
	for _, ev := range svc.events.ring {
		if ev.Kind != fleet.EventSessionLimited {
			continue
		}
		if p, ok := ev.Payload.(fleet.SessionLimitedPayload); ok {
			out = append(out, p)
		}
	}
	return out
}

func TestTurnLimit_TwoSessionsThatAnswerEachOtherStop(t *testing.T) {
	one, _ := boundRig(t)
	alice := one.join(t, "alice")
	bob := one.join(t, "bob")

	// Both directions fill both sessions' hours.
	for i := 0; i < testMessageBound; i++ {
		if got := one.send(t, alice, one, "bob", fmt.Sprintf("alice %d", i)); got.isError {
			t.Fatalf("alice %d = %+v", i, got)
		}
		if got := one.send(t, bob, one, "alice", fmt.Sprintf("bob %d", i)); got.isError {
			t.Fatalf("bob %d = %+v", i, got)
		}
	}
	if n := len(one.d.got("bob")); n != testMessageBound {
		t.Fatalf("bob received %d messages, want %d", n, testMessageBound)
	}

	over := one.send(t, alice, one, "bob", "one too many")
	if over.isError || over.Outcome != fleet.OutcomeDeferred || !over.Limited || over.HoldID == "" {
		t.Fatalf("the message over the bound = %+v", over)
	}
	if !strings.Contains(over.Reason, "limited to 3 messages") {
		t.Errorf("reason = %q, want the bound", over.Reason)
	}
	// More stopped messages stay in the same occurrence: one event, not one
	// per message.
	for i := 0; i < 3; i++ {
		if again := one.send(t, alice, one, "bob", fmt.Sprintf("also kept %d", i)); again.Outcome != fleet.OutcomeDeferred || !again.Limited {
			t.Fatalf("kept message %d = %+v", i, again)
		}
	}
	if evs := sessionLimitedEvents(one.svc); len(evs) != 1 {
		t.Fatalf("%d session.limited events, want one", len(evs))
	}
	if n := len(one.d.got("bob")); n != testMessageBound {
		t.Errorf("a limited message reached the driver: %d messages", n)
	}

	state := sessionOf(t, one, "bob")
	if state.State.MessageLimit == nil {
		t.Fatal("the receiving session's state carries no messageLimit")
	}
	ml := state.State.MessageLimit
	if ml.PerHour != testMessageBound || ml.Kept != 4 || ml.ReachedAt == nil || ml.LastAt == nil {
		t.Errorf("messageLimit = %+v, want perHour %d and 4 kept", ml, testMessageBound)
	}
}

func TestTurnLimit_APersonsMessageGoesAtOnceAndClears(t *testing.T) {
	iss := newProofIssuer(t)
	keys := filepath.Join(t.TempDir(), "keys.json")
	iss.keyList(t, keys)
	one, _ := boundRig(t)
	one.svc.SetHumanProof(humanproof.NewVerifier([]string{keys}))
	alice := one.join(t, "alice")
	one.join(t, "bob")

	overTheBound(t, one, alice)
	before := len(one.d.got("bob"))
	text := "a person typed this"
	proof := iss.mint(t, proofFor{aud: "one", target: "bob", text: text, id: "hp-turnlimit-flow"})
	code, raw := labelCall(t, http.MethodPost, one.srv.URL+"/v1/machines/one/sessions/bob/input", alice,
		map[string]any{"text": text, "submit": true}, proofHeader(proof))
	if code != http.StatusOK {
		t.Fatalf("a proven person's send = %d %s", code, raw)
	}
	got := one.d.got("bob")
	if len(got) != before+1 || !strings.HasSuffix(got[len(got)-1].text, text) {
		t.Fatalf("the person's message did not go at once: %+v", got)
	}
	if st := sessionOf(t, one, "bob"); st.State.MessageLimit != nil {
		t.Errorf("the person's message left messageLimit = %+v", st.State.MessageLimit)
	}
	// The kept one still arrives with the next turn, in order. Staging is the
	// release loop's, so wait for it before the turn claims the spool.
	holdWait(t, "the kept message to be staged", staged(one.d, "bob", 1))
	texts := one.d.turn(t, "bob")
	if len(texts) != 1 || !strings.HasSuffix(texts[0], "over") {
		t.Fatalf("the next turn read %q", texts)
	}
	if got := one.send(t, alice, one, "bob", "after the person"); got.isError || got.Outcome == fleet.OutcomeRefused || got.Outcome == fleet.OutcomeDeferred {
		t.Fatalf("a message after the person cleared the count = %+v", got)
	}
}

func TestTurnLimit_SurvivesARestartAndARename(t *testing.T) {
	one, _ := boundRig(t)
	alice := one.join(t, "alice")
	one.join(t, "bob")
	overTheBound(t, one, alice)

	one.restart(t)
	one.svc.SetSessionMessagesPerHour(testMessageBound)
	// The open occurrence came back with the count, so this does not announce
	// the same occurrence again.
	if got := one.send(t, alice, one, "bob", "after restart"); got.Outcome != fleet.OutcomeDeferred || !got.Limited {
		t.Fatalf("the bound did not survive the restart: %+v", got)
	}
	if evs := sessionLimitedEvents(one.svc); len(evs) != 0 {
		t.Errorf("a restart sent %d more session.limited events", len(evs))
	}

	one.rename(t, "bob", "robert")
	state := sessionOf(t, one, "robert")
	if state.State.MessageLimit == nil {
		t.Fatal("the count did not follow the rename")
	}
	if got := one.send(t, alice, one, "robert", "after rename"); got.Outcome != fleet.OutcomeDeferred || !got.Limited {
		t.Fatalf("the bound did not follow the rename: %+v", got)
	}
}

func TestTurnLimit_OffCountsAndHoldsNothing(t *testing.T) {
	one, _ := chatPair(t, false)
	one.d.takeTurns(t)
	one.svc.SetSessionMessagesPerHour(0)
	alice := one.join(t, "alice")
	one.join(t, "bob")

	for i := 0; i < DefaultSessionMessagesPerHour*3; i++ {
		got := one.send(t, alice, one, "bob", fmt.Sprintf("off %d", i))
		if got.isError || got.Outcome == fleet.OutcomeRefused || got.Outcome == fleet.OutcomeDeferred {
			t.Fatalf("message %d with the bound off = %+v", i, got)
		}
	}
	if st := sessionOf(t, one, "bob"); st.State.MessageLimit != nil {
		t.Errorf("the bound was off, yet state carries %+v", st.State.MessageLimit)
	}
	one.svc.turnLimit.mu.Lock()
	defer one.svc.turnLimit.mu.Unlock()
	if len(one.svc.turnLimit.recs) != 0 {
		t.Errorf("the bound was off, yet %d sessions are counted", len(one.svc.turnLimit.recs))
	}
}

func TestTurnLimit_WhatCannotBeKeptIsRefusedAndSaysWhy(t *testing.T) {
	one, _ := chatPair(t, false) // no next-turn capability
	one.svc.SetSessionMessagesPerHour(1)
	alice := one.join(t, "alice")
	one.join(t, "bob")

	if got := one.send(t, alice, one, "bob", "first"); got.isError || got.Outcome == fleet.OutcomeRefused {
		t.Fatalf("the first message = %+v", got)
	}
	before := len(one.d.got("bob"))
	got := one.send(t, alice, one, "bob", "over")
	if got.isError || got.Outcome != fleet.OutcomeRefused || got.Limited {
		t.Fatalf("a message that cannot be kept = %+v, want a plain refusal", got)
	}
	if !strings.Contains(got.Reason, "limited to 1 message") || !strings.Contains(got.Reason, "not supported") {
		t.Errorf("reason = %q, want the bound and the cause", got.Reason)
	}
	if n := len(one.d.got("bob")); n != before {
		t.Errorf("a refused message reached the driver: %d, want %d", n, before)
	}
	if evs := sessionLimitedEvents(one.svc); len(evs) != 0 {
		t.Errorf("a message that was not kept opened %d occurrences", len(evs))
	}
}

func TestTurnLimit_ARepeatOfAKeptMessageIsTheSameHold(t *testing.T) {
	one, _ := boundRig(t)
	alice := one.join(t, "alice")
	one.join(t, "bob")
	overTheBound(t, one, alice)

	first := one.send(t, alice, one, "bob", "over")
	if first.Outcome != fleet.OutcomeDeferred || !first.Limited || first.HoldID == "" {
		t.Fatalf("the message at the bound = %+v", first)
	}
	if again := one.send(t, alice, one, "bob", "over"); again.HoldID != first.HoldID || !again.Limited {
		t.Fatalf("a repeat = %+v, want hold %s", again, first.HoldID)
	}

	// A retry after the hour moved is still the same held message, not a second
	// delivery: a repeat is answered before a new place is taken.
	one.svc.turnLimit.mu.Lock()
	one.svc.turnLimit.now = func() time.Time { return time.Now().Add(turnLimitWindow + time.Minute) }
	one.svc.turnLimit.mu.Unlock()
	if after := one.send(t, alice, one, "bob", "over"); after.HoldID != first.HoldID {
		t.Fatalf("a repeat after the window moved = %+v, want hold %s", after, first.HoldID)
	}
}

func TestTurnLimit_RacingSendsNeverPassTheLimit(t *testing.T) {
	one, _ := boundRig(t)
	alice := one.join(t, "alice")
	one.join(t, "bob")
	// All but the last place used: one racing send may take it.
	for i := 0; i < testMessageBound-1; i++ {
		if got := one.send(t, alice, one, "bob", fmt.Sprintf("first %d", i)); got.isError || got.Outcome == fleet.OutcomeRefused || got.Outcome == fleet.OutcomeDeferred {
			t.Fatalf("message %d = %+v", i, got)
		}
	}

	const racing = 50
	answers := make([]toolAnswer, racing)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < racing; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			answers[i] = one.send(t, alice, one, "bob", fmt.Sprintf("race %d", i))
		}(i)
	}
	close(start)
	wg.Wait()

	delivered, limited, held := 0, 0, 0
	for _, got := range answers {
		switch {
		case got.isError:
			t.Errorf("a racing send failed: %+v", got)
		case got.Outcome == fleet.OutcomeDeferred && !got.Limited:
			t.Errorf("a racing send was deferred without the limit: %+v", got)
		case got.Outcome == fleet.OutcomeDeferred:
			limited++
			if got.HoldID != "" {
				held++
			}
		case got.Outcome == fleet.OutcomeRefused:
			// A waiting-queue bound can refuse the extras: not a delivery.
		default:
			delivered++
		}
	}
	if delivered != 1 {
		t.Errorf("%d racing sends were delivered, want exactly one", delivered)
	}
	if limited == 0 || held != limited {
		t.Errorf("%d limited, %d with a hold", limited, held)
	}
	if n := len(one.d.got("bob")); n != testMessageBound {
		t.Errorf("%d messages reached the driver, want %d: a racing send passed the bound", n, testMessageBound)
	}
	if evs := sessionLimitedEvents(one.svc); len(evs) != 1 {
		t.Errorf("%d session.limited events, want one", len(evs))
	}
}

// A message from a session on another machine is counted by the machine that
// owns the receiver, however the peer identifies it.
func TestTurnLimit_APeersSessionCountsTheSame(t *testing.T) {
	for _, signed := range []bool{false, true} {
		name := "a token peer"
		if signed {
			name = "a signed peer"
		}
		t.Run(name, func(t *testing.T) {
			one, two := chatPair(t, signed)
			one.d.takeTurns(t)
			two.d.takeTurns(t)
			one.svc.SetSessionMessagesPerHour(testMessageBound)
			two.svc.SetSessionMessagesPerHour(testMessageBound)
			alice := one.join(t, "alice")
			one.join(t, "bob")
			carol := two.join(t, "carol")
			overTheBound(t, one, alice)
			if got := two.send(t, carol, one, "bob", "from a peer"); got.Outcome != fleet.OutcomeDeferred || !got.Limited {
				t.Fatalf("a peer's message over the bound = %+v", got)
			}
			two.svc.turnLimit.mu.Lock()
			n := len(two.svc.turnLimit.recs)
			two.svc.turnLimit.mu.Unlock()
			if n != 0 {
				t.Errorf("the relaying machine counted %d sessions", n)
			}
		})
	}

	t.Run("without Fleet-Sender", func(t *testing.T) {
		// A peer that predates the sender extension, or a shared-token fleet,
		// asserts the session only in Fleet-On-Behalf-Of. It is still counted.
		one, _ := boundRig(t)
		alice := one.join(t, "alice")
		one.join(t, "bob")
		overTheBound(t, one, alice)
		code, raw := labelCall(t, http.MethodPost, one.srv.URL+"/v1/machines/one/sessions/bob/input", "two-token",
			map[string]any{"text": "relayed by assertion only", "submit": true},
			map[string]string{onBehalfOfHeader: sessionPrincipalPrefix + "two/carol"})
		if code != http.StatusOK {
			t.Fatalf("the relayed send = %d %s", code, raw)
		}
		var r fleet.DeliveryReceipt
		if err := json.Unmarshal(raw, &r); err != nil {
			t.Fatalf("the relayed send: %v in %s", err, raw)
		}
		if r.Outcome != fleet.OutcomeDeferred || !r.Limited {
			t.Fatalf("a relayed session's message over the bound = %+v", r)
		}
	})

	t.Run("a peer holding human relay", func(t *testing.T) {
		// Its sessions are still sessions: exempting them would let a loop
		// across that peer clear its own count.
		one, two := chatPair(t, false, func(o, _ *Config) {
			o.Principals[0].Grants = append(o.Principals[0].Grants, GrantHumanRelay)
		})
		one.d.takeTurns(t)
		two.d.takeTurns(t)
		one.svc.SetSessionMessagesPerHour(testMessageBound)
		two.svc.SetSessionMessagesPerHour(testMessageBound)
		alice := one.join(t, "alice")
		one.join(t, "bob")
		carol := two.join(t, "carol")
		overTheBound(t, one, alice)
		if got := two.send(t, carol, one, "bob", "a session behind a relay"); got.Outcome != fleet.OutcomeDeferred || !got.Limited {
			t.Fatalf("a human-relay peer's session over the bound = %+v", got)
		}
	})
}

// The same as TestTurnLimit_APersonsMessageGoesAtOnceAndClears, for a principal
// whose grant makes its message the person's own (the proof case is above).
func TestTurnLimit_AGrantsMessageGoesAtOnceAndClears(t *testing.T) {
	one, _ := boundRig(t)
	alice := one.join(t, "alice")
	one.join(t, "bob")
	overTheBound(t, one, alice)

	before := len(one.d.got("bob"))
	code, raw := labelCall(t, http.MethodPost, one.srv.URL+"/v1/machines/one/sessions/bob/input", "op-token",
		map[string]any{"text": "a person typed this", "submit": true}, nil)
	if code != http.StatusOK {
		t.Fatalf("a granted person's send = %d %s", code, raw)
	}
	var r fleet.DeliveryReceipt
	if err := json.Unmarshal(raw, &r); err != nil {
		t.Fatalf("a granted person's send: %v in %s", err, raw)
	}
	if got := one.d.got("bob"); len(got) != before+1 || !strings.HasSuffix(got[len(got)-1].text, "a person typed this") {
		t.Fatalf("the granted person's message did not go at once: %+v", got)
	}
	if st := sessionOf(t, one, "bob"); st.State.MessageLimit != nil {
		t.Errorf("the granted person's message left messageLimit = %+v", st.State.MessageLimit)
	}
	if got := one.send(t, alice, one, "bob", "after the person"); got.isError || got.Outcome == fleet.OutcomeRefused || got.Outcome == fleet.OutcomeDeferred {
		t.Fatalf("a message after the person cleared the count = %+v", got)
	}
}

// The rows of the plan's "what is counted" table the other tests do not pin on
// their own: an unconfirmed send still counts, and one that starts no turn does
// not.
func TestTurnLimit_WhatIsCounted(t *testing.T) {
	t.Run("unknown counts", func(t *testing.T) {
		one, _ := boundRig(t)
		alice := one.join(t, "alice")
		one.join(t, "bob")
		one.d.setMode("bob", "unknown")
		for i := 0; i < testMessageBound; i++ {
			if got := one.send(t, alice, one, "bob", fmt.Sprintf("unknown %d", i)); got.Outcome != fleet.OutcomeUnknown {
				t.Fatalf("message %d = %+v, want unknown", i, got)
			}
		}
		one.d.setMode("bob", "")
		if got := one.send(t, alice, one, "bob", "after an unconfirmed hour"); got.Outcome != fleet.OutcomeDeferred || !got.Limited {
			t.Fatalf("a message after an unconfirmed hour = %+v", got)
		}
	})

	t.Run("turn next does not count", func(t *testing.T) {
		one, _ := boundRig(t)
		alice := one.join(t, "alice")
		one.join(t, "bob")
		for i := 0; i < testMessageBound; i++ {
			if r := one.waitFor(t, alice, one, "bob", fmt.Sprintf("waiting %d", i)); r.Limited {
				t.Fatalf("a turn:next message %d was limited", i)
			}
		}
		// The hour is untouched: as many ordinary sends fit as if none had
		// waited, and the next one is over.
		for i := 0; i < testMessageBound; i++ {
			if got := one.send(t, alice, one, "bob", fmt.Sprintf("ordinary %d", i)); got.isError || got.Outcome == fleet.OutcomeRefused || got.Outcome == fleet.OutcomeDeferred {
				t.Fatalf("ordinary message %d = %+v", i, got)
			}
		}
		if got := one.send(t, alice, one, "bob", "over"); got.Outcome != fleet.OutcomeDeferred || !got.Limited {
			t.Fatalf("a message after %d next-turn ones = %+v", testMessageBound, got)
		}
	})
}

// A send that was held (#588) took its place in the hour when it arrived. If
// the hold then ends without delivering it, the place comes back.
func TestTurnLimit_AHeldSendThatIsGivenUpGivesItsPlaceBack(t *testing.T) {
	fill := func(t *testing.T, one *chatMachine, alice string) []string {
		t.Helper()
		one.d.setMode("bob", "busy") // refused, clears by itself: held
		var ids []string
		for i := 0; i < testMessageBound; i++ {
			got := one.send(t, alice, one, "bob", fmt.Sprintf("held %d", i))
			if got.Outcome != fleet.OutcomeDeferred || got.Limited || got.HoldID == "" {
				t.Fatalf("held message %d = %+v", i, got)
			}
			ids = append(ids, got.HoldID)
		}
		if got := one.send(t, alice, one, "bob", "over"); got.Outcome != fleet.OutcomeDeferred || !got.Limited {
			t.Fatalf("a message after %d held ones = %+v", testMessageBound, got)
		}
		return ids
	}
	accepted := func(t *testing.T, one *chatMachine, alice, why string) {
		t.Helper()
		one.d.setMode("bob", "")
		if got := one.send(t, alice, one, "bob", "after the place came back"); got.isError || got.Outcome == fleet.OutcomeRefused || got.Outcome == fleet.OutcomeDeferred {
			t.Fatalf("%s: the next message = %+v", why, got)
		}
	}

	t.Run("not-a-sessions-to-cancel", func(t *testing.T) {
		// The cancel route is not one a session credential may call (#749 kept
		// listing for the sender, not cancelling), so a counted hold's sender
		// cannot give its place back early: it stays spent until the hold ends.
		one, _ := boundRig(t)
		alice := one.join(t, "alice")
		one.join(t, "bob")
		for _, id := range fill(t, one, alice) {
			code, raw := labelCall(t, http.MethodDelete, one.srv.URL+"/v1/machines/one/sessions/bob/holds/"+id, alice, nil, nil)
			if code != http.StatusUnauthorized {
				t.Fatalf("a session's cancel = %d %s", code, raw)
			}
		}
		if got := one.send(t, alice, one, "bob", "still over"); got.Outcome != fleet.OutcomeDeferred || !got.Limited {
			t.Fatalf("the place came back without the hold ending: %+v", got)
		}
	})

	t.Run("expired", func(t *testing.T) {
		one, _ := boundRig(t)
		alice := one.join(t, "alice")
		one.join(t, "bob")
		// Long enough for the four sends that fill the hour, short enough not
		// to hold the test up.
		one.svc.SetHoldExpiry(500 * time.Millisecond)
		ids := fill(t, one, alice)
		holdWait(t, "the holds to expire", func() bool {
			expired := map[string]bool{}
			for _, e := range holdEvents(one.svc, fleet.EventDeliveryEnded) {
				if e.State == fleet.HoldExpired {
					expired[e.HoldID] = true
				}
			}
			for _, id := range ids {
				if !expired[id] {
					return false
				}
			}
			return true
		})
		accepted(t, one, alice, "after the expiries")
	})
}
