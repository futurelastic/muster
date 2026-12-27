package service

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/humanproof"
	"github.com/futurelastic/muster/internal/sessioncred"
)

// muster #639: a session's runtime connects the messaging tool as soon as it is
// up, which can be before its session has an id and before this service is
// ready, and it never tries a failed connection again.

const (
	rpcInitialize = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`
	rpcToolsList  = `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`
)

func TestMessagingTool_ATokenNotYetBoundGetsTheHandshakeAndNothingElse(t *testing.T) {
	one, _ := chatPair(t, false)
	one.join(t, "bob")
	p, err := one.store.Mint("fake")
	if err != nil {
		t.Fatal(err)
	}
	token := readTokenFile(t, p.Path())

	for _, body := range []string{rpcInitialize, rpcToolsList} {
		if code, out := one.rpc(t, token, body, nil); code != http.StatusOK || out["result"] == nil {
			t.Fatalf("%s = %d %v, want an answer", body, code, out)
		}
	}
	got := one.tool(t, token, "send_message", map[string]any{"session": "bob", "text": "hi"})
	if !got.isError || got.Kind != fleet.ErrorUnreachable {
		t.Fatalf("a send before the session is bound = %+v, want a refusal to try again", got)
	}
	if n := len(one.d.got("bob")); n != 0 {
		t.Fatalf("%d messages were delivered by a token that names no session", n)
	}
	for _, path := range []string{"/v1/sessions", "/v1/whoami"} {
		if code, _ := labelCall(t, http.MethodGet, one.srv.URL+path, token, nil, nil); code != http.StatusUnauthorized {
			t.Errorf("GET %s with an unbound token = %d, want 401", path, code)
		}
	}

	one.d.put("alice")
	if err := p.Bind("alice"); err != nil {
		t.Fatal(err)
	}
	if got := one.tool(t, token, "send_message", map[string]any{"session": "bob", "text": "hi"}); got.isError {
		t.Fatalf("the same token after the bind = %+v", got)
	}

	// A token whose create failed is nobody's.
	dropped, err := one.store.Mint("fake")
	if err != nil {
		t.Fatal(err)
	}
	gone := readTokenFile(t, dropped.Path())
	dropped.Drop()
	if code, _ := one.rpc(t, gone, rpcInitialize, nil); code != http.StatusUnauthorized {
		t.Errorf("a dropped token = %d, want 401", code)
	}
}

func TestMessagingTool_BeforeTheServiceIsReadyOnlyTheHandshakeIsAnswered(t *testing.T) {
	one, _ := chatPair(t, false)
	bound := one.join(t, "alice")
	p, err := one.store.Mint("fake")
	if err != nil {
		t.Fatal(err)
	}
	unbound := readTokenFile(t, p.Path())
	early := httptest.NewServer(one.svc.StartupHandler())
	t.Cleanup(early.Close)

	do := func(method, path, token, body string) (int, error) {
		req, err := http.NewRequest(method, early.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, err
		}
		defer resp.Body.Close()
		return resp.StatusCode, nil
	}
	for _, token := range []string{bound, unbound} {
		for _, body := range []string{rpcInitialize, rpcToolsList} {
			if code, err := do(http.MethodPost, MCPPath, token, body); code != http.StatusOK {
				t.Errorf("%s = %d %v, want 200", body, code, err)
			}
		}
	}
	if code, err := do(http.MethodGet, MCPPath, bound, ""); code != http.StatusMethodNotAllowed {
		t.Errorf("GET the endpoint = %d %v, want 405", code, err)
	}
	// Anything else must read as "not up yet": a status would read as some other
	// service on the address to whatever is waiting for this one.
	for name, req := range map[string][3]string{
		"health":        {http.MethodGet, "/v1/health", "op-token"},
		"sessions":      {http.MethodGet, "/v1/sessions", bound},
		"an operator":   {http.MethodPost, MCPPath, "op-token"},
		"no credential": {http.MethodPost, MCPPath, ""},
	} {
		if code, err := do(req[0], req[1], req[2], rpcInitialize); err == nil {
			t.Errorf("%s was answered %d, want the connection dropped", name, code)
		}
	}
}

// muster #750: a receiving session takes a set number of messages from
// sessions in a rolling hour. The default is 20; these tests set a smaller one.
const testMessageBound = 3

func TestTurnLimit_CountsAWindowAndGivesBackWhatDidNotArrive(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	r := newTurnLimitStore()
	r.perHour = testMessageBound
	r.now = func() time.Time { return now }
	for i, id := range []string{"m1", "m2", "m3"} {
		release, ok := r.reserve("fake", "a", id)
		if !ok {
			t.Fatalf("message %d was refused", i+1)
		}
		if i == 0 {
			release()
		}
		now = now.Add(time.Second)
	}
	// The released message gave its place back.
	if _, ok := r.reserve("fake", "a", "again"); !ok {
		t.Fatal("a released message stayed counted")
	}
	// A message over the bound opens nothing until it is really kept.
	if _, ok := r.reserve("fake", "a", "over"); ok {
		t.Fatal("a message over the bound took a place")
	}
	if _, ok := r.snapshot("fake", "a", 0); ok {
		t.Fatal("an unkept message opened an occurrence")
	}
	if !r.noteStopped("fake", "a") {
		t.Fatal("the first kept message did not open an occurrence")
	}
	if _, ok := r.reserve("fake", "a", "also over"); ok {
		t.Fatal("a second message over the bound took a place")
	}
	if r.noteStopped("fake", "a") {
		t.Fatal("a second kept message opened another occurrence")
	}
	if _, ok := r.reserve("fake", "b", "other"); !ok {
		t.Fatal("another session shares the count")
	}
	now = now.Add(turnLimitWindow)
	if _, ok := r.reserve("fake", "a", "later"); !ok {
		t.Fatal("the window never empties")
	}
}

// boundRig is a pair with sessions that can keep a next-turn message, and a
// small bound on both machines.
func boundRig(t *testing.T, edit ...func(one, two *Config)) (*chatMachine, *chatMachine) {
	t.Helper()
	one, two := chatPair(t, false, edit...)
	one.d.takeTurns(t)
	two.d.takeTurns(t)
	one.svc.SetSessionMessagesPerHour(testMessageBound)
	two.svc.SetSessionMessagesPerHour(testMessageBound)
	return one, two
}

// overTheBound fills bob's hour from alice, and checks the next one is kept.
func overTheBound(t *testing.T, one *chatMachine, alice string) {
	t.Helper()
	for i := 0; i < testMessageBound; i++ {
		if got := one.send(t, alice, one, "bob", "hi"); got.isError || got.Outcome == fleet.OutcomeRefused || got.Outcome == fleet.OutcomeDeferred {
			t.Fatalf("message %d = %+v", i+1, got)
		}
	}
	if got := one.send(t, alice, one, "bob", "over"); got.Outcome != fleet.OutcomeDeferred || !got.Limited || got.HoldID == "" {
		t.Fatalf("the bound is not reached: %+v", got)
	}
}

func TestTurnLimit_ASessionTakesOnlySoManyMessagesFromSessions(t *testing.T) {
	one, _ := boundRig(t)
	alice := one.join(t, "alice")
	one.join(t, "bob")

	// A refused message is not counted.
	one.d.setMode("bob", "refused")
	for i := 0; i < 3; i++ {
		if got := one.send(t, alice, one, "bob", "refused"); got.Outcome != fleet.OutcomeRefused {
			t.Fatalf("a refused message = %+v", got)
		}
	}
	one.d.setMode("bob", "")

	overTheBound(t, one, alice)
	if n := len(one.d.got("bob")); n != testMessageBound {
		t.Errorf("%d messages arrived, want %d: a limited one was written", n, testMessageBound)
	}
	// A repeat of the kept message is the same hold, not a second one.
	if again := one.send(t, alice, one, "bob", "over"); again.HoldID == "" || again.HoldID != one.send(t, alice, one, "bob", "over").HoldID {
		t.Fatalf("a repeat at the bound = %+v", again)
	}
	// A message that is not submitted is not counted either.
	bobsInput := "/v1/machines/one/sessions/bob/input"
	for i := 0; i < 3; i++ {
		code, raw := labelCall(t, http.MethodPost, one.srv.URL+bobsInput, alice,
			map[string]any{"text": "a draft", "submit": false}, nil)
		if code != http.StatusOK {
			t.Fatalf("an unsubmitted send = %d %s", code, raw)
		}
	}
	// A person's message is delivered at once and clears the count, so the
	// next session message is let through.
	iss := newProofIssuer(t)
	keys := filepath.Join(t.TempDir(), "keys.json")
	iss.keyList(t, keys)
	one.svc.SetHumanProof(humanproof.NewVerifier([]string{keys}))
	text := "a person typed this"
	proof := iss.mint(t, proofFor{aud: "one", target: "bob", text: text, id: "hp-turnlimit"})
	code, raw := labelCall(t, http.MethodPost, one.srv.URL+bobsInput, alice,
		map[string]any{"text": text, "submit": true}, proofHeader(proof))
	if code != http.StatusOK {
		t.Fatalf("a proven person's send = %d %s", code, raw)
	}
	before := len(one.d.got("bob"))
	if got := one.send(t, alice, one, "bob", "after the person"); got.isError || got.Outcome == fleet.OutcomeRefused || got.Outcome == fleet.OutcomeDeferred {
		t.Fatalf("a message after the person cleared the count = %+v", got)
	}
	if n := len(one.d.got("bob")); n != before+1 {
		t.Errorf("the message after the person did not arrive: %d", n)
	}
}

// Who the bound does not count, each on its own: every case here is exempt for
// that one reason and would be limited without it.
func TestTurnLimit_WhoIsNotCounted(t *testing.T) {
	t.Run("a caller that is not a session", func(t *testing.T) {
		one, _ := boundRig(t, func(o, _ *Config) {
			o.Principals = append(o.Principals, Principal{Name: "bot", Token: "bot-token", Grants: []Grant{GrantRead, GrantSend}})
		})
		alice := one.join(t, "alice")
		one.join(t, "bob")
		overTheBound(t, one, alice)
		code, raw := labelCall(t, http.MethodPost, one.srv.URL+"/v1/machines/one/sessions/bob/input", "bot-token",
			map[string]any{"text": "from a bot", "submit": true}, nil)
		if code != http.StatusOK || strings.Contains(string(raw), turnLimitKeptReason(testMessageBound)) {
			t.Fatalf("a service's send = %d %s", code, raw)
		}
		if n := len(one.d.got("bob")); n != testMessageBound+1 {
			t.Errorf("%d messages arrived, want the service's one too", n)
		}
	})

	t.Run("a proven person", func(t *testing.T) {
		iss := newProofIssuer(t)
		keys := filepath.Join(t.TempDir(), "keys.json")
		iss.keyList(t, keys)
		one, _ := boundRig(t)
		one.svc.SetHumanProof(humanproof.NewVerifier([]string{keys}))
		alice := one.join(t, "alice")
		one.join(t, "bob")
		overTheBound(t, one, alice)
		text := "a person typed this"
		proof := iss.mint(t, proofFor{aud: "one", target: "bob", text: text, id: "hp-not-counted"})
		code, raw := labelCall(t, http.MethodPost, one.srv.URL+"/v1/machines/one/sessions/bob/input", alice,
			map[string]any{"text": text, "submit": true}, proofHeader(proof))
		if code != http.StatusOK || strings.Contains(string(raw), turnLimitKeptReason(testMessageBound)) {
			t.Fatalf("a proven person's send = %d %s", code, raw)
		}
	})

	t.Run("text that is not submitted", func(t *testing.T) {
		one, _ := boundRig(t)
		alice := one.join(t, "alice")
		one.join(t, "bob")
		for i := 0; i < 3; i++ {
			code, raw := labelCall(t, http.MethodPost, one.srv.URL+"/v1/machines/one/sessions/bob/input", alice,
				map[string]any{"text": "a draft", "submit": false}, nil)
			if code != http.StatusOK {
				t.Fatalf("an unsubmitted send = %d %s", code, raw)
			}
		}
		// The whole hour is still there.
		overTheBound(t, one, alice)
	})

	t.Run("a relaying machine", func(t *testing.T) {
		// The machine that owns the receiver counts; the one passing it on
		// keeps no count, or a message would be counted twice and against a
		// session that is not its own.
		one, two := boundRig(t)
		alice := one.join(t, "alice")
		one.join(t, "bob")
		carol := two.join(t, "carol")
		overTheBound(t, one, alice)
		if got := two.send(t, carol, one, "bob", "from a peer"); got.Outcome != fleet.OutcomeDeferred || !got.Limited {
			t.Fatalf("a peer's message over the bound = %+v", got)
		}
		two.svc.turnLimit.mu.Lock()
		defer two.svc.turnLimit.mu.Unlock()
		if n := len(two.svc.turnLimit.recs); n != 0 {
			t.Errorf("the relaying machine counted %d sessions", n)
		}
	})

	t.Run("a session behind a human-relay peer", func(t *testing.T) {
		// humanRelay is true for everything a peer holding the grant relays.
		// Its sessions are still sessions: exempting them would let a loop
		// across that peer clear its own count.
		one, two := boundRig(t, func(o, _ *Config) {
			o.Principals[0].Grants = append(o.Principals[0].Grants, GrantHumanRelay)
		})
		one.join(t, "bob")
		carol := two.join(t, "carol")
		overTheBound(t, one, one.join(t, "alice"))
		if got := two.send(t, carol, one, "bob", "a session behind a relay"); got.Outcome != fleet.OutcomeDeferred || !got.Limited {
			t.Fatalf("a human-relay peer's session over the bound = %+v", got)
		}
	})
}

// The handler bound before the service is ready, and the handshake an unbound
// token gets after, are for this machine only: a request naming any other host
// (a rebound name) is refused.
func TestMessagingTool_TheEarlyHandshakeIsLoopbackOnly(t *testing.T) {
	one, _ := chatPair(t, false)
	p, err := one.store.Mint("fake")
	if err != nil {
		t.Fatal(err)
	}
	unbound := readTokenFile(t, p.Path())
	early := httptest.NewServer(one.svc.StartupHandler())
	t.Cleanup(early.Close)

	for name, url := range map[string]string{"before the service is ready": early.URL, "once it is": one.srv.URL} {
		for _, method := range []string{http.MethodPost, http.MethodGet} {
			if method == http.MethodGet && url == one.srv.URL {
				continue // the ready service's GET is the mux's own 405
			}
			req, err := http.NewRequest(method, url+MCPPath, strings.NewReader(rpcInitialize))
			if err != nil {
				t.Fatal(err)
			}
			req.Host = "rebound.example"
			req.Header.Set("Authorization", "Bearer "+unbound)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("%s: %s: %v", name, method, err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusForbidden {
				t.Errorf("%s: %s naming another host = %d, want 403", name, method, resp.StatusCode)
			}
		}
	}
}

// muster #640: the handshake is what says a session's runtime reached the tool.
// A tool list or a call of another session's credential says nothing of it.
func TestMessagingTool_TheHandshakeMarksTheSessionConnected(t *testing.T) {
	one, _ := chatPair(t, false)
	p, err := one.store.Mint("fake")
	if err != nil {
		t.Fatal(err)
	}
	token := readTokenFile(t, p.Path())
	one.d.put("alice")
	if err := p.Bind("alice"); err != nil {
		t.Fatal(err)
	}
	p.NoteTool(sessioncred.ToolMark{URL: "u"})
	p.Keep()

	connected := func() bool {
		t.Helper()
		m, ok := one.store.ToolOf("fake", "alice", time.Now())
		if !ok {
			t.Fatal("the record is gone")
		}
		return m.Connected
	}
	if code, out := one.rpc(t, token, rpcToolsList, nil); code != http.StatusOK || out["result"] == nil {
		t.Fatalf("tools/list = %d %v", code, out)
	}
	if connected() {
		t.Fatal("a tool list marked the session connected")
	}
	if code, out := one.rpc(t, token, rpcInitialize, nil); code != http.StatusOK || out["result"] == nil {
		t.Fatalf("initialize = %d %v", code, out)
	}
	if !connected() {
		t.Fatal("the handshake did not mark the session connected")
	}
}
