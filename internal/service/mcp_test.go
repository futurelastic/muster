package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/drivers/remote"
	"github.com/futurelastic/muster/internal/peerkey"
	"github.com/futurelastic/muster/internal/sessioncred"
	"github.com/futurelastic/muster/internal/state"
)

// muster #638: a session lists, messages and answers sessions through the MCP
// endpoint. The rig below is two whole machines that are each other's peer, so
// a reply travels the way it does between real ones, and either can be
// restarted on its own state directory.

// chatDriver is a runtime whose sessions record what reaches them. mode says how
// a session takes input: "" accepts it, "busy" refuses for a cause that clears
// (so the service holds the send), "refused" refuses for good, "unknown" takes
// it without being able to say so, "stalled" and "ended" end the delivery without
// taking it, and "error" fails the call (no receipt at all).
type chatDriver struct {
	*labelDriver
	machine fleet.MachineId

	chatMu sync.Mutex
	sent   []chatSend
	mode   map[string]string
	// onSend and onRename let a test act in the middle of a call: before the
	// text is judged, and after the rename took effect but before the caller
	// hears of it.
	onSend   func(id string)
	onRename func()
	// closeErr, when set, is what a close answers, with nothing closed.
	closeErr error

	// lists counts the listings. partial makes one answer incomplete, as an
	// unread screen or a slow server does, and unlisted leaves that one row
	// out of it.
	lists    atomic.Int64
	partial  bool
	unlisted string

	// turns makes the driver take messages that wait for a next turn
	// (waiting_test.go); nil is a runtime that cannot.
	turns *turnBox

	// facts is what the turns of its sessions say (stops_flow_test.go); nil is a
	// runtime that keeps none.
	facts *stopFacts
}

func (d *chatDriver) setPartial(partial bool, unlisted string) {
	d.labelDriver.mu.Lock()
	defer d.labelDriver.mu.Unlock()
	d.partial, d.unlisted = partial, unlisted
}

func (d *chatDriver) Rename(ctx context.Context, req fleet.Request, ref fleet.SessionRef, to string) (fleet.RenameAck, error) {
	ack, err := d.labelDriver.Rename(ctx, req, ref, to)
	if d.onRename != nil {
		d.onRename()
	}
	return ack, err
}

type chatSend struct {
	to, text string
	opts     driver.SendOptions
}

func newChatDriver(machine fleet.MachineId) *chatDriver {
	return &chatDriver{labelDriver: newLabelDriver(), machine: machine, mode: map[string]string{}}
}

func (d *chatDriver) Send(_ context.Context, req fleet.Request, ref fleet.SessionRef, text string, opts driver.SendOptions) (fleet.DeliveryReceipt, error) {
	if d.onSend != nil {
		d.onSend(ref.ID)
	}
	// What the Driver contract asks of a write bound to one run (muster #938).
	if want := req.Expect.StartedAt; want != nil && !d.holds(ref.ID, *want) {
		return fleet.DeliveryReceipt{}, driver.ErrAnotherSession
	}
	d.chatMu.Lock()
	defer d.chatMu.Unlock()
	switch d.mode[ref.ID] {
	case "busy":
		return fleet.DeliveryReceipt{Outcome: fleet.OutcomeRefused, Reason: "composer holds unsent input"}.Clearing(), nil
	case "refused":
		return fleet.DeliveryReceipt{Outcome: fleet.OutcomeRefused, Reason: "the composer will not take it"}, nil
	case "stalled":
		return fleet.DeliveryReceipt{Outcome: fleet.OutcomeStalled, Reason: "the session stalled"}, nil
	case "ended":
		return fleet.DeliveryReceipt{Outcome: fleet.OutcomeEnded, Reason: "the session ended"}, nil
	case "error":
		return fleet.DeliveryReceipt{}, errors.New("the runtime did not answer")
	}
	d.sent = append(d.sent, chatSend{to: ref.ID, text: text, opts: opts})
	if d.mode[ref.ID] == "unknown" {
		return fleet.DeliveryReceipt{Outcome: fleet.OutcomeUnknown, Reason: "not confirmed"}, nil
	}
	return fleet.DeliveryReceipt{Outcome: fleet.OutcomeQueued}, nil
}

