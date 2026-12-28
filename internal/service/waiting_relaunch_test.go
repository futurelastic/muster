package service

// muster #749: a paced relaunch (muster #714) closes a session and resumes it.
// What waits for its next turn waits for the resumed one.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/nextturn"
	"github.com/futurelastic/muster/internal/sessioncred"
	"github.com/futurelastic/muster/internal/state"
)

// rlTurnDriver is a relaunchable runtime that also keeps waiting messages. Each
// start of a name is a new run.
type rlTurnDriver struct {
	*rlDriver
	*turnBox
	facts *stopFacts
}

func (d rlTurnDriver) StopCheck(context.Context, fleet.SessionRef) (driver.StopCheck, string, error) {
	return d.facts.check()
}

func (d rlTurnDriver) StopPoll(_ context.Context, ref fleet.SessionRef, _ string, watches []driver.StopWatch) ([]driver.StopResult, error) {
	return d.facts.poll(ref.ID, watches)
}

func (d rlTurnDriver) Capabilities() fleet.DriverCapabilities {
	c := d.rlDriver.Capabilities()
	c.DeliversNextTurn = true
	return c
}

// Rename moves a session to another name, as a real runtime would, so the
// service's own rename route works on this rig: a kept reply is shown to follow
// the session it answers across a rename (muster #750). The run a name is on
// follows too — a rename is not a restart.
func (d rlTurnDriver) Rename(_ context.Context, _ fleet.Request, ref fleet.SessionRef, to string) (fleet.RenameAck, error) {
	d.rlDriver.mu.Lock()
	s, ok := d.rlDriver.sessions[ref.ID]
	if ok {
		delete(d.rlDriver.sessions, ref.ID)
		s.s.ID, s.s.Name = to, to
		d.rlDriver.sessions[to] = s
	}
	d.rlDriver.mu.Unlock()
	if !ok {
		return fleet.RenameAck{}, fleet.ErrNoSuchSession
	}
	d.turnBox.set(func() {
		if run, on := d.turnBox.runs[ref.ID]; on {
			d.turnBox.runs[to] = run
			delete(d.turnBox.runs, ref.ID)
		}
	})
	return fleet.RenameAck{Accepted: true}, nil
}

type rlWaitingRig struct {
	*rlRig
	turns *turnBox
	creds *sessioncred.Store
	facts *stopFacts
}

// newRlWaitingRig is a relaunch rig with one idle session, s01, whose sends are
// kept until a turn reads them.
func newRlWaitingRig(t *testing.T) *rlWaitingRig {
	t.Helper()
	clock := &rlClock{t: time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)}
	d := newRlDriver(clock)
	facts := newStopFacts()
	turns := newTurnBox(t, func(id string) bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		_, ok := d.sessions[id]
		return ok
	})
	starts := 0
	d.afterCreate = func(name string) {
		starts++
		run := strconv.Itoa(starts)
		turns.set(func() { turns.runs[name] = run })
	}
	dir := t.TempDir()
	st, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := NewWithState("testbox", st)
	if err != nil {
		t.Fatal(err)
	}
	creds, err := sessioncred.Open(st)
	if err != nil {
		t.Fatal(err)
	}
	svc.SetSessionCredentials(creds)
	svc.relaunch.manual = true
	svc.relaunch.now = clock.now
	svc.setHoldPoll(5 * time.Millisecond)
	if err := svc.RegisterLocalDriver(rlKind, rlTurnDriver{d, turns, facts}); err != nil {
		t.Fatal(err)
	}
	svc.stops.least, svc.stops.most = 2*time.Millisecond, 20*time.Millisecond
	svc.StartHolds()
	srv := httptest.NewServer(NewMux(svc, tokenCfg()))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { _ = svc.Close() })
	r := &rlRig{t: t, dir: dir, svc: svc, d: d, clock: clock, srv: srv, cwd: t.TempDir()}
	r.sessions(1)
	return &rlWaitingRig{rlRig: r, turns: turns, creds: creds, facts: facts}
}

