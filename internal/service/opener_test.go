package service

// muster #612: who opened a session and from which session, as verified — never
// as the create body says.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/drivers/stub"
	"github.com/futurelastic/muster/internal/peerkey"
)

// replayingDriver is labelDriver honouring an idempotency key.
type replayingDriver struct {
	*labelDriver
	byKey map[string]string
}

func (d *replayingDriver) Create(ctx context.Context, req fleet.Request, key string, spec fleet.SessionSpec) (fleet.Session, error) {
	d.mu.Lock()
	id, seen := d.byKey[key]
	s := d.sessions[id]
	d.mu.Unlock()
	if seen {
		s.Replayed = true
		return s, nil
	}
	s, err := d.labelDriver.Create(ctx, req, key, spec)
	d.mu.Lock()
	d.byKey[key] = s.ID
	d.mu.Unlock()
	return s, err
}

var openerPrincipals = func() []Principal {
	all := []Grant{GrantRead, GrantCreate, GrantClose, GrantRename, GrantLabel}
	trusted := append(append([]Grant(nil), all...), GrantActingPerson)
	who := func(name, kind string, grants []Grant) Principal {
		return Principal{Name: name, Token: name + "-token", Kind: kind, Grants: grants}
	}
	return []Principal{
		who("entrybox", PrincipalService, trusted), // a configured peer
		who("ungranted-peer", "", all),             // a configured peer
		who("host", "", trusted),
		who("botsvc", PrincipalService, all),
		who("chat", PrincipalChannel, all),
		who("plain", "", all),
	}
}()

type openerRig struct {
	t   *testing.T
	svc *Service
	d   *replayingDriver
	srv *httptest.Server
	n   int
}

func newOpenerRig(t *testing.T) *openerRig {
	t.Helper()
	r := &openerRig{t: t, svc: New("owner"), d: &replayingDriver{labelDriver: newLabelDriver(), byKey: map[string]string{}}}
	if err := r.svc.RegisterLocalDriver("fake", r.d); err != nil {
		t.Fatal(err)
	}
	for _, peer := range []string{"entrybox", "ungranted-peer"} {
		if err := r.svc.RegisterPeerDriver(fleet.MachineId(peer), &stub.Driver{}); err != nil {
			t.Fatal(err)
		}
	}
	r.srv = httptest.NewServer(NewMux(r.svc, Config{AllowLocalMutations: true, Principals: openerPrincipals}))
	t.Cleanup(r.srv.Close)
	return r
}

// createAs creates a session as a principal and returns the answer.
func (r *openerRig) createAs(who string, headers map[string]string, body map[string]any) fleet.Session {
	r.t.Helper()
	r.n++
	return r.createKey(who, fmt.Sprintf("open-%d", r.n), headers, body)
}

func (r *openerRig) createKey(who, key string, headers map[string]string, body map[string]any) fleet.Session {
	r.t.Helper()
	if body == nil {
		body = map[string]any{"cwd": "/work"}
	}
	code, raw := labelCall(r.t, http.MethodPost, r.srv.URL+"/v1/machines/owner/sessions", who+"-token", body,
		withHeaders(map[string]string{"Idempotency-Key": key}, headers))
	if code >= 300 {
		r.t.Fatalf("create as %s: %d %s", who, code, raw)
	}
	return decodeSession(r.t, raw)
}

// every reads a session by all three live routes and checks they agree with the
// create's answer.
func (r *openerRig) every(made fleet.Session, openedBy, parent string) {
	r.t.Helper()
	check := func(route string, s fleet.Session) {
		r.t.Helper()
		if got := opened(s.OpenedBy); got != openedBy {
			r.t.Errorf("%s: openedBy = %s, want %s", route, got, openedBy)
		}
		if got := parented(s.Parent); got != parent {
			r.t.Errorf("%s: parent = %s, want %s", route, got, parent)
		}
	}
	check("create", made)
	_, raw := labelCall(r.t, http.MethodGet, r.srv.URL+"/v1/sessions?scope=local", "host-token", nil, nil)
	var col fleet.Collection[fleet.Session]
	if err := json.Unmarshal(raw, &col); err != nil {
		r.t.Fatalf("list: %s", raw)
	}
	found := false
	for _, s := range col.Items() {
		if s.ID == made.ID {
			found = true
			check("list", s)
		}
	}
	if !found {
		r.t.Errorf("list: %s is missing: %s", made.ID, raw)
	}
	_, raw = labelCall(r.t, http.MethodGet, r.srv.URL+"/v1/machines/owner/sessions/"+made.ID, "host-token", nil, nil)
	check("read", decodeSession(r.t, raw))
}

