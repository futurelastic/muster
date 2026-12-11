package service

import (
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/futurelastic/muster/internal/drivers/stub"
	"github.com/futurelastic/muster/internal/humanproof"
)

// muster #566. A per-machine setting retires every client-vouched path to a
// human relay: only a signed proof makes an input the user's own turn. These
// tests drive each of the four old paths through the real mux twice, once under
// the default "grant" mode (unchanged) and once under "proof-only".

type proofOnlyRig struct {
	svc *Service
	d   *routeDriver
	srv *httptest.Server
}

func newProofOnlyRig(t *testing.T, proofOnly bool, cfg Config) *proofOnlyRig {
	t.Helper()
	svc := New("owner")
	svc.SetHumanRelayProofOnly(proofOnly)
	d := &routeDriver{Driver: stub.Driver{DeadlineMs: 500}}
	if err := svc.RegisterLocalDriver("stub", d); err != nil {
		t.Fatal(err)
	}
	return &proofOnlyRig{svc: svc, d: d, srv: httptest.NewServer(NewMux(svc, cfg))}
}

func (r *proofOnlyRig) close() { r.srv.Close() }

func auditRead() Principal {
	return Principal{Name: "auditor", Token: "auditor-token", Grants: []Grant{GrantRead}}
}

func recordForToken(t *testing.T, srv *httptest.Server, token, text string) InputRecord {
	t.Helper()
	_, page := getAudit(t, srv, "owner", token, "sha256="+textSHA256(text))
	if len(page.Records) != 1 {
		t.Fatalf("records for %q = %+v", text, page.Records)
	}
	return page.Records[0]
}

// The human-relay grant no longer makes an input human under proof-only.
func TestHumanRelayProofOnly_RetiresTheGrant(t *testing.T) {
	principals := []Principal{
		{Name: "relay", Token: "relay-token", Grants: []Grant{GrantSend, GrantHumanRelay}},
		auditRead(),
	}
	grant := newProofOnlyRig(t, false, Config{AllowLocalMutations: true, Principals: principals})
	t.Cleanup(grant.close)
	mustOK(t, postInput(t, grant.srv, "relay-token", nil, map[string]any{"text": "grant still holds"}))
	if got := grant.d.last(t); !got.HumanRelay || got.From != nil {
		t.Fatalf("grant mode: driver got humanRelay=%v from=%+v, want the user's own turn", got.HumanRelay, got.From)
	}
	if r := recordFor(t, grant.srv, "grant still holds"); !r.HumanRelay || r.Via != inputViaGrant {
		t.Errorf("grant mode: record = %+v, want via %q", r, inputViaGrant)
	}

	only := newProofOnlyRig(t, true, Config{AllowLocalMutations: true, Principals: principals})
	t.Cleanup(only.close)
	mustOK(t, postInput(t, only.srv, "relay-token", nil, map[string]any{"text": "grant retired"}))
	if got := only.d.last(t); got.HumanRelay || got.From == nil {
		t.Fatalf("proof-only: driver got humanRelay=%v from=%+v, want labelled", got.HumanRelay, got.From)
	}
	if r := recordFor(t, only.srv, "grant retired"); r.HumanRelay || r.Via != "" {
		t.Errorf("proof-only: record = %+v, want no human-relay fact", r)
	}
}

// A principal's humanRelayFor no longer vouches for a listed person either.
func TestHumanRelayProofOnly_RetiresHumanRelayFor(t *testing.T) {
	principals := []Principal{
		{Name: "webui", Token: "webui-token", Grants: []Grant{GrantSend, GrantActingPerson}, HumanRelayFor: []string{"u-1@idp-a"}},
		auditRead(),
	}
	headers := actingHeaders("u-1", "idp-a")

	grant := newProofOnlyRig(t, false, Config{AllowLocalMutations: true, Principals: principals})
	t.Cleanup(grant.close)
	mustOK(t, postInput(t, grant.srv, "webui-token", headers, map[string]any{"text": "listed still holds"}))
	if got := grant.d.last(t); !got.HumanRelay || got.From != nil {
		t.Fatalf("grant mode: driver got humanRelay=%v from=%+v, want the listed person's own turn", got.HumanRelay, got.From)
	}
	if r := recordFor(t, grant.srv, "listed still holds"); !r.HumanRelay || r.Via != inputViaList {
		t.Errorf("grant mode: record = %+v, want via %q", r, inputViaList)
	}

	only := newProofOnlyRig(t, true, Config{AllowLocalMutations: true, Principals: principals})
	t.Cleanup(only.close)
	mustOK(t, postInput(t, only.srv, "webui-token", headers, map[string]any{"text": "listed retired"}))
	if got := only.d.last(t); got.HumanRelay || got.From == nil {
		t.Fatalf("proof-only: driver got humanRelay=%v from=%+v, want labelled", got.HumanRelay, got.From)
	}
	if r := recordFor(t, only.srv, "listed retired"); r.HumanRelay || r.Via != "" {
		t.Errorf("proof-only: record = %+v, want no human-relay fact", r)
	}
}

