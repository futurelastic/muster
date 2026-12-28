package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/drivers/stub"
	"github.com/futurelastic/muster/internal/state"
)

// Tests for muster #993: a closed record says the state last read of the
// session, whether the start-up read found the end, and who asked for a close.

func (d *labelDriver) setStatus(id string, status fleet.Status) {
	d.mu.Lock()
	defer d.mu.Unlock()
	s := d.sessions[id]
	s.State = fleet.ObservedState(status, "fixture", nil)
	d.sessions[id] = s
}

// factsRig is a service over a state directory, which boot starts again.
type factsRig struct {
	t   *testing.T
	dir string
	d   *labelDriver
	svc *Service
	srv *httptest.Server
}

func newFactsRig(t *testing.T) *factsRig {
	t.Helper()
	r := &factsRig{t: t, dir: t.TempDir(), d: newLabelDriver()}
	r.boot()
	return r
}

func (r *factsRig) boot() {
	r.t.Helper()
	st, err := state.Open(r.dir)
	if err != nil {
		r.t.Fatal(err)
	}
	svc, err := NewWithState("test-machine", st)
	if err != nil {
		r.t.Fatal(err)
	}
	r.svc, r.srv = svc, labelServer(r.t, svc, r.d, tokenCfg())
}

func (r *factsRig) session() string {
	r.t.Helper()
	code, raw := create(r.t, r.srv, testToken, nil)
	if code != http.StatusCreated {
		r.t.Fatalf("create: %d %s", code, raw)
	}
	return decodeSession(r.t, raw).ID
}

// records are the closed records by id, decoded from the wire.
func (r *factsRig) records() map[string]fleet.ClosedSession {
	r.t.Helper()
	col, _ := listClosed(r.t, r.srv, "")
	out := map[string]fleet.ClosedSession{}
	for _, c := range col.Items() {
		out[c.ID] = c
	}
	return out
}

func (r *factsRig) close(id, query string) (int, []byte) {
	r.t.Helper()
	return labelCall(r.t, http.MethodDelete, r.srv.URL+"/v1/machines/test-machine/sessions/"+id+query, testToken, nil, nil)
}

func statusOf(s *fleet.LastState) fleet.Status {
	if s == nil {
		return "absent"
	}
	return s.Status
}

func found(b *bool) string {
	switch {
	case b == nil:
		return "absent"
	case *b:
		return "true"
	}
	return "false"
}

// The issue's first oracle: the machine stops with one session in a turn, one
// idle and one at a question; after the start-up read each record says which,
// and that the start found it. Only the keeper read the states: nobody listed.
func TestClosed_SaysWhatASessionWasDoingWhenTheMachineStopped(t *testing.T) {
	r := newFactsRig(t)
	working, idle, asking := r.session(), r.session(), r.session()
	r.d.setStatus(working, fleet.StatusWorking)
	r.d.setStatus(asking, fleet.StatusWaitingInput)
	before := time.Now()
	r.svc.keepStatesPass(context.Background())

	// The machine stops: no Close, and the sessions are gone at the next start.
	for _, id := range []string{working, idle, asking} {
		r.d.vanish(id)
	}
	r.boot()
	r.svc.SweepLocal(context.Background())

	got := r.records()
	for id, want := range map[string]fleet.Status{working: fleet.StatusWorking, idle: fleet.StatusIdle, asking: fleet.StatusWaitingInput} {
		c := got[id]
		if statusOf(c.LastState) != want || found(c.FoundAtStart) != "true" || c.ClosedFor != nil {
			t.Errorf("%s: lastState=%s foundAtStart=%s closedFor=%+v, want %s, true, none", id, statusOf(c.LastState), found(c.FoundAtStart), c.ClosedFor, want)
		}
		if c.LastState != nil && (c.LastState.At.Before(before) || c.LastState.At.After(time.Now())) {
			t.Errorf("%s: lastState.at = %v, want the reading's time", id, c.LastState.At)
		}
	}
}

