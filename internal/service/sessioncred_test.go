package service

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/drivers/stub"
	"github.com/futurelastic/muster/internal/sessioncred"
	"github.com/futurelastic/muster/internal/state"
	"github.com/futurelastic/muster/internal/telemetry"
)

// muster #637 (per-session credentials), exercised through the HTTP surface the
// four Done-when lines name. The mints a driver would perform at Create are
// performed here directly against the same store the service holds, so the test
// is about what the SERVICE does with a credential (audit, refusal, end of life,
// restart) and nothing about tmux or opencode.

// credStoreFor opens a session-credential store over dir, the way the binary
// does at start (cmd/muster/main.go).
func credStoreFor(t *testing.T, dir string) *sessioncred.Store {
	t.Helper()
	st, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	store, err := sessioncred.Open(st)
	if err != nil {
		t.Fatal(err)
	}
	return store
}

// sessionCredRig is a driver fixture with per-session credentials switched on:
// the service a real machine runs, plus the store its drivers would mint into.
// It builds through buildMux so a test can read the route table the mux holds.
func sessionCredRig(t *testing.T, d driver.Driver) (*Service, *httptest.Server, *sessioncred.Store, *timedMux) {
	t.Helper()
	store := credStoreFor(t, t.TempDir())
	svc := New("test-machine")
	svc.SetSessionCredentials(store)
	if err := svc.RegisterLocalDriver("fake", d); err != nil {
		t.Fatal(err)
	}
	m := buildMux(svc, tokenCfg())
	srv := httptest.NewServer(m)
	t.Cleanup(srv.Close)
	return svc, srv, store, m
}

// sessionCredServer is sessionCredRig without the mux, for tests that only need
// the HTTP surface (the mux's route table is NewMux's, not a fixture's).
func sessionCredServer(t *testing.T, d driver.Driver) (*Service, *httptest.Server, *sessioncred.Store) {
	svc, srv, store, _ := sessionCredRig(t, d)
	return svc, srv, store
}

// mintBare mints a credential straight against the store for id, the way a driver
// would at Create, and returns the bearer token. It does not touch the service, so
// it works for a session the fixture never created.
func mintBare(t *testing.T, store *sessioncred.Store, id string) string {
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

// createSessionWithRuntime creates one session over HTTP and reports it with the
// runtime the machine served the create under (the Fleet-Runtime header every
// resolution sets).
func createSessionWithRuntime(t *testing.T, srv *httptest.Server) (fleet.Session, fleet.RuntimeId) {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"cwd": "/work"})
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/machines/test-machine/sessions", bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+testToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "sessioncred-create")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create = %d %s", resp.StatusCode, body)
	}
	return decodeSession(t, body), fleet.RuntimeId(resp.Header.Get("Fleet-Runtime"))
}

func readTokenFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading token file %s: %v", path, err)
	}
	return string(raw)
}

// mintForSession creates a session and mints the credential a driver would have
// minted for it, returning the session, the runtime and the bearer token.
func mintForSession(t *testing.T, srv *httptest.Server, store *sessioncred.Store) (fleet.Session, fleet.RuntimeId, string) {
	t.Helper()
	sess, rt := createSessionWithRuntime(t, srv)
	p, err := store.Mint(rt)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Bind(sess.ID); err != nil {
		t.Fatal(err)
	}
	p.Keep()
	return sess, rt, readTokenFile(t, p.Path())
}

func decodeEnvelope(t *testing.T, raw []byte) fleet.ErrorEnvelope {
	t.Helper()
	var env fleet.ErrorEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("decoding error envelope %s: %v", raw, err)
	}
	return env
}

// recordingPeerDriver is a peer driver that remembers the caller it was told
// about — what the remote driver forwards as Fleet-On-Behalf-Of.
type recordingPeerDriver struct {
	stub.Driver
	mu     sync.Mutex
	caller fleet.Caller
}

func (d *recordingPeerDriver) Send(_ context.Context, req fleet.Request, _ fleet.SessionRef, _ string, _ driver.SendOptions) (fleet.DeliveryReceipt, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.caller = req.Caller
	return fleet.DeliveryReceipt{Outcome: fleet.OutcomeQueued}, nil
}