// sendWaiting sends s01 a message that waits, as token.
func (r *rlWaitingRig) sendWaiting(token, text string) fleet.DeliveryReceipt {
	r.t.Helper()
	code, raw := r.call(http.MethodPost, "/v1/machines/testbox/sessions/s01/input", token,
		`{"text":`+strconv.Quote(text)+`,"turn":"next"}`, nil)
	var out fleet.DeliveryReceipt
	if code != http.StatusOK || json.Unmarshal(raw, &out) != nil || out.Outcome != fleet.OutcomeDeferred {
		r.t.Fatalf("send = %d %s", code, raw)
	}
	return out
}

// withSender adds a second session, s02, and gives both credentials, as every
// start of one does from here on. It returns s02's token.
func (r *rlWaitingRig) withSender() string {
	r.t.Helper()
	mint := func(name string) string {
		p, err := r.creds.Mint(rlKind)
		if err != nil {
			r.t.Fatal(err)
		}
		if err := p.Bind(name); err != nil {
			r.t.Fatal(err)
		}
		p.Keep()
		return readTokenFile(r.t, p.Path())
	}
	r.create("s02", "")
	mint("s01")
	sender := mint("s02")
	r.d.afterCreate = func(prev func(string)) func(string) {
		return func(name string) {
			prev(name)
			mint(name)
		}
	}(r.d.afterCreate)
	return sender
}

func (r *rlWaitingRig) hold(id string) (state string, outcome fleet.Outcome) {
	r.t.Helper()
	code, raw := r.call(http.MethodGet, "/v1/machines/testbox/sessions/s01/holds", testToken, "", nil)
	var l fleet.HoldList
	if code != http.StatusOK || json.Unmarshal(raw, &l) != nil {
		r.t.Fatalf("holds = %d %s", code, raw)
	}
	for _, h := range l.Holds {
		if h.HoldID == id {
			return h.State, h.Outcome
		}
	}
	return "", ""
}

func (r *rlWaitingRig) waiting() int {
	return r.waitingFor("s01")
}

// waitingFor is how many messages wait for the named session's next turn.
func (r *rlWaitingRig) waitingFor(name string) int {
	return r.turns.spoolOf(name, r.turns.run(name)).Waiting()
}

func TestNextTurn_APacedRelaunchKeepsWhatWaits(t *testing.T) {
	r := newRlWaitingRig(t)
	got := r.sendWaiting(testToken, "after the relaunch")
	holdWait(t, "staged", func() bool { return r.waiting() == 1 })
	before := r.turns.run("s01")

	run := r.finish(r.start(`{}`).ID)
	if row := rowOf(t, run, "s01"); row.State != fleet.RelaunchRowResumed {
		t.Fatalf("row = %+v", row)
	}
	if r.turns.run("s01") == before {
		t.Fatal("the session was not started again")
	}
	holdWait(t, "staged for the resumed session", func() bool { return r.waiting() == 1 })
	if st, _ := r.hold(got.HoldID); st != fleet.HoldOpen {
		t.Fatalf("state = %q", st)
	}
}

func TestNextTurn_APacedRelaunchThatTookOneReportsItUnknown(t *testing.T) {
	r := newRlWaitingRig(t)
	got := r.sendWaiting(testToken, "being read")
	holdWait(t, "staged", func() bool { return r.waiting() == 1 })
	r.turns.spoolOf("s01", r.turns.run("s01")).Take(time.Now(), nextturn.Taken{}, nil)
	r.finish(r.start(`{}`).ID)
	holdWait(t, "unknown", func() bool {
		st, o := r.hold(got.HoldID)
		return st == fleet.HoldReleased && o == fleet.OutcomeUnknown
	})
}