// Many changes between two passes are one write, and a listing alone writes
// none of them.
func TestLastState_IsSavedByThePassAndNotPerChange(t *testing.T) {
	r := newFactsRig(t)
	id := r.session()
	path := filepath.Join(r.dir, stateDocName+".json")
	for _, s := range []fleet.Status{fleet.StatusWorking, fleet.StatusIdle, fleet.StatusWorking} {
		r.d.setStatus(id, s)
		listLocal(t, r.srv, "")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("the states document was written by a listing: %v", err)
	}
	// The listing just now is fresh, so the pass reads nothing and saves it.
	r.svc.keepStatesPass(context.Background())
	raw, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(raw), `"working"`) {
		t.Fatalf("saved states = %s (%v), want the last reading", raw, err)
	}
}

func TestLastState_UnknownAndDeadDoNotReplaceAStatus(t *testing.T) {
	r := newFactsRig(t)
	known, never := r.session(), r.session()
	r.d.setStatus(never, fleet.StatusUnknown)
	// never was idle at its create; put it on a record that read nothing.
	r.svc.history.mu.Lock()
	r.svc.history.seen[labelKey{"fake", never}].State = nil
	r.svc.history.mu.Unlock()
	r.d.setStatus(known, fleet.StatusWorking)
	listLocal(t, r.srv, "")
	for _, s := range []fleet.Status{fleet.StatusUnknown, fleet.StatusDead} {
		r.d.setStatus(known, s)
		listLocal(t, r.srv, "")
	}
	r.d.vanish(known)
	r.d.vanish(never)
	listLocal(t, r.srv, "")

	got := r.records()
	if s := statusOf(got[known].LastState); s != fleet.StatusWorking {
		t.Errorf("lastState = %s, want the last status that was read", s)
	}
	if got[never].LastState != nil {
		t.Errorf("lastState = %+v, want absent when none was read", got[never].LastState)
	}
	// Seen alive by this process, so not the start's finding.
	if f := found(got[known].FoundAtStart); f != "false" {
		t.Errorf("foundAtStart = %s, want false", f)
	}
}

func TestLastState_ARecycledIdInheritsNothing(t *testing.T) {
	r := newFactsRig(t)
	id := r.session()
	r.d.setStatus(id, fleet.StatusWorking)
	listLocal(t, r.srv, "")
	r.d.recycle(id)
	r.d.setStatus(id, fleet.StatusUnknown)
	listLocal(t, r.srv, "")
	r.d.vanish(id)
	listLocal(t, r.srv, "")
	col, raw := listClosed(t, r.srv, "")
	if len(col.Items()) != 2 {
		t.Fatalf("want two records, got %s", raw)
	}
	// Newest first: the run that took the id never had a state read.
	if col.Items()[0].LastState != nil || statusOf(col.Items()[1].LastState) != fleet.StatusWorking {
		t.Errorf("lastState = %s then %s", statusOf(col.Items()[0].LastState), statusOf(col.Items()[1].LastState))
	}
}

// A start-up read that cannot answer ends nothing; the end is still the start's
// finding when a later read answers.
func TestFoundAtStart_AFailedFirstReadIsStillFoundLater(t *testing.T) {
	r := newFactsRig(t)
	id := r.session()
	r.d.vanish(id)
	r.boot()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r.svc.listNarrowed(ctx, fleet.SystemRequest(), "other", ScopeLocal, driver.ListFilter{}, 0)
	if n := len(r.svc.history.list(time.Time{})); n != 0 {
		t.Fatalf("%d records before any read of the runtime", n)
	}
	r.svc.keepStatesPass(context.Background())
	if f := found(r.records()[id].FoundAtStart); f != "true" {
		t.Errorf("foundAtStart = %s, want true", f)
	}
}