func (d *chatDriver) setMode(id, mode string) {
	d.chatMu.Lock()
	defer d.chatMu.Unlock()
	d.mode[id] = mode
}

// holds reports whether id is held by the run that started at started.
func (d *chatDriver) holds(id string, started time.Time) bool {
	d.labelDriver.mu.Lock()
	defer d.labelDriver.mu.Unlock()
	s, ok := d.sessions[id]
	return ok && s.StartedAt != nil && s.StartedAt.Equal(started)
}

// got is what reached the session id, oldest first.
func (d *chatDriver) got(id string) []chatSend {
	d.chatMu.Lock()
	defer d.chatMu.Unlock()
	var out []chatSend
	for _, s := range d.sent {
		if s.to == id {
			out = append(out, s)
		}
	}
	return out
}

func (d *chatDriver) List(context.Context, fleet.Request, driver.ListFilter) (fleet.Collection[fleet.Session], error) {
	d.lists.Add(1)
	d.labelDriver.mu.Lock()
	defer d.labelDriver.mu.Unlock()
	var items []fleet.Session
	for id, s := range d.sessions {
		if !d.partial || id != d.unlisted {
			items = append(items, s)
		}
	}
	sort.Slice(items, func(i, j int) bool { return items[i].ID < items[j].ID })
	source := fleet.SourceStatus{Machine: d.machine, Status: fleet.SourceOK, ObservedAt: time.Now()}
	if d.partial {
		source.Status, source.Error = fleet.SourceDegraded, "one screen was not captured"
	}
	return fleet.NewCollection(items, []fleet.SourceStatus{source})
}

// put seeds a session, started at its own time.
func (d *chatDriver) put(id string) {
	d.labelDriver.mu.Lock()
	defer d.labelDriver.mu.Unlock()
	d.n++
	ts := d.epoch.Add(time.Duration(d.n) * time.Second)
	d.sessions[id] = fleet.Session{
		SessionRef: fleet.SessionRef{Machine: d.machine, ID: id, Name: "name of " + id},
		Agent:      "coder", Cwd: "/work", StartedAt: &ts,
		State: fleet.ObservedState(fleet.StatusIdle, "chatDriver fixture", nil),
	}
}

// drop ends a session outside the service's API.
func (d *chatDriver) drop(id string) {
	d.labelDriver.mu.Lock()
	defer d.labelDriver.mu.Unlock()
	delete(d.sessions, id)
}

type chatMachine struct {
	name fleet.MachineId
	dir  string
	d    *chatDriver
	// d2 is a second runtime on the same machine, for a test that needs one.
	d2     *chatDriver
	cfg    Config
	srv    *httptest.Server
	mux    atomic.Pointer[timedMux]
	peer   *chatMachine
	signer *peerkey.Signer
	// holdsLater leaves the release loop for the test to start.
	holdsLater bool
	// prepare, when set, runs on each service this machine starts, before it
	// does anything.
	prepare func(t *testing.T, svc *Service)
	// wrap, when set, sits in front of the mux: a test uses it to alter, lose or
	// record what a peer is sent.
	wrap atomic.Pointer[func(http.ResponseWriter, *http.Request, http.Handler)]

	svc   *Service
	store *sessioncred.Store
}

func (m *chatMachine) handle(w http.ResponseWriter, r *http.Request) {
	mux := m.mux.Load()
	if wrap := m.wrap.Load(); wrap != nil {
		(*wrap)(w, r, mux)
		return
	}
	mux.ServeHTTP(w, r)
}

func (m *chatMachine) intercept(f func(http.ResponseWriter, *http.Request, http.Handler)) {
	m.wrap.Store(&f)
}