func (d *recordingPeerDriver) callerPrincipal() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.caller.Principal
}

// routePlaceholder matches one {placeholder} segment of a mux pattern.
var routePlaceholder = regexp.MustCompile(`\{[^}]*\}`)

// concretePath turns a mux pattern ("GET /v1/machines/{machine}/sessions/{id}/input")
// into a request a probe can send: every {placeholder} becomes "x" and the
// trailing {$} is dropped. It does not need to name a real session — the gate
// refuses before anything resolves, which is exactly what is being shown.
func concretePath(pattern string) (method, path string) {
	method, rest, _ := strings.Cut(pattern, " ")
	rest = strings.ReplaceAll(rest, "{$}", "")
	return method, routePlaceholder.ReplaceAllString(rest, "x")
}

// tattleDriver is a working fixture that records which driver operations the
// service reached. A refused request must never touch it.
type tattleDriver struct {
	*doneDriver
	mu    sync.Mutex
	calls []string
}

func newTattleDriver() *tattleDriver {
	return &tattleDriver{doneDriver: &doneDriver{labelDriver: newLabelDriver()}}
}

func (d *tattleDriver) note(op string) {
	d.mu.Lock()
	d.calls = append(d.calls, op)
	d.mu.Unlock()
}

func (d *tattleDriver) seen() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.calls...)
}

func (d *tattleDriver) Create(ctx context.Context, req fleet.Request, key string, spec fleet.SessionSpec) (fleet.Session, error) {
	d.note("Create")
	return d.doneDriver.Create(ctx, req, key, spec)
}

func (d *tattleDriver) Send(ctx context.Context, req fleet.Request, ref fleet.SessionRef, text string, opts driver.SendOptions) (fleet.DeliveryReceipt, error) {
	d.note("Send")
	return d.doneDriver.Send(ctx, req, ref, text, opts)
}

func (d *tattleDriver) Respond(ctx context.Context, req fleet.Request, ref fleet.SessionRef, resp fleet.Response) (fleet.DeliveryReceipt, error) {
	d.note("Respond")
	return d.doneDriver.Respond(ctx, req, ref, resp)
}

func (d *tattleDriver) State(ctx context.Context, req fleet.Request, ref fleet.SessionRef) (fleet.SessionState, error) {
	d.note("State")
	return d.doneDriver.State(ctx, req, ref)
}

func (d *tattleDriver) Interrupt(ctx context.Context, req fleet.Request, ref fleet.SessionRef) (fleet.Ack, error) {
	d.note("Interrupt")
	return d.doneDriver.Interrupt(ctx, req, ref)
}

func (d *tattleDriver) Close(ctx context.Context, req fleet.Request, ref fleet.SessionRef) (fleet.Ack, error) {
	d.note("Close")
	return d.doneDriver.Close(ctx, req, ref)
}

func (d *tattleDriver) Discard(ctx context.Context, req fleet.Request, ref fleet.SessionRef, expectDigest string, opts driver.DiscardOptions) (fleet.Ack, error) {
	d.note("Discard")
	return d.doneDriver.Discard(ctx, req, ref, expectDigest, opts)
}

func (d *tattleDriver) Rename(ctx context.Context, req fleet.Request, ref fleet.SessionRef, to string) (fleet.RenameAck, error) {
	d.note("Rename")
	return d.doneDriver.Rename(ctx, req, ref, to)
}

func (d *tattleDriver) List(ctx context.Context, req fleet.Request, filter driver.ListFilter) (fleet.Collection[fleet.Session], error) {
	d.note("List")
	return d.doneDriver.List(ctx, req, filter)
}