// Sessions that go away while the service is stopping are left for the next
// start, with the state they had before.
func TestFoundAtStart_NothingEndsAndNothingIsReadWhileStopping(t *testing.T) {
	r := newFactsRig(t)
	id := r.session()
	r.d.setStatus(id, fleet.StatusWorking)
	listLocal(t, r.srv, "")

	r.svc.StopSweeps()
	r.d.setStatus(id, fleet.StatusIdle)
	listLocal(t, r.srv, "")
	r.d.vanish(id)
	listLocal(t, r.srv, "")
	if n := len(r.svc.history.list(time.Time{})); n != 0 {
		t.Fatalf("%d records written while stopping", n)
	}
	if err := r.svc.Close(); err != nil {
		t.Fatal(err)
	}
	r.boot()
	r.svc.SweepLocal(context.Background())
	c := r.records()[id]
	if statusOf(c.LastState) != fleet.StatusWorking || found(c.FoundAtStart) != "true" {
		t.Errorf("lastState=%s foundAtStart=%s, want working, true", statusOf(c.LastState), found(c.FoundAtStart))
	}
}

// The end found at start goes on the feed too, with its facts.
func TestFoundAtStart_IsAnnouncedOnTheFeed(t *testing.T) {
	r := newFactsRig(t)
	id := r.session()
	r.svc.keepStatesPass(context.Background())
	r.d.vanish(id)
	r.boot()
	sub, _, _ := r.svc.events.add(ScopeLocal, driver.SubscribeFilter{CwdPrefix: "/work"}, 0, "")
	r.svc.SweepLocal(context.Background())
	listLocal(t, r.srv, "")

	select {
	case ev := <-sub.ch:
		p, ok := ev.Payload.(fleet.SessionStatePayload)
		if !ok || ev.Kind != fleet.EventSessionClosed || p.Ref.ID != id || p.State.Status != fleet.StatusDead ||
			statusOf(p.LastState) != fleet.StatusIdle || found(p.FoundAtStart) != "true" {
			t.Errorf("event = %s %+v", ev.Kind, ev.Payload)
		}
	default:
		t.Fatal("no session.closed for the end found at start")
	}
	if len(sub.ch) != 0 {
		t.Errorf("announced more than once: %d more", len(sub.ch))
	}
}

func TestClose_RecordsWhoAskedAndTheReason(t *testing.T) {
	r := newOpenerRig(t)
	cases := []struct {
		who, query string
		headers    map[string]string
		want       fleet.ClosedFor
	}{
		{"botsvc", "?reason=" + url.QueryEscape("task finished"), nil,
			fleet.ClosedFor{Kind: fleet.OpenerService, ID: "botsvc", Machine: "owner", Reason: "task finished"}},
		{"chat", "", nil, fleet.ClosedFor{Kind: fleet.OpenerChannel, ID: "chat", Machine: "owner"}},
		{"plain", "?reason=", nil, fleet.ClosedFor{Kind: fleet.OpenerUnknown}},
		{"host", "?reason=x", actingHeaders("u-1", "idp"),
			fleet.ClosedFor{Kind: fleet.OpenerPerson, ID: "u-1", Issuer: "idp", Reason: "x"}},
	}
	for _, c := range cases {
		id := r.createAs("plain", nil, nil).ID
		code, raw := labelCall(t, http.MethodDelete, r.srv.URL+"/v1/machines/owner/sessions/"+id+c.query, c.who+"-token", nil, c.headers)
		if code != http.StatusAccepted {
			t.Fatalf("%s: close = %d %s", c.who, code, raw)
		}
		var got *fleet.ClosedSession
		for _, rec := range r.svc.history.list(time.Time{}) {
			if rec.ID == id {
				got = &rec
			}
		}
		if got == nil || got.ClosedFor == nil || *got.ClosedFor != c.want {
			t.Errorf("%s: record = %+v, want closedFor %+v", c.who, got, c.want)
		} else if found(got.FoundAtStart) != "false" {
			t.Errorf("%s: foundAtStart = %s, want false", c.who, found(got.FoundAtStart))
		}
	}
}