// A trusted peer's Fleet-Human-Relay assertion no longer vouches for a person.
func TestHumanRelayProofOnly_RetiresAPeerAssertion(t *testing.T) {
	principals := []Principal{
		{Name: "entrybox", Token: "peer-token", Grants: []Grant{GrantSend}},
		auditRead(),
	}
	headers := map[string]string{onBehalfOfHeader: "human-relay", humanRelayHeader: "1"}
	body := map[string]any{"text": "asserted", "route": "terminal"}

	grant := newProofOnlyRig(t, false, Config{AllowLocalMutations: true, Principals: principals})
	t.Cleanup(grant.close)
	if err := grant.svc.RegisterPeerDriver("entrybox", &stub.Driver{}); err != nil {
		t.Fatal(err)
	}
	mustOK(t, postInput(t, grant.srv, "peer-token", headers, body))
	if got := grant.d.last(t); !got.HumanRelay {
		t.Fatalf("grant mode: driver got %+v, want a human relay", got)
	}
	if r := recordFor(t, grant.srv, "asserted"); !r.HumanRelay || r.Via != inputViaPeer {
		t.Errorf("grant mode: record = %+v, want via %q", r, inputViaPeer)
	}

	only := newProofOnlyRig(t, true, Config{AllowLocalMutations: true, Principals: principals})
	t.Cleanup(only.close)
	if err := only.svc.RegisterPeerDriver("entrybox", &stub.Driver{}); err != nil {
		t.Fatal(err)
	}
	mustOK(t, postInput(t, only.srv, "peer-token", headers, body))
	if got := only.d.last(t); got.HumanRelay || got.From == nil {
		t.Fatalf("proof-only: driver got humanRelay=%v from=%+v, want labelled", got.HumanRelay, got.From)
	}
	if r := recordFor(t, only.srv, "asserted"); r.HumanRelay || r.Via != "" {
		t.Errorf("proof-only: record = %+v, want no human-relay fact", r)
	}
}

// A peer's "person" form is a stronger assertion than "1": the owner also
// requires the acting-person claim to be honoured. When the owner forwards the
// call again it must keep that form, so byPerson survives even though the audit
// says the path was a peer (#566).
func TestHumanRelayPeerPersonFormKeepsItsRefinement(t *testing.T) {
	principals := []Principal{
		{Name: "entrybox", Token: "peer-token", Grants: []Grant{GrantSend, GrantActingPerson}},
		auditRead(),
	}
	headers := withHeaders(
		map[string]string{onBehalfOfHeader: "webui", humanRelayHeader: humanRelayPerson},
		actingHeaders("u-1", "idp-a"),
	)
	rig := newProofOnlyRig(t, false, Config{AllowLocalMutations: true, Principals: principals})
	t.Cleanup(rig.close)
	if err := rig.svc.RegisterPeerDriver("entrybox", &stub.Driver{}); err != nil {
		t.Fatal(err)
	}
	mustOK(t, postInput(t, rig.srv, "peer-token", headers, map[string]any{"text": "person form"}))
	got := rig.d.last(t)
	if !got.HumanRelay || !got.HumanRelayPerson {
		t.Fatalf("driver got humanRelay=%v humanRelayPerson=%v, want the peer's person form kept", got.HumanRelay, got.HumanRelayPerson)
	}
	if r := recordFor(t, rig.srv, "person form"); r.Via != inputViaPeer || r.Person != "u-1@idp-a" {
		t.Errorf("record = %+v, want via %q and the honoured person", r, inputViaPeer)
	}
}