// Done-when (1), locally: a call with session A's credential is audited as A.
func TestSessionCredential_SendIsAuditedAsTheSession(t *testing.T) {
	_, srv, store := sessionCredServer(t, &doneDriver{labelDriver: newLabelDriver()})
	sess, _, token := mintForSession(t, srv, store)
	if !sessioncred.IsToken(token) {
		t.Fatalf("minted token %q is not a session credential", token)
	}

	logs := captureLog(t)
	code, raw := labelCall(t, http.MethodPost,
		srv.URL+"/v1/machines/test-machine/sessions/"+sess.ID+"/input", token,
		map[string]any{"text": "work for the session"}, nil)
	if code != http.StatusOK {
		t.Fatalf("send with the session's own credential = %d %s", code, raw)
	}

	want := `audit: actor="session:test-machine/` + sess.ID + `" verb=send`
	if got := logs.String(); !strings.Contains(got, want) {
		t.Fatalf("the audit line does not name the session as the actor:\nwant substring %q\ngot:\n%s", want, got)
	}
}

// Done-when (1), on a peer: when a session's call is relayed, the owning machine
// records the session as the actor and the relaying machine as the voucher. The
// owning machine sees the relaying peer's assertion, never the raw token.
func TestSessionCredential_RelayedCallIsAuditedAsTheSession(t *testing.T) {
	svc := New("owner")
	d := &sendCapturingDriver{Driver: stub.Driver{DeadlineMs: 500}}
	if err := svc.RegisterLocalDriver("stub", d); err != nil {
		t.Fatal(err)
	}
	if err := svc.RegisterPeerDriver("entrybox", &stub.Driver{}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewMux(svc, Config{AllowLocalMutations: true, Principals: []Principal{
		{Name: "entrybox", Token: "peer-token", Grants: []Grant{GrantSend}},
	}}))
	t.Cleanup(srv.Close)

	logs := captureLog(t)
	resp := postInput(t, srv, "peer-token",
		map[string]string{onBehalfOfHeader: "session:entrybox/s1"},
		map[string]any{"text": "a session's message"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("relayed send = %d: %s", resp.StatusCode, decodeError(t, resp).Error.Message)
	}

	want := `audit: actor="session:entrybox/s1 via entrybox" verb=send`
	if got := logs.String(); !strings.Contains(got, want) {
		t.Fatalf("the owning machine did not record the session as the relayed actor:\nwant substring %q\ngot:\n%s", want, got)
	}
}

// Done-when (1), the entering side: a session that reaches a peer has the peer
// told the caller is the session, not the machine that minted it.
func TestSessionCredential_RelaysAsTheSessionToAPeer(t *testing.T) {
	store := credStoreFor(t, t.TempDir())
	svc := New("test-machine")
	svc.SetSessionCredentials(store)
	if err := svc.RegisterLocalDriver("fake", &doneDriver{labelDriver: newLabelDriver()}); err != nil {
		t.Fatal(err)
	}
	peer := &recordingPeerDriver{Driver: stub.Driver{DeadlineMs: 500}}
	if err := svc.RegisterPeerDriver("entrybox", peer); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewMux(svc, Config{Token: testToken, AllowLocalMutations: true, AllowPeerRelay: true}))
	t.Cleanup(srv.Close)

	sess, _, token := mintForSession(t, srv, store)
	code, raw := labelCall(t, http.MethodPost,
		srv.URL+"/v1/machines/entrybox/sessions/"+sess.ID+"/input", token,
		map[string]any{"text": "work for a peer's session"}, nil)
	if code != http.StatusOK {
		t.Fatalf("session send to a peer = %d %s", code, raw)
	}
	if got, want := peer.callerPrincipal(), "session:test-machine/"+sess.ID; got != want {
		t.Fatalf("the peer was told the caller is %q, want the session's own name %q", got, want)
	}
}