// start brings the service up on the machine's state directory, which is also
// how a restart is made.
func (m *chatMachine) start(t *testing.T) {
	t.Helper()
	st, err := state.Open(m.dir)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := NewWithState(m.name, st)
	if err != nil {
		t.Fatal(err)
	}
	store, err := sessioncred.Open(st)
	if err != nil {
		t.Fatal(err)
	}
	svc.SetSessionCredentials(store)
	if m.prepare != nil {
		m.prepare(t, svc)
	}
	svc.setHoldPoll(5 * time.Millisecond)
	if err := svc.RegisterLocalDriver("fake", m.d); err != nil {
		t.Fatal(err)
	}
	if m.d2 != nil {
		if err := svc.RegisterLocalDriver("fake2", m.d2); err != nil {
			t.Fatal(err)
		}
	}
	svc.stops.least, svc.stops.most = 2*time.Millisecond, 20*time.Millisecond
	opts := []remote.Option{remote.WithSelf(m.name)}
	if m.signer != nil {
		opts = append(opts, remote.WithSigner(m.signer))
	} else {
		opts = append(opts, remote.WithIdentity(string(m.name)+"-token"))
	}
	if err := svc.RegisterPeerDriver(m.peer.name, remote.New(m.peer.name, m.peer.srv.URL, opts...)); err != nil {
		t.Fatal(err)
	}
	if !m.holdsLater {
		svc.StartHolds()
	}
	svc.StartStops()
	m.svc, m.store = svc, store
	m.mux.Store(buildMux(svc, m.cfg))
	t.Cleanup(func() { _ = svc.Close() })
}

func (m *chatMachine) restart(t *testing.T) {
	t.Helper()
	if err := m.svc.Close(); err != nil {
		t.Fatal(err)
	}
	m.start(t)
}

// chatPair is machines "one" and "two". signed makes each authenticate to the
// other with a key; otherwise with a token. edit changes a machine's
// configuration before it starts.
func chatPair(t *testing.T, signed bool, edit ...func(one, two *Config)) (*chatMachine, *chatMachine) {
	t.Helper()
	build := func(name fleet.MachineId) *chatMachine {
		m := &chatMachine{name: name, dir: t.TempDir(), d: newChatDriver(name)}
		m.srv = httptest.NewServer(http.HandlerFunc(m.handle))
		t.Cleanup(m.srv.Close)
		return m
	}
	one, two := build("one"), build("two")
	one.peer, two.peer = two, one
	var keys map[fleet.MachineId]*keyPeer
	if signed {
		keys = map[fleet.MachineId]*keyPeer{"one": newKeyPeer(t, "one"), "two": newKeyPeer(t, "two")}
		one.signer, two.signer = keys["one"].signer, keys["two"].signer
	}
	for _, m := range []*chatMachine{one, two} {
		peer := Principal{Name: string(m.peer.name), Grants: []Grant{GrantRead, GrantSend, GrantRelay}}
		if signed {
			peer.PublicKey = keys[m.peer.name].pub
		} else {
			peer.Token = string(m.peer.name) + "-token"
		}
		m.cfg = Config{Principals: []Principal{peer, {Name: "op", Token: "op-token", Grants: Grants()}}}
	}
	for _, f := range edit {
		f(&one.cfg, &two.cfg)
	}
	one.start(t)
	two.start(t)
	return one, two
}

// join creates a session with a credential, as a create does, and returns its
// token.
func (m *chatMachine) join(t *testing.T, id string) string {
	t.Helper()
	return m.joinOn(t, "fake", m.d, id)
}

func (m *chatMachine) joinOn(t *testing.T, runtime fleet.RuntimeId, d *chatDriver, id string) string {
	t.Helper()
	d.put(id)
	p, err := m.store.Mint(runtime)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Bind(id); err != nil {
		t.Fatal(err)
	}
	p.Keep()
	return readTokenFile(t, p.Path())
}

func (m *chatMachine) op(t *testing.T, method, path string, body any) {
	t.Helper()
	code, raw := labelCall(t, method, m.srv.URL+path, "op-token", body, nil)
	if code/100 != 2 {
		t.Fatalf("%s %s = %d %s", method, path, code, raw)
	}
}

func (m *chatMachine) rename(t *testing.T, from, to string) {
	t.Helper()
	m.op(t, http.MethodPost, "/v1/machines/"+string(m.name)+"/sessions/"+from+"/rename", map[string]any{"name": to})
}

func (m *chatMachine) close(t *testing.T, id string) {
	t.Helper()
	m.op(t, http.MethodDelete, "/v1/machines/"+string(m.name)+"/sessions/"+id, nil)
}

// rpc posts one JSON-RPC message to the machine's MCP endpoint.
func (m *chatMachine) rpc(t *testing.T, token, body string, header map[string]string) (int, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, m.srv.URL+"/v1/mcp", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("not JSON: %s", raw)
		}
	}
	return resp.StatusCode, out
}

