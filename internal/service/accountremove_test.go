package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/drivers/stub"
)

// muster #796: the remove route. The driver is a stub; what is under test is
// who may call it, what reaches the driver, the audit line and the gap a paced
// relaunch leaves.

const goneAccountDigest = "c-0123456789ab"

type removerDriver struct {
	accountDriver
	mu    sync.Mutex
	calls []string
}

func (d *removerDriver) RemoveAccount(_ context.Context, id string, req driver.AccountRemoveRequest) (fleet.AccountRemoval, string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls = append(d.calls, id+" new="+req.NewDefault+" none="+map[bool]string{true: "true", false: "false"}[req.NoDefault])
	if id == "busy" {
		return fleet.AccountRemoval{}, goneAccountDigest, &fleet.Error{Kind: fleet.ErrorConflict, Reason: fleet.ReasonAccountInUse,
			Sessions: []fleet.SessionRef{{Machine: "testbox", ID: "s1", Name: "one"}}, Message: "sessions are bound to this account"}
	}
	return fleet.AccountRemoval{ID: id, Removed: true, Default: req.NewDefault}, goneAccountDigest, nil
}

func (d *removerDriver) called() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.calls...)
}

var _ driver.AccountRemover = (*removerDriver)(nil)

func removeServer(t *testing.T, cfg Config) (*httptest.Server, *Service, *removerDriver) {
	t.Helper()
	svc := New("testbox")
	rd := &removerDriver{accountDriver: accountDriver{Driver: stub.Driver{DeadlineMs: 1000}}}
	for rt, d := range map[fleet.RuntimeId]driver.Driver{"rt": rd, "one": &signInDriver{Driver: stub.Driver{DeadlineMs: 1000}}} {
		if err := svc.RegisterLocalDriver(rt, d); err != nil {
			t.Fatal(err)
		}
	}
	srv := httptest.NewServer(NewMux(svc, cfg))
	t.Cleanup(srv.Close)
	return srv, svc, rd
}

func TestAccounts_RemoveNeedsTheCredentialsGrantAndAuditsOnce(t *testing.T) {
	logged := captureCredLog(t)
	srv, _, rd := removeServer(t, Config{Principals: []Principal{credHolder, credReadOnly, credEverythingElse}})

	for _, who := range []string{"tok-read", "tok-other"} {
		if code, body := credDo(t, srv, who, "DELETE", "/v1/runtimes/rt/accounts/a1", ""); code != http.StatusUnauthorized {
			t.Errorf("%s removed an account: %d %s", who, code, body)
		}
	}
	if code, body := credDo(t, srv, "tok-cred", "DELETE", "/v1/runtimes/rt/accounts/a1?machine=peer", ""); code != http.StatusNotImplemented {
		t.Errorf("another machine: %d %s", code, body)
	}
	if code, body := credDo(t, srv, "tok-cred", "DELETE", "/v1/runtimes/one/accounts/a1", ""); code != http.StatusNotImplemented {
		t.Errorf("a runtime that removes none: %d %s", code, body)
	}
	for _, q := range []string{"newDefault=", "noDefault=yes", "noDefault=", "newDefault=a2&newDefault=a3", "noDefault=true&noDefault=true"} {
		if code, body := credDo(t, srv, "tok-cred", "DELETE", "/v1/runtimes/rt/accounts/a1?"+q, ""); code != http.StatusBadRequest {
			t.Errorf("query %q: %d %s", q, code, body)
		}
	}
	if got := rd.called(); len(got) != 0 {
		t.Fatalf("a refused request reached the driver: %v", got)
	}
	before := strings.Count(logged(), "action=remove-account")

	code, body := credDo(t, srv, "tok-cred", "DELETE", "/v1/runtimes/rt/accounts/a1?newDefault=a2", "")
	var out fleet.AccountRemoval
	if code != http.StatusOK || json.Unmarshal(body, &out) != nil || !out.Removed || out.ID != "a1" || out.Default != "a2" {
		t.Fatalf("remove: %d %s", code, body)
	}
	if got := rd.called(); len(got) != 1 || got[0] != "a1 new=a2 none=false" {
		t.Errorf("driver calls: %v", got)
	}
	lines := logged()
	if n := strings.Count(lines, "action=remove-account"); n != before+1 {
		t.Errorf("%d audit line(s) for one remove:\n%s", n-before, lines)
	}
	want := "route=DELETE /v1/runtimes/{runtime}/accounts/{id} target=testbox/rt account=" + goneAccountDigest +
		" action=remove-account outcome=performed"
	if !strings.Contains(lines, want) || !strings.Contains(lines, "operator") {
		t.Errorf("no audit line %q by the operator in:\n%s", want, lines)
	}

	code, body = credDo(t, srv, "tok-cred", "DELETE", "/v1/runtimes/rt/accounts/busy?noDefault=true", "")
	var refusal struct {
		Error fleet.Error `json:"error"`
	}
	if code != http.StatusConflict || json.Unmarshal(body, &refusal) != nil || !strings.Contains(string(body), `"sessions"`) {
		t.Errorf("bound account: %d %s", code, body)
	}
}

func TestAccounts_RemoveSeesASessionARelaunchHasClosed(t *testing.T) {
	srv, svc, rd := removeServer(t, Config{Principals: []Principal{credHolder}})
	run := &relaunchRun{ID: "r1", Runtime: "rt", Status: fleet.RelaunchRunning, Rows: []*relaunchRow{
		{ID: "gap", Name: "moving", Account: "a1", State: fleet.RelaunchRowCreating, Closed: true},
		{ID: "own", Name: "bare", State: fleet.RelaunchRowCreating, Closed: true},
		{ID: "up", Name: "still up", Account: "a2", State: fleet.RelaunchRowWaiting},
		{ID: "done", Name: "over", Account: "a2", State: fleet.RelaunchRowResumed, Closed: true},
		// A close nobody has answered: the session may be gone already (muster #828).
		{ID: "shut", Name: "unanswered", Account: "a3", State: fleet.RelaunchRowClosing},
	}}
	svc.relaunch.mu.Lock()
	svc.relaunch.runs = append(svc.relaunch.runs, run)
	svc.relaunch.mu.Unlock()

	code, body := credDo(t, srv, "tok-cred", "DELETE", "/v1/runtimes/rt/accounts/a1", "")
	if code != http.StatusConflict || !strings.Contains(string(body), `"moving"`) || !strings.Contains(string(body), fleet.ReasonAccountInUse) {
		t.Errorf("an account a relaunch is coming back to: %d %s", code, body)
	}
	// A row bound to no account runs on the machine's own sign-in.
	code, body = credDo(t, srv, "tok-cred", "DELETE", "/v1/runtimes/rt/accounts/_primary", "")
	if code != http.StatusConflict || !strings.Contains(string(body), `"bare"`) {
		t.Errorf("the own sign-in under a relaunch: %d %s", code, body)
	}
	code, body = credDo(t, srv, "tok-cred", "DELETE", "/v1/runtimes/rt/accounts/a3", "")
	if code != http.StatusConflict || !strings.Contains(string(body), `"unanswered"`) {
		t.Errorf("an account under a close nobody answered: %d %s", code, body)
	}
	if got := rd.called(); len(got) != 0 {
		t.Fatalf("the driver was asked to remove under a relaunch: %v", got)
	}
	if code, body := credDo(t, srv, "tok-cred", "DELETE", "/v1/runtimes/rt/accounts/a2", ""); code != http.StatusOK {
		t.Errorf("a row not between close and create blocks a remove: %d %s", code, body)
	}
}