// Done-when (2): a verb other than list and send is refused, and says why. The
// allowlist is deliberately tiny; everything not on it fails by default, so a
// route added later is refused without anyone remembering to add it here.
//
// The test enumerates the mux's own route table rather than a hand-written list,
// so a route added after this file was written is covered the day it is added.
func TestSessionCredential_EveryOtherRouteIsRefused(t *testing.T) {
	d := newTattleDriver()
	svc, srv, store, m := sessionCredRig(t, d)

	// The routes a session credential exists for, by the pattern the mux registered
	// them under. A session may only list, send, ask its own name, and use the MCP
	// endpoint, whose tools are those same requests (#638). The reply route is not
	// here: it admits only a session holding the request it names. The API
	// description is the one more (#744): static text the router's refusals
	// point every caller at.
	allowed := map[string]bool{
		"GET /v1/sessions":     true,
		"GET /v1/whoami":       true,
		"GET /v1/openapi.json": true,
		"POST /v1/mcp":         true,
		"POST /v1/machines/{machine}/sessions/{id}/input": true,
		// muster #749: its own held and waiting sends, never their text.
		"GET /v1/machines/{machine}/sessions/{id}/holds": true,
	}
	for pattern := range allowed {
		if !slices.Contains(m.registered, pattern) {
			t.Fatalf("the mux did not register %q; the allowlist no longer names real routes", pattern)
		}
	}
	if len(m.registered) < 40 {
		t.Fatalf("the mux registered only %d routes; enumeration is no longer a real sweep", len(m.registered))
	}

	// The session is created and its credential minted the way a driver mints
	// it, against the same store the service holds. Refusals happen before
	// anything resolves a session; this session exists only for the controls.
	sess, _, token := mintForSession(t, srv, store)

	// Positive controls: the two data routes a session credential exists for.
	if code, raw := labelCall(t, http.MethodGet, srv.URL+"/v1/sessions?scope=local", token, nil, nil); code != http.StatusOK {
		t.Fatalf("the session credential cannot list: %d %s", code, raw)
	}
	if code, _, raw := sendInput(t, srv, token, sess.ID); code != http.StatusOK {
		t.Fatalf("the session credential cannot send: %d %s", code, raw)
	}
	// The send above records a request, which starts the stop-notice loop, and
	// that loop lists the runtime on its own time (muster #977). End it and wait
	// for it, so that from here on only a refused route can reach the driver.
	svc.stopStops()
	before := len(d.seen())

	for _, pattern := range m.registered {
		if allowed[pattern] {
			continue
		}
		method, path := concretePath(pattern)
		t.Run(pattern, func(t *testing.T) {
			code, raw := labelCall(t, method, srv.URL+path, token, nil, nil)
			if code != http.StatusUnauthorized {
				t.Fatalf("%s = %d %s, want 401", pattern, code, raw)
			}
			env := decodeEnvelope(t, raw)
			if env.Error.Kind != fleet.ErrorUnauthorized || env.Error.Reason != fleet.ReasonSessionCredential {
				t.Fatalf("refusal = %+v, want unauthorized with reason %q", env.Error, fleet.ReasonSessionCredential)
			}
		})
	}
	if got := len(d.seen()); got != before {
		t.Fatalf("a refused route reached the driver: %v", d.seen()[before:])
	}
}

// Done-when (3): a session's credential answers 401 once the session closes. A
// session can leave in several ways, and the credential must not outlive it in
// any of them.
func TestSessionCredential_EndsWithTheSession(t *testing.T) {
	refused := func(t *testing.T, srv *httptest.Server, token string) {
		t.Helper()
		code, raw := labelCall(t, http.MethodGet, srv.URL+"/v1/whoami", token, nil, nil)
		if code != http.StatusUnauthorized {
			t.Fatalf("the dead session's credential still works: whoami = %d %s", code, raw)
		}
	}
	list := func(t *testing.T, srv *httptest.Server) {
		t.Helper()
		if code, raw := labelCall(t, http.MethodGet, srv.URL+"/v1/sessions?scope=local", testToken, nil, nil); code != http.StatusOK {
			t.Fatalf("list = %d %s", code, raw)
		}
	}

	t.Run("closed over the API", func(t *testing.T) {
		_, srv, store := sessionCredServer(t, newLabelDriver())
		sess, _, token := mintForSession(t, srv, store)
		if _, ok := store.Lookup(token); !ok {
			t.Fatal("the minted credential was not live before the close")
		}
		code, raw := labelCall(t, http.MethodDelete, srv.URL+"/v1/machines/test-machine/sessions/"+sess.ID, testToken, nil, nil)
		if code != http.StatusAccepted {
			t.Fatalf("close = %d %s", code, raw)
		}
		if _, ok := store.Lookup(token); ok {
			t.Fatal("the credential is still live after the session closed over the API")
		}
		refused(t, srv, token)
	})

	t.Run("closed by the closer", func(t *testing.T) {
		r := newCloserRig(t, CloserOn)
		store := credStoreFor(t, t.TempDir())
		r.svc.SetSessionCredentials(store)
		t0 := r.now
		id := r.session(map[string]string{fleet.LabelDone: doneLabel(t0)})
		r.drv.set(id, idleAt(t0))
		token := mintBare(t, store, id)

		r.at(t0.Add(5 * time.Minute))
		r.pass()
		if _, ok := store.Lookup(token); ok {
			t.Fatal("the credential outlived a session the closer closed")
		}
	})

	t.Run("a captured exit", func(t *testing.T) {
		d := newLabelDriver()
		_, srv, store := sessionCredServer(t, d)
		sess, _, token := mintForSession(t, srv, store)
		d.exitVia(sess.ID, 0, "")
		list(t, srv)
		if _, ok := store.Lookup(token); ok {
			t.Fatal("the credential outlived the session's captured exit")
		}
	})

	t.Run("gone from a complete listing", func(t *testing.T) {
		d := newLabelDriver()
		_, srv, store := sessionCredServer(t, d)
		sess, _, token := mintForSession(t, srv, store)
		d.vanish(sess.ID)
		list(t, srv)
		if _, ok := store.Lookup(token); ok {
			t.Fatal("the credential outlived the session it was minted for")
		}
	})
}