func TestNextTurn_ARelaunchThatFailsEndsWhatWaited(t *testing.T) {
	r := newRlWaitingRig(t)
	got := r.sendWaiting(testToken, "never read")
	holdWait(t, "staged", func() bool { return r.waiting() == 1 })
	r.d.createFails = func(fleet.SessionSpec) error { return errors.New("no room") }
	run := r.finish(r.start(`{}`).ID)
	if row := rowOf(t, run, "s01"); row.State != fleet.RelaunchRowFailed {
		t.Fatalf("row = %+v", row)
	}
	holdWait(t, "ended", func() bool {
		st, _ := r.hold(got.HoldID)
		return st == fleet.HoldEnded
	})
}

// A numbered message keeps its number: the relaunch moves its record to the new
// session's credential (muster #766), and the message and its stop watch follow.
func TestNextTurn_ANumberedOneKeepsItsNumberAfterARelaunch(t *testing.T) {
	r := newRlWaitingRig(t)
	sender := r.withSender()

	got := r.sendWaiting(sender, "answer me")
	if got.Reply == nil || got.Reply.Number == 0 {
		t.Fatalf("send = %+v", got)
	}
	holdWait(t, "staged", func() bool { return r.waiting() == 1 })
	handle, _ := r.creds.HandleOf(rlKind, "s01")

	r.finish(r.start(`{"sessions":["s01"]}`).ID)
	holdWait(t, "staged for the resumed session", func() bool { return r.waiting() == 1 })
	now, ok := r.creds.HandleOf(rlKind, "s01")
	if !ok || now == handle {
		t.Fatalf("handle = %q then %q", handle, now)
	}
	var h holdRecord
	for _, rec := range r.svc.waiting.queueOf("s01") {
		h = rec
	}
	if h.TargetHandle != now || h.replyNumber() != got.Reply.Number {
		t.Fatalf("the message is bound to %q number %d, want %q number %d",
			h.TargetHandle, h.replyNumber(), now, got.Reply.Number)
	}
	if _, ok := r.svc.requests.byNumber(now, h.replyNumber()); !ok {
		t.Fatal("its number answers nothing")
	}
	if w := r.watch(); w.Handle != now || w.Number != got.Reply.Number || w.Carrying != "" {
		t.Fatalf("the watch is on %q number %d carrying %q", w.Handle, w.Number, w.Carrying)
	}
	// A message that expires or is cancelled after the records moved and before
	// it has followed them is still found, so its watch can be ended.
	before := holdRecord{TargetHandle: handle, Reply: &fleet.ReplyReceipt{Number: got.Reply.Number}}
	if key, ok := r.svc.watchOf(before); !ok || key.request != got.Reply.Request {
		t.Fatalf("watchOf with the old handle = %+v %v", key, ok)
	}
}

// A relaunch that could not show the resumed session holds the same conversation
// moves nothing, and the message is numbered again there, as before.
func TestNextTurn_AnUnprovenRelaunchNumbersItAgain(t *testing.T) {
	r := newRlWaitingRig(t)
	sender := r.withSender()
	minted := r.d.afterCreate
	r.d.afterCreate = func(name string) {
		minted(name)
		r.d.mu.Lock()
		defer r.d.mu.Unlock()
		r.d.sessions[name].s.Conversation = nil
		r.d.sessions[name].s.ResumeOutcome = nil
	}

	got := r.sendWaiting(sender, "answer me")
	if got.Reply == nil || got.Reply.Number == 0 {
		t.Fatalf("send = %+v", got)
	}
	holdWait(t, "staged", func() bool { return r.waiting() == 1 })
	handle, _ := r.creds.HandleOf(rlKind, "s01")

	row := rowOf(t, r.finish(r.start(`{"sessions":["s01"]}`).ID), "s01")
	if row.State != fleet.RelaunchRowResumed || !strings.Contains(row.Error, "not moved") {
		t.Fatalf("row = %+v", row)
	}
	holdWait(t, "staged for the resumed session", func() bool { return r.waiting() == 1 })
	now, _ := r.creds.HandleOf(rlKind, "s01")
	var h holdRecord
	for _, rec := range r.svc.waiting.queueOf("s01") {
		h = rec
	}
	if h.TargetHandle != now || h.replyNumber() == 0 || h.replyNumber() == got.Reply.Number {
		t.Fatalf("the message is bound to %q number %d, want a new number on %q", h.TargetHandle, h.replyNumber(), now)
	}
	if _, ok := r.svc.requests.byNumber(now, h.replyNumber()); !ok {
		t.Fatal("its number answers nothing")
	}
	if _, ok := r.svc.requests.byNumber(handle, got.Reply.Number); !ok {
		t.Fatal("the old record was moved")
	}
}

