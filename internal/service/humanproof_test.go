package service

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/futurelastic/muster/internal/drivers/remote"
	"github.com/futurelastic/muster/internal/drivers/stub"
	"github.com/futurelastic/muster/internal/humanproof"
)

// muster #565. A signed human proof, not the client's grant, makes an input the
// user's own turn. These tests mint proofs the way the issuer does (the claims
// and signing are the contract's) and drive them through the real mux, locally
// and across a peer relay.

var spkiHead = []byte{0x30, 0x2a, 0x30, 0x05, 0x06, 0x03, 0x2b, 0x65, 0x70, 0x03, 0x21, 0x00}

type proofIssuer struct {
	priv ed25519.PrivateKey
	fp   string
}

func newProofIssuer(t *testing.T) *proofIssuer {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return &proofIssuer{priv: priv, fp: humanproof.Fingerprint(pub)}
}

func (i *proofIssuer) keyList(t *testing.T, path string) {
	t.Helper()
	pub := i.priv.Public().(ed25519.PublicKey)
	der := append(append([]byte(nil), spkiHead...), pub...)
	raw, _ := json.Marshal(map[string]any{"v": 1, "keys": []map[string]string{{
		"fingerprint": i.fp, "alg": "ed25519", "publicKey": base64.RawURLEncoding.EncodeToString(der)}}})
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

type proofFor struct {
	aud, target, verb, text, id string
	iat, exp                    time.Time
}

func (i *proofIssuer) mint(t *testing.T, p proofFor) string {
	t.Helper()
	if p.verb == "" {
		p.verb = "input"
	}
	if p.iat.IsZero() {
		p.iat = time.Now()
		p.exp = p.iat.Add(30 * time.Second)
	}
	claims, _ := json.Marshal(map[string]any{
		"v": 1, "typ": "human-proof", "iss": i.fp, "person": "boss", "app": "viewer", "sid": "ses_1",
		"aud": p.aud, "target": p.target, "verb": p.verb, "bodyHash": humanproof.BodyHash(p.text),
		"iat": p.iat.UnixMilli(), "exp": p.exp.UnixMilli(), "id": p.id,
	})
	head := base64.RawURLEncoding.EncodeToString(claims)
	return head + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(i.priv, []byte(head)))
}

func proofHeader(v string) map[string]string { return map[string]string{humanProofHeader: v} }

func proofServer(t *testing.T, iss *proofIssuer) (*httptest.Server, *routeDriver) {
	t.Helper()
	keys := filepath.Join(t.TempDir(), "keys.json")
	iss.keyList(t, keys)
	svc := New("owner")
	svc.SetHumanProof(humanproof.NewVerifier([]string{keys}))
	d := &routeDriver{Driver: stub.Driver{DeadlineMs: 500}}
	if err := svc.RegisterLocalDriver("stub", d); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewMux(svc, Config{AllowLocalMutations: true, Principals: []Principal{
		{Name: "viewer", Token: "viewer-token", Grants: []Grant{GrantSend}},
		{Name: "auditor", Token: "auditor-token", Grants: []Grant{GrantRead}},
	}}))
	t.Cleanup(srv.Close)
	return srv, d
}

func TestHumanProof_AValidProofIsTheUsersOwnTurn(t *testing.T) {
	iss := newProofIssuer(t)
	srv, d := proofServer(t, iss)
	text := "continue with the next step"
	mustOK(t, postInput(t, srv, "viewer-token", proofHeader(iss.mint(t, proofFor{aud: "owner", target: "s1", text: text, id: "hp-1"})), map[string]any{"text": text}))
	if got := d.last(t); !got.HumanRelay || got.From != nil {
		t.Fatalf("driver got humanRelay=%v from=%+v, want the user's own turn, unlabelled", got.HumanRelay, got.From)
	}
	r := recordFor(t, srv, text)
	if !r.HumanRelay || r.Via != "proof" || r.Person != "boss" || r.Issuer != iss.fp || r.ProofRefused != "" {
		t.Errorf("record = %+v", r)
	}
}

// Slash commands are a person's: a /rc through input needs a valid proof just as
// it needs a human-relay grant.
func TestHumanProof_ASlashCommandIsAllowedOnlyWithAProof(t *testing.T) {
	iss := newProofIssuer(t)
	srv, d := proofServer(t, iss)
	text := "/rc"
	mustOK(t, postInput(t, srv, "viewer-token", proofHeader(iss.mint(t, proofFor{aud: "owner", target: "s1", text: text, id: "hp-rc"})), map[string]any{"text": text}))
	if got := d.last(t); !got.HumanRelay {
		t.Fatal("a valid proof did not make the slash command a person's")
	}
	mustOK(t, postInput(t, srv, "viewer-token", nil, map[string]any{"text": "/remote-control"}))
	if got := d.last(t); got.HumanRelay {
		t.Fatal("no proof, no grant: believed")
	}
}

