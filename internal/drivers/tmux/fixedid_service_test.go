package tmux

// muster #873: with the setting on, a new terminal session has an id this
// service made, apart from the name the multiplexer holds it under. These tests
// run the real service over the real driver and a fake multiplexer.

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/drivers/remote"
	"github.com/futurelastic/muster/internal/service"
	"github.com/futurelastic/muster/internal/state"
)

const fixedIDToken = "t873"

// fixedIDRig is a service over the driver on its own state directory, with a
// peer in front of it, so a test can restart it and see what survives.
type fixedIDRig struct {
	t   *testing.T
	f   *fakeMux
	dir string
	cwd string

	svc        *service.Service
	d          *Driver
	owner      *httptest.Server
	relay      *httptest.Server
	relaySvc   *service.Service
	settingOff bool
	keys       int
}

func newFixedIDRig(t *testing.T, f *fakeMux) *fixedIDRig {
	t.Helper()
	f.createAdds = true
	r := &fixedIDRig{t: t, f: f, dir: t.TempDir(), cwd: t.TempDir()}
	r.start()
	t.Cleanup(r.stop)
	return r
}

func (r *fixedIDRig) start() {
	r.t.Helper()
	st, err := state.Open(r.dir)
	if err != nil {
		r.t.Fatal(err)
	}
	opts := []Option{
		withExec(r.f.exec), withNonce(func() string { return testNonce }),
		withClock(func() time.Time { return time.Unix(1785760000, 0) }),
		WithState(st),
	}
	if !r.settingOff {
		opts = append(opts, WithFixedIDs())
	}
	r.d = New("testbox", opts...)
	if r.svc, err = service.NewWithState("testbox", st); err != nil {
		r.t.Fatal(err)
	}
	if err := r.svc.RegisterLocalDriver("tmux", r.d); err != nil {
		r.t.Fatal(err)
	}
	serve := func(svc *service.Service) *httptest.Server {
		return httptest.NewServer(service.NewMux(svc, service.Config{Token: fixedIDToken, AllowLocalMutations: true, AllowPeerRelay: true}))
	}
	r.owner = serve(r.svc)
	r.relaySvc = service.New("relaybox")
	if err := r.relaySvc.RegisterPeerDriver("testbox", remote.New("testbox", r.owner.URL,
		remote.WithSelf("relaybox"), remote.WithIdentity(fixedIDToken))); err != nil {
		r.t.Fatal(err)
	}
	r.relay = serve(r.relaySvc)
}

func (r *fixedIDRig) stop() {
	if r.owner == nil {
		return
	}
	r.relay.Close()
	r.owner.Close()
	_ = r.relaySvc.Close()
	_ = r.svc.Close()
	r.owner = nil
}

func (r *fixedIDRig) restart() {
	r.t.Helper()
	r.stop()
	r.start()
}

func (r *fixedIDRig) call(base, method, path string, body any) (int, []byte) {
	r.t.Helper()
	var in io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			r.t.Fatal(err)
		}
		in = strings.NewReader(string(raw))
	}
	req, err := http.NewRequest(method, base+path, in)
	if err != nil {
		r.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+fixedIDToken)
	req.Header.Set("Content-Type", "application/json")
	if method == http.MethodPost {
		r.keys++
		req.Header.Set("Idempotency-Key", "k"+strconv.Itoa(r.keys))
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		r.t.Fatal(err)
	}
	return resp.StatusCode, raw
}

func sessionPath(ref, suffix string) string {
	return "/v1/machines/testbox/sessions/" + url.PathEscape(ref) + suffix
}

func (r *fixedIDRig) create(name string) fleet.Session {
	r.t.Helper()
	code, raw := r.call(r.owner.URL, http.MethodPost, "/v1/machines/testbox/sessions",
		map[string]any{"cwd": r.cwd, "name": name})
	if code != http.StatusCreated && code != http.StatusOK {
		r.t.Fatalf("create %q = %d %s", name, code, raw)
	}
	var s fleet.Session
	if err := json.Unmarshal(raw, &s); err != nil {
		r.t.Fatal(err)
	}
	return s
}

// list is every session the service lists, by id.
func (r *fixedIDRig) list() map[string]fleet.Session {
	r.t.Helper()
	code, raw := r.call(r.owner.URL, http.MethodGet, "/v1/sessions", nil)
	if code != http.StatusOK {
		r.t.Fatalf("list = %d %s", code, raw)
	}
	var page struct {
		Items []fleet.Session `json:"items"`
	}
	if err := json.Unmarshal(raw, &page); err != nil {
		r.t.Fatal(err)
	}
	out := map[string]fleet.Session{}
	for _, s := range page.Items {
		out[s.ID] = s
	}
	return out
}