func opened(o *fleet.Opener) string {
	if o == nil {
		return "absent"
	}
	return strings.TrimRight(fmt.Sprintf("%s %s@%s on %s", o.Kind, o.ID, o.Issuer, o.Machine), " ")
}

func parented(p *fleet.ParentSession) string {
	if p == nil {
		return "absent"
	}
	return string(p.Machine) + "/" + p.ID
}

const unknownOpener = "unknown @ on"

func extensionOf(v any) string {
	raw, _ := json.Marshal(v)
	return peerkey.EncodeExtension(raw)
}

func actingSession(machine, id string) map[string]string {
	return map[string]string{peerkey.ActingSessionHeader: extensionOf(map[string]any{"machine": machine, "id": id})}
}

func senderSaying(kind, name, machine string) map[string]string {
	return map[string]string{peerkey.SenderHeader: extensionOf(map[string]any{"kind": kind, "name": name, "machine": machine})}
}

func TestOpener_PersonAndParent(t *testing.T) {
	r := newOpenerRig(t)
	made := r.createAs("host", withHeaders(actingHeaders("u-1", "idp"), actingSession("elsewhere", "lead")), nil)
	r.every(made, "person u-1@idp on", "elsewhere/lead")
}

func TestOpener_ActingSessionAlone(t *testing.T) {
	r := newOpenerRig(t)
	longest := strings.Repeat("x", maxSessionIDBytes)
	r.every(r.createAs("host", actingSession("elsewhere", longest), nil), "session "+longest+"@ on elsewhere", "elsewhere/"+longest)
	for name, h := range map[string]map[string]string{
		"id too long":      actingSession("elsewhere", longest+"x"),
		"no id":            actingSession("elsewhere", ""),
		"no machine":       actingSession("", "lead"),
		"control char":     actingSession("elsewhere", "a\tb"),
		"not an object":    {peerkey.ActingSessionHeader: extensionOf("lead")},
		"not an extension": {peerkey.ActingSessionHeader: "lead"},
	} {
		made := r.createAs("host", h, nil)
		if got := opened(made.OpenedBy); got != unknownOpener || made.Parent != nil {
			t.Errorf("%s: openedBy = %s parent = %s, want the claim dropped", name, got, parented(made.Parent))
		}
	}

	// A parent here gets its start from this machine's own record.
	parent := r.createAs("plain", nil, nil)
	child := r.createAs("host", actingSession("owner", parent.ID), nil)
	if child.Parent == nil || child.Parent.StartedAt == nil || !child.Parent.StartedAt.Equal(*parent.StartedAt) {
		t.Errorf("parent = %+v, want the start of %s", child.Parent, parent.ID)
	}
}

func TestCallerFacts_KindPerPrincipal(t *testing.T) {
	r := newOpenerRig(t)
	r.every(r.createAs("botsvc", nil, nil), "service botsvc@ on owner", "absent")
	r.every(r.createAs("chat", nil, nil), "channel chat@ on owner", "absent")
	r.every(r.createAs("plain", nil, nil), unknownOpener, "absent")
	r.every(r.createAs("host", nil, nil), unknownOpener, "absent")

	// No principal table: nobody is anybody.
	d := newLabelDriver()
	srv := labelServer(t, New("test-machine"), d, tokenCfg())
	_, raw := create(t, srv, testToken, nil)
	if got := opened(decodeSession(t, raw).OpenedBy); got != unknownOpener {
		t.Errorf("no principal table: openedBy = %s", got)
	}
}

func TestOpener_BodyCannotSetIt(t *testing.T) {
	r := newOpenerRig(t)
	made := r.createAs("plain", nil, map[string]any{"cwd": "/work",
		"openedBy": map[string]any{"kind": "person", "id": "forged"},
		"parent":   map[string]any{"machine": "owner", "id": "forged"},
		"labels":   map[string]string{"openedBy": "forged", "parent": "forged"},
	})
	r.every(made, unknownOpener, "absent")
}