type toolAnswer struct {
	isError bool
	// The rest is the structured content: a delivery, a list or an error.
	Outcome  fleet.Outcome       `json:"outcome"`
	HoldID   string              `json:"holdId"`
	Limited  bool                `json:"limited"`
	Reply    *fleet.ReplyReceipt `json:"reply"`
	Kind     fleet.ErrorKind     `json:"kind"`
	Reason   string              `json:"reason"`
	Message  string              `json:"message"`
	Machine  fleet.MachineId     `json:"machine"`
	Sessions []mcpSession        `json:"sessions"`
	Complete bool                `json:"complete"`
	Failed   []mcpFailedSource   `json:"failed"`
	You      mcpSelf             `json:"you"`
	// What read_answer says.
	Status    fleet.FinalMessageStatus `json:"status"`
	Text      string                   `json:"text"`
	Truncated bool                     `json:"truncated"`
}

func (m *chatMachine) tool(t *testing.T, token, name string, args map[string]any) toolAnswer {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 7, "method": "tools/call",
		"params": map[string]any{"name": name, "arguments": args}})
	code, out := m.rpc(t, token, string(raw), nil)
	result, _ := out["result"].(map[string]any)
	if code != http.StatusOK || result == nil {
		t.Fatalf("%s = %d %v", name, code, out)
	}
	structured, _ := json.Marshal(result["structuredContent"])
	var a toolAnswer
	if err := json.Unmarshal(structured, &a); err != nil {
		t.Fatalf("%s: %v in %s", name, err, structured)
	}
	a.isError, _ = result["isError"].(bool)
	return a
}

func (m *chatMachine) send(t *testing.T, token string, to *chatMachine, session, text string) toolAnswer {
	t.Helper()
	return m.tool(t, token, "send_message", map[string]any{"session": session, "machine": string(to.name), "text": text})
}

func (m *chatMachine) replyTool(t *testing.T, token string, number int, text string) toolAnswer {
	t.Helper()
	return m.tool(t, token, "reply", map[string]any{"number": number, "text": text})
}

// ---- 1 ----

func TestMCP_ListsAndSendsLocallyAndToAPeer(t *testing.T) {
	logs := captureLog(t)
	one, two := chatPair(t, false)
	alice := one.join(t, "alice")
	one.join(t, "bob")
	two.join(t, "carol")

	code, out := one.rpc(t, alice, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`, nil)
	result, _ := out["result"].(map[string]any)
	if code != http.StatusOK || result["protocolVersion"] != "2025-11-25" || result["instructions"] == "" {
		t.Fatalf("initialize = %d %v", code, out)
	}
	_, out = one.rpc(t, alice, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"1999-01-01"}}`, nil)
	if v := out["result"].(map[string]any)["protocolVersion"]; v != "2025-06-18" {
		t.Fatalf("an unknown version was answered %v", v)
	}
	if code, out := one.rpc(t, alice, `{"jsonrpc":"2.0","method":"notifications/initialized"}`, nil); code != http.StatusAccepted || out != nil {
		t.Fatalf("notification = %d %v", code, out)
	}
	if code, out := one.rpc(t, alice, `{"jsonrpc":"2.0","id":2,"method":"ping"}`, nil); code != http.StatusOK || out["result"] == nil {
		t.Fatalf("ping = %d %v", code, out)
	}
	_, out = one.rpc(t, alice, `{"jsonrpc":"2.0","id":3,"method":"tools/list"}`, nil)
	var names []string
	for _, tool := range out["result"].(map[string]any)["tools"].([]any) {
		names = append(names, tool.(map[string]any)["name"].(string))
	}
	if strings.Join(names, ",") != "list_sessions,send_message,reply,read_answer" {
		t.Fatalf("tools = %v", names)
	}

	list := one.tool(t, alice, "list_sessions", nil)
	var ids []string
	for _, s := range list.Sessions {
		ids = append(ids, string(s.Machine)+"/"+s.ID+"/"+string(s.Agent)+"/"+string(s.State))
	}
	sort.Strings(ids)
	want := "one/alice/coder/idle,one/bob/coder/idle,two/carol/coder/idle"
	if list.isError || strings.Join(ids, ",") != want || !list.Complete || list.You != (mcpSelf{Machine: "one", ID: "alice"}) {
		t.Fatalf("list = %v complete=%v you=%+v, want %s", ids, list.Complete, list.You, want)
	}

	for _, target := range []struct {
		m  *chatMachine
		id string
	}{{one, "bob"}, {two, "carol"}} {
		got := one.send(t, alice, target.m, target.id, "hello "+target.id)
		if got.isError || got.Outcome != fleet.OutcomeQueued || got.Reply == nil || got.Reply.Number != 1 || got.You.ID != "alice" {
			t.Fatalf("send to %s = %+v reply=%+v", target.id, got, got.Reply)
		}
		in := target.m.d.got(target.id)
		if len(in) != 1 || in[0].text != "hello "+target.id || in[0].opts.ReplyNumber != 1 ||
			in[0].opts.From == nil || in[0].opts.From.Session != "alice" || in[0].opts.From.Machine != "one" {
			t.Fatalf("%s received %+v", target.id, in)
		}
	}
	for _, want := range []string{
		`audit: actor="session:one/alice" verb=send`,
		`audit: actor="session:one/alice via one" verb=send`,
	} {
		if !strings.Contains(logs.String(), want) {
			t.Fatalf("the audit lacks %q", want)
		}
	}
}