func TestClose_ABadReasonIsRefusedAndClosesNothing(t *testing.T) {
	r := newFactsRig(t)
	id := r.session()
	for name, q := range map[string]string{
		"too long":       "?reason=" + strings.Repeat("x", fleet.MaxCloseReasonBytes+1),
		"two lines":      "?reason=" + url.QueryEscape("a\nb"),
		"line separator": "?reason=" + url.QueryEscape("a\u2028b"),
		"given twice":    "?reason=a&reason=b",
		"not utf-8":      "?reason=%ff",
		"bad escape":     "?reason=%zz",
	} {
		if code, raw := r.close(id, q); code != http.StatusBadRequest {
			t.Errorf("%s: %d %s, want 400", name, code, raw)
		}
	}
	if _, live, _ := listLocal(t, r.srv, ""); len(live) != 1 {
		t.Fatalf("a refused close closed: %+v", live)
	}
	if code, raw := r.close(id, "?reason="+strings.Repeat("x", fleet.MaxCloseReasonBytes)); code != http.StatusAccepted {
		t.Errorf("a reason at the limit: %d %s", code, raw)
	}
}

// closedFrames is a driver stream of fixed events.
type closedFrames struct{ events []fleet.Event }

func (s *closedFrames) Next(context.Context) (fleet.Event, error) {
	if len(s.events) == 0 {
		return fleet.Event{}, io.EOF
	}
	ev := s.events[0]
	s.events = s.events[1:]
	return ev, nil
}

func (s *closedFrames) Close() error { return nil }

func deliver(svc *Service, kind fleet.EventKind, id string, status fleet.Status) {
	_ = svc.drainStream(context.Background(), &closedFrames{events: []fleet.Event{{
		Machine: svc.self, Kind: kind, Payload: fleet.SessionStatePayload{
			Ref:   fleet.SessionRef{Machine: svc.self, ID: id},
			State: fleet.ObservedState(status, "fixture", nil),
		},
	}}}, "fake", func(fleet.Event) {})
}

// announcingDriver sends its session.closed before Close returns, as a driver
// with its own stream does, and can refuse the close after.
type announcingDriver struct {
	*labelDriver
	svc    *Service
	refuse bool
}

func (d *announcingDriver) Close(ctx context.Context, req fleet.Request, ref fleet.SessionRef) (fleet.Ack, error) {
	deliver(d.svc, fleet.EventSessionClosed, ref.ID, fleet.StatusDead)
	if d.refuse {
		return fleet.Ack{}, &fleet.Error{Kind: fleet.ErrorConflict, Message: "refused"}
	}
	return d.labelDriver.Close(ctx, req, ref)
}

func closedEvents(sub *subscriber) []fleet.SessionStatePayload {
	var out []fleet.SessionStatePayload
	for {
		select {
		case ev := <-sub.ch:
			if ev.Kind == fleet.EventSessionClosed {
				out = append(out, ev.Payload.(fleet.SessionStatePayload))
			}
		default:
			return out
		}
	}
}