func TestOpener_ActingSessionNeedsTheGrant(t *testing.T) {
	r := newOpenerRig(t)
	r.every(r.createAs("plain", actingSession("owner", "lead"), nil), unknownOpener, "absent")
	r.every(r.createAs("botsvc", actingSession("owner", "lead"), nil), "service botsvc@ on owner", "absent")

	srv := labelServer(t, New("test-machine"), newLabelDriver(), tokenCfg())
	code, raw := labelCall(t, http.MethodPost, srv.URL+"/v1/machines/test-machine/sessions", testToken,
		map[string]any{"cwd": "/work"}, withHeaders(map[string]string{"Idempotency-Key": "no-table"}, actingSession("m", "lead")))
	if code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, raw)
	}
	if s := decodeSession(t, raw); s.Parent != nil || s.OpenedBy.Kind != fleet.OpenerUnknown {
		t.Errorf("no principal table: %s", raw)
	}
}

// A caller of this machine cannot say what a relaying machine says.
func TestOpener_ClientSenderHeaderIsIgnored(t *testing.T) {
	r := newOpenerRig(t)
	r.every(r.createAs("plain", senderSaying("service", "forged", "owner"), nil), unknownOpener, "absent")
	r.every(r.createAs("chat", senderSaying("service", "forged", "chat"), nil), "channel chat@ on owner", "absent")
}

func TestOpener_NonPeerRelayIsUnknown(t *testing.T) {
	r := newOpenerRig(t)
	for _, who := range []string{"botsvc", "host"} {
		h := withHeaders(map[string]string{onBehalfOfHeader: "someone"},
			withHeaders(senderSaying("service", "forged", who), actingSession("owner", "lead")))
		r.every(r.createAs(who, h, nil), unknownOpener, "absent")
	}
}

func TestOpener_PeerWithoutTheGrant(t *testing.T) {
	r := newOpenerRig(t)
	h := withHeaders(map[string]string{onBehalfOfHeader: "webui"}, actingHeaders("u-1", "idp"))
	h = withHeaders(h, withHeaders(actingSession("ungranted-peer", "lead"), senderSaying("service", "webui", "ungranted-peer")))
	r.every(r.createAs("ungranted-peer", h, nil), "service webui@ on ungranted-peer", "absent")
}

// The peer's own principal has a kind; a relayed call never uses it.
func TestOpener_KindedPeerWithoutTheHeader(t *testing.T) {
	r := newOpenerRig(t)
	r.every(r.createAs("entrybox", map[string]string{onBehalfOfHeader: "webui"}, nil), unknownOpener, "absent")
	r.every(r.createAs("entrybox", nil, nil), unknownOpener, "absent")
}

func TestOpener_RelayedKindIsServiceOrChannel(t *testing.T) {
	r := newOpenerRig(t)
	for _, kind := range []string{"service", "channel"} {
		r.every(r.createAs("entrybox", senderSaying(kind, "webui", "entrybox"), nil), kind+" webui@ on entrybox", "absent")
	}
	for _, said := range [][2]string{{"person", "u-1"}, {"session", "lead"}, {"", "webui"}, {"robot", "webui"}, {"service", ""}} {
		r.every(r.createAs("entrybox", senderSaying(said[0], said[1], "entrybox"), nil), unknownOpener, "absent")
	}
}

func TestOpener_PeerNamesAnotherMachine(t *testing.T) {
	r := newOpenerRig(t)
	for _, machine := range []string{"owner", "ungranted-peer", ""} {
		r.every(r.createAs("entrybox", senderSaying("service", "webui", machine), nil), unknownOpener, "absent")
	}
}

func TestOpener_ReplayNeverChangesIt(t *testing.T) {
	r := newOpenerRig(t)
	first := r.createKey("chat", "same-key", nil, nil)
	again := r.createKey("host", "same-key", withHeaders(actingHeaders("u-1", "idp"), actingSession("owner", "lead")), nil)
	if again.ID != first.ID {
		t.Fatalf("the repeat made a second session: %s and %s", first.ID, again.ID)
	}
	r.every(again, "channel chat@ on owner", "absent")
}