// A relaunch that loses its name to another session ends what waited: the other
// session is not the one it was sent to.
func TestNextTurn_ARelaunchThatLosesItsNameGivesTheOtherSessionNothing(t *testing.T) {
	r := newRlWaitingRig(t)
	got := r.sendWaiting(testToken, "for the closed one")
	holdWait(t, "staged", func() bool { return r.waiting() == 1 })
	r.d.beforeCreate = func(name string) {
		r.turns.set(func() { r.turns.runs["s01"] = "another" })
		r.d.mu.Lock()
		defer r.d.mu.Unlock()
		started := r.d.clock.now().Add(time.Hour)
		r.d.sessions["s01"] = &rlSession{state: idleState(), s: fleet.Session{
			SessionRef: fleet.SessionRef{Machine: "testbox", ID: "s01", Name: "s01"},
			Runtime:    rlKind, Cwd: "/elsewhere", StartedAt: &started, State: idleState(),
		}}
	}
	run := r.finish(r.start(`{}`).ID)
	if row := rowOf(t, run, "s01"); row.State != fleet.RelaunchRowFailed {
		t.Fatalf("row = %+v", row)
	}
	holdWait(t, "ended", func() bool {
		st, _ := r.hold(got.HoldID)
		return st == fleet.HoldEnded
	})
	if n := r.turns.spoolOf("s01", "another").Waiting(); n != 0 {
		t.Fatalf("%d given to the session that took the name", n)
	}
}

func TestNextTurn_ARefusedRelaunchCloseKeepsWhatWaits(t *testing.T) {
	r := newRlWaitingRig(t)
	got := r.sendWaiting(testToken, "still here")
	holdWait(t, "staged", func() bool { return r.waiting() == 1 })
	r.d.closeFails = errors.New("the runtime would not close it")
	run := r.finish(r.start(`{}`).ID)
	if row := rowOf(t, run, "s01"); row.Closed {
		t.Fatalf("row = %+v", row)
	}
	holdWait(t, "staged again", func() bool { return r.waiting() == 1 })
	if st, _ := r.hold(got.HoldID); st != fleet.HoldOpen {
		t.Fatalf("state = %q", st)
	}
}

// Between the close and the new run there is no session: what is carried waits
// for the relaunch to be done with it, and is nobody's staged copy.
func TestNextTurn_WhatIsCarriedWaitsForTheRelaunch(t *testing.T) {
	r := newRlWaitingRig(t)
	got := r.sendWaiting(testToken, "carried")
	holdWait(t, "staged", func() bool { return r.waiting() == 1 })
	looked := false
	r.d.beforeCreate = func(string) {
		looked = true
		time.Sleep(50 * time.Millisecond) // several passes
		q := r.svc.waiting.queueOf("s01")
		if len(q) != 1 || !q[0].Carrying || q[0].Staged || q[0].Instance != "" {
			t.Errorf("between the runs the queue is %+v", q)
		}
	}
	r.finish(r.start(`{}`).ID)
	if !looked {
		t.Fatal("the relaunch never created")
	}
	holdWait(t, "staged for the resumed session", func() bool { return r.waiting() == 1 })
	if st, _ := r.hold(got.HoldID); st != fleet.HoldOpen {
		t.Fatalf("state = %q", st)
	}
}

