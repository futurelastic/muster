package service

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/drivers/remote"
	"github.com/futurelastic/muster/internal/sessioncred"
	"github.com/futurelastic/muster/internal/state"
)

// muster #637 (per-session credentials), the peer half: a session on this
// machine reaches a session on a peer, and the peer records the session as the
// actor. The peer's own refusal reaches the caller, and a session is never
// forwarded to a peer that has no identity to forward it under.

// recordedRequest is one request a peer received, flattened to what a test cares
// about: what it carried and what it said.
type recordedRequest struct {
	method, path, auth, onBehalf, body string
}

// requestLog wraps a peer's server and remembers every request it received, so a
// test can prove a secret never travelled and a dial never happened.
type requestLog struct {
	mu   sync.Mutex
	seen []recordedRequest
}

func (l *requestLog) record(r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(body))
	rr := recordedRequest{
		method:   r.Method,
		path:     r.URL.Path,
		auth:     r.Header.Get("Authorization"),
		onBehalf: r.Header.Get(onBehalfOfHeader),
		body:     string(body),
	}
	l.mu.Lock()
	l.seen = append(l.seen, rr)
	l.mu.Unlock()
}

func (l *requestLog) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.seen)
}

func (l *requestLog) first() recordedRequest {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.seen) == 0 {
		return recordedRequest{}
	}
	return l.seen[0]
}

// since returns the requests recorded after the first n, so a test can look at
// only what one call sent.
func (l *requestLog) since(n int) []recordedRequest {
	l.mu.Lock()
	defer l.mu.Unlock()
	if n > len(l.seen) {
		return nil
	}
	out := make([]recordedRequest, len(l.seen)-n)
	copy(out, l.seen[n:])
	return out
}

func (l *requestLog) carries(secret string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, rr := range l.seen {
		if strings.Contains(rr.auth, secret) || strings.Contains(rr.onBehalf, secret) ||
			strings.Contains(rr.body, secret) || strings.Contains(rr.path, secret) {
			return true
		}
	}
	return false
}

// swapMux is a stable handler whose target can be replaced, so a machine can
// restart behind a URL that does not change (muster #871's peer restart).
type swapMux struct {
	mu sync.Mutex
	h  http.Handler
}

func (s *swapMux) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	h := s.h
	s.mu.Unlock()
	h.ServeHTTP(w, r)
}

func (s *swapMux) set(h http.Handler) {
	s.mu.Lock()
	s.h = h
	s.mu.Unlock()
}

// peerRig is two machines: "one" holds the session and relays, "two" owns the
// session the message is meant for and records everything it is sent.
type peerRig struct {
	oneSrv, twoSrv *httptest.Server
	store          *sessioncred.Store
	log            *requestLog

	// "two" is restartable: its state directory survives, its driver is
	// re-seeded under the present id, and its server URL stays put behind a
	// swapMux so "one"'s peer driver keeps dialing it.
	twoDir     string
	twoStarted time.Time
	twoGrants  []Grant
	twoSvc     *Service
	twoMux     *swapMux
}

// newPeerRig builds the two machines. twoGrants is what "two" allows "one";
// peerOpts configures "one"'s driver to "two" (omit them for a peer with no
// identity at all).
func newPeerRig(t *testing.T, twoGrants []Grant, peerOpts ...remote.Option) *peerRig {
	t.Helper()

	log := &requestLog{}
	r := &peerRig{
		log:        log,
		twoDir:     t.TempDir(),
		twoStarted: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		twoGrants:  twoGrants,
		twoMux:     &swapMux{},
	}

	// The peer's own session, seeded directly: it is not what is under test.
	r.startTwo(t, "s9")

	twoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		log.record(req)
		r.twoMux.ServeHTTP(w, req)
	}))
	r.twoSrv = twoSrv
	t.Cleanup(twoSrv.Close)

	// This machine: it holds the session and relays under its own identity.
	oneSvc := New("one")
	store := credStoreFor(t, t.TempDir())
	oneSvc.SetSessionCredentials(store)
	if err := oneSvc.RegisterLocalDriver("fake", newLabelDriver()); err != nil {
		t.Fatal(err)
	}
	opts := append([]remote.Option{remote.WithSelf("one")}, peerOpts...)
	if err := oneSvc.RegisterPeerDriver("two", remote.New("two", twoSrv.URL, opts...)); err != nil {
		t.Fatal(err)
	}
	oneMux := buildMux(oneSvc, Config{Token: testToken, AllowLocalMutations: true, AllowPeerRelay: true})
	oneSrv := httptest.NewServer(oneMux)
	t.Cleanup(oneSrv.Close)

	r.oneSrv, r.store = oneSrv, store
	return r
}