func TestOpener_NoOtherRouteChangesIt(t *testing.T) {
	r := newOpenerRig(t)
	made := r.createAs("chat", nil, nil)
	claims := withHeaders(actingHeaders("u-1", "idp"), actingSession("owner", "lead"))
	base := r.srv.URL + "/v1/machines/owner/sessions/" + made.ID
	if code, raw := labelCall(t, http.MethodPost, base+"/labels", "host-token", map[string]any{"labels": map[string]string{"job": "x"}}, claims); code >= 300 {
		t.Fatalf("labels: %d %s", code, raw)
	}
	if code, raw := labelCall(t, http.MethodPost, base+"/rename", "host-token", map[string]any{"name": "renamed"}, claims); code >= 300 {
		t.Fatalf("rename: %d %s", code, raw)
	}
	made.ID = "renamed"
	r.every(made, "channel chat@ on owner", "absent")
}

func TestOpener_ClosedRecordKeepsIt(t *testing.T) {
	ends := map[fleet.ClosureKind]func(r *openerRig, id string){
		fleet.ClosedByClose: func(r *openerRig, id string) {
			code, raw := labelCall(t, http.MethodDelete, r.srv.URL+"/v1/machines/owner/sessions/"+id, "host-token", nil, nil)
			if code != http.StatusAccepted {
				t.Fatalf("close: %d %s", code, raw)
			}
		},
		fleet.ClosedByExit:   func(r *openerRig, id string) { r.d.exitVia(id, 1, "") },
		fleet.ClosedByAbsent: func(r *openerRig, id string) { r.d.vanish(id) },
	}
	for by, end := range ends {
		r := newOpenerRig(t)
		made := r.createAs("host", withHeaders(actingHeaders("u-1", "idp"), actingSession("elsewhere", "lead")), nil)
		end(r, made.ID)
		labelCall(t, http.MethodGet, r.srv.URL+"/v1/sessions?scope=local", "host-token", nil, nil)
		_, raw := labelCall(t, http.MethodGet, r.srv.URL+"/v1/sessions/closed?scope=local", "host-token", nil, nil)
		var col fleet.Collection[fleet.ClosedSession]
		if err := json.Unmarshal(raw, &col); err != nil || len(col.Items()) != 1 {
			t.Fatalf("%s: closed = %s", by, raw)
		}
		c := col.Items()[0]
		if c.ClosedBy != by || opened(c.OpenedBy) != "person u-1@idp on" || parented(c.Parent) != "elsewhere/lead" {
			t.Errorf("%s: %s", by, raw)
		}
	}
}

// openerViews serves a local row opened by a person to a session's own
// credential and to an operator's. addPeer adds a peer whose row was too.
func openerViews(t *testing.T) (srv *httptest.Server, operator, session string, addPeer func()) {
	t.Helper()
	store := credStoreFor(t, t.TempDir())
	svc := New("testbox")
	svc.SetSessionCredentials(store)
	person := &fleet.Opener{Kind: fleet.OpenerPerson, ID: "u-1", Issuer: "idp"}
	parent := &fleet.ParentSession{Machine: "testbox", ID: "lead"}

	local := syntheticFleet(1)
	local[0].OpenedBy, local[0].Parent = person, parent
	if err := svc.RegisterLocalDriver("fake", newFleetFakeDriver(local)); err != nil {
		t.Fatal(err)
	}
	srv = httptest.NewServer(NewMux(svc, Config{Token: testToken, AllowLocalMutations: true}))
	t.Cleanup(srv.Close)
	watchLocal(t, svc, driver.SubscribeFilter{})
	waitCovered(t, svc)

	remote := syntheticFleet(1)
	remote[0].Machine, remote[0].ID, remote[0].OpenedBy, remote[0].Parent = "peerbox", "theirs", person, parent
	peer := newFleetFakeDriver(remote)
	peer.source = &fleet.SourceStatus{Machine: "peerbox", Status: fleet.SourceOK}
	addPeer = func() {
		if err := svc.RegisterPeerDriver("peerbox", peer); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		if person.ID != "u-1" || person.Issuer != "idp" {
			t.Errorf("the view changed the stored opener: %+v", person)
		}
	})
	return srv, testToken, mintBare(t, store, local[0].ID), addPeer
}