func (r *fixedIDRig) named(name string) fleet.Session {
	r.t.Helper()
	for _, s := range r.list() {
		if s.Name == name {
			return s
		}
	}
	r.t.Fatalf("no session is listed under %q", name)
	return fleet.Session{}
}

func (r *fixedIDRig) rename(ref, to string) (int, []byte) {
	r.t.Helper()
	return r.call(r.owner.URL, http.MethodPost, sessionPath(ref, "/rename"), map[string]any{"name": to})
}

func (r *fixedIDRig) mustRename(ref, to string) fleet.RenameAck {
	r.t.Helper()
	code, raw := r.rename(ref, to)
	if code != http.StatusAccepted {
		r.t.Fatalf("rename %q to %q = %d %s", ref, to, code, raw)
	}
	var ack fleet.RenameAck
	if err := json.Unmarshal(raw, &ack); err != nil {
		r.t.Fatal(err)
	}
	return ack
}

// reaches asserts that a read and a message addressed by ref both reach the
// session with id, which is now called name.
func (r *fixedIDRig) reaches(base, ref, id, name string) {
	r.t.Helper()
	code, raw := r.call(base, http.MethodGet, sessionPath(ref, ""), nil)
	var s fleet.Session
	if code != http.StatusOK || json.Unmarshal(raw, &s) != nil || s.ID != id || s.Name != name {
		r.t.Errorf("read by %q = %d %s, want id %q name %q", ref, code, raw, id, name)
		return
	}
	code, raw = r.call(base, http.MethodPost, sessionPath(ref, "/input"), map[string]any{"text": "hello " + ref})
	var receipt fleet.DeliveryReceipt
	if (code != http.StatusOK && code != http.StatusAccepted) || json.Unmarshal(raw, &receipt) != nil ||
		receipt.Outcome == fleet.OutcomeRefused {
		r.t.Errorf("send by %q = %d %s", ref, code, raw)
	}
}

// The epic's end state on this runtime: renamed twice, then reached by id and by
// both earlier names, before and after a restart, here and through a peer.
func TestFixedID_EndState_TwoRenamesReachableByIdAndBothNames(t *testing.T) {
	r := newFixedIDRig(t, twoSessions())

	made := r.create("plan")
	id := made.ID
	if !driver.ValidSessionID(id) || id == "plan" || made.Name != "plan" {
		t.Fatalf("created id %q name %q, want a made id and the name asked for", id, made.Name)
	}
	if got := r.list()[id]; got.Name != "plan" || got.Attach == nil {
		t.Fatalf("listed as %+v", got)
	}
	for _, s := range r.f.sessions {
		if s.name == "plan" && s.fixedID != id {
			t.Errorf("the session's own copy of the id is %q, want %q", s.fixedID, id)
		}
	}

	if ack := r.mustRename(id, "plan two"); ack.ID != id {
		t.Fatalf("rename ack id = %q, want %q", ack.ID, id)
	}
	if ack := r.mustRename("plan two", "plan three"); ack.ID != id {
		t.Fatalf("second rename ack id = %q, want %q", ack.ID, id)
	}

	check := func(when string) {
		t.Helper()
		for _, via := range []string{r.owner.URL, r.relay.URL} {
			for _, ref := range []string{id, "plan", "plan two", "plan three"} {
				r.reaches(via, ref, id, "plan three")
			}
		}
		if got := r.list()[id]; !slices.Equal(got.PreviousNames, []string{"plan two", "plan"}) {
			t.Errorf("%s: previousNames = %q", when, got.PreviousNames)
		}
		if t.Failed() {
			t.Fatalf("failed %s", when)
		}
	}
	check("before the restart")
	r.restart()
	check("after the restart")

	// The other sessions are still listed, under their names.
	for _, was := range []string{"alpha💬", "beta"} {
		r.named(was)
	}
}