// A restart between the close and the carry leaves the messages bound to the
// closed run: the create of the row carries them.
func TestNextTurn_AMessageSurvivesARestartInTheMiddleOfARelaunch(t *testing.T) {
	r := newRlWaitingRig(t)
	got := r.sendWaiting(testToken, "over a restart")
	holdWait(t, "staged", func() bool { return r.waiting() == 1 })
	var dir string
	var left *rlDriver
	r.d.afterClose = func(string) {
		if dir == "" {
			dir, left = pictureOf(t, r.rlRig)
		}
	}
	id := r.start(`{}`).ID
	r.finish(id)
	if dir == "" {
		t.Fatal("never closed")
	}

	turns := r.turns
	old := turns.run("s01")
	left.afterCreate = func(string) { turns.set(func() { turns.runs["s01"] = old + "-again" }) }
	turns.set(func() {
		turns.live = func(name string) bool {
			left.mu.Lock()
			defer left.mu.Unlock()
			_, ok := left.sessions[name]
			return ok
		}
	})
	st, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := NewWithState("testbox", st)
	if err != nil {
		t.Fatal(err)
	}
	svc.relaunch.manual = true
	svc.relaunch.now = r.clock.now
	svc.setHoldPoll(5 * time.Millisecond)
	if err := svc.RegisterLocalDriver(rlKind, rlTurnDriver{left, turns, r.facts}); err != nil {
		t.Fatal(err)
	}
	svc.StartHolds()
	srv := httptest.NewServer(NewMux(svc, tokenCfg()))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { _ = svc.Close() })
	again := &rlWaitingRig{turns: turns, rlRig: &rlRig{t: t, dir: dir, svc: svc, d: left, clock: r.clock, srv: srv, cwd: r.cwd}}
	again.finish(id)
	holdWait(t, "staged for the resumed session", func() bool { return again.waiting() == 1 })
	if st, _ := again.hold(got.HoldID); st != fleet.HoldOpen {
		t.Fatalf("state = %q", st)
	}
}

