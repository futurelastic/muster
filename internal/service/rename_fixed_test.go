package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/drivers/remote"
	"github.com/futurelastic/muster/internal/state"
)

// muster #872: rename of a session whose id is fixed changes the name and
// nothing else.

// fixedDriver is a runtime with ids of its own: it keeps listing each session
// under its original title, as a runtime whose title was not changed would.
type fixedDriver struct {
	*nameDriver
	tmu     sync.Mutex
	titles  []fleet.SessionRef
	renames int
}

func (d *fixedDriver) FixedIDs() bool { return true }

func (d *fixedDriver) Rename(context.Context, fleet.Request, fleet.SessionRef, string) (fleet.RenameAck, error) {
	d.tmu.Lock()
	defer d.tmu.Unlock()
	d.renames++
	return fleet.RenameAck{}, driver.ErrUnsupported
}

func (d *fixedDriver) SyncTitle(_ context.Context, _ fleet.Request, ref fleet.SessionRef) fleet.TitleSync {
	d.tmu.Lock()
	defer d.tmu.Unlock()
	d.titles = append(d.titles, ref)
	return fleet.TitleSync{Status: fleet.TitleSynced, Evidence: "fixture"}
}

func (d *fixedDriver) synced() []fleet.SessionRef {
	d.tmu.Lock()
	defer d.tmu.Unlock()
	return slices.Clone(d.titles)
}

// add puts a session under id, listed with title.
func (d *fixedDriver) add(id, title string) time.Time {
	d.put(id)
	d.mu2().Lock()
	defer d.mu2().Unlock()
	s := d.sessions[id]
	s.Name = title
	d.sessions[id] = s
	return *s.StartedAt
}

// mu2 is the listing's own lock, which nameDriver's mu shadows.
func (d *fixedDriver) mu2() *sync.Mutex { return &d.labelDriver.mu }

type fixedRig struct {
	t     *testing.T
	dir   string
	fixed *fixedDriver
	moves *labelDriver
	svc   *Service
	srv   *httptest.Server
}

// newFixedRig is a service with a runtime of each kind: "fixed", whose ids do
// not move, and "moving", whose rename moves the id.
func newFixedRig(t *testing.T) *fixedRig {
	t.Helper()
	r := &fixedRig{t: t, dir: t.TempDir(), fixed: &fixedDriver{nameDriver: newNameDriver()}, moves: newLabelDriver()}
	r.start()
	t.Cleanup(r.stop)
	return r
}

func (r *fixedRig) start() {
	r.t.Helper()
	st, err := state.Open(r.dir)
	if err != nil {
		r.t.Fatal(err)
	}
	svc, err := NewWithState("test-machine", st)
	if err != nil {
		r.t.Fatal(err)
	}
	if err := svc.RegisterLocalDriver("fixed", r.fixed); err != nil {
		r.t.Fatal(err)
	}
	if err := svc.RegisterLocalDriver("moving", r.moves); err != nil {
		r.t.Fatal(err)
	}
	r.svc, r.srv = svc, httptest.NewServer(NewMux(svc, tokenCfg()))
}

func (r *fixedRig) stop() {
	if r.srv != nil {
		r.srv.Close()
		_ = r.svc.Close()
		r.srv = nil
	}
}

func (r *fixedRig) addMoving(id string) {
	r.moves.mu.Lock()
	defer r.moves.mu.Unlock()
	ts := r.moves.epoch.Add(24 * time.Hour)
	r.moves.sessions[id] = fleet.Session{
		SessionRef: fleet.SessionRef{Machine: "test-machine", ID: id},
		StartedAt:  &ts,
		State:      fleet.ObservedState(fleet.StatusIdle, "fixture", nil),
	}
}

func (r *fixedRig) url(id, suffix string) string {
	return r.srv.URL + "/v1/machines/test-machine/sessions/" + url.PathEscape(id) + suffix
}

func (r *fixedRig) rename(id, to string) (int, []byte) {
	r.t.Helper()
	return labelCall(r.t, http.MethodPost, r.url(id, "/rename"), testToken, map[string]any{"name": to}, nil)
}

