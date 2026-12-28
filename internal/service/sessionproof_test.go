package service

// muster #914, ADR 914: a create may carry the calling session's own credential
// beside its bearer. It proves which session opens the new one, and grants
// nothing.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/drivers/remote"
	"github.com/futurelastic/muster/internal/drivers/stub"
	"github.com/futurelastic/muster/internal/peerkey"
	"github.com/futurelastic/muster/internal/sessioncred"
)

func sessionProofOf(token string) map[string]string {
	return map[string]string{sessionProofHeader: token}
}

// mintFor mints the credential a driver would have minted for a session, and
// returns it.
func mintFor(t *testing.T, store *sessioncred.Store, id string) string {
	t.Helper()
	p, err := store.Mint("fake")
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Bind(id); err != nil {
		t.Fatal(err)
	}
	p.Keep()
	return readTokenFile(t, p.Path())
}

// proofRig is the opener rig with sessionCredentials on and one session,
// "lead", that holds a credential.
func proofRig(t *testing.T) (r *openerRig, store *sessioncred.Store, lead fleet.Session, token string) {
	t.Helper()
	r = newOpenerRig(t)
	store = credStoreFor(t, t.TempDir())
	r.svc.SetSessionCredentials(store)
	lead = r.createAs("plain", nil, nil)
	return r, store, lead, mintFor(t, store, lead.ID)
}

func checkParent(t *testing.T, what string, made, want fleet.Session) {
	t.Helper()
	p := made.Parent
	if p == nil || p.Machine != want.Machine || p.ID != want.ID || p.StartedAt == nil || !p.StartedAt.Equal(*want.StartedAt) {
		t.Errorf("%s: parent = %+v, want %s/%s started %v", what, p, want.Machine, want.ID, want.StartedAt)
	}
}

func (r *openerRig) closedOf(id string) fleet.ClosedSession {
	r.t.Helper()
	code, raw := labelCall(r.t, http.MethodDelete, r.srv.URL+"/v1/machines/owner/sessions/"+id, "host-token", nil, nil)
	if code >= 300 {
		r.t.Fatalf("close %s: %d %s", id, code, raw)
	}
	_, raw = labelCall(r.t, http.MethodGet, r.srv.URL+"/v1/sessions/closed?scope=local", "host-token", nil, nil)
	var col fleet.Collection[fleet.ClosedSession]
	if err := json.Unmarshal(raw, &col); err != nil {
		r.t.Fatalf("closed: %s", raw)
	}
	for _, c := range col.Items() {
		if c.ID == id {
			return c
		}
	}
	r.t.Fatalf("closed: %s is missing: %s", id, raw)
	return fleet.ClosedSession{}
}

func TestSessionProof_RecordsTheCallingSession(t *testing.T) {
	r, _, lead, token := proofRig(t)

	child := r.createAs("plain", sessionProofOf(token), nil)
	parent := "owner/" + lead.ID
	r.every(child, "session "+lead.ID+"@ on owner", parent)
	checkParent(t, "create", child, lead)

	// A session comes before the caller's kind, and after an honoured person.
	r.every(r.createAs("botsvc", sessionProofOf(token), nil), "session "+lead.ID+"@ on owner", parent)
	r.every(r.createAs("host", withHeaders(actingHeaders("u-1", "idp"), sessionProofOf(token)), nil), "person u-1@idp on", parent)

	// A claim naming the same session agrees with it, with or without a start.
	agreeing := r.createAs("host", withHeaders(sessionProofOf(token), actingSession("owner", lead.ID)), nil)
	r.every(agreeing, "session "+lead.ID+"@ on owner", parent)
	checkParent(t, "agreeing claim", agreeing, lead)

	// A claim this service does not honour leaves the proof standing.
	r.every(r.createAs("plain", withHeaders(sessionProofOf(token), actingSession("elsewhere", "other")), nil),
		"session "+lead.ID+"@ on owner", parent)

	// The closed record still says so, after the parent has ended too.
	code, raw := labelCall(t, http.MethodDelete, r.srv.URL+"/v1/machines/owner/sessions/"+lead.ID, "host-token", nil, nil)
	if code >= 300 {
		t.Fatalf("close the parent: %d %s", code, raw)
	}
	c := r.closedOf(child.ID)
	if got := parented(c.Parent); got != parent {
		t.Errorf("closed: parent = %s, want %s", got, parent)
	}
	if got := opened(c.OpenedBy); got != "session "+lead.ID+"@ on owner" {
		t.Errorf("closed: openedBy = %s", got)
	}
}