func TestFixedID_RecordsStayUnderTheIdThroughARename(t *testing.T) {
	r := newFixedIDRig(t, twoSessions())
	made := r.create("plan")
	code, raw := r.call(r.owner.URL, http.MethodPost, sessionPath(made.ID, "/labels"),
		map[string]any{"labels": map[string]any{"job": "x"}})
	if code != http.StatusOK {
		t.Fatalf("labels = %d %s", code, raw)
	}
	r.mustRename(made.ID, "renamed")
	for _, when := range []string{"after the rename", "after a restart"} {
		if got := r.list()[made.ID]; got.Labels["job"] != "x" {
			t.Errorf("%s: labels = %v", when, got.Labels)
		}
		if _, ok := r.d.createRecordFor(made.ID, r.cwd); !ok {
			t.Errorf("%s: the create record is not under the id", when)
		}
		if recs := r.d.loadRecords(); recs[made.ID].Name != "renamed" {
			t.Errorf("%s: session record = %+v", when, recs[made.ID])
		} else if _, old := recs["renamed"]; old {
			t.Errorf("%s: a second record was made under the new name", when)
		}
		r.restart()
	}
}

// Either copy of the id finds the session again.
func TestFixedID_EitherCopyRecoversTheId(t *testing.T) {
	t.Run("the service's state is lost", func(t *testing.T) {
		r := newFixedIDRig(t, twoSessions())
		made := r.create("plan")
		r.stop()
		if err := os.Remove(filepath.Join(r.dir, sessionIDsFile+".json")); err != nil {
			t.Fatal(err)
		}
		r.start()
		if got := r.list()[made.ID]; got.Name != "plan" {
			t.Fatalf("listed as %+v", r.list())
		}
	})
	t.Run("the session's option is lost", func(t *testing.T) {
		r := newFixedIDRig(t, twoSessions())
		made := r.create("plan")
		r.setOption("plan", "")
		r.restart()
		if got := r.list()[made.ID]; got.Name != "plan" {
			t.Fatalf("listed as %+v", r.list())
		}
		if got := r.option("plan"); got != made.ID {
			t.Errorf("the session's copy was not written again: %q", got)
		}
	})
}

func (r *fixedIDRig) setOption(name, value string) {
	r.f.mu.Lock()
	defer r.f.mu.Unlock()
	for i := range r.f.sessions {
		if r.f.sessions[i].name == name {
			r.f.sessions[i].fixedID = value
		}
	}
}

func (r *fixedIDRig) option(name string) string {
	r.f.mu.Lock()
	defer r.f.mu.Unlock()
	for _, s := range r.f.sessions {
		if s.name == name {
			return s.fixedID
		}
	}
	return ""
}

func TestFixedID_DisagreeingCopiesReadUnknown(t *testing.T) {
	r := newFixedIDRig(t, twoSessions())
	r.list()
	made := r.create("plan")
	r.setOption("plan", "zzzzzzzzzz")

	got, ok := r.list()["plan"]
	if !ok {
		t.Fatalf("the session is not listed by name: %+v", r.list())
	}
	if got.State.Status != fleet.StatusUnknown || !strings.Contains(got.State.Evidence, made.ID) ||
		!strings.Contains(got.State.Evidence, "zzzzzzzzzz") {
		t.Errorf("state = %+v, want unknown naming both ids", got.State)
	}
	// The fact is the listing's and a single read's alike.
	code, raw := r.call(r.owner.URL, http.MethodGet, sessionPath("plan", ""), nil)
	var one fleet.Session
	if code != http.StatusOK || json.Unmarshal(raw, &one) != nil || one.State.Status != fleet.StatusUnknown {
		t.Errorf("read = %d %s, want unknown", code, raw)
	}
}

func TestFixedID_TwoSessionsClaimingOneId(t *testing.T) {
	r := newFixedIDRig(t, twoSessions())
	r.list()
	made := r.create("plan")
	r.setOption("beta", made.ID)
	got := r.list()
	if got[made.ID].Name != "plan" {
		t.Errorf("the session the id was recorded for lost it: %+v", got[made.ID])
	}
	if b := got["beta"]; b.State.Status != fleet.StatusUnknown {
		t.Errorf("the second claimant reads %+v, want unknown under its name", b)
	}
}