func listAs(t *testing.T, srv *httptest.Server, token, query string, header map[string]string) (listReply, []string) {
	t.Helper()
	h := map[string]string{"Authorization": "Bearer " + token}
	for k, v := range header {
		h[k] = v
	}
	reply := listGet(t, srv, query, h)
	var seen []string
	if reply.code == http.StatusOK {
		for _, s := range reply.collection(t).Items() {
			seen = append(seen, opened(s.OpenedBy)+" from "+parented(s.Parent))
		}
	}
	return reply, seen
}

const (
	wholePerson = "person u-1@idp on from testbox/lead"
	bareKind    = "person @ on from testbox/lead"
)

func TestListSnapshot_TheTwoViewsAreNeverShared(t *testing.T) {
	for _, sessionFirst := range []bool{true, false} {
		srv, operator, session, _ := openerViews(t)
		order := []string{session, operator}
		if !sessionFirst {
			order = []string{operator, session}
		}
		tags := map[string]string{}
		for _, token := range append(order, order...) {
			want := wholePerson
			if token == session {
				want = bareKind
			}
			reply, seen := listAs(t, srv, token, "?scope=local", nil)
			if len(seen) != 1 || seen[0] != want {
				t.Fatalf("sessionFirst=%v: read %v, want %s: %d %s", sessionFirst, seen, want, reply.code, reply.body)
			}
			tags[token] = reply.etag()
		}
		if tags[session] == "" || tags[session] == tags[operator] {
			t.Fatalf("validators: session %q operator %q, want two", tags[session], tags[operator])
		}
		// One caller's validator says nothing about the other's answer.
		reply, seen := listAs(t, srv, session, "?scope=local", inm(tags[operator]))
		if reply.code != http.StatusOK || len(seen) != 1 || seen[0] != bareKind {
			t.Errorf("operator's validator sent by the session: %d %v", reply.code, seen)
		}
	}
}

func TestOpener_ASessionSeesOnlyTheKindOfAPerson(t *testing.T) {
	srv, operator, session, addPeer := openerViews(t)
	addPeer() // a fleet read with a peer is never cached
	for token, want := range map[string]string{session: bareKind, operator: wholePerson} {
		for _, query := range []string{"", "?detail=summary", "?detail=list"} {
			_, seen := listAs(t, srv, token, query, nil)
			if len(seen) != 2 || seen[0] != want || seen[1] != want {
				t.Errorf("%q: read %v, want %s for the local row and the peer's", query, seen, want)
			}
		}
	}
}

// A signing peer's create headers are honoured only as it signed them.
func TestSigned_AnAlteredOpenerIsNotHonoured(t *testing.T) {
	svc := New("owner")
	if err := svc.RegisterLocalDriver("fake", newLabelDriver()); err != nil {
		t.Fatal(err)
	}
	if err := svc.RegisterPeerDriver("entry", &stub.Driver{}); err != nil {
		t.Fatal(err)
	}
	k := newKeyPeer(t, "entry")
	srv := httptest.NewServer(NewMux(svc, Config{AllowLocalMutations: true, Principals: []Principal{
		{Name: "entry", PublicKey: k.pub, Grants: []Grant{GrantCreate, GrantActingPerson}},
	}}))
	t.Cleanup(srv.Close)

	genuine := withHeaders(actingSession("entry", "lead"), senderSaying("service", "webui", "entry"))
	n := 0
	// request signs a create carrying hdr.
	request := func(hdr map[string]string) *http.Request {
		t.Helper()
		n++
		raw := []byte(`{"cwd":"/work"}`)
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/machines/owner/sessions", bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", fmt.Sprintf("signed-%d", n))
		req.Header.Set(onBehalfOfHeader, "webui")
		for name, v := range hdr {
			req.Header.Set(name, v)
		}
		if err := k.signer.Sign(req, raw, "owner"); err != nil {
			t.Fatal(err)
		}
		return req
	}
	f := &signedFixture{srv: srv, svc: svc, key: k, self: "owner"}
	read := func(req *http.Request) (string, string) {
		t.Helper()
		resp, raw := f.send(t, req)
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("create: %d %s", resp.StatusCode, raw)
		}
		s := decodeSession(t, raw)
		return opened(s.OpenedBy), parented(s.Parent)
	}

	if by, from := read(request(genuine)); by != "session lead@ on entry" || from != "entry/lead" {
		t.Fatalf("a genuine create: openedBy %s parent %s", by, from)
	}
	other := request(genuine) // another request's signed headers
	for name, change := range map[string]func(*http.Request, string){
		"changed": func(r *http.Request, h string) {
			_, sig, _ := strings.Cut(r.Header.Get(h), "; ")
			r.Header.Set(h, extensionOf(map[string]any{"machine": "entry", "id": "other", "kind": "channel", "name": "x"})+"; "+sig)
		},
		"moved from another request": func(r *http.Request, h string) { r.Header.Set(h, other.Header.Get(h)) },
		"repeated":                   func(r *http.Request, h string) { r.Header.Add(h, r.Header.Get(h)) },
		"unsigned":                   func(r *http.Request, h string) { r.Header.Set(h, genuine[h]) },
	} {
		req := request(genuine)
		for h := range genuine {
			change(req, h)
		}
		if by, from := read(req); by != unknownOpener || from != "absent" {
			t.Errorf("%s: openedBy %s parent %s, want both claims dropped", name, by, from)
		}
	}
}

