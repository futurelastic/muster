package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/drivers/remote"
	"github.com/futurelastic/muster/internal/drivers/stub"
)

// muster #858: an environment handed to a new session can do as much as the
// other fields that ask for more than a create, so it needs the `send` grant
// beside `create` — on a create, a relayed create and a revive.

// envDriver creates sessions and records the environment each create carried.
type envDriver struct {
	stub.Driver
	mu   sync.Mutex
	envs []map[string]string
}

func (d *envDriver) Create(_ context.Context, _ fleet.Request, key string, spec fleet.SessionSpec) (fleet.Session, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.envs = append(d.envs, spec.Env)
	return fleet.Session{SessionRef: fleet.SessionRef{ID: "s-" + key}}, nil
}

func (d *envDriver) created() []map[string]string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]map[string]string(nil), d.envs...)
}

var envCreateCases = []struct {
	name, body    string
	needsSendOnly bool // accepted only from a caller that also holds send
}{
	{"env", `{"cwd":"/w","env":{"MODEL_KEY":"v1"}}`, true},
	{"env with an empty value", `{"cwd":"/w","env":{"MODEL_KEY":""}}`, true},
	{"no env", `{"cwd":"/w"}`, false},
	{"empty env", `{"cwd":"/w","env":{}}`, false},
	{"null env", `{"cwd":"/w","env":null}`, false},
}

