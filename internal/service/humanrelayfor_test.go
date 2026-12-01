package service

import (
	"net/http"
	"net/http/httptest"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/drivers/remote"
	"github.com/futurelastic/muster/internal/drivers/stub"
)

// muster #524. A principal that serves both a signed-in person and scripts can
// name the persons whose input is the user's own turn. The decision rests on the
// acting-person claim the service HONOURED, matched against the principal's
// humanRelayFor — never on anything a caller sets.

const listedPerson = "u-1@idp-a"

// humanRelayForPrincipals: webui lists one person; scripted lists a person but
// holds no acting-person grant, so its claims are dropped and the entry can
// never match.
func humanRelayForPrincipals() []Principal {
	return []Principal{
		{Name: "webui", Token: "webui-token", Grants: []Grant{GrantSend, GrantActingPerson}, HumanRelayFor: []string{listedPerson}},
		{Name: "scripted", Token: "scripted-token", Grants: []Grant{GrantSend}, HumanRelayFor: []string{listedPerson}},
		{Name: "auditor", Token: "auditor-token", Grants: []Grant{GrantRead}},
	}
}

func humanRelayForServer(t *testing.T) (*httptest.Server, *routeDriver) {
	t.Helper()
	svc := New("owner")
	d := &routeDriver{Driver: stub.Driver{DeadlineMs: 500}}
	if err := svc.RegisterLocalDriver("stub", d); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewMux(svc, Config{AllowLocalMutations: true, Principals: humanRelayForPrincipals()}))
	t.Cleanup(srv.Close)
	return srv, d
}

func TestHumanRelayFor_ListedPersonArrivesUnlabelledAndAuditedAsHumanRelay(t *testing.T) {
	srv, d := humanRelayForServer(t)
	mustOK(t, postInput(t, srv, "webui-token", actingHeaders("u-1", "idp-a"), map[string]any{"text": "go ahead", "from": nil}))
	got := d.last(t)
	if !got.HumanRelay || got.From != nil {
		t.Fatalf("driver got humanRelay=%v from=%+v, want the user's own turn, unlabelled", got.HumanRelay, got.From)
	}
	r := recordFor(t, srv, "go ahead")
	if !r.HumanRelay || r.Person != listedPerson || r.Principal != "webui" || r.Direction != "local" {
		t.Errorf("record = %+v", r)
	}
}

func TestHumanRelayFor_EverythingElseStaysLabelled(t *testing.T) {
	srv, d := humanRelayForServer(t)
	cases := map[string]struct {
		token   string
		headers map[string]string
		person  string // what the audit records
	}{
		"a person who is not listed":                                 {"webui-token", actingHeaders("u-2", "idp-a"), "u-2@idp-a"},
		"the listed id from another idp":                             {"webui-token", actingHeaders("u-1", "idp-b"), "u-1@idp-b"},
		"no person (the install secret)":                             {"webui-token", nil, ""},
		"half a claim":                                               {"webui-token", actingHeaders("u-1", ""), ""},
		"a listed person on a principal with no acting-person grant": {"scripted-token", actingHeaders("u-1", "idp-a"), ""},
	}
	i := 0
	for name, tc := range cases {
		i++
		text := "text " + name
		resp := postInput(t, srv, tc.token, tc.headers, map[string]any{"text": text})
		mustOK(t, resp)
		got := d.last(t)
		if got.HumanRelay || got.From == nil || got.From.Agent == "" {
			t.Errorf("%s: driver got humanRelay=%v from=%+v, want a labelled send", name, got.HumanRelay, got.From)
		}
		r := recordFor(t, srv, text)
		if r.HumanRelay || r.Person != tc.person {
			t.Errorf("%s: record = %+v, want humanRelay=false person=%q", name, r, tc.person)
		}
	}
	if i != len(cases) {
		t.Fatal("unreachable")
	}
}

// Nothing the caller sends sets it: the relay assertion header on a direct call,
// or on one from a caller that is no configured peer, is ignored.
func TestHumanRelayFor_AHeaderASenderSetsIsNeverEnough(t *testing.T) {
	srv, d := humanRelayForServer(t)
	for name, h := range map[string]map[string]string{
		"person assertion, direct":          {humanRelayHeader: humanRelayPerson},
		"person assertion, claimed relay":   {onBehalfOfHeader: "webui", humanRelayHeader: humanRelayPerson},
		"grant assertion, claimed relay":    {onBehalfOfHeader: "webui", humanRelayHeader: "1"},
		"person assertion with a claim too": withHeaders(map[string]string{onBehalfOfHeader: "webui", humanRelayHeader: humanRelayPerson}, actingHeaders("u-1", "idp-a")),
	} {
		mustOK(t, postInput(t, srv, "webui-token", h, map[string]any{"text": name}))
		if got := d.last(t); got.HumanRelay {
			t.Errorf("%s: believed", name)
		}
	}
}