// muster #610: what a session was asked for, what it runs, who opened it, from
// where, and its labels, on all three routes, long after the create and the end.
func TestSessionRecord_AllFieldsEverywhere(t *testing.T) {
	r := newOpenerRig(t)
	var later atomic.Int64
	r.svc.history.now = func() time.Time { return time.Now().Add(time.Duration(later.Load())) }

	made := r.createAs("host", withHeaders(actingHeaders("u-1", "idp"), actingSession("elsewhere", "lead")),
		map[string]any{"cwd": "/work", "model": "m1", "effort": "high", "labels": map[string]string{"job": "x"}})
	r.d.mu.Lock()
	row := r.d.sessions[made.ID]
	row.ModelObserved = "m1-full"
	r.d.sessions[made.ID] = row
	r.d.mu.Unlock()

	const want = "m1 high m1-full person u-1@idp on elsewhere/lead map[job:x]"
	of := func(model, effort, observed string, by *fleet.Opener, from *fleet.ParentSession, labels any) string {
		return fmt.Sprintf("%s %s %s %s %s %v", model, effort, observed, opened(by), parented(from), labels)
	}
	get := func(path string, into any) {
		t.Helper()
		_, raw := labelCall(t, http.MethodGet, r.srv.URL+path, "host-token", nil, nil)
		if err := json.Unmarshal(raw, into); err != nil {
			t.Fatalf("%s: %s", path, raw)
		}
	}

	later.Store(int64(31 * time.Minute))
	var list fleet.Collection[fleet.Session]
	get("/v1/sessions?scope=local", &list)
	var one fleet.Session
	get("/v1/machines/owner/sessions/"+made.ID, &one)
	if len(list.Items()) != 1 {
		t.Fatalf("list = %+v", list.Items())
	}
	routes := map[string]fleet.Session{"list": list.Items()[0], "read": one}
	for _, detail := range []string{"summary", "list"} {
		var lean fleet.Collection[fleet.Session]
		get("/v1/sessions?scope=local&detail="+detail, &lean)
		if len(lean.Items()) != 1 {
			t.Fatalf("detail=%s = %+v", detail, lean.Items())
		}
		routes["detail="+detail] = lean.Items()[0]
	}
	for route, s := range routes {
		if got := of(s.Model, s.Effort, s.ModelObserved, s.OpenedBy, s.Parent, s.Labels); got != want {
			t.Errorf("%s: %s, want %s", route, got, want)
		}
	}

	if code, raw := labelCall(t, http.MethodDelete, r.srv.URL+"/v1/machines/owner/sessions/"+made.ID, "host-token", nil, nil); code != http.StatusAccepted {
		t.Fatalf("close: %d %s", code, raw)
	}
	later.Store(int64(62 * time.Minute))
	var closed fleet.Collection[fleet.ClosedSession]
	get("/v1/sessions/closed?scope=local", &closed)
	if len(closed.Items()) != 1 {
		t.Fatalf("closed = %+v", closed.Items())
	}
	c := closed.Items()[0]
	if got := of(c.Model, c.Effort, c.ModelObserved, c.OpenedBy, c.Parent, c.Labels); got != want {
		t.Errorf("closed: %s, want %s", got, want)
	}
}