func envCreate(t *testing.T, srv *httptest.Server, token, machine, key, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/machines/"+machine+"/sessions", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Idempotency-Key", key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

// checkEnvCreates runs every case as a caller that does or does not hold send,
// and holds the driver to having been asked exactly for the accepted ones.
func checkEnvCreates(t *testing.T, srv *httptest.Server, token, machine string, d *envDriver, holdsSend bool) {
	t.Helper()
	for i, tc := range envCreateCases {
		before := len(d.created())
		code, raw := envCreate(t, srv, token, machine, token+"-"+string(rune('a'+i)), tc.body)
		if tc.needsSendOnly && !holdsSend {
			if code != http.StatusUnauthorized || !strings.Contains(raw, "send grant, which env requires") {
				t.Errorf("%s without send → %d %s; want 401 naming env and the send grant", tc.name, code, raw)
			}
			if n := len(d.created()) - before; n != 0 {
				t.Errorf("%s without send: the driver was asked %d times", tc.name, n)
			}
			continue
		}
		if code != http.StatusCreated {
			t.Errorf("%s (send=%v) → %d %s; want 201", tc.name, holdsSend, code, raw)
		}
		if n := len(d.created()) - before; n != 1 {
			t.Errorf("%s (send=%v): the driver was asked %d times, want once", tc.name, holdsSend, n)
		}
	}
}

func TestCreateEnvNeedsSend(t *testing.T) {
	d := &envDriver{Driver: stub.Driver{DeadlineMs: 1000}}
	srv := rcServer(t, d, Config{Principals: []Principal{
		{Name: "create-only", Token: "tok-c", Grants: []Grant{GrantRead, GrantCreate}},
		{Name: "create-send", Token: "tok-cs", Grants: []Grant{GrantRead, GrantCreate, GrantSend}},
	}})
	checkEnvCreates(t, srv, "tok-c", "testbox", d, false)
	checkEnvCreates(t, srv, "tok-cs", "testbox", d, true)
}

// relayGrants is who holds what across one relay: the caller on the machine it
// talks to, and that machine on the one that owns the session. accepted is
// whether a body carrying an environment gets through.
type relayGrants struct {
	name            string
	caller, machine []Grant
	accepted        bool
}

var (
	createOnly    = []Grant{GrantRead, GrantCreate}
	createAndSend = []Grant{GrantRead, GrantCreate, GrantSend}
)

// The unequal rows are what place the check: the owning machine judges, against
// the relaying machine's grants. A check on the entering machine would answer
// both of them the other way.
var envRelayCases = []relayGrants{
	{"neither holds send", createOnly, createOnly, false},
	{"both hold send", createAndSend, createAndSend, true},
	{"only the caller holds send", createAndSend, createOnly, false},
	{"only the relaying machine holds send", createOnly, createAndSend, true},
}

// envRelay wires an entering machine to an owning one that runs owned.
func envRelay(t *testing.T, g relayGrants, owned driver.Driver) *httptest.Server {
	t.Helper()
	ownerSvc := New("owner")
	if err := ownerSvc.RegisterLocalDriver("stub", owned); err != nil {
		t.Fatal(err)
	}
	owner := httptest.NewServer(NewMux(ownerSvc, Config{Principals: []Principal{
		{Name: "entrybox", Token: "peer-token", Grants: g.machine},
	}}))
	t.Cleanup(owner.Close)

	entrySvc := New("entrybox")
	if err := entrySvc.RegisterPeerDriver("owner",
		remote.New("owner", owner.URL, remote.WithIdentity("peer-token"), remote.WithSelf("entrybox"))); err != nil {
		t.Fatal(err)
	}
	entry := httptest.NewServer(NewMux(entrySvc, Config{Principals: []Principal{
		{Name: "caller", Token: "caller-token", Grants: append([]Grant{GrantRelay}, g.caller...)},
	}}))
	t.Cleanup(entry.Close)
	return entry
}

func TestCreateEnvNeedsSend_Relayed(t *testing.T) {
	for _, g := range envRelayCases {
		t.Run(g.name, func(t *testing.T) {
			d := &envDriver{Driver: stub.Driver{DeadlineMs: 1000}}
			checkEnvCreates(t, envRelay(t, g, d), "caller-token", "owner", d, g.accepted)
		})
	}
}

// checkEnvRevive revives once and holds the driver to having been asked only if
// the call was to be accepted.
func checkEnvRevive(t *testing.T, srv *httptest.Server, token, machine string, d *reviveDriver, accepted bool) {
	t.Helper()
	code, raw := reviveRequest(t, srv, token, machine, `{"env":{"MODEL_KEY":"v1"}}`)
	if !accepted {
		if code != http.StatusUnauthorized || !strings.Contains(raw, "send grant, which env requires") {
			t.Errorf("revive without send → %d %s; want 401 naming env and the send grant", code, raw)
		}
		if len(d.calls) != 0 {
			t.Errorf("a refused revive reached the driver: %v", d.calls)
		}
		return
	}
	if code != http.StatusOK || len(d.calls) != 1 {
		t.Fatalf("revive with send → %d %s, %d driver calls; want 200 and one", code, raw, len(d.calls))
	}
	// A caller that got here holds send, so a bypass or `auto` session comes
	// back too.
	if !d.calls[0].MayBypass {
		t.Error("revive with send: MayBypass = false")
	}
}

// A revive hands a new process an environment, so it takes the same pair of
// grants a create carrying one does, served here or by a peer.
func TestReviveNeedsSend(t *testing.T) {
	for _, tc := range []struct {
		name     string
		grants   []Grant
		accepted bool
	}{
		{"create only", createOnly, false},
		{"create and send", createAndSend, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newReviveDriver()
			srv := rcServer(t, d, Config{Principals: []Principal{{Name: "caller", Token: "caller-token", Grants: tc.grants}}})
			checkEnvRevive(t, srv, "caller-token", "testbox", d, tc.accepted)
		})
	}
}

func TestReviveNeedsSend_Relayed(t *testing.T) {
	for _, g := range envRelayCases {
		t.Run(g.name, func(t *testing.T) {
			d := newReviveDriver()
			checkEnvRevive(t, envRelay(t, g, d), "caller-token", "owner", d, g.accepted)
		})
	}
}

// The served description is where a client that holds only the service learns
// which grants a route takes.
func TestAPIDescriptionNamesTheSendGrant(t *testing.T) {
	raw, err := buildOpenAPI(apiRoutes())
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Paths map[string]map[string]json.RawMessage `json:"paths"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string][]string{
		"/v1/machines/{machine}/sessions":             {"`env`", "`send`"},
		"/v1/machines/{machine}/sessions/{id}/revive": {"`env`", "`send`"},
	} {
		var op struct {
			Description string `json:"description"`
		}
		if err := json.Unmarshal(doc.Paths[path]["post"], &op); err != nil {
			t.Fatalf("POST %s is not described: %v", path, err)
		}
		for _, w := range want {
			if !strings.Contains(op.Description, w) {
				t.Errorf("POST %s: description %q does not name %s", path, op.Description, w)
			}
		}
	}
}