// Every way a proof can be wrong still delivers the input, labelled, and records
// the code. Nothing is dropped and the caller is never told which check failed.
func TestHumanProof_AnythingWrongIsDeliveredLabelledWithTheCodeRecorded(t *testing.T) {
	iss := newProofIssuer(t)
	other := newProofIssuer(t)
	now := time.Now()
	cases := []struct {
		name  string
		proof func(text string) string
		code  string
	}{
		{"another session", func(x string) string { return iss.mint(t, proofFor{aud: "owner", target: "s2", text: x, id: "a1"}) }, humanproof.CodeTargetMismatch},
		{"another machine", func(x string) string { return iss.mint(t, proofFor{aud: "elsewhere", target: "s1", text: x, id: "a2"}) }, humanproof.CodeAudienceMismatch},
		{"another text", func(x string) string {
			return iss.mint(t, proofFor{aud: "owner", target: "s1", text: x + "!", id: "a3"})
		}, humanproof.CodeBodyMismatch},
		{"another verb", func(x string) string {
			return iss.mint(t, proofFor{aud: "owner", target: "s1", verb: "interrupt", text: x, id: "a4"})
		}, humanproof.CodeVerbMismatch},
		{"expired", func(x string) string {
			return iss.mint(t, proofFor{aud: "owner", target: "s1", text: x, id: "a5", iat: now.Add(-3 * time.Minute), exp: now.Add(-2 * time.Minute)})
		}, humanproof.CodeExpired},
		{"an unlisted key", func(x string) string { return other.mint(t, proofFor{aud: "owner", target: "s1", text: x, id: "a6"}) }, humanproof.CodeIssuerUnknown},
		{"not a proof", func(string) string { return "not-a-proof" }, humanproof.CodeMalformed},
	}
	srv, d := proofServer(t, iss)
	for _, tc := range cases {
		text := "text " + tc.name
		mustOK(t, postInput(t, srv, "viewer-token", proofHeader(tc.proof(text)), map[string]any{"text": text}))
		if got := d.last(t); got.HumanRelay || got.From == nil {
			t.Errorf("%s: humanRelay=%v from=%+v, want labelled", tc.name, got.HumanRelay, got.From)
		}
		if r := recordFor(t, srv, text); r.HumanRelay || r.Via != "" || r.ProofRefused != tc.code {
			t.Errorf("%s: record = %+v, want proofRefused %s", tc.name, r, tc.code)
		}
	}
}

func TestHumanProof_AReplayedProofIsRefused(t *testing.T) {
	iss := newProofIssuer(t)
	srv, d := proofServer(t, iss)
	text := "once"
	proof := iss.mint(t, proofFor{aud: "owner", target: "s1", text: text, id: "hp-once"})
	mustOK(t, postInput(t, srv, "viewer-token", proofHeader(proof), map[string]any{"text": text}))
	if !d.last(t).HumanRelay {
		t.Fatal("the first use was refused")
	}
	mustOK(t, postInput(t, srv, "viewer-token", proofHeader(proof), map[string]any{"text": text}))
	if got := d.last(t); got.HumanRelay || got.From == nil {
		t.Fatal("a proof was accepted twice")
	}
	_, page := getAudit(t, srv, "owner", "auditor-token", "sha256="+textSHA256(text))
	if len(page.Records) != 2 || page.Records[1].ProofRefused != humanproof.CodeReplayed && page.Records[0].ProofRefused != humanproof.CodeReplayed {
		t.Errorf("records = %+v, want one replayed", page.Records)
	}
}

// With no trusted key list a proof verifies nothing, whoever signed it.
func TestHumanProof_NoTrustListMeansNoProof(t *testing.T) {
	iss := newProofIssuer(t)
	svc := New("owner")
	d := &routeDriver{Driver: stub.Driver{DeadlineMs: 500}}
	if err := svc.RegisterLocalDriver("stub", d); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewMux(svc, Config{AllowLocalMutations: true, Principals: []Principal{
		{Name: "viewer", Token: "viewer-token", Grants: []Grant{GrantSend}}, {Name: "auditor", Token: "auditor-token", Grants: []Grant{GrantRead}}}}))
	t.Cleanup(srv.Close)
	mustOK(t, postInput(t, srv, "viewer-token", proofHeader(iss.mint(t, proofFor{aud: "owner", target: "s1", text: "x", id: "n1"})), map[string]any{"text": "x"}))
	if got := d.last(t); got.HumanRelay {
		t.Fatal("a proof verified with nothing trusted")
	}
	if r := recordFor(t, srv, "x"); r.ProofRefused != codeProofOff {
		t.Errorf("record = %+v", r)
	}
}