// Done-when (4): the credential survives a service restart and a relaunch of the
// same session: a new process over the same state directory accepts it, hands the
// session its own token file again, and reports what it is.
func TestSessionCredential_SurvivesARestart(t *testing.T) {
	dir := t.TempDir()
	store1 := credStoreFor(t, dir)
	svc1 := New("test-machine")
	svc1.SetSessionCredentials(store1)
	if err := svc1.RegisterLocalDriver("fake", newLabelDriver()); err != nil {
		t.Fatal(err)
	}
	srv1 := httptest.NewServer(NewMux(svc1, tokenCfg()))
	t.Cleanup(srv1.Close)
	sess, rt, token := mintForSession(t, srv1, store1)
	path := store1.PathFor(rt, sess.ID)
	if path == "" {
		t.Fatal("PathFor found no credential for the minted session")
	}

	// The process stops; a new one opens the same directory.
	store2 := credStoreFor(t, dir)
	if _, ok := store2.Lookup(token); !ok {
		t.Fatal("the credential did not survive reopening the state directory")
	}
	if got := store2.PathFor(rt, sess.ID); got != path {
		t.Fatalf("PathFor = %q, want the same file %q — a relaunched session is handed its own credential again", got, path)
	}

	svc2 := New("test-machine")
	svc2.SetSessionCredentials(store2)
	if err := svc2.RegisterLocalDriver("fake", newLabelDriver()); err != nil {
		t.Fatal(err)
	}
	srv2 := httptest.NewServer(NewMux(svc2, tokenCfg()))
	t.Cleanup(srv2.Close)

	code, raw := labelCall(t, http.MethodGet, srv2.URL+"/v1/whoami", token, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("whoami after restart = %d %s", code, raw)
	}
	var report fleet.GrantReport
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatalf("decoding whoami %s: %v", raw, err)
	}
	if want := "session:test-machine/" + sess.ID; report.Principal != want {
		t.Fatalf("whoami principal = %q, want %q", report.Principal, want)
	}
	if report.Session == nil || report.Session.ID != sess.ID || report.Session.Machine != "test-machine" {
		t.Fatalf("whoami reported session %+v, want the minted session on this machine", report.Session)
	}
}