// relayFixture wires an entering machine whose principal lists the person to an
// owning machine reached through a peer principal with the given grants.
func relayFixture(t *testing.T, peerGrants []Grant) (entry *httptest.Server, owner *httptest.Server, od *routeDriver) {
	t.Helper()
	ownerSvc := New("owner")
	od = &routeDriver{Driver: stub.Driver{DeadlineMs: 500}}
	if err := ownerSvc.RegisterLocalDriver("stub", od); err != nil {
		t.Fatal(err)
	}
	if err := ownerSvc.RegisterPeerDriver("entrybox", &stub.Driver{}); err != nil {
		t.Fatal(err)
	}
	owner = httptest.NewServer(NewMux(ownerSvc, Config{AllowLocalMutations: true, Principals: []Principal{
		{Name: "entrybox", Token: "peer-token", Grants: peerGrants},
		{Name: "auditor", Token: "auditor-token", Grants: []Grant{GrantRead}},
	}}))
	t.Cleanup(owner.Close)

	entrySvc := New("entrybox")
	if err := entrySvc.RegisterLocalDriver("stub", &stub.Driver{}); err != nil {
		t.Fatal(err)
	}
	if err := entrySvc.RegisterPeerDriver("owner",
		remote.New("owner", owner.URL, remote.WithIdentity("peer-token"), remote.WithSelf("entrybox"))); err != nil {
		t.Fatal(err)
	}
	entry = httptest.NewServer(NewMux(entrySvc, Config{AllowLocalMutations: true, Principals: []Principal{
		{Name: "webui", Token: "webui-token", Grants: []Grant{GrantSend, GrantRelay, GrantActingPerson}, HumanRelayFor: []string{listedPerson}},
	}}))
	t.Cleanup(entry.Close)
	return entry, owner, od
}

func TestHumanRelayFor_ThroughAPeerRelay(t *testing.T) {
	entry, owner, od := relayFixture(t, []Grant{GrantSend, GrantActingPerson})

	mustOK(t, postInputTo(t, entry, "owner", "webui-token", actingHeaders("u-1", "idp-a"), map[string]any{"text": "listed"}))
	if got := od.last(t); !got.HumanRelay || got.From != nil {
		t.Errorf("listed person across a relay: humanRelay=%v from=%+v, want unlabelled", got.HumanRelay, got.From)
	}
	r := recordFor(t, owner, "listed")
	if !r.HumanRelay || r.Person != listedPerson || r.Direction != "relayed-in" || r.Principal != "webui via entrybox" {
		t.Errorf("owner's record = %+v", r)
	}

	mustOK(t, postInputTo(t, entry, "owner", "webui-token", actingHeaders("u-2", "idp-a"), map[string]any{"text": "unlisted"}))
	if got := od.last(t); got.HumanRelay || got.From == nil {
		t.Errorf("unlisted person across a relay: humanRelay=%v from=%+v, want labelled", got.HumanRelay, got.From)
	}
	if r := recordFor(t, owner, "unlisted"); r.HumanRelay || r.Person != "u-2@idp-a" {
		t.Errorf("owner's record = %+v", r)
	}

	mustOK(t, postInputTo(t, entry, "owner", "webui-token", nil, map[string]any{"text": "no person"}))
	if got := od.last(t); got.HumanRelay || got.From == nil {
		t.Errorf("no person across a relay: humanRelay=%v from=%+v, want labelled", got.HumanRelay, got.From)
	}
	if r := recordFor(t, owner, "no person"); r.HumanRelay || r.Person != "" {
		t.Errorf("owner's record = %+v", r)
	}
}

// The owner honours the person form only when the relaying peer holds
// acting-person THERE: a peer without it has every claim dropped, so the
// assertion has nothing behind it and the input is labelled.
func TestHumanRelayFor_AnUngrantedPeerCannotRelayAListedPerson(t *testing.T) {
	entry, owner, od := relayFixture(t, []Grant{GrantSend})

	mustOK(t, postInputTo(t, entry, "owner", "webui-token", actingHeaders("u-1", "idp-a"), map[string]any{"text": "listed, ungranted peer"}))
	if got := od.last(t); got.HumanRelay || got.From == nil {
		t.Fatalf("an ungranted peer relayed a listed person unlabelled: humanRelay=%v from=%+v", got.HumanRelay, got.From)
	}
	r := recordFor(t, owner, "listed, ungranted peer")
	if r.HumanRelay || r.Person != "" || r.PersonDropped == "" {
		t.Errorf("owner's record = %+v, want the claim dropped and recorded", r)
	}
}

// A peer built before #524 asserts grants only; "1" keeps meaning what it did.
func TestHumanRelayFor_TheGrantAssertionIsUnchanged(t *testing.T) {
	_, owner, od := relayFixture(t, []Grant{GrantSend})
	mustOK(t, postInput(t, owner, "peer-token", map[string]string{onBehalfOfHeader: "person", humanRelayHeader: "1"}, map[string]any{"text": "grant"}))
	if got := od.last(t); !got.HumanRelay {
		t.Error("a trusted peer's grant assertion stopped being honoured")
	}
}

func TestPrincipalRelaysPerson(t *testing.T) {
	p := Principal{HumanRelayFor: []string{listedPerson, "a@b@idp"}}
	if !p.RelaysPerson(&fleet.Person{ID: "u-1", Issuer: "idp-a"}) || !p.RelaysPerson(&fleet.Person{ID: "a@b", Issuer: "idp"}) {
		t.Error("a listed person must match, an id holding '@' included")
	}
	if p.RelaysPerson(nil) || p.RelaysPerson(&fleet.Person{ID: "u-1", Issuer: "idp-b"}) || (Principal{}).RelaysPerson(&fleet.Person{ID: "u-1", Issuer: "idp-a"}) {
		t.Error("nobody, an unlisted person and an empty list must not match")
	}
}

func TestPersonRefMalformed(t *testing.T) {
	for ref, wantBad := range map[string]bool{
		"u-1@idp-a": false, "a@b@idp": false,
		"": true, "u-1": true, "@idp": true, "u-1@": true, "u\t1@idp": true,
	} {
		if got := PersonRefMalformed(ref) != ""; got != wantBad {
			t.Errorf("PersonRefMalformed(%q) malformed=%v, want %v", ref, got, wantBad)
		}
	}
	_ = http.StatusOK
}