func (r *fixedRig) mustRename(id, to string) fleet.RenameAck {
	r.t.Helper()
	code, raw := r.rename(id, to)
	var ack fleet.RenameAck
	if code != http.StatusAccepted || json.Unmarshal(raw, &ack) != nil {
		r.t.Fatalf("rename %s -> %q = %d %s", id, to, code, raw)
	}
	return ack
}

func (r *fixedRig) get(address string) (int, fleet.Session) {
	r.t.Helper()
	code, raw := labelCall(r.t, http.MethodGet, r.url(address, ""), testToken, nil, nil)
	if code != http.StatusOK {
		return code, fleet.Session{}
	}
	return code, decodeSession(r.t, raw)
}

func (r *fixedRig) listed(id string) fleet.Session {
	r.t.Helper()
	code, items, raw := listLocal(r.t, r.srv, "")
	if code != http.StatusOK {
		r.t.Fatalf("list = %d %s", code, raw)
	}
	for _, s := range items {
		if s.ID == id {
			return s
		}
	}
	r.t.Fatalf("%s is not listed: %s", id, raw)
	return fleet.Session{}
}

func TestFixedRename_TheNameChangesAndTheIDStays(t *testing.T) {
	r := newFixedRig(t)
	r.fixed.add("ses_1", "first")

	ack := r.mustRename("ses_1", "second")
	if !ack.Accepted || ack.ID != "ses_1" || ack.Title == nil || ack.Title.Status != fleet.TitleSynced {
		t.Fatalf("ack = %+v", ack)
	}
	if got := r.fixed.synced(); len(got) != 1 || got[0].ID != "ses_1" || got[0].Name != "second" {
		t.Errorf("title sync asked for %+v", got)
	}
	if r.fixed.renames != 0 {
		t.Errorf("the driver's Rename was called %d times", r.fixed.renames)
	}

	check := func(stage string) {
		t.Helper()
		for i := 0; i < 2; i++ {
			s := r.listed("ses_1")
			if s.Name != "second" || !slices.Equal(s.PreviousNames, []string{"first"}) {
				t.Fatalf("%s: listed name %q previous %v", stage, s.Name, s.PreviousNames)
			}
		}
		for _, address := range []string{"ses_1", "second", "first"} {
			code, s := r.get(address)
			if code != http.StatusOK || s.ID != "ses_1" || s.Name != "second" {
				t.Fatalf("%s: GET %q = %d id %q name %q", stage, address, code, s.ID, s.Name)
			}
		}
	}
	check("before restart")
	r.stop()
	r.start()
	check("after restart")

	// A send by the old name reaches the fixed id and says the name moved.
	r.fixed.forget()
	code, hdr, body := callHeader(t, http.MethodPost, r.url("first", "/input"), testToken, map[string]any{"text": "hi"})
	if code != http.StatusOK && code != http.StatusAccepted {
		t.Fatalf("send by the old name = %d %s", code, body)
	}
	if hdr.Get("Fleet-Name-Moved") != "second" || !r.fixed.saw("ses_1") {
		t.Errorf("send by the old name: header %q, reached the id: %v", hdr.Get("Fleet-Name-Moved"), r.fixed.saw("ses_1"))
	}
	for _, v := range []struct{ method, suffix string }{{http.MethodPost, "/rename"}, {http.MethodDelete, ""}} {
		code, body := labelCall(t, v.method, r.url("first", v.suffix), testToken, map[string]any{"name": "x"}, nil)
		if code != http.StatusConflict || !strings.Contains(string(body), string(fleet.ReasonStaleName)) {
			t.Errorf("%s%s by the old name = %d %s, want 409 stale-name", v.method, v.suffix, code, body)
		}
	}
}