// The reserved variable is refused in a caller-supplied environment, so a session
// can never be told to read another session's token file. Refused for both routes
// that accept an environment — create and revive — and refused whether or not the
// feature is on, because it is a name this service owns either way.
func TestCreateAndRevive_RefuseTheReservedName(t *testing.T) {
	t.Run("create", func(t *testing.T) {
		_, srv, _ := sessionCredServer(t, newLabelDriver())
		code, raw := labelCall(t, http.MethodPost, srv.URL+"/v1/machines/test-machine/sessions", testToken,
			map[string]any{"cwd": "/work", "env": map[string]string{sessioncred.EnvName: "/somewhere/else"}},
			map[string]string{"Idempotency-Key": "reserved-env"})
		if code != http.StatusBadRequest {
			t.Fatalf("create with a reserved variable = %d %s, want 400", code, raw)
		}
		env := decodeEnvelope(t, raw)
		if env.Error.Kind != fleet.ErrorInvalid || !strings.Contains(env.Error.Message, sessioncred.EnvName) {
			t.Fatalf("refusal = %+v, want invalid naming %s", env.Error, sessioncred.EnvName)
		}
	})

	t.Run("revive", func(t *testing.T) {
		d := newReviveDriver()
		srv := rcServer(t, d, Config{Token: testToken, AllowLocalMutations: true})
		code, raw := reviveRequest(t, srv, testToken, "testbox",
			`{"env":{"`+sessioncred.EnvName+`":"/somewhere/else"}}`)
		if code != http.StatusBadRequest || !strings.Contains(raw, sessioncred.EnvName) {
			t.Fatalf("revive with a reserved variable = %d %s, want 400 naming %s", code, raw, sessioncred.EnvName)
		}
		if len(d.calls) != 0 {
			t.Fatal("a refused revive reached the driver")
		}
	})
}

// Decision 2, single-token mode: with no principal table to consult, the
// credential is bounded by the same flags that bound the shared token — read
// always, send only with AllowLocalMutations, relay only with AllowPeerRelay.
// Read is the positive control in both cases, so a refusal cannot be explained
// away by the credential being rejected outright.
func TestSessionCredential_SingleTokenModeFollowsTheFlags(t *testing.T) {
	// The operator's own token cannot create a session without
	// AllowLocalMutations either, so the credential is minted the way a driver
	// would mint it, straight against the store; only the SESSION's request is
	// under test here.
	t.Run("no local mutations means no send", func(t *testing.T) {
		store := credStoreFor(t, t.TempDir())
		svc := New("test-machine")
		svc.SetSessionCredentials(store)
		if err := svc.RegisterLocalDriver("fake", &doneDriver{labelDriver: newLabelDriver()}); err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(NewMux(svc, Config{Token: testToken, AllowLocalMutations: false}))
		t.Cleanup(srv.Close)

		token := mintBare(t, store, "s1")
		if code, raw := labelCall(t, http.MethodGet, srv.URL+"/v1/sessions?scope=local", token, nil, nil); code != http.StatusOK {
			t.Fatalf("read must always be allowed: %d %s", code, raw)
		}
		if code, _, raw := sendInput(t, srv, token, "s1"); code != http.StatusUnauthorized {
			t.Fatalf("send without AllowLocalMutations = %d %s, want 401", code, raw)
		}
	})

	t.Run("no peer relay means no relay", func(t *testing.T) {
		store := credStoreFor(t, t.TempDir())
		svc := New("test-machine")
		svc.SetSessionCredentials(store)
		if err := svc.RegisterLocalDriver("fake", &doneDriver{labelDriver: newLabelDriver()}); err != nil {
			t.Fatal(err)
		}
		if err := svc.RegisterPeerDriver("entrybox", &recordingPeerDriver{Driver: stub.Driver{DeadlineMs: 500}}); err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(NewMux(svc, Config{Token: testToken, AllowLocalMutations: true}))
		t.Cleanup(srv.Close)

		token := mintBare(t, store, "s1")
		code, raw := labelCall(t, http.MethodPost,
			srv.URL+"/v1/machines/entrybox/sessions/s1/input", token,
			map[string]any{"text": "work for a peer's session"}, nil)
		if code != http.StatusUnauthorized {
			t.Fatalf("relay without AllowPeerRelay = %d %s, want 401", code, raw)
		}
	})
}