// A session's own credential cannot create (muster #637), so it claims nothing
// here: a session is named as an opener only by a trusted host.
func TestOpener_SessionCredentialClaimsNothing(t *testing.T) {
	d := newLabelDriver()
	_, srv, store, _ := sessionCredRig(t, d)
	code, raw := labelCall(t, http.MethodPost, srv.URL+"/v1/machines/test-machine/sessions", mintBare(t, store, "me"),
		map[string]any{"cwd": "/work"}, withHeaders(map[string]string{"Idempotency-Key": "own"},
			withHeaders(actingHeaders("u-1", "idp"), actingSession("test-machine", "me"))))
	if code != http.StatusUnauthorized || !strings.Contains(string(raw), "session-credential") {
		t.Errorf("create with a session's credential: %d %s", code, raw)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.sessions) != 0 {
		t.Errorf("it created %d sessions", len(d.sessions))
	}
}

// A kind this build does not know, from a newer peer, is not known to be no
// person: a session's credential reads the kind and nothing that names it.
func TestSessionView_AnUnknownKindIsReduced(t *testing.T) {
	var items []fleet.Session
	for _, kind := range []fleet.OpenerKind{"person", "delegate", "session", "service", "channel", "unknown"} {
		items = append(items, fleet.Session{
			SessionRef: fleet.SessionRef{Machine: "m", ID: string(kind)},
			OpenedBy:   &fleet.Opener{Kind: kind, ID: "n", Issuer: "i", Machine: "m"},
		})
	}
	col, err := fleet.NewCollection(items, []fleet.SourceStatus{{Machine: "m", Status: fleet.SourceOK}})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"person": "person @ on", "delegate": "delegate @ on",
		"session": "session n@i on m", "service": "service n@i on m",
		"channel": "channel n@i on m", "unknown": "unknown n@i on m",
	}
	for _, s := range sessionView(col).Items() {
		if got := opened(s.OpenedBy); got != want[s.ID] {
			t.Errorf("%s: a session reads %q, want %q", s.ID, got, want[s.ID])
		}
	}
}

// listedThenDriver runs then once, after a listing has read its rows and before
// the caller of List sees them.
type listedThenDriver struct {
	*labelDriver
	mu   sync.Mutex
	then func()
}

func (d *listedThenDriver) List(ctx context.Context, req fleet.Request, f driver.ListFilter) (fleet.Collection[fleet.Session], error) {
	col, err := d.labelDriver.List(ctx, req, f)
	d.mu.Lock()
	then := d.then
	d.then = nil
	d.mu.Unlock()
	if then != nil {
		then()
	}
	return col, err
}

// A label write reads a listing to find the session. A close that completes
// after that read is newer than the evidence, and stands.
func TestLabelWrite_ACloseDuringItsListingStands(t *testing.T) {
	d := &listedThenDriver{labelDriver: newLabelDriver()}
	svc := New("owner")
	if err := svc.RegisterLocalDriver("fake", d); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewMux(svc, Config{AllowLocalMutations: true, Principals: openerPrincipals}))
	t.Cleanup(srv.Close)
	call := func(method, path string, body any, h map[string]string) (int, []byte) {
		t.Helper()
		return labelCall(t, method, srv.URL+path, "host-token", body, h)
	}
	code, raw := call(http.MethodPost, "/v1/machines/owner/sessions",
		map[string]any{"cwd": "/work", "model": "m1"}, map[string]string{"Idempotency-Key": "late-label"})
	if code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, raw)
	}
	path := "/v1/machines/owner/sessions/" + decodeSession(t, raw).ID
	call(http.MethodGet, "/v1/sessions?scope=local", nil, nil)
	closed := func() []fleet.ClosedSession {
		t.Helper()
		_, raw := call(http.MethodGet, "/v1/sessions/closed?scope=local", nil, nil)
		var col fleet.Collection[fleet.ClosedSession]
		if err := json.Unmarshal(raw, &col); err != nil {
			t.Fatalf("closed: %s", raw)
		}
		return col.Items()
	}

	var at time.Time
	d.then = func() {
		req, _ := http.NewRequest(http.MethodDelete, srv.URL+path, nil)
		req.Header.Set("Authorization", "Bearer host-token")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Error(err)
			return
		}
		resp.Body.Close()
		if got := closed(); resp.StatusCode >= 300 || len(got) != 1 {
			t.Errorf("close: %d, closed %+v", resp.StatusCode, got)
		} else {
			at = got[0].ClosedAt
		}
	}
	call(http.MethodPost, path+"/labels", map[string]any{"labels": map[string]any{"job": "x"}}, nil)

	for _, when := range []string{"after the write", "after the next listing"} {
		got := closed()
		if len(got) != 1 || got[0].ClosedBy != fleet.ClosedByClose || !got[0].ClosedAt.Equal(at) {
			t.Errorf("%s: closed = %+v, want the close as it was recorded at %s", when, got, at)
		}
		call(http.MethodGet, "/v1/sessions?scope=local", nil, nil)
	}
}