// A message the bound keeps is a reply like any other: after a paced relaunch it
// follows the session it answers, and its number is given again on the new run
// (muster #750).
func TestTurnLimit_AKeptReplyFollowsARenameAndARelaunch(t *testing.T) {
	r := newRlWaitingRig(t)
	sender := r.withSender()

	send := func(text string) fleet.DeliveryReceipt {
		t.Helper()
		code, raw := r.call(http.MethodPost, "/v1/machines/testbox/sessions/s01/input", sender,
			`{"text":`+strconv.Quote(text)+`}`, nil)
		var out fleet.DeliveryReceipt
		if code != http.StatusOK || json.Unmarshal(raw, &out) != nil {
			t.Fatalf("send %q = %d %s", text, code, raw)
		}
		return out
	}
	// The rig's driver takes no ordinary send, so the hour is filled by taking
	// its one place directly; the reply that arrives is what the bound keeps.
	r.svc.SetSessionMessagesPerHour(1)
	if _, ok := r.svc.turnLimit.reserve(rlKind, "s01", "the-only-place"); !ok {
		t.Fatal("the hour's only place was not taken")
	}
	got := send("answer me")
	if got.Outcome != fleet.OutcomeDeferred || !got.Limited || got.Reply == nil || got.Reply.Number == 0 {
		t.Fatalf("a reply over the limit = %+v", got)
	}
	holdWait(t, "staged", func() bool { return r.waiting() == 1 })
	handle, _ := r.creds.HandleOf(rlKind, "s01")
	number := got.Reply.Number

	// The session it answers is renamed: a reply follows it by handle, so it
	// still answers the same session, now under its new name.
	if code, raw := r.call(http.MethodPost, "/v1/machines/testbox/sessions/s01/rename", testToken,
		`{"name":"s01x"}`, nil); code != http.StatusAccepted {
		t.Fatalf("rename = %d %s", code, raw)
	}
	holdWait(t, "staged for the renamed session", func() bool { return r.waitingFor("s01x") == 1 })
	if now, ok := r.creds.HandleOf(rlKind, "s01x"); !ok || now != handle {
		t.Fatalf("a rename changed the handle: %q then %q", handle, now)
	}
	var h holdRecord
	for _, rec := range r.svc.waiting.queueOf("s01x") {
		h = rec
	}
	if !h.Limited || h.TargetHandle != handle || h.replyNumber() != number {
		t.Fatalf("the kept reply after the rename is bound to %q number %d, want %q number %d",
			h.TargetHandle, h.replyNumber(), handle, number)
	}
	if _, ok := r.svc.requests.byNumber(handle, h.replyNumber()); !ok {
		t.Fatal("its number answers nothing after the rename")
	}

	// Then a paced relaunch: the resumed run has another credential, and the
	// reply follows that too.
	r.finish(r.start(`{"sessions":["s01x"]}`).ID)
	holdWait(t, "staged for the resumed session", func() bool { return r.waitingFor("s01x") == 1 })
	now, ok := r.creds.HandleOf(rlKind, "s01x")
	if !ok || now == handle {
		t.Fatalf("handle = %q then %q", handle, now)
	}
	for _, rec := range r.svc.waiting.queueOf("s01x") {
		h = rec
	}
	// The record moved with the relaunch, so the number is the same one.
	if !h.Limited || h.TargetHandle != now || h.replyNumber() != number {
		t.Fatalf("the kept reply is bound to %q number %d, want %q number %d",
			h.TargetHandle, h.replyNumber(), now, number)
	}
	if _, ok := r.svc.requests.byNumber(now, h.replyNumber()); !ok {
		t.Fatal("its number answers nothing after the relaunch")
	}
}

// The hour a session has used follows it across a paced relaunch: the resumed
// run has another credential, and what it already took from sessions still
// counts against it (muster #750).
func TestTurnLimit_TheCountSurvivesAPacedRelaunch(t *testing.T) {
	r := newRlWaitingRig(t)
	mint := func(name string) string {
		p, err := r.creds.Mint(rlKind)
		if err != nil {
			t.Fatal(err)
		}
		if err := p.Bind(name); err != nil {
			t.Fatal(err)
		}
		p.Keep()
		return readTokenFile(t, p.Path())
	}
	r.create("s02", "")
	mint("s01")
	sender := mint("s02")

	r.svc.SetSessionMessagesPerHour(1)
	if _, ok := r.svc.turnLimit.reserve(rlKind, "s01", "the-only-place"); !ok {
		t.Fatal("the hour's only place was not taken")
	}
	before, _ := r.creds.HandleOf(rlKind, "s01")
	r.finish(r.start(`{"sessions":["s01"]}`).ID)
	// The resumed run's credential appears after the close was settled, as a
	// launcher provides it; the count must adopt the new handle, not start over.
	now := mint("s01")
	if now == before {
		t.Fatalf("handle = %q then %q", before, now)
	}
	code, raw := r.call(http.MethodPost, "/v1/machines/testbox/sessions/s01/input", sender,
		`{"text":"after the relaunch"}`, nil)
	var got fleet.DeliveryReceipt
	if code != http.StatusOK || json.Unmarshal(raw, &got) != nil {
		t.Fatalf("send after the relaunch = %d %s", code, raw)
	}
	if got.Outcome != fleet.OutcomeDeferred || !got.Limited {
		t.Fatalf("what the new run already took = %+v, want a limited deferred message", got)
	}
	holdWait(t, "staged for the resumed session", func() bool { return r.waiting() == 1 })
}