// The token value itself must never turn up anywhere the caller can read it: not
// in a listing, not in the environment handed to the session, not in whoami, not
// in the body of a refusal, and not in the log. The credential is delivered as a
// file path (exercised in the drivers); the value stays a secret between the mint
// and the session's own process.
func TestSessionCredential_ValueNeverLeaks(t *testing.T) {
	logs := captureLog(t)
	_, srv, store := sessionCredServer(t, newLabelDriver())
	sess, _, token := mintForSession(t, srv, store)
	if len(token) < 16 {
		t.Fatalf("minted token %q is too short to be a real secret", token)
	}

	bodies := map[string][]byte{}
	read := func(name, method, path, bearer string, body any) {
		_, raw := labelCall(t, method, path, bearer, body, nil)
		bodies[name] = raw
	}
	read("list", http.MethodGet, srv.URL+"/v1/sessions?scope=local", testToken, nil)
	read("environment", http.MethodGet, srv.URL+"/v1/machines/test-machine/sessions/"+sess.ID+"/environment", testToken, nil)
	read("whoami", http.MethodGet, srv.URL+"/v1/whoami", token, nil)
	read("refusal", http.MethodPost, srv.URL+"/v1/machines/test-machine/sessions/"+sess.ID+"/rename", token, map[string]any{"name": "x"})

	for name, body := range bodies {
		if strings.Contains(string(body), token) {
			t.Fatalf("the %s response carried the raw token: %s", name, body)
		}
	}
	if strings.Contains(logs.String(), token) {
		t.Fatalf("the log carried the raw token:\n%s", logs.String())
	}
}

// A session credential lists, both locally and across the fleet — the one read
// its authority exists for.
func TestSessionCredential_ListsLocalAndFleet(t *testing.T) {
	svc, srv, store := sessionCredServer(t, newLabelDriver())
	if err := svc.RegisterPeerDriver("entrybox", &stub.Driver{DeadlineMs: 1000}); err != nil {
		t.Fatal(err)
	}
	_, _, token := mintForSession(t, srv, store)
	for _, scope := range []string{"local", "fleet"} {
		if code, raw := labelCall(t, http.MethodGet, srv.URL+"/v1/sessions?scope="+scope, token, nil, nil); code != http.StatusOK {
			t.Fatalf("list scope=%s = %d %s", scope, code, raw)
		}
	}
}

// A session credential can ask its own name. It is neither a list nor a send,
// but it reads nothing but the caller, so it is allowed.
func TestSessionCredential_WhoAmI(t *testing.T) {
	_, srv, store := sessionCredServer(t, newLabelDriver())
	sess, _, token := mintForSession(t, srv, store)

	code, raw := labelCall(t, http.MethodGet, srv.URL+"/v1/whoami", token, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("whoami = %d %s", code, raw)
	}
	var report fleet.GrantReport
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatalf("decoding whoami %s: %v", raw, err)
	}
	if want := "session:test-machine/" + sess.ID; report.Principal != want {
		t.Fatalf("whoami principal = %q, want %q", report.Principal, want)
	}
	if report.Session == nil || report.Session.ID != sess.ID || report.Session.Machine != "test-machine" {
		t.Fatalf("whoami reported session %+v, want the calling session", report.Session)
	}
}

// Every call is filed under exactly one principal name for sessions — the
// constant "session" — so a machine's metrics do not grow a row per session it
// ever hosted, and a session's reads never bill the machine's shared identity.
func TestSessionCredential_MetricsUseOnePrincipal(t *testing.T) {
	store := credStoreFor(t, t.TempDir())
	svc := New("test-machine")
	svc.metrics = telemetry.New() // not the process-wide default: tests must not see each other
	svc.SetSessionCredentials(store)
	if err := svc.RegisterLocalDriver("fake", newLabelDriver()); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewMux(svc, tokenCfg()))
	t.Cleanup(srv.Close)

	// Two different sessions read; both must be filed under the same principal.
	_, _, first := mintForSession(t, srv, store)
	_, _, second := mintForSession(t, srv, store)
	for _, token := range []string{first, second} {
		if code, raw := labelCall(t, http.MethodGet, srv.URL+"/v1/sessions?scope=local", token, nil, nil); code != http.StatusOK {
			t.Fatalf("list = %d %s", code, raw)
		}
	}

	var rows []telemetry.Row
	for key, r := range rowsOf(svc) {
		if strings.HasPrefix(key, "route|GET /v1/sessions|") {
			rows = append(rows, r)
		}
	}
	if len(rows) != 1 {
		t.Fatalf("GET /v1/sessions was filed under %d principals, want exactly one for all sessions", len(rows))
	}
	if rows[0].Principal != "session" {
		t.Fatalf("metrics row principal = %q, want the shared constant %q", rows[0].Principal, "session")
	}
}