// On a machine with no principal table the shared token can assert the relay
// headers today; proof-only retires that too.
func TestHumanRelayProofOnly_RetiresTheSharedTokenRelay(t *testing.T) {
	headers := map[string]string{onBehalfOfHeader: "someone", humanRelayHeader: "1"}

	grant := newProofOnlyRig(t, false, Config{Token: "shared", AllowLocalMutations: true})
	t.Cleanup(grant.close)
	mustOK(t, postInputTo(t, grant.srv, "owner", "shared", headers, map[string]any{"text": "shared holds", "submit": true}))
	if got := grant.d.last(t); !got.HumanRelay {
		t.Fatalf("grant mode: driver got %+v, want the shared token's relay honoured", got)
	}
	if r := recordForToken(t, grant.srv, "shared", "shared holds"); !r.HumanRelay || r.Via != inputViaPeer {
		t.Errorf("grant mode: record = %+v, want via %q", r, inputViaPeer)
	}

	only := newProofOnlyRig(t, true, Config{Token: "shared", AllowLocalMutations: true})
	t.Cleanup(only.close)
	mustOK(t, postInputTo(t, only.srv, "owner", "shared", headers, map[string]any{"text": "shared retired", "submit": true}))
	if got := only.d.last(t); got.HumanRelay {
		t.Fatalf("proof-only: driver got %+v, want a labelled input", got)
	}
	if r := recordForToken(t, only.srv, "shared", "shared retired"); r.HumanRelay || r.Via != "" {
		t.Errorf("proof-only: record = %+v, want no human-relay fact", r)
	}
}

// proof-only retires the human-relay paths, not the remote-control grant: /rc
// and /remote-control through input still work, with no human-relay fact.
func TestHumanRelayProofOnly_RemoteControlStillUnlocks(t *testing.T) {
	principals := []Principal{
		{Name: "toggler", Token: "send-rc", Grants: []Grant{GrantSend, GrantRemoteControl}},
		auditRead(),
	}
	rig := newProofOnlyRig(t, true, Config{AllowLocalMutations: true, Principals: principals})
	t.Cleanup(rig.close)
	mustOK(t, postInput(t, rig.srv, "send-rc", nil, map[string]any{"text": "/rc", "submit": true}))
	if got := rig.d.last(t); !got.RemoteControl || got.HumanRelay {
		t.Fatalf("driver got remoteControl=%v humanRelay=%v, want the remote-control grant and no human relay", got.RemoteControl, got.HumanRelay)
	}
}

// Under proof-only a valid proof is the one path left, and a grant with a bad
// proof is labelled: the grant no longer rescues it.
func TestHumanRelayProofOnly_AValidProofIsTheOnlyPath(t *testing.T) {
	iss := newProofIssuer(t)
	keys := filepath.Join(t.TempDir(), "keys.json")
	iss.keyList(t, keys)
	svc := New("owner")
	svc.SetHumanProof(humanproof.NewVerifier([]string{keys}))
	svc.SetHumanRelayProofOnly(true)
	d := &routeDriver{Driver: stub.Driver{DeadlineMs: 500}}
	if err := svc.RegisterLocalDriver("stub", d); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewMux(svc, Config{AllowLocalMutations: true, Principals: []Principal{
		{Name: "relay", Token: "relay-token", Grants: []Grant{GrantSend, GrantHumanRelay}},
		auditRead(),
	}}))
	t.Cleanup(srv.Close)

	text := "proved"
	mustOK(t, postInput(t, srv, "relay-token", proofHeader(iss.mint(t, proofFor{aud: "owner", target: "s1", text: text, id: "po-1"})), map[string]any{"text": text}))
	if got := d.last(t); !got.HumanRelay || got.From != nil {
		t.Fatalf("driver got humanRelay=%v from=%+v, want the user's own turn", got.HumanRelay, got.From)
	}
	if r := recordFor(t, srv, text); !r.HumanRelay || r.Via != inputViaProof || r.Person != "boss" {
		t.Errorf("record = %+v, want via %q", r, inputViaProof)
	}

	// The grant holder with a proof that does not verify is labelled, not
	// rescued by the grant it still holds.
	mustOK(t, postInput(t, srv, "relay-token", proofHeader("garbage"), map[string]any{"text": "unproved"}))
	if got := d.last(t); got.HumanRelay || got.From == nil {
		t.Fatalf("a bad proof kept the grant's human relay alive: %+v", got)
	}
	if r := recordFor(t, srv, "unproved"); r.HumanRelay || r.Via != "" || r.ProofRefused != humanproof.CodeMalformed {
		t.Errorf("record = %+v", r)
	}
}