func TestClosedEvent_CarriesTheFactsBeforeAndAfterTheRecord(t *testing.T) {
	d := &announcingDriver{labelDriver: newLabelDriver()}
	svc := New("test-machine")
	d.svc = svc
	srv := labelServer(t, svc, d, tokenCfg())
	sub, _, _ := svc.events.add(ScopeLocal, driver.SubscribeFilter{}, 0, "")
	newSession := func() string {
		_, raw := create(t, srv, testToken, nil)
		return decodeSession(t, raw).ID
	}

	// A state frame is a reading; the close's own frame arrives before the
	// record exists.
	id := newSession()
	deliver(svc, fleet.EventSessionState, id, fleet.StatusWorking)
	code, raw := labelCall(t, http.MethodDelete, srv.URL+"/v1/machines/test-machine/sessions/"+id+"?reason=why", testToken, nil, nil)
	if code != http.StatusAccepted {
		t.Fatalf("close: %d %s", code, raw)
	}
	got := closedEvents(sub)
	if len(got) != 1 || got[0].ClosedFor == nil || got[0].ClosedFor.Reason != "why" ||
		statusOf(got[0].LastState) != fleet.StatusWorking || found(got[0].FoundAtStart) != "false" ||
		got[0].Reason != "" || got[0].Principal != "" {
		t.Errorf("event before the record = %+v", got)
	}

	// A frame after the record (a driver that polls) reads it from there, once.
	id = newSession()
	svc.history.closedByRequest("fake", id, time.Now())
	svc.history.mu.Lock()
	k := labelKey{"fake", id}
	for i := range svc.history.closed {
		if svc.history.closed[i].ID == id {
			svc.history.closed[i].ClosedFor = &fleet.ClosedFor{Kind: fleet.OpenerUnknown, Reason: "late"}
		}
	}
	svc.history.mu.Unlock()
	deliver(svc, fleet.EventSessionClosed, k.id, fleet.StatusDead)
	deliver(svc, fleet.EventSessionClosed, k.id, fleet.StatusDead)
	got = closedEvents(sub)
	if len(got) != 2 || got[0].ClosedFor == nil || got[0].ClosedFor.Reason != "late" || got[1].ClosedFor != nil {
		t.Errorf("events after the record = %+v", got)
	}

	// A refused close leaves nothing behind for the next frame or record.
	id = newSession()
	d.refuse = true
	labelCall(t, http.MethodDelete, srv.URL+"/v1/machines/test-machine/sessions/"+id+"?reason=no", testToken, nil, nil)
	closedEvents(sub)
	deliver(svc, fleet.EventSessionClosed, id, fleet.StatusDead)
	if got = closedEvents(sub); len(got) != 1 || got[0].ClosedFor != nil {
		t.Errorf("event after a refused close = %+v", got)
	}
}

// A listing that finds the session gone before the close is recorded does not
// lose who asked.
func TestClose_CompletingAnAbsentRecordSaysWhoAsked(t *testing.T) {
	r := newFactsRig(t)
	id := r.session()
	in := r.svc.history.beginClose("fake", id, fleet.ClosedFor{Kind: fleet.OpenerUnknown, Reason: "raced"})
	at := r.svc.history.now()
	r.d.vanish(id)
	listLocal(t, r.srv, "")
	r.svc.history.recordClose("fake", id, at, in)
	col, raw := listClosed(t, r.srv, "")
	if len(col.Items()) != 1 {
		t.Fatalf("want one record, got %s", raw)
	}
	c := col.Items()[0]
	if c.ClosedBy != fleet.ClosedByClose || c.ClosedFor == nil || c.ClosedFor.Reason != "raced" || found(c.FoundAtStart) != "false" {
		t.Errorf("record = %s", raw)
	}
}

func TestCloser_RecordsItselfAsWhoAsked(t *testing.T) {
	r := newCloserRig(t, CloserOn)
	t0 := r.now
	id := r.session(map[string]string{fleet.LabelDone: doneLabel(t0)})
	r.drv.set(id, idleAt(t0))
	r.at(t0.Add(6 * time.Minute))
	r.pass()
	got := r.svc.history.list(time.Time{})
	want := fleet.ClosedFor{Kind: fleet.OpenerService, ID: CloserPrincipal, Machine: "test-machine", Reason: CloseReasonDone}
	if len(got) != 1 || got[0].ClosedFor == nil || *got[0].ClosedFor != want || statusOf(got[0].LastState) != fleet.StatusIdle {
		t.Fatalf("records = %+v, want closedFor %+v", got, want)
	}
}