// A rename follows the session: the same credential keeps working, now as the
// session under its new name, and the old name holds no credential any more.
func TestSessionCredential_RenameFollowsTheSession(t *testing.T) {
	_, srv, store := sessionCredServer(t, newLabelDriver())
	sess, rt, token := mintForSession(t, srv, store)
	path := store.PathFor(rt, sess.ID)
	if path == "" {
		t.Fatal("PathFor found no credential for the minted session")
	}

	code, raw := labelCall(t, http.MethodPost,
		srv.URL+"/v1/machines/test-machine/sessions/"+sess.ID+"/rename", testToken,
		map[string]any{"name": "renamed"}, nil)
	if code != http.StatusAccepted {
		t.Fatalf("rename = %d %s", code, raw)
	}

	code, raw = labelCall(t, http.MethodGet, srv.URL+"/v1/whoami", token, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("the credential stopped working after a rename: whoami = %d %s", code, raw)
	}
	var report fleet.GrantReport
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatalf("decoding whoami %s: %v", raw, err)
	}
	if want := "session:test-machine/renamed"; report.Principal != want {
		t.Fatalf("whoami after rename = %q, want %q", report.Principal, want)
	}
	if got := store.PathFor(rt, "renamed"); got != path {
		t.Fatalf("the credential did not move to the new name: PathFor = %q, want %q", got, path)
	}
	if store.PathFor(rt, sess.ID) != "" {
		t.Fatal("the old name still holds a credential after the rename")
	}
}

// fromCapturingDriver hosts sessions and records the From the service stamped on
// each send, so a test can see what the session's message was labelled with.
type fromCapturingDriver struct {
	*labelDriver
	mu    sync.Mutex
	froms []*fleet.MessageFrom
}

func (d *fromCapturingDriver) Send(_ context.Context, _ fleet.Request, _ fleet.SessionRef, _ string, opts driver.SendOptions) (fleet.DeliveryReceipt, error) {
	d.mu.Lock()
	d.froms = append(d.froms, opts.From)
	d.mu.Unlock()
	return fleet.DeliveryReceipt{Outcome: fleet.OutcomeQueued}, nil
}

func (d *fromCapturingDriver) lastFrom() *fleet.MessageFrom {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.froms) == 0 {
		return nil
	}
	return d.froms[len(d.froms)-1]
}

// A session's message is labelled with the session that sent it, on its own
// machine, whatever the body claims and whatever a relay header says. The caller
// has no way to name itself as someone else.
func TestSessionCredential_LabelNamesTheCallingSession(t *testing.T) {
	d := &fromCapturingDriver{labelDriver: newLabelDriver()}
	_, srv, store := sessionCredServer(t, d)
	sess, _, token := mintForSession(t, srv, store)

	check := func(t *testing.T, code int, raw []byte) {
		t.Helper()
		if code != http.StatusOK {
			t.Fatalf("send = %d %s", code, raw)
		}
		from := d.lastFrom()
		if from == nil {
			t.Fatal("the driver saw no from")
		}
		if from.Session != sess.ID || from.Machine != "test-machine" {
			t.Fatalf("the driver was told from=%+v, want the session %s on this machine", from, sess.ID)
		}
	}

	// A body that claims to be someone else is overwritten.
	code, raw := labelCall(t, http.MethodPost,
		srv.URL+"/v1/machines/test-machine/sessions/"+sess.ID+"/input", token,
		map[string]any{"text": "hi", "from": map[string]any{
			"agent": "someone-else", "session": "elsewhere", "machine": "other", "relayOfHuman": true,
		}}, nil)
	check(t, code, raw)

	// An inbound relay header changes nothing: a session acts as itself.
	code, raw = labelCall(t, http.MethodPost,
		srv.URL+"/v1/machines/test-machine/sessions/"+sess.ID+"/input", token,
		map[string]any{"text": "hi"}, map[string]string{onBehalfOfHeader: "session:other/machine9"})
	check(t, code, raw)
}