// A session this service did not start gets an id when it is first listed, and
// keeps it.
func TestFixedID_AdoptedSessionGetsAnIdAndKeepsIt(t *testing.T) {
	r := newFixedIDRig(t, twoSessions())
	r.list()
	r.f.addSession(fakeSession{name: "outside", paneID: "%9", id: "$9", cwd: "/work/o", pid: 900, created: 1785700000},
		idleFixtureFor("outside"))

	first := r.named("outside")
	if !driver.ValidSessionID(first.ID) {
		t.Fatalf("adopted id = %q", first.ID)
	}
	if got := r.option("outside"); got != first.ID {
		t.Errorf("the session's copy = %q, want %q", got, first.ID)
	}
	r.restart()
	if got := r.named("outside"); got.ID != first.ID {
		t.Errorf("after a restart the id is %q, want %q", got.ID, first.ID)
	}
	// Renamed from outside this service, the id stays.
	r.f.renameSession("outside", "moved")
	if got := r.named("moved"); got.ID != first.ID {
		t.Errorf("after an outside rename the id is %q, want %q", got.ID, first.ID)
	}
	// Ended, it is forgotten: the next session of that name is another one.
	r.f.dropSession("moved")
	r.list()
	r.f.addSession(fakeSession{name: "moved", paneID: "%10", id: "$10", cwd: "/work/o", pid: 901, created: 1785700100},
		idleFixtureFor("moved"))
	if got := r.named("moved"); got.ID == first.ID {
		t.Error("a new session was given an ended session's id")
	}
}

func TestFixedID_CreateNumbersPastALiveId(t *testing.T) {
	r := newFixedIDRig(t, twoSessions())
	made := r.create("plan")
	next := r.create(made.ID)
	if next.Name == made.ID || next.ID == made.ID {
		t.Fatalf("a create took a live id as its name: id %q name %q", next.ID, next.Name)
	}
}

func TestFixedID_RenameOntoALiveIdIsAConflict(t *testing.T) {
	r := newFixedIDRig(t, twoSessions())
	a := r.create("plan")
	b := r.create("other")
	code, raw := r.rename(b.ID, a.ID)
	if code != http.StatusConflict {
		t.Errorf("rename onto a live id = %d %s, want 409", code, raw)
	}
	code, raw = r.rename(b.ID, "plan")
	if code != http.StatusConflict {
		t.Errorf("rename onto a name in use = %d %s, want 409", code, raw)
	}
}

// A close addressed by the id ends the session that has it, under whatever name.
func TestFixedID_CloseByIdAfterARename(t *testing.T) {
	r := newFixedIDRig(t, twoSessions())
	made := r.create("plan")
	r.mustRename(made.ID, "renamed")
	r.f.mu.Lock()
	r.f.calls = nil
	r.f.mu.Unlock()
	code, raw := r.call(r.owner.URL, http.MethodDelete, sessionPath(made.ID, ""), nil)
	if code >= 300 {
		t.Fatalf("close = %d %s", code, raw)
	}
	var killed []string
	for _, c := range r.f.callsSnapshot() {
		if c[0] == "kill-session" {
			killed = append(killed, strings.Join(c, " "))
		}
	}
	if len(killed) != 1 || strings.Contains(killed[0], made.ID) {
		t.Errorf("kill calls = %q, want one that names the multiplexer's session", killed)
	}
}

// No multiplexer command names a session by its fixed id: the multiplexer does
// not know it.
func TestFixedID_NoCommandTargetsTheId(t *testing.T) {
	r := newFixedIDRig(t, twoSessions())
	made := r.create("plan")
	r.mustRename(made.ID, "renamed")
	r.f.mu.Lock()
	r.f.calls = nil
	r.f.mu.Unlock()
	r.list()
	r.reaches(r.owner.URL, made.ID, made.ID, "renamed")
	for _, c := range r.f.callsSnapshot() {
		for i, a := range c {
			if a == "-t" && i+1 < len(c) && strings.Contains(c[i+1], made.ID) {
				t.Errorf("a command targets the id: %q", c)
			}
		}
	}
}

// The listing costs what it did: resolving an id spawns nothing.
func TestFixedID_ListingSpawnsAreConstant(t *testing.T) {
	r := newFixedIDRig(t, twoSessions())
	r.create("plan")
	r.list()
	spawns := func() int {
		r.f.mu.Lock()
		r.f.calls = nil
		r.f.mu.Unlock()
		r.list()
		return len(r.f.callsSnapshot())
	}
	before := spawns()
	r.create("second")
	r.create("third")
	r.list()
	if after := spawns(); after > before {
		t.Errorf("spawns per listing grew from %d to %d", before, after)
	}
}