func TestMCP_TransportErrors(t *testing.T) {
	one, _ := chatPair(t, false)
	alice := one.join(t, "alice")
	for _, c := range []struct {
		name, body string
		status     int
		code       float64
	}{
		{"unknown method", `{"jsonrpc":"2.0","id":1,"method":"resources/list"}`, 200, rpcNoSuchMethod},
		{"bad JSON", `{"jsonrpc":`, 400, rpcParseError},
		{"a batch", `[{"jsonrpc":"2.0","id":1,"method":"ping"}]`, 400, rpcInvalidRequest},
		{"not 2.0", `{"id":1,"method":"ping"}`, 400, rpcInvalidRequest},
		{"unknown tool", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"x"}}`, 200, rpcInvalidParams},
	} {
		code, out := one.rpc(t, alice, c.body, nil)
		rpcErr, _ := out["error"].(map[string]any)
		if code != c.status || rpcErr == nil || rpcErr["code"] != c.code {
			t.Errorf("%s = %d %v, want %d code %v", c.name, code, out, c.status, c.code)
		}
	}
	if code, _ := one.rpc(t, alice, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, map[string]string{"MCP-Protocol-Version": "2024-11-05"}); code != http.StatusBadRequest {
		t.Errorf("an unsupported MCP-Protocol-Version = %d, want 400", code)
	}
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		if code, raw := labelCall(t, method, one.srv.URL+"/v1/mcp", alice, nil, nil); code != http.StatusMethodNotAllowed {
			t.Errorf("%s /v1/mcp = %d %s, want 405", method, code, raw)
		}
	}
	if a := one.tool(t, alice, "send_message", map[string]any{"session": "bob", "txet": "x"}); !a.isError || a.Kind != fleet.ErrorInvalid || !strings.Contains(a.Message, "txet") {
		t.Errorf("a misspelled argument = %+v", a)
	}
	if a := one.tool(t, alice, "send_message", map[string]any{"session": "..", "text": "x"}); !a.isError || a.Kind != fleet.ErrorInvalid {
		t.Errorf("session .. = %+v", a)
	}
}

// ---- 2 ----

func TestMCP_OnlyALiveSessionCredentialOnLoopback(t *testing.T) {
	one, _ := chatPair(t, false)
	alice := one.join(t, "alice")
	gone := one.join(t, "gone")
	one.close(t, "gone")

	ping := `{"jsonrpc":"2.0","id":1,"method":"ping"}`
	for name, token := range map[string]string{"none": "", "wrong": "mstr-sess-nope", "ended": gone} {
		if code, out := one.rpc(t, token, ping, nil); code != http.StatusUnauthorized {
			t.Errorf("%s credential = %d %v, want 401", name, code, out)
		}
	}
	code, out := one.rpc(t, "op-token", ping, nil)
	if e, _ := out["error"].(map[string]any); code != http.StatusUnauthorized || e["reason"] != fleet.ReasonSessionOnly {
		t.Errorf("an operator token = %d %v, want 401 %s", code, out, fleet.ReasonSessionOnly)
	}

	// Off loopback in any one respect. The handler is driven directly: a real
	// connection in a test can only be a loopback one.
	loopback := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1}
	elsewhere := &net.TCPAddr{IP: net.IPv4(192, 0, 2, 7), Port: 1}
	for _, c := range []struct {
		name, remote, host, origin string
		local                      net.Addr
		status                     int
	}{
		{"loopback", "127.0.0.1:5", "127.0.0.1:80", "", loopback, 200},
		{"named localhost, loopback origin", "[::1]:5", "localhost:80", "http://[::1]:3000", loopback, 200},
		{"a remote address", "192.0.2.9:5", "127.0.0.1:80", "", loopback, 403},
		{"a local address", "127.0.0.1:5", "127.0.0.1:80", "", elsewhere, 403},
		{"a Host", "127.0.0.1:5", "machine.example", "", loopback, 403},
		{"an Origin", "127.0.0.1:5", "127.0.0.1:80", "http://evil.example", loopback, 403},
		{"a null Origin", "127.0.0.1:5", "127.0.0.1:80", "null", loopback, 403},
	} {
		req := httptest.NewRequest(http.MethodPost, "/v1/mcp", strings.NewReader(ping))
		req = req.WithContext(context.WithValue(req.Context(), http.LocalAddrContextKey, c.local))
		req.RemoteAddr, req.Host = c.remote, c.host
		req.Header.Set("Authorization", "Bearer "+alice)
		if c.origin != "" {
			req.Header.Set("Origin", c.origin)
		}
		rec := httptest.NewRecorder()
		one.mux.Load().ServeHTTP(rec, req)
		if rec.Code != c.status {
			t.Errorf("%s = %d %s, want %d", c.name, rec.Code, rec.Body, c.status)
		}
		if c.status == 403 && !strings.Contains(rec.Body.String(), fleet.ReasonNotLoopback) {
			t.Errorf("%s: the refusal does not say why: %s", c.name, rec.Body)
		}
	}
}

func TestMCP_TextAtTheLimitThatIsAllEscapesPasses(t *testing.T) {
	one, _ := chatPair(t, false)
	alice := one.join(t, "alice")
	one.join(t, "bob")
	text := strings.Repeat("\x01", one.svc.MaxInputBytes())
	if a := one.send(t, alice, one, "bob", text); a.isError || a.Outcome != fleet.OutcomeQueued {
		t.Fatalf("a text at the limit = %+v", a)
	}
	if a := one.send(t, alice, one, "bob", text+"x"); !a.isError || a.Kind != fleet.ErrorInvalid {
		t.Fatalf("a text over the limit = %+v", a)
	}
}

// ---- 3 ----

func TestMCP_DeferredAndRefusedCarryTheirReason(t *testing.T) {
	one, _ := chatPair(t, false)
	alice := one.join(t, "alice")
	one.join(t, "busy")
	one.join(t, "no")
	one.d.setMode("busy", "busy")
	one.d.setMode("no", "refused")
	if a := one.send(t, alice, one, "busy", "x"); a.isError || a.Outcome != fleet.OutcomeDeferred || a.HoldID == "" || a.Reason != "composer holds unsent input" {
		t.Fatalf("deferred = %+v", a)
	}
	if a := one.send(t, alice, one, "no", "x"); a.isError || a.Outcome != fleet.OutcomeRefused || a.Reason != "the composer will not take it" {
		t.Fatalf("refused = %+v", a)
	}
}

func TestMCP_AGrantOrPeerRefusalIsAToolResult(t *testing.T) {
	one, two := chatPair(t, false, func(_, two *Config) { two.Principals[0].Grants = []Grant{GrantRead} })
	alice := one.join(t, "alice")
	two.join(t, "carol")
	if a := one.send(t, alice, two, "carol", "x"); !a.isError || a.Kind != fleet.ErrorUnauthorized || a.Message == "" {
		t.Fatalf("a peer without the grant = %+v", a)
	}
	a := one.tool(t, alice, "send_message", map[string]any{"session": "carol", "machine": "nine", "text": "x"})
	if !a.isError || a.Kind != fleet.ErrorNotFound || a.Message == "" {
		t.Fatalf("an unknown machine = %+v", a)
	}
	if got := two.d.got("carol"); len(got) != 0 {
		t.Fatalf("a refused send arrived: %+v", got)
	}
}
