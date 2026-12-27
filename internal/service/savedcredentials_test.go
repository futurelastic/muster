package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/drivers/stub"
)

// muster #628: what the service makes of a revoking sign-out and of the saved
// token files — the parameters it passes on, what it refuses itself, and the one
// audit line. The driver's own rules are tested beside the driver.

const (
	revokedDigest = "c-aaaaaaaaaaaa"
	removedDigest = "c-0123456789ab"
)

// revokerDriver is a runtime whose sign-out revokes.
type revokerDriver struct{ managerDriver }

func (m *revokerDriver) RevokeLogin(_ context.Context, provider string, req driver.RevokeRequest) (fleet.CredentialRemoval, string, error) {
	out := fleet.CredentialRemoval{Provider: provider, Kind: fleet.CredentialSubscription, Removed: true,
		AccountID: req.Account, LoginKind: fleet.LoginKindInteractive, State: fleet.LoginSignedOut,
		Account: &fleet.RuntimeCredentialAccount{Email: "person@example.invalid"}}
	if err := m.note("revoke " + provider + " " + req.Account + " " + strconv.FormatBool(req.Confirmed)); err != nil {
		return out, revokedDigest, err
	}
	return out, revokedDigest, nil
}

func revokeServer(t *testing.T) (*httptest.Server, *revokerDriver) {
	t.Helper()
	svc := New("testbox")
	md := &revokerDriver{managerDriver: managerDriver{Driver: stub.Driver{DeadlineMs: 1000}}}
	if err := svc.RegisterLocalDriver("rt", md); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewMux(svc, Config{Principals: []Principal{credHolder}}))
	t.Cleanup(srv.Close)
	return srv, md
}

func auditLines(log, action string) []string {
	var out []string
	for _, line := range strings.Split(log, "\n") {
		if strings.Contains(line, "action="+action) {
			out = append(out, line)
		}
	}
	return out
}

func TestCredentials_SignOutPassesAccountAndConfirmation(t *testing.T) {
	srv, md := revokeServer(t)
	const route = "/v1/runtimes/rt/credentials/anthropic/subscription"
	for query, want := range map[string]string{
		"":                                     "revoke anthropic  false",
		"?confirmRevoke=1&account=a-1":         "revoke anthropic a-1 false",
		"?confirmRevoke=true&account=_primary": "revoke anthropic _primary true",
	} {
		if code, body := credDo(t, srv, "tok-cred", "DELETE", route+query, ""); code != http.StatusOK {
			t.Fatalf("%q: status %d: %s", query, code, body)
		}
		if got := md.called(); got[len(got)-1] != want {
			t.Errorf("%q: the driver saw %q, want %q", query, got[len(got)-1], want)
		}
	}
	before := len(md.called())
	if code, _ := credDo(t, srv, "tok-cred", "DELETE", route+"?confirmRevoke=true&machine=other", ""); code != http.StatusNotImplemented {
		t.Errorf("another machine's sign-out: status %d", code)
	}
	if len(md.called()) != before {
		t.Error("a sign-out naming another machine reached the driver")
	}
}

func TestCredentials_ADriverWithoutRevokeSignsOutAsBefore(t *testing.T) {
	srv, md := credServer(t, credHolder)
	const route = "/v1/runtimes/rt/credentials/openai/subscription"
	code, body := credDo(t, srv, "tok-cred", "DELETE", route, "")
	if code != http.StatusOK || strings.TrimSpace(string(body)) != `{"provider":"openai","kind":"subscription","removed":true}` {
		t.Fatalf("sign-out = %d %s", code, body)
	}
	// A named account is refused rather than ignored.
	if code, body := credDo(t, srv, "tok-cred", "DELETE", route+"?account=a-1", ""); code != http.StatusBadRequest {
		t.Fatalf("sign-out of a named account = %d %s", code, body)
	}
	if got := md.called(); len(got) != 1 {
		t.Errorf("the driver saw %v", got)
	}
}

func TestCredentials_SignOutAndSavedRemoveAuditOnce(t *testing.T) {
	logs := captureCredLog(t)
	srv, _ := revokeServer(t)
	credDo(t, srv, "tok-cred", "DELETE",
		"/v1/runtimes/rt/credentials/anthropic/subscription?confirmRevoke=true&account=a-1", "")
	credDo(t, srv, "tok-cred", "DELETE", "/v1/runtimes/rt/saved-credentials/"+removedDigest+"?force=true", "")

	for action, wants := range map[string][]string{
		"sign-out":     {`actor="`, "kind=subscription", "account=" + revokedDigest, "login=interactive"},
		"saved-remove": {`actor="`, "digest=" + removedDigest, "kind=long-lived-token"},
	} {
		lines := auditLines(logs(), action)
		if len(lines) != 1 {
			t.Fatalf("%s: %d audit lines: %v", action, len(lines), lines)
		}
		for _, want := range wants {
			if !strings.Contains(lines[0], want) {
				t.Errorf("%s: %q lacks %q", action, lines[0], want)
			}
		}
	}
	if strings.Contains(logs(), "person@example.invalid") {
		t.Error("an address was logged")
	}
}

// What a caller puts in the digest's place never reaches the driver or the log.
func TestCredentials_SavedRemoveTakesOnlyADigest(t *testing.T) {
	logs := captureCredLog(t)
	srv, md := credServer(t, credHolder)
	const token = "sk-ant-oat01-pasted-where-a-digest-goes"
	code, body := credDo(t, srv, "tok-cred", "DELETE", "/v1/runtimes/rt/saved-credentials/"+token, "")
	if code != http.StatusNotFound || len(md.called()) != 0 {
		t.Fatalf("status %d, driver saw %v: %s", code, md.called(), body)
	}
	if strings.Contains(logs(), "sk-ant") {
		t.Errorf("the path segment was logged: %s", logs())
	}
}

func TestCredentials_SavedListNamesItsMachineAndRuntime(t *testing.T) {
	srv, _ := credServer(t, credHolder)
	code, body := credDo(t, srv, "tok-cred", "GET", "/v1/runtimes/rt/saved-credentials", "")
	var got fleet.SavedCredentials
	if code != http.StatusOK || json.Unmarshal(body, &got) != nil || got.Machine != "testbox" || got.Runtime != "rt" ||
		!got.Complete || !strings.Contains(string(body), `"credentials":[]`) {
		t.Fatalf("list = %d %s", code, body)
	}
	if code, _ := credDo(t, srv, "tok-cred", "GET", "/v1/runtimes/plain/saved-credentials", ""); code != http.StatusNotImplemented {
		t.Errorf("a runtime that keeps none: status %d", code)
	}
}