// revivingDriver is labelDriver that can also revive one session it holds aside.
type revivingDriver struct {
	*labelDriver
	aside fleet.Session
}

func (d *revivingDriver) Revive(context.Context, fleet.Request, fleet.SessionRef, driver.ReviveSpec) (fleet.Session, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.sessions[d.aside.ID] = d.aside
	return d.aside, nil
}

// A revive answers before any listing has seen the session again, and it was
// recorded as ended: the answer still says all the record holds.
func TestRevive_AnEndedSessionAnswersWithItsFields(t *testing.T) {
	d := &revivingDriver{labelDriver: newLabelDriver()}
	svc := New("owner")
	if err := svc.RegisterLocalDriver("fake", d); err != nil {
		t.Fatal(err)
	}
	// A revive carries `env`, which takes `send` beside `create` (muster #858).
	var ps []Principal
	for _, p := range openerPrincipals {
		p.Grants = append(slices.Clone(p.Grants), GrantSend)
		ps = append(ps, p)
	}
	srv := httptest.NewServer(NewMux(svc, Config{AllowLocalMutations: true, Principals: ps}))
	t.Cleanup(srv.Close)
	call := func(method, path string, body any, h map[string]string) (int, []byte) {
		t.Helper()
		return labelCall(t, method, srv.URL+path, "host-token", body, h)
	}

	code, raw := call(http.MethodPost, "/v1/machines/owner/sessions",
		map[string]any{"cwd": "/work", "model": "m1", "effort": "high", "labels": map[string]string{"job": "x"}},
		withHeaders(map[string]string{"Idempotency-Key": "revive"},
			withHeaders(actingHeaders("u-1", "idp"), actingSession("elsewhere", "lead"))))
	if code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, raw)
	}
	made := decodeSession(t, raw)
	d.mu.Lock()
	row := d.sessions[made.ID]
	row.ModelObserved = "m1-full"
	d.sessions[made.ID], d.aside = row, row
	d.aside.ModelObserved = "" // the revive's own answer names no model
	d.mu.Unlock()
	call(http.MethodGet, "/v1/sessions?scope=local", nil, nil)
	d.vanish(made.ID)
	call(http.MethodGet, "/v1/sessions?scope=local", nil, nil)
	closed := func() []fleet.ClosedSession {
		t.Helper()
		_, raw := call(http.MethodGet, "/v1/sessions/closed?scope=local", nil, nil)
		var col fleet.Collection[fleet.ClosedSession]
		if err := json.Unmarshal(raw, &col); err != nil {
			t.Fatalf("closed: %s", raw)
		}
		return col.Items()
	}
	if got := closed(); len(got) != 1 || got[0].ClosedBy != fleet.ClosedByAbsent {
		t.Fatalf("closed before the revive = %+v, want one absent record", got)
	}

	code, raw = call(http.MethodPost, "/v1/machines/owner/sessions/"+made.ID+"/revive",
		map[string]any{"env": map[string]string{"K": "v"}}, nil)
	if code != http.StatusOK {
		t.Fatalf("revive: %d %s", code, raw)
	}
	s := decodeSession(t, raw)
	got := fmt.Sprintf("%s %s %s %s %s %v", s.Model, s.Effort, s.ModelObserved, opened(s.OpenedBy), parented(s.Parent), s.Labels)
	if want := "m1 high m1-full person u-1@idp on elsewhere/lead map[job:x]"; got != want {
		t.Errorf("revive answered %s, want %s", got, want)
	}
	if left := closed(); len(left) != 0 {
		t.Errorf("closed after the revive = %+v, want none", left)
	}
}
