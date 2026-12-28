//go:build !windows

package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/service"
)

// The routes, through a real service with the real driver and a stand-in server.

type client struct {
	t   *testing.T
	url string
	n   int
}

func serve(t *testing.T, cfg Config) *client { return serveAs(t, cfg, service.New("testbox")) }

// serveAs is serve for a service the test has set up. Its address is known before the
// driver is built, as in the service's own start.
func serveAs(t *testing.T, cfg Config, svc *service.Service) *client {
	t.Helper()
	var mux atomic.Pointer[http.Handler]
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { (*mux.Load()).ServeHTTP(w, r) }))
	early := svc.StartupHandler()
	mux.Store(&early)
	if cfg.Credentials != nil {
		cfg.MessagingURL = srv.URL + service.MCPPath
	}
	var built *Driver
	stop := svc.StartOptionalRuntime(context.Background(), service.OptionalRuntime{Runtime: DefaultRuntime, DeadlineMs: DefaultDeadlineMs,
		Build: func(context.Context, int) (driver.Driver, error) {
			d, err := New(cfg)
			if err != nil {
				return nil, err
			}
			built = d
			return d, nil
		}})
	all := http.Handler(service.NewMux(svc, service.Config{Principals: []service.Principal{
		{Name: "ops", Token: "tok-ops", Grants: []service.Grant{service.GrantRead, service.GrantCreate, service.GrantSend, service.GrantClose, service.GrantCredentials, service.GrantInterrupt, service.GrantRecord}},
	}}))
	mux.Store(&all)
	t.Cleanup(func() {
		srv.Close()
		stop()
		if built != nil {
			_ = built.Shutdown()
		}
	})
	return &client{t: t, url: srv.URL}
}

func (c *client) call(method, path, body string, want int, into any) {
	c.t.Helper()
	req, err := http.NewRequest(method, c.url+path, strings.NewReader(body))
	must(c.t, err)
	c.n++
	req.Header.Set("Authorization", "Bearer tok-ops")
	req.Header.Set("Content-Type", "application/json")
	if strings.HasSuffix(path, "/sessions") {
		req.Header.Set("Idempotency-Key", "k-"+strconv.Itoa(c.n))
	}
	resp, err := http.DefaultClient.Do(req)
	must(c.t, err)
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != want {
		c.t.Fatalf("%s %s: %d %s", method, path, resp.StatusCode, raw)
	}
	if e, ok := into.(*fleet.Error); ok {
		into = &struct{ Error *fleet.Error }{e}
	}
	if into != nil {
		must(c.t, json.Unmarshal(raw, into))
	}
}

const accountsPath = "/v1/runtimes/codex/accounts"

func (c *client) signIn(r *rig, address string) fleet.CredentialLogin {
	c.t.Helper()
	var l fleet.CredentialLogin
	c.call("POST", accountsPath+"/login", "", 200, &l)
	if l.State != fleet.LoginPending || l.URL != testPage || l.Code != testCode || l.NeedsCode || l.ExpiresAt == nil {
		c.t.Fatalf("the attempt reads %+v", l)
	}
	r.act(actApprove + address)
	for l.State == fleet.LoginPending || l.State == fleet.LoginProving {
		time.Sleep(20 * time.Millisecond)
		next := fleet.CredentialLogin{} // a field left out stays zero
		c.call("GET", accountsPath+"/login/"+l.ID, "", 200, &next)
		l = next
	}
	return l
}

func (c *client) accounts() []fleet.RuntimeAccount {
	c.t.Helper()
	var out fleet.RuntimeAccounts
	c.call("GET", accountsPath, "", 200, &out)
	return out.Accounts
}