// A proof never widens or narrows a grant: a principal that already holds
// human-relay is still a human relay when its proof is wrong.
func TestHumanProof_NeverNarrowsAGrant(t *testing.T) {
	iss := newProofIssuer(t)
	keys := filepath.Join(t.TempDir(), "keys.json")
	iss.keyList(t, keys)
	svc := New("owner")
	svc.SetHumanProof(humanproof.NewVerifier([]string{keys}))
	d := &routeDriver{Driver: stub.Driver{DeadlineMs: 500}}
	if err := svc.RegisterLocalDriver("stub", d); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewMux(svc, Config{AllowLocalMutations: true, Principals: []Principal{
		{Name: "relay", Token: "relay-token", Grants: []Grant{GrantSend, GrantHumanRelay}}, {Name: "auditor", Token: "auditor-token", Grants: []Grant{GrantRead}}}}))
	t.Cleanup(srv.Close)
	mustOK(t, postInput(t, srv, "relay-token", proofHeader("garbage"), map[string]any{"text": "g"}))
	if got := d.last(t); !got.HumanRelay {
		t.Fatal("a bad proof narrowed a grant")
	}
	if r := recordFor(t, srv, "g"); !r.HumanRelay || r.Via != inputViaGrant || r.ProofRefused != humanproof.CodeMalformed {
		t.Errorf("record = %+v", r)
	}
}

// Across a peer relay the entering machine forwards the proof untouched and the
// owning machine checks it itself, with its own id as the audience.
func TestHumanProof_VerifiedOnTheOwningMachineAfterARelay(t *testing.T) {
	iss := newProofIssuer(t)
	keys := filepath.Join(t.TempDir(), "keys.json")
	iss.keyList(t, keys)

	ownerSvc := New("owner")
	ownerSvc.SetHumanProof(humanproof.NewVerifier([]string{keys}))
	od := &routeDriver{Driver: stub.Driver{DeadlineMs: 500}}
	if err := ownerSvc.RegisterLocalDriver("stub", od); err != nil {
		t.Fatal(err)
	}
	if err := ownerSvc.RegisterPeerDriver("entrybox", &stub.Driver{}); err != nil {
		t.Fatal(err)
	}
	owner := httptest.NewServer(NewMux(ownerSvc, Config{AllowLocalMutations: true, Principals: []Principal{
		{Name: "entrybox", Token: "peer-token", Grants: []Grant{GrantSend}},
		{Name: "auditor", Token: "auditor-token", Grants: []Grant{GrantRead}},
	}}))
	t.Cleanup(owner.Close)

	// The entering machine trusts no key list: it cannot judge a proof meant for
	// another machine, and need not.
	entrySvc := New("entrybox")
	if err := entrySvc.RegisterLocalDriver("stub", &stub.Driver{}); err != nil {
		t.Fatal(err)
	}
	if err := entrySvc.RegisterPeerDriver("owner",
		remote.New("owner", owner.URL, remote.WithIdentity("peer-token"), remote.WithSelf("entrybox"))); err != nil {
		t.Fatal(err)
	}
	entry := httptest.NewServer(NewMux(entrySvc, Config{AllowLocalMutations: true, Principals: []Principal{
		{Name: "viewer", Token: "viewer-token", Grants: []Grant{GrantSend, GrantRelay}},
	}}))
	t.Cleanup(entry.Close)

	text := "across the wire"
	mustOK(t, postInputTo(t, entry, "owner", "viewer-token", proofHeader(iss.mint(t, proofFor{aud: "owner", target: "s1", text: text, id: "r1"})), map[string]any{"text": text}))
	if got := od.last(t); !got.HumanRelay || got.From != nil {
		t.Fatalf("owner got humanRelay=%v from=%+v, want the user's own turn, unlabelled", got.HumanRelay, got.From)
	}
	if r := recordFor(t, owner, text); !r.HumanRelay || r.Via != "proof" || r.Person != "boss" || r.Direction != "relayed-in" {
		t.Errorf("owner's record = %+v", r)
	}

	// A proof made for the entering machine's id is not this owner's: refused
	// there, and the input arrives labelled with the relayed sender.
	text = "wrong audience"
	mustOK(t, postInputTo(t, entry, "owner", "viewer-token", proofHeader(iss.mint(t, proofFor{aud: "entrybox", target: "s1", text: text, id: "r2"})), map[string]any{"text": text}))
	if got := od.last(t); got.HumanRelay || got.From == nil || got.From.Agent == "" {
		t.Fatalf("owner got humanRelay=%v from=%+v, want labelled", got.HumanRelay, got.From)
	}
	if r := recordFor(t, owner, text); r.HumanRelay || r.ProofRefused != humanproof.CodeAudienceMismatch {
		t.Errorf("owner's record = %+v", r)
	}

	// No proof at all: as before.
	mustOK(t, postInputTo(t, entry, "owner", "viewer-token", nil, map[string]any{"text": "plain"}))
	if got := od.last(t); got.HumanRelay || got.From == nil {
		t.Fatal("an input with no proof arrived as a person's")
	}
}