// With the setting off nothing on the wire changes.
func TestFixedIDOff_WireIsUnchanged(t *testing.T) {
	f := twoSessions()
	f.createAdds = true
	r := &fixedIDRig{t: t, f: f, dir: t.TempDir(), cwd: t.TempDir(), settingOff: true}
	r.start()
	t.Cleanup(r.stop)

	made := r.create("plan")
	if made.ID != "plan" || made.Name != "plan" {
		t.Fatalf("created id %q name %q", made.ID, made.Name)
	}
	ack := r.mustRename("plan", "renamed")
	if ack.ID != "" {
		t.Errorf("rename ack carries id %q", ack.ID)
	}
	if got := r.named("renamed"); got.ID != "renamed" {
		t.Errorf("id after the rename = %q", got.ID)
	}
	if got := r.option("renamed"); got != "" {
		t.Errorf("the session was given an id option %q", got)
	}
	if _, err := os.Stat(filepath.Join(r.dir, sessionIDsFile+".json")); !os.IsNotExist(err) {
		t.Errorf("an id document was written: %v", err)
	}
}

// Turning the setting on and off again loses no session: each is still listed
// and can be addressed by name.
func TestFixedID_OnOffOn_EverySessionListedAndAddressableByName(t *testing.T) {
	f := twoSessions()
	f.createAdds = true
	r := &fixedIDRig{t: t, f: f, dir: t.TempDir(), cwd: t.TempDir(), settingOff: true}
	r.start()
	t.Cleanup(r.stop)

	r.create("before")
	r.list()
	ids := map[string]string{"alpha💬": "alpha💬", "beta": "beta", "before": "before"}
	check := func(when string) {
		t.Helper()
		listed := r.list()
		if len(listed) != len(ids) {
			t.Fatalf("%s: %d sessions listed, want %d", when, len(listed), len(ids))
		}
		for name, id := range ids {
			got, ok := listed[id]
			if !ok || got.Name != name {
				t.Fatalf("%s: %q listed as %+v", when, name, listed)
			}
			code, raw := r.call(r.owner.URL, http.MethodGet, sessionPath(name, ""), nil)
			if code != http.StatusOK {
				t.Fatalf("%s: read by name %q = %d %s", when, name, code, raw)
			}
		}
	}

	r.settingOff = false
	r.restart()
	check("on")
	made := r.create("while on")
	ids["while on"] = made.ID
	check("on, with a new session")

	r.settingOff = true
	r.restart()
	check("off again")
	r.create("after")
	ids["after"] = "after"
	check("off, with a new session")

	r.settingOff = false
	r.restart()
	check("on again")
}

// A session is addressed by its name whether or not anything has listed it yet:
// one started by someone else, and one renamed by someone else.
func TestFixedID_AddressedByNameBeforeAnyListing(t *testing.T) {
	outside := func(r *fixedIDRig, name, pane string) {
		r.f.addSession(fakeSession{name: name, paneID: pane, id: "$" + pane[1:], cwd: "/work/o", pid: 900, created: 1785700000},
			idleFixtureFor(name))
	}
	byName := func(t *testing.T, r *fixedIDRig, base, name string) string {
		t.Helper()
		code, raw := r.call(base, http.MethodGet, sessionPath(name, ""), nil)
		var s fleet.Session
		if code != http.StatusOK || json.Unmarshal(raw, &s) != nil || !driver.ValidSessionID(s.ID) || s.Name != name {
			t.Fatalf("read by %q = %d %s", name, code, raw)
		}
		return s.ID
	}
	for _, via := range []string{"on its own machine", "through a peer"} {
		t.Run(via, func(t *testing.T) {
			r := newFixedIDRig(t, twoSessions())
			base := r.owner.URL
			if via == "through a peer" {
				base = r.relay.URL
			}
			outside(r, "outside", "%9")
			id := byName(t, r, base, "outside")
			r.f.renameSession("outside", "moved")
			if got := byName(t, r, base, "moved"); got != id {
				t.Errorf("after an outside rename the id is %q, want %q", got, id)
			}
		})
	}
	t.Run("a message first", func(t *testing.T) {
		r := newFixedIDRig(t, twoSessions())
		outside(r, "outside", "%9")
		code, raw := r.call(r.owner.URL, http.MethodPost, sessionPath("outside", "/input"), map[string]any{"text": "hello"})
		var receipt fleet.DeliveryReceipt
		if code >= 300 || json.Unmarshal(raw, &receipt) != nil || receipt.Outcome == fleet.OutcomeRefused {
			t.Errorf("send by name = %d %s", code, raw)
		}
	})
	t.Run("a name no session holds", func(t *testing.T) {
		r := newFixedIDRig(t, twoSessions())
		code, raw := r.call(r.owner.URL, http.MethodGet, sessionPath("nobody", ""), nil)
		if code != http.StatusNotFound {
			t.Errorf("read = %d %s, want 404", code, raw)
		}
	})
}