// startTwo (re)builds the owning machine "two" over its state directory, seeding
// the session under presentID. It is how a restart is made: the history survives
// in the directory, the driver is re-seeded as a runtime would be re-observed.
func (r *peerRig) startTwo(t *testing.T, presentID string) {
	t.Helper()
	st, err := state.Open(r.twoDir)
	if err != nil {
		t.Fatal(err)
	}
	drv := &fromCapturingDriver{labelDriver: newLabelDriver()}
	started := r.twoStarted
	drv.sessions[presentID] = fleet.Session{
		SessionRef: fleet.SessionRef{Machine: "two", ID: presentID},
		StartedAt:  &started,
		State:      fleet.ObservedState(fleet.StatusIdle, "peer fixture", nil),
	}
	svc, err := NewWithState("two", st)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.RegisterLocalDriver("fake", drv); err != nil {
		t.Fatal(err)
	}
	mux := buildMux(svc, Config{Principals: []Principal{
		{Name: "one", Token: "one-token", Grants: r.twoGrants},
	}})
	r.twoSvc = svc
	r.twoMux.set(mux)
}

// restartTwo stops "two" and brings it back on the same directory, re-seeding
// its session under the name it now holds.
func (r *peerRig) restartTwo(t *testing.T, presentID string) {
	t.Helper()
	if err := r.twoSvc.Close(); err != nil {
		t.Fatal(err)
	}
	r.startTwo(t, presentID)
}

// createAndMint creates a session on "one" and mints the credential a driver
// would have minted for it.
func (r *peerRig) createAndMint(t *testing.T) (fleet.Session, string) {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"cwd": "/work"})
	req, err := http.NewRequest(http.MethodPost, r.oneSrv.URL+"/v1/machines/one/sessions", bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+testToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "peer-session-637")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create on one = %d %s", resp.StatusCode, body)
	}
	sess := decodeSession(t, body)
	p, err := r.store.Mint("fake")
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Bind(sess.ID); err != nil {
		t.Fatal(err)
	}
	p.Keep()
	return sess, readTokenFile(t, p.Path())
}

// Done-when (1), on a peer: the owning machine records the session as the actor
// and the relaying machine as the voucher, and sees only the relaying peer's
// assertion — never the raw session token.
func TestSessionCredential_PeerSendIsAuditedAsTheSession(t *testing.T) {
	logs := captureLog(t)
	r := newPeerRig(t, []Grant{GrantSend}, remote.WithIdentity("one-token"))
	sess, token := r.createAndMint(t)

	code, raw := labelCall(t, http.MethodPost,
		r.oneSrv.URL+"/v1/machines/two/sessions/s9/input", token,
		map[string]any{"text": "work for a peer's session"}, nil)
	if code != http.StatusOK {
		t.Fatalf("relayed send = %d %s", code, raw)
	}

	want := `audit: actor="session:one/` + sess.ID + ` via one" verb=send`
	if got := logs.String(); !strings.Contains(got, want) {
		t.Fatalf("the owning machine did not record the session as the relayed actor:\nwant substring %q\ngot:\n%s", want, got)
	}
	if got := r.log.first().onBehalf; got != "session:one/"+sess.ID {
		t.Fatalf("the peer was told on-behalf-of %q, want the session %q", got, "session:one/"+sess.ID)
	}
	if r.log.carries(token) {
		t.Fatal("the raw session token was forwarded to the peer")
	}
}

// A peer that does not grant the relaying machine the send verb refuses, and
// its refusal reaches the session as a 401.
func TestSessionCredential_PeerWithoutThisMachinesSendGrantRefuses(t *testing.T) {
	r := newPeerRig(t, []Grant{GrantRead}, remote.WithIdentity("one-token"))
	_, token := r.createAndMint(t)

	code, raw := labelCall(t, http.MethodPost,
		r.oneSrv.URL+"/v1/machines/two/sessions/s9/input", token,
		map[string]any{"text": "work for a peer's session"}, nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("a peer without the send grant answered %d %s, want 401", code, raw)
	}
	if r.log.carries(token) {
		t.Fatal("the raw session token was forwarded to the peer")
	}
}

// A relayed request carries the relaying machine's own identity, never a
// forwarded session token. A peer driver with no identity cannot build one, so
// the call is refused before it dials — and the peer receives nothing at all.
func TestSessionCredential_NeverForwardedToAPeerWithNoIdentity(t *testing.T) {
	r := newPeerRig(t, []Grant{GrantSend}) // no remote.WithIdentity
	_, token := r.createAndMint(t)

	code, raw := labelCall(t, http.MethodPost,
		r.oneSrv.URL+"/v1/machines/two/sessions/s9/input", token,
		map[string]any{"text": "work for a peer's session"}, nil)
	if code == http.StatusOK {
		t.Fatalf("a send through a peer with no identity succeeded: %d %s", code, raw)
	}
	if got := r.log.count(); got != 0 {
		t.Fatalf("a peer with no identity was still dialed: %d request(s)", got)
	}
}