// Before this service has a start time for the run, the parent is named without
// one rather than with a guess.
func TestSessionProof_WhileTheParentsCreateRunsTheStartIsLeftOut(t *testing.T) {
	r, store, lead, _ := proofRig(t)
	p, err := store.Mint("fake")
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Bind(lead.ID); err != nil {
		t.Fatal(err)
	}
	child := r.createAs("plain", sessionProofOf(readTokenFile(t, p.Path())), nil)
	if child.Parent == nil || child.Parent.ID != lead.ID || child.Parent.StartedAt != nil {
		t.Errorf("parent = %+v, want %s with no start", child.Parent, lead.ID)
	}
}

func TestSessionProof_UnusableProofRecordsNoParent(t *testing.T) {
	r, store, lead, token := proofRig(t)
	other := r.createAs("plain", nil, nil)
	ended := r.createAs("plain", nil, nil)
	endedToken := mintFor(t, store, ended.ID)
	if code, raw := labelCall(t, http.MethodDelete, r.srv.URL+"/v1/machines/owner/sessions/"+ended.ID, "host-token", nil, nil); code >= 300 {
		t.Fatalf("close: %d %s", code, raw)
	}
	otherToken := mintFor(t, store, other.ID)

	cases := map[string]struct {
		who     string
		headers map[string]string
		audit   string
	}{
		"unknown":          {"plain", sessionProofOf("mstr-sess-nobodyhasthisone"), "session-proof dropped"},
		"ended":            {"plain", sessionProofOf(endedToken), "session-proof dropped"},
		"no prefix":        {"plain", sessionProofOf("not-a-credential"), "session-proof dropped"},
		"a bearer form":    {"plain", sessionProofOf("Bearer " + token), "session-proof dropped"},
		"too long":         {"plain", sessionProofOf("mstr-sess-" + strings.Repeat("x", maxSessionProofBytes)), "session-proof dropped"},
		"relayed":          {"entrybox", withHeaders(sessionProofOf(token), map[string]string{onBehalfOfHeader: "someone"}), "session-proof dropped"},
		"a different one":  {"host", withHeaders(sessionProofOf(token), actingSession("owner", other.ID)), "audit: parent dropped"},
		"another machine":  {"host", withHeaders(sessionProofOf(token), actingSession("elsewhere", lead.ID)), "audit: parent dropped"},
		"an earlier start": {"host", withHeaders(sessionProofOf(token), map[string]string{peerkey.ActingSessionHeader: extensionOf(map[string]any{"machine": "owner", "id": lead.ID, "startedAt": "2001-01-01T00:00:00Z"})}), "audit: parent dropped"},
	}
	for name, c := range cases {
		logs := captureLog(t)
		made := r.createAs(c.who, c.headers, nil)
		if made.Parent != nil || (made.OpenedBy != nil && made.OpenedBy.Kind == fleet.OpenerSession) {
			t.Errorf("%s: openedBy = %s parent = %s, want no parent", name, opened(made.OpenedBy), parented(made.Parent))
		}
		if got := logs.String(); !strings.Contains(got, c.audit) {
			t.Errorf("%s: the log says nothing of %q:\n%s", name, c.audit, got)
		}
		if got := logs.String(); strings.Contains(got, token) || strings.Contains(got, endedToken) {
			t.Errorf("%s: a credential reached the log", name)
		}
	}

	// Two values of the header, whether they disagree or repeat one another.
	for name, values := range map[string][]string{"two sessions": {token, otherToken}, "repeated": {token, token}} {
		logs := captureLog(t)
		req, err := http.NewRequest(http.MethodPost, r.srv.URL+"/v1/machines/owner/sessions", strings.NewReader(`{"cwd":"/work"}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer plain-token")
		req.Header.Set("Idempotency-Key", "two-"+name)
		for _, v := range values {
			req.Header.Add(sessionProofHeader, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var made fleet.Session
		err = json.NewDecoder(resp.Body).Decode(&made)
		resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusCreated {
			t.Fatalf("%s: create = %d %v", name, resp.StatusCode, err)
		}
		if made.Parent != nil {
			t.Errorf("%s: parent = %s, want none", name, parented(made.Parent))
		}
		if got := logs.String(); !strings.Contains(got, "session-proof dropped") || strings.Contains(got, token) {
			t.Errorf("%s: log:\n%s", name, got)
		}
	}
}

func TestSessionProof_GrantsNothing(t *testing.T) {
	r, _, _, token := proofRig(t)
	sessions := func() int {
		r.d.mu.Lock()
		defer r.d.mu.Unlock()
		return len(r.d.sessions)
	}
	before := sessions()
	create := func(bearer string, headers map[string]string) (int, []byte) {
		return labelCall(t, http.MethodPost, r.srv.URL+"/v1/machines/owner/sessions", bearer, map[string]any{"cwd": "/work"},
			withHeaders(map[string]string{"Idempotency-Key": "no-right"}, headers))
	}

	// No bearer at all, one nobody knows, and the session's own as the bearer.
	for name, bearer := range map[string]string{"no bearer": "", "unknown bearer": "nobody-token", "the session itself": token} {
		code, raw := create(bearer, sessionProofOf(token))
		if code != http.StatusUnauthorized {
			t.Errorf("%s: %d %s, want 401", name, code, raw)
		}
		if strings.Contains(string(raw), token) {
			t.Errorf("%s: the refusal carries the credential", name)
		}
	}
	// A principal that may read and not create is refused as it was without one.
	reader := Principal{Name: "reader", Token: "reader-token", Grants: []Grant{GrantRead}}
	srv := httptest.NewServer(NewMux(r.svc, Config{AllowLocalMutations: true, Principals: []Principal{reader}}))
	defer srv.Close()
	with, withRaw := labelCall(t, http.MethodPost, srv.URL+"/v1/machines/owner/sessions", "reader-token",
		map[string]any{"cwd": "/work"}, withHeaders(map[string]string{"Idempotency-Key": "reader"}, sessionProofOf(token)))
	without, _ := labelCall(t, http.MethodPost, srv.URL+"/v1/machines/owner/sessions", "reader-token",
		map[string]any{"cwd": "/work"}, map[string]string{"Idempotency-Key": "reader"})
	if with != without || with < 400 {
		t.Errorf("a reader got %d with a proof and %d without: %s", with, without, withRaw)
	}
	// And the elevated fields of a create still take `send` (ADR 860).
	code, raw := labelCall(t, http.MethodPost, r.srv.URL+"/v1/machines/owner/sessions", "plain-token",
		map[string]any{"cwd": "/work", "permissionMode": "bypass"},
		withHeaders(map[string]string{"Idempotency-Key": "elevated"}, sessionProofOf(token)))
	if code < 400 || strings.Contains(string(raw), token) {
		t.Errorf("an elevated create without send = %d %s", code, raw)
	}
	if got := sessions(); got != before {
		t.Errorf("a refused create reached the driver: %d sessions, had %d", got, before)
	}
}

func TestSessionProof_IsNotReadWithSessionCredentialsOff(t *testing.T) {
	r, _, _, token := proofRig(t)
	r.svc.SetSessionCredentials(nil)
	logs := captureLog(t)
	made := r.createAs("plain", sessionProofOf(token), nil)
	if made.Parent != nil || opened(made.OpenedBy) != unknownOpener {
		t.Errorf("openedBy = %s parent = %s, want the header ignored", opened(made.OpenedBy), parented(made.Parent))
	}
	if strings.Contains(logs.String(), "session-proof") {
		t.Errorf("the log speaks of a header the service does not read:\n%s", logs.String())
	}
}

// proofPeerRig is two machines: "one" holds the calling session, "two" serves
// the create "one" relays to it. Every request "two" receives is recorded whole.
type proofPeerRig struct {
	one, two *httptest.Server
	store    *sessioncred.Store
	lead     fleet.Session
	token    string

	mu   sync.Mutex
	wire []string
	// older drops the acting-session header on the way in, as a peer built
	// before muster #612 ignores it.
	older bool
}

func newProofPeerRig(t *testing.T, oneOnTwo ...Grant) *proofPeerRig {
	t.Helper()
	r := &proofPeerRig{store: credStoreFor(t, t.TempDir())}
	trusted := []Grant{GrantRead, GrantCreate, GrantClose, GrantRelay, GrantActingPerson}

	two := New("two")
	if err := two.RegisterLocalDriver("fake", newLabelDriver()); err != nil {
		t.Fatal(err)
	}
	if err := two.RegisterPeerDriver("one", &stub.Driver{}); err != nil {
		t.Fatal(err)
	}
	mux := NewMux(two, Config{AllowLocalMutations: true, Principals: []Principal{
		{Name: "one", Token: "one-token", Grants: oneOnTwo},
		{Name: "host", Token: "host-token", Grants: trusted},
	}})
	r.two = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		var b strings.Builder
		b.WriteString(req.Method + " " + req.URL.String() + "\n")
		_ = req.Header.Write(&b)
		r.wire = append(r.wire, b.String())
		older := r.older
		r.mu.Unlock()
		if older {
			req.Header.Del(peerkey.ActingSessionHeader)
		}
		mux.ServeHTTP(w, req)
	}))
	t.Cleanup(r.two.Close)

	one := New("one")
	one.SetSessionCredentials(r.store)
	if err := one.RegisterLocalDriver("fake", newLabelDriver()); err != nil {
		t.Fatal(err)
	}
	if err := one.RegisterPeerDriver("two", remote.New("two", r.two.URL,
		remote.WithSelf("one"), remote.WithIdentity("one-token"))); err != nil {
		t.Fatal(err)
	}
	r.one = httptest.NewServer(NewMux(one, Config{AllowLocalMutations: true, AllowPeerRelay: true,
		Principals: []Principal{{Name: "host", Token: "host-token", Grants: trusted}}}))
	t.Cleanup(r.one.Close)

	code, raw := labelCall(t, http.MethodPost, r.one.URL+"/v1/machines/one/sessions", "host-token",
		map[string]any{"cwd": "/work"}, map[string]string{"Idempotency-Key": "lead"})
	if code != http.StatusCreated {
		t.Fatalf("create the lead: %d %s", code, raw)
	}
	r.lead = decodeSession(t, raw)
	r.token = mintFor(t, r.store, r.lead.ID)
	return r
}

func (r *proofPeerRig) create(t *testing.T, key string, headers map[string]string) fleet.Session {
	t.Helper()
	code, raw := labelCall(t, http.MethodPost, r.one.URL+"/v1/machines/two/sessions", "host-token",
		map[string]any{"cwd": "/work"}, withHeaders(map[string]string{"Idempotency-Key": key}, headers))
	if code != http.StatusCreated {
		t.Fatalf("create on the peer: %d %s", code, raw)
	}
	if strings.Contains(string(raw), r.token) {
		t.Fatal("the answer carries the credential")
	}
	return decodeSession(t, raw)
}

// carried reports whether any request "two" received held the credential, or
// the header it arrives in.
func (r *proofPeerRig) carried() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, w := range r.wire {
		if strings.Contains(w, r.token) || strings.Contains(w, sessionProofHeader) {
			return true
		}
	}
	return false
}

func TestSessionProof_ThroughAPeer(t *testing.T) {
	logs := captureLog(t)
	r := newProofPeerRig(t, GrantRead, GrantCreate, GrantClose, GrantActingPerson)

	child := r.create(t, "child", sessionProofOf(r.token))
	checkParent(t, "create", child, r.lead)
	wantBy := "session " + r.lead.ID + "@ on one"
	if got := opened(child.OpenedBy); got != wantBy {
		t.Errorf("openedBy = %s, want %s", got, wantBy)
	}

	// The owner holds it, live and then closed.
	_, raw := labelCall(t, http.MethodGet, r.two.URL+"/v1/machines/two/sessions/"+child.ID, "host-token", nil, nil)
	checkParent(t, "read on the owner", decodeSession(t, raw), r.lead)
	if code, raw := labelCall(t, http.MethodDelete, r.two.URL+"/v1/machines/two/sessions/"+child.ID, "host-token", nil, nil); code >= 300 {
		t.Fatalf("close: %d %s", code, raw)
	}
	_, raw = labelCall(t, http.MethodGet, r.two.URL+"/v1/sessions/closed?scope=local", "host-token", nil, nil)
	var col fleet.Collection[fleet.ClosedSession]
	if err := json.Unmarshal(raw, &col); err != nil || len(col.Items()) != 1 {
		t.Fatalf("closed: %v %s", err, raw)
	}
	if got := parented(col.Items()[0].Parent); got != "one/"+r.lead.ID {
		t.Errorf("closed: parent = %s", got)
	}

	// Proofs that are no use forward nothing.
	if made := r.create(t, "unknown", sessionProofOf("mstr-sess-nobodyhasthisone")); made.Parent != nil {
		t.Errorf("unknown proof through a peer: parent = %s", parented(made.Parent))
	}
	if made := r.create(t, "disagree", withHeaders(sessionProofOf(r.token), actingSession("one", "another"))); made.Parent != nil {
		t.Errorf("disagreeing claim through a peer: parent = %s", parented(made.Parent))
	}
	// A refused create relays nothing of it either.
	code, raw := labelCall(t, http.MethodPost, r.one.URL+"/v1/machines/two/sessions", "host-token",
		map[string]any{"cwd": "/work", "conversationId": "not valid", "resume": "x"},
		withHeaders(map[string]string{"Idempotency-Key": "bad"}, sessionProofOf(r.token)))
	if code < 400 || strings.Contains(string(raw), r.token) {
		t.Errorf("a refused create = %d %s", code, raw)
	}

	if r.carried() {
		t.Error("the peer was sent the credential")
	}
	if strings.Contains(logs.String(), r.token) {
		t.Error("the credential reached a log")
	}
}

// A peer that does not take this machine's word for a session, or that predates
// the header it arrives in, creates all the same and answers with no parent.
func TestSessionProof_APeerThatRecordsNoParent(t *testing.T) {
	ungranted := newProofPeerRig(t, GrantRead, GrantCreate)
	if made := ungranted.create(t, "child", sessionProofOf(ungranted.token)); made.Parent != nil {
		t.Errorf("without acting-person on the owner: parent = %s", parented(made.Parent))
	}
	older := newProofPeerRig(t, GrantRead, GrantCreate, GrantActingPerson)
	older.older = true
	if made := older.create(t, "child", sessionProofOf(older.token)); made.Parent != nil {
		t.Errorf("an older peer: parent = %s", parented(made.Parent))
	}
	if ungranted.carried() || older.carried() {
		t.Error("a peer was sent the credential")
	}
}