// Labels and a held message are kept by id, so nothing moves.
func TestFixedRename_WhatIsKeptByIDStays(t *testing.T) {
	r := newFixedRig(t)
	r.fixed.add("ses_1", "first")
	code, raw := labelCall(t, http.MethodPost, r.url("ses_1", "/labels"), testToken,
		map[string]any{"labels": map[string]any{"job": "x"}}, nil)
	if code != http.StatusOK {
		t.Fatalf("labels = %d %s", code, raw)
	}
	r.fixed.refuseAsNotReady()
	code, raw = labelCall(t, http.MethodPost, r.url("ses_1", "/input"), testToken, map[string]any{"text": "later"}, nil)
	if code != http.StatusOK {
		t.Fatalf("held send = %d %s", code, raw)
	}

	r.mustRename("ses_1", "second")

	if got := r.listed("ses_1").Labels["job"]; got != "x" {
		t.Errorf("label after the rename = %q", got)
	}
	if n := len(r.svc.holds.queueOf("ses_1")); n != 1 {
		t.Errorf("holds under the id = %d, want 1", n)
	}
}

// The event carries the unchanging id and both names, and no from/to; each
// accepted rename gets exactly one follow-up.
func TestFixedRename_Events(t *testing.T) {
	r := newFixedRig(t)
	r.fixed.add("ses_1", "first")
	r.svc.events.rename.window = time.Hour
	sub, _, _ := r.svc.events.add(ScopeLocal, driver.SubscribeFilter{}, 0, "")

	// The next session.renamed, past whatever else the feed carries.
	next := func() fleet.SessionRenamed {
		t.Helper()
		for {
			select {
			case ev := <-sub.ch:
				if ev.Kind == fleet.EventSessionRenamed {
					return ev.Payload.(fleet.SessionRenamed)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("no session.renamed arrived")
			}
		}
	}

	r.mustRename("ses_1", "second")
	first := next()
	raw, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	var keys map[string]any
	if err := json.Unmarshal(raw, &keys); err != nil {
		t.Fatal(err)
	}
	if keys["id"] != "ses_1" || keys["name"] != "second" || keys["previousName"] != "first" || keys["corroboration"] != "accepted" {
		t.Errorf("payload = %s", raw)
	}
	for _, k := range []string{"from", "to"} {
		if _, ok := keys[k]; ok {
			t.Errorf("payload carries %q: %s", k, raw)
		}
	}

	// A second rename inside the window settles the first.
	r.mustRename("ses_1", "third")
	if got := next(); got.Name != "second" || got.Corroboration != fleet.RenameUnconfirmed {
		t.Errorf("first rename's follow-up = %+v", got)
	}
	if got := next(); got.Name != "third" || got.Corroboration != fleet.RenameAccepted {
		t.Errorf("second accept = %+v", got)
	}
	// Renaming to the name it has announces nothing and settles nothing.
	r.mustRename("ses_1", "third")

	// The session closing settles the second.
	r.svc.events.publish(fleet.Event{Machine: "test-machine", Kind: fleet.EventSessionClosed,
		Payload: fleet.SessionStatePayload{Ref: fleet.SessionRef{Machine: "test-machine", ID: "ses_1"}}})
	if got := next(); got.Name != "third" || got.ID != "ses_1" || got.Corroboration != fleet.RenameUnconfirmed {
		t.Errorf("follow-up after a close = %+v", got)
	}

	// A clean window corroborates.
	r.svc.events.rename.window = 20 * time.Millisecond
	r.mustRename("ses_1", "fourth")
	next()
	if got := next(); got.Name != "fourth" || got.PreviousName != "third" || got.Corroboration != fleet.RenameCorroborated {
		t.Errorf("follow-up after a clean window = %+v", got)
	}
}

// The form for an id that moves is unchanged on the wire.
func TestSessionRenamed_MovedFormIsUnchanged(t *testing.T) {
	raw, err := json.Marshal(fleet.SessionRenamed{Machine: "m", From: "a", To: "b", Corroboration: fleet.RenameAccepted})
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"machine":"m","from":"a","to":"b","corroboration":"accepted"}`; string(raw) != want {
		t.Errorf("payload = %s, want %s", raw, want)
	}
}

func TestFixedRename_ANameInUseIsRefused(t *testing.T) {
	r := newFixedRig(t)
	r.fixed.add("ses_1", "one")
	r.fixed.add("ses_2", "two")
	r.addMoving("mover")
	r.listed("ses_1")

	for _, taken := range []string{"two", "ses_2", "mover"} {
		if code, raw := r.rename("ses_1", taken); code != http.StatusConflict {
			t.Errorf("rename to %q = %d %s, want 409", taken, code, raw)
		}
	}
	if got := r.listed("ses_1").Name; got != "one" {
		t.Errorf("name after refusals = %q", got)
	}

	// A name a session only used to have is free.
	r.mustRename("ses_2", "three")
	r.mustRename("ses_1", "two")

	// So is the name of a session that has ended.
	r.fixed.vanish("ses_2")
	r.mustRename("ses_1", "three")
}

// A rename that moves an id is refused onto a name the service holds, which its
// runtime cannot see, until that session is gone.
func TestFixedRename_AMovingRenameCannotTakeAHeldName(t *testing.T) {
	r := newFixedRig(t)
	r.fixed.add("ses_1", "one")
	r.addMoving("mover")
	r.mustRename("ses_1", "held")

	if code, raw := r.rename("mover", "held"); code != http.StatusConflict {
		t.Fatalf("moving rename onto a held name = %d %s, want 409", code, raw)
	}
	r.fixed.vanish("ses_1")
	if code, raw := r.rename("mover", "held"); code != http.StatusAccepted {
		t.Fatalf("moving rename after the holder ended = %d %s", code, raw)
	}
}

func TestFixedRename_TwoRenamesToOneName(t *testing.T) {
	r := newFixedRig(t)
	for i := range 8 {
		r.fixed.add(fmt.Sprintf("ses_%d", i), fmt.Sprintf("n%d", i))
	}
	codes := make([]int, 8)
	var wg sync.WaitGroup
	for i := range codes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i], _ = r.rename(fmt.Sprintf("ses_%d", i), "same")
		}()
	}
	wg.Wait()
	won := 0
	for _, c := range codes {
		switch c {
		case http.StatusAccepted:
			won++
		case http.StatusConflict:
		default:
			t.Errorf("status %d", c)
		}
	}
	if won != 1 {
		t.Errorf("%d renames to one name were accepted, want 1", won)
	}
}

func TestFixedRename_Refusals(t *testing.T) {
	r := newFixedRig(t)
	started := r.fixed.add("ses_1", "one")

	wrong := url.QueryEscape(started.Add(time.Hour).Format(time.RFC3339Nano))
	code, raw := labelCall(t, http.MethodPost, r.url("ses_1", "/rename")+"?startedAt="+wrong, testToken,
		map[string]any{"name": "two"}, nil)
	if code != http.StatusConflict {
		t.Errorf("wrong startedAt = %d %s, want 409", code, raw)
	}
	for _, bad := range []string{"a\nb", "a\x1b[1m", strings.Repeat("x", maxHeldNameBytes+1)} {
		if code, raw := r.rename("ses_1", bad); code != http.StatusBadRequest {
			t.Errorf("rename to %q = %d %s, want 400", bad, code, raw)
		}
	}
	code, raw = labelCall(t, http.MethodPost, r.url("ses_9", "/rename")+"?runtime=fixed", testToken,
		map[string]any{"name": "two"}, nil)
	if code != http.StatusNotFound {
		t.Errorf("rename of an unknown id = %d %s, want 404", code, raw)
	}
	if s := r.listed("ses_1"); s.Name != "one" || len(s.PreviousNames) != 0 {
		t.Errorf("after refusals: %q %v", s.Name, s.PreviousNames)
	}
	if len(r.fixed.synced()) != 0 {
		t.Error("a refused rename set the runtime's title")
	}
}

// The closed record keeps the final name, and a later run under the id takes
// nothing of the held name.
func TestFixedRename_ClosedRecordAndAReusedID(t *testing.T) {
	r := newFixedRig(t)
	r.fixed.add("ses_1", "one")
	r.mustRename("ses_1", "two")

	r.fixed.recycle("ses_1")
	if s := r.listed("ses_1"); s.Name != "one" || len(s.PreviousNames) != 0 {
		t.Errorf("the new run reads %q %v, want the runtime's own name", s.Name, s.PreviousNames)
	}
	code, raw := labelCall(t, http.MethodGet, r.srv.URL+"/v1/sessions/closed", testToken, nil, nil)
	if code != http.StatusOK || !strings.Contains(string(raw), `"name":"two"`) {
		t.Errorf("closed records = %d %s, want one named two", code, raw)
	}
	if code, _ := labelCall(t, http.MethodGet, r.url("two", "")+"?runtime=fixed", testToken, nil, nil); code != http.StatusNotFound {
		t.Errorf("GET by the ended run's name = %d, want 404", code)
	}
}

// A driver builds its state and close frames from the name it knows.
func TestFixedRename_DriverFramesCarryTheHeldName(t *testing.T) {
	r := newFixedRig(t)
	r.fixed.add("ses_1", "one")
	r.mustRename("ses_1", "two")

	frame := func() fleet.Event {
		return fleet.Event{Machine: "test-machine", Kind: fleet.EventSessionState,
			Payload: fleet.SessionStatePayload{Ref: fleet.SessionRef{Machine: "test-machine", ID: "ses_1", Name: "one"}}}
	}
	stamped := func() string {
		return r.svc.stampHeldName("fixed", frame()).Payload.(fleet.SessionStatePayload).Ref.Name
	}
	if got := stamped(); got != "two" {
		t.Errorf("a state frame names %q, want two", got)
	}
	// Its close frame can arrive after the close has been recorded.
	if code, raw := labelCall(t, http.MethodDelete, r.url("ses_1", ""), testToken, nil, nil); code != http.StatusAccepted {
		t.Fatalf("close = %d %s", code, raw)
	}
	if got := stamped(); got != "two" {
		t.Errorf("a frame after the close names %q, want two", got)
	}
}

// A relaying machine announces no id move for a session whose id is fixed: the
// owner's own frame says what happened.
func TestFixedRename_ThroughAPeer(t *testing.T) {
	two := New("two")
	owner := &fixedDriver{nameDriver: newNameDriver()}
	owner.add("ses_1", "one")
	if err := two.RegisterLocalDriver("fixed", owner); err != nil {
		t.Fatal(err)
	}
	twoSrv := httptest.NewServer(buildMux(two, Config{Principals: []Principal{
		{Name: "one", Token: "one-token", Grants: []Grant{GrantRead, GrantRename}},
	}}))
	t.Cleanup(twoSrv.Close)

	one := New("one")
	if err := one.RegisterLocalDriver("fake", newLabelDriver()); err != nil {
		t.Fatal(err)
	}
	if err := one.RegisterPeerDriver("two", remote.New("two", twoSrv.URL, remote.WithSelf("one"), remote.WithIdentity("one-token"))); err != nil {
		t.Fatal(err)
	}
	oneSrv := httptest.NewServer(buildMux(one, Config{Token: testToken, AllowLocalMutations: true, AllowPeerRelay: true}))
	t.Cleanup(oneSrv.Close)
	sub, _, _ := one.events.add(ScopeFleet, driver.SubscribeFilter{}, 0, "")

	code, raw := labelCall(t, http.MethodPost, oneSrv.URL+"/v1/machines/two/sessions/ses_1/rename", testToken,
		map[string]any{"name": "two"}, nil)
	var ack fleet.RenameAck
	if code != http.StatusAccepted || json.Unmarshal(raw, &ack) != nil || ack.ID != "ses_1" {
		t.Fatalf("relayed rename = %d %s", code, raw)
	}
	for {
		select {
		case ev := <-sub.ch:
			if p, ok := ev.Payload.(fleet.SessionRenamed); ok && (p.From != "" || p.To != "") {
				t.Fatalf("the relay announced an id move: %+v", p)
			}
		case <-time.After(100 * time.Millisecond):
			return
		}
	}
}