func TestRoutes_SignInAndList(t *testing.T) {
	var mu sync.Mutex
	var logged bytes.Buffer
	old := log.Writer()
	log.SetOutput(writer(func(p []byte) (int, error) { mu.Lock(); defer mu.Unlock(); return logged.Write(p) }))
	t.Cleanup(func() { log.SetOutput(old) })

	r := newRig(t)
	c := serve(t, r.config(quick()))
	if a := c.accounts(); len(a) != 0 {
		t.Fatalf("accounts before any: %+v", a)
	}
	first := c.signIn(r, "One@example.test")
	if first.State != fleet.LoginApproved || first.Account == nil || first.Account.Email != "One@example.test" || first.AccountID == "" || first.Code != "" {
		t.Fatalf("ended %+v", first)
	}
	again := c.signIn(r, "one@example.test") // the same address in another case
	other := c.signIn(r, "two@example.test")
	if again.AccountID != first.AccountID || other.AccountID == first.AccountID {
		t.Error("an address and its account do not go together")
	}
	rows := c.accounts()
	if len(rows) != 2 {
		t.Fatalf("listed %+v", rows)
	}
	for _, a := range rows {
		seats := map[string]int{first.AccountID: 2, other.AccountID: 1}[a.ID]
		if a.State != fleet.AccountOK || a.Default != (a.ID == first.AccountID) || a.Provider != "openai" ||
			*a.Seats != seats || *a.SeatsFree != seats || *a.SeatsSignInRequired != 0 || *a.Sessions != 0 ||
			a.PlanLimits.Available || a.PlanLimits.Reason == "" || *a.Account.Plan != "pro" {
			t.Errorf("row %+v", a)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	all := logged.String() + r.logged()
	if n := strings.Count(all, "action=add-account outcome=performed"); n != 3 || !strings.Contains(all, first.AccountID) {
		t.Errorf("%d audit lines for 3 sign-ins", n)
	}
	for _, secret := range []string{"example.test", testCode, signInSecret, r.state} {
		if strings.Contains(strings.ToLower(all), strings.ToLower(secret)) {
			t.Errorf("the log holds %q:\n%s", secret, all)
		}
	}
}

// muster #921: the account a create names is on its answer, the listing and the
// closed record, and the bind has its audit line.
func TestRoutes_ASessionSaysItsAccount(t *testing.T) {
	var mu sync.Mutex
	var logged bytes.Buffer
	old := log.Writer()
	log.SetOutput(writer(func(p []byte) (int, error) { mu.Lock(); defer mu.Unlock(); return logged.Write(p) }))
	t.Cleanup(func() { log.SetOutput(old) })

	r, cfg := sessionRig(t)
	c := serve(t, cfg)
	c.signIn(r, "one@example.test")
	two := c.signIn(r, "two@example.test").AccountID
	body := func(account string) string {
		return `{"cwd":"` + t.TempDir() + `","runtime":"codex","sandbox":{},"account":"` + account + `"}`
	}
	before := len(r.starts())
	var refused fleet.Error
	c.call("POST", "/v1/machines/testbox/sessions", body("nobody"), 400, &refused)
	if refused.Kind != fleet.ErrorInvalid || refused.Reason != fleet.ReasonAccountUnknown || len(r.starts()) != before {
		t.Errorf("an unknown account was answered %+v", refused)
	}

	var s fleet.Session
	c.call("POST", "/v1/machines/testbox/sessions", body(two), 201, &s)
	var list fleet.Collection[fleet.Session]
	c.call("GET", "/v1/sessions", "", 200, &list)
	if s.Account != two || len(list.Items()) != 1 || list.Items()[0].Account != two {
		t.Errorf("the create said %q and the list %+v", s.Account, list.Items())
	}
	c.call("DELETE", "/v1/machines/testbox/sessions/"+s.ID, "", 202, nil)
	var closed fleet.Collection[fleet.ClosedSession]
	c.call("GET", "/v1/sessions/closed", "", 200, &closed)
	if len(closed.Items()) != 1 || closed.Items()[0].Account != two {
		t.Errorf("the closed record reads %+v", closed.Items())
	}
	mu.Lock()
	defer mu.Unlock()
	if all := logged.String(); strings.Count(all, "action=bind-account outcome=performed") != 1 ||
		!strings.Contains(all, "account="+two+" action=bind-account") {
		t.Errorf("the bind is not on record:\n%s", all)
	}
}

type writer func([]byte) (int, error)

func (w writer) Write(p []byte) (int, error) { return w(p) }

func (c *client) row() fleet.RuntimeInfo {
	c.t.Helper()
	var out fleet.Collection[fleet.RuntimeInfo]
	c.call("GET", "/v1/runtimes", "", 200, &out)
	for _, r := range out.Items() {
		if r.Runtime == DefaultRuntime {
			return r
		}
	}
	c.t.Fatal("the runtime is not listed")
	return fleet.RuntimeInfo{}
}

// Without a guard the runtime signs accounts in and starts no session.
func TestRoutes_ACreateIsRefusedAndStartsNothing(t *testing.T) {
	r := newRig(t)
	c := serve(t, r.config(quick()))
	c.signIn(r, "one@example.test")
	before := len(r.starts())
	cwd := t.TempDir()
	for _, body := range []string{`{"cwd":"` + cwd + `","runtime":"codex"}`, `{"cwd":"` + cwd + `"}`} {
		var e fleet.Error
		c.call("POST", "/v1/machines/testbox/sessions", body, 501, &e)
		if e.Kind != fleet.ErrorUnsupported || e.Reason != fleet.ReasonRuntimeUnavailable {
			t.Errorf("refused with %+v", e)
		}
	}
	if len(r.starts()) != before {
		t.Error("a process was started")
	}
	if a := c.accounts()[0]; *a.SeatsFree != 1 || *a.Sessions != 0 {
		t.Errorf("a seat was taken: %+v", a)
	}
	if row := c.row(); row.Status != fleet.RuntimeUnavailable || !strings.Contains(row.Reason, "no guard is configured") {
		t.Errorf("the row says %s: %s", row.Status, row.Reason)
	}
	var list fleet.Collection[fleet.Session]
	c.call("GET", "/v1/sessions", "", 200, &list)
	if !list.Complete() || len(list.Items()) != 0 {
		t.Errorf("the session list reads %+v", list)
	}
}

func TestRoutes_WhereItCannotRunTheyRefuseWithTheReason(t *testing.T) {
	r := newRig(t)
	other := r.config(quick())
	other.goos = "windows"
	noState := r.config(quick())
	noState.StateDir = ""
	for reason, cfg := range map[string]Config{"Linux and macOS only": other, "FLEET_STATE_DIR": noState} {
		c := serve(t, cfg)
		if row := c.row(); row.Status != fleet.RuntimeUnavailable || !strings.Contains(row.Reason, reason) {
			t.Errorf("the row says %s: %s", row.Status, row.Reason)
		}
		var e fleet.Error
		c.call("POST", "/v1/machines/testbox/sessions", `{"cwd":"`+t.TempDir()+`","runtime":"codex","sandbox":{}}`, 501, &e)
		if e.Kind != fleet.ErrorUnsupported || e.Reason != fleet.ReasonRuntimeUnavailable || !strings.Contains(e.Message, reason) {
			t.Errorf("a create answered %+v", e)
		}
		for _, call := range [][2]string{{"POST", "/login"}, {"GET", ""}, {"GET", "/login/x"}} {
			var e fleet.Error
			c.call(call[0], accountsPath+call[1], "", 501, &e)
			if e.Reason != fleet.ReasonRuntimeUnavailable || !strings.Contains(e.Message, reason) {
				t.Errorf("%s %s: %+v", call[0], call[1], e)
			}
		}
	}
	if len(r.starts()) != 0 {
		t.Error("a process was started")
	}
}