func TestRelaunch_ItsClosesSayWhoStartedTheRun(t *testing.T) {
	r := newRlRig(t, tokenCfg())
	r.sessions(1)
	r.finish(r.start(`{}`).ID)
	got := r.svc.history.list(time.Time{})
	want := fleet.ClosedFor{Kind: fleet.OpenerUnknown, Reason: "relaunch"}
	if len(got) != 1 || got[0].ClosedFor == nil || *got[0].ClosedFor != want {
		t.Fatalf("records = %+v, want closedFor %+v", got, want)
	}
}

// A document written before the fields existed reads, and serves them as
// absent: not known, never idle, false or a person.
func TestClosed_ADocumentWithoutTheNewFieldsKeepsThemAbsent(t *testing.T) {
	dir := t.TempDir()
	old := `{"seen":[{"runtime":"fake","id":"gone","lastSeen":"` + time.Now().Add(-time.Minute).Format(time.RFC3339Nano) + `"}],` +
		`"closed":[{"machine":"test-machine","id":"old","name":"old","runtime":"fake","labels":{},` +
		`"lastSeenAt":"` + time.Now().Add(-time.Hour).Format(time.RFC3339Nano) + `",` +
		`"closedAt":"` + time.Now().Add(-time.Hour).Format(time.RFC3339Nano) + `","closedBy":"close","evidence":"closed through this service"}]}`
	if err := os.WriteFile(filepath.Join(dir, historyStateName+".json"), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	r := &factsRig{t: t, dir: dir, d: newLabelDriver()}
	r.boot()
	_, body := listClosed(t, r.srv, "")
	for _, key := range []string{`"lastState"`, `"foundAtStart"`, `"closedFor"`} {
		if strings.Contains(string(body), key) {
			t.Errorf("an old record serves %s: %s", key, body)
		}
	}
	// A session that old document held, gone at this start, has no state.
	r.svc.SweepLocal(context.Background())
	c := r.records()["gone"]
	if c.LastState != nil || found(c.FoundAtStart) != "true" {
		raw, _ := json.Marshal(c)
		t.Errorf("record = %s", raw)
	}
}

// closeRecorder is a peer that keeps the request a close reached it with.
type closeRecorder struct {
	stub.Driver
	got fleet.Request
}

func (d *closeRecorder) Close(_ context.Context, req fleet.Request, _ fleet.SessionRef) (fleet.Ack, error) {
	d.got = req
	return fleet.Ack{Accepted: true}, nil
}

// A close for a peer's session carries the reason and who asked, for the owner
// to record; this machine records nothing.
func TestClose_ForAPeerCarriesTheReasonAndTheCaller(t *testing.T) {
	svc := New("owner")
	peer := &closeRecorder{Driver: stub.Driver{DeadlineMs: 2000}}
	if err := svc.RegisterPeerDriver("farbox", peer); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewMux(svc, Config{AllowLocalMutations: true, Principals: []Principal{
		{Name: "botsvc", Token: "botsvc-token", Kind: PrincipalService, Grants: []Grant{GrantRead, GrantClose, GrantRelay}},
	}}))
	t.Cleanup(srv.Close)
	code, raw := labelCall(t, http.MethodDelete, srv.URL+"/v1/machines/farbox/sessions/s9?reason=bye", "botsvc-token", nil, nil)
	if code != http.StatusAccepted {
		t.Fatalf("close = %d %s", code, raw)
	}
	want := fleet.Opener{Kind: fleet.OpenerService, ID: "botsvc", Machine: "owner"}
	if peer.got.CloseReason != "bye" || peer.got.Sender == nil || *peer.got.Sender != want {
		t.Errorf("request = reason %q, sender %+v", peer.got.CloseReason, peer.got.Sender)
	}
	if n := len(svc.history.list(time.Time{})); n != 0 {
		t.Errorf("the relaying machine recorded %d closes", n)
	}
}
