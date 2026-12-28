package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/drivers/stub"
)

// swDriver can switch model and effort, so the routes (muster #526) can be
// exercised without a multiplexer. It records what it was asked for.
type swDriver struct {
	stub.Driver
	support *fleet.SwitchSupport
	calls   []string
	receipt fleet.DeliveryReceipt
}

func (d *swDriver) Capabilities() fleet.DriverCapabilities {
	c := d.Driver.Capabilities()
	c.Switch = d.support
	return c
}

func (d *swDriver) SwitchModel(_ context.Context, _ fleet.Request, _ fleet.SessionRef, v string) (fleet.DeliveryReceipt, error) {
	d.calls = append(d.calls, "model:"+v)
	return d.receipt, nil
}

func (d *swDriver) SwitchEffort(_ context.Context, _ fleet.Request, _ fleet.SessionRef, v string) (fleet.DeliveryReceipt, error) {
	d.calls = append(d.calls, "effort:"+v)
	return d.receipt, nil
}

var _ driver.Switcher = (*swDriver)(nil)

func newSwDriver() *swDriver {
	return &swDriver{
		Driver: stub.Driver{DeadlineMs: 1000},
		support: &fleet.SwitchSupport{
			Model:  &fleet.SwitchValues{Values: []string{"opus", "sonnet"}},
			Effort: &fleet.SwitchValues{Values: []string{"low", "high"}},
		},
		receipt: fleet.DeliveryReceipt{Outcome: fleet.OutcomeSubmitted},
	}
}

func swRequest(t *testing.T, srv *httptest.Server, token, verb, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/machines/testbox/sessions/s1/"+verb, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

func TestSwitch_AcceptedValueReachesTheDriverAndAnswersTheReceipt(t *testing.T) {
	d := newSwDriver()
	srv := rcServer(t, d, Config{Token: testToken, AllowLocalMutations: true})

	code, raw := swRequest(t, srv, testToken, "model", `{"model":"sonnet"}`)
	if code != http.StatusOK || !strings.Contains(raw, `"outcome":"submitted"`) {
		t.Fatalf("model → %d %s, want 200 submitted", code, raw)
	}
	code, raw = swRequest(t, srv, testToken, "effort", `{"effort":"high"}`)
	if code != http.StatusOK || !strings.Contains(raw, `"outcome":"submitted"`) {
		t.Fatalf("effort → %d %s, want 200 submitted", code, raw)
	}
	if len(d.calls) != 2 || d.calls[0] != "model:sonnet" || d.calls[1] != "effort:high" {
		t.Fatalf("driver saw %v", d.calls)
	}
}

func TestSwitch_ARefusedReceiptIsStillA200(t *testing.T) {
	d := newSwDriver()
	d.receipt = fleet.DeliveryReceipt{Outcome: fleet.OutcomeRefused, Reason: "the session is working"}
	srv := rcServer(t, d, Config{Token: testToken, AllowLocalMutations: true})
	code, raw := swRequest(t, srv, testToken, "model", `{"model":"opus"}`)
	if code != http.StatusOK || !strings.Contains(raw, `"outcome":"refused"`) {
		t.Fatalf("→ %d %s, want 200 refused", code, raw)
	}
}

// A value outside the advertised set, or one that is not a plain token, is
// refused with the stable reason and never reaches the driver. The second kind
// is the one that matters: the value is typed into the session.
func TestSwitch_ValueOutsideTheSetIsRefusedBeforeTheDriver(t *testing.T) {
	d := newSwDriver()
	srv := rcServer(t, d, Config{Token: testToken, AllowLocalMutations: true})
	for _, body := range []string{
		`{"model":"haiku"}`,        // not offered
		`{"model":"Sonnet"}`,       // exact match, no case folding
		`{"model":"opus\n/clear"}`, // newline: a second command
		`{"model":"opus /exit"}`,   // space
		`{"model":"/clear"}`,       // leading slash
		`{"model":"-x"}`,           // leading dash
		`{"model":""}`, `{}`, `{"model":null}`, `{"model":3}`,
		`not json`,
	} {
		code, raw := swRequest(t, srv, testToken, "model", body)
		if code != http.StatusBadRequest {
			t.Errorf("%s → %d %s, want 400", body, code, raw)
			continue
		}
		if body != `not json` && !strings.Contains(raw, fleet.ReasonSwitchValueNotOffered) {
			t.Errorf("%s → %s, want reason %s", body, raw, fleet.ReasonSwitchValueNotOffered)
		}
	}
	// Each setting checks its own list: an effort value is not a model.
	if code, raw := swRequest(t, srv, testToken, "model", `{"model":"high"}`); code != http.StatusBadRequest {
		t.Errorf("an effort value as a model → %d %s, want 400", code, raw)
	}
	if len(d.calls) != 0 {
		t.Fatalf("a refused value reached the driver: %v", d.calls)
	}
}

// A runtime without the capability: no interface at all, an interface with no
// declaration, and a declaration for the other setting only.
func TestSwitch_RuntimeWithoutTheCapabilityIsUnsupported(t *testing.T) {
	plain := rcServer(t, &stub.Driver{DeadlineMs: 1000}, Config{Token: testToken, AllowLocalMutations: true})
	code, raw := swRequest(t, plain, testToken, "model", `{"model":"opus"}`)
	if code != http.StatusNotImplemented || !strings.Contains(raw, fleet.ReasonSwitchUnsupported) {
		t.Fatalf("no interface → %d %s, want 501 %s", code, raw, fleet.ReasonSwitchUnsupported)
	}

	d := newSwDriver()
	d.support = &fleet.SwitchSupport{Model: &fleet.SwitchValues{Values: []string{"opus"}}}
	srv := rcServer(t, d, Config{Token: testToken, AllowLocalMutations: true})
	code, raw = swRequest(t, srv, testToken, "effort", `{"effort":"low"}`)
	if code != http.StatusNotImplemented || !strings.Contains(raw, fleet.ReasonSwitchUnsupported) {
		t.Fatalf("effort undeclared → %d %s, want 501", code, raw)
	}
	d.support = nil
	code, raw = swRequest(t, srv, testToken, "model", `{"model":"opus"}`)
	if code != http.StatusNotImplemented {
		t.Fatalf("nothing declared → %d %s, want 501", code, raw)
	}
	if len(d.calls) != 0 {
		t.Fatalf("an unsupported call reached the driver: %v", d.calls)
	}
}

// Each verb is its own grant; send, human-relay and every other grant imply
// neither, and holding one does not give the other.
func TestSwitch_EachVerbIsItsOwnGrant(t *testing.T) {
	d := newSwDriver()
	var rest []Grant
	for _, g := range Grants() {
		if g != GrantModel && g != GrantEffort {
			rest = append(rest, g)
		}
	}
	srv := rcServer(t, d, Config{Principals: []Principal{
		{Name: "everything-else", Token: "tok-other", Grants: rest},
		{Name: "model-only", Token: "tok-model", Grants: []Grant{GrantRead, GrantModel}},
		{Name: "effort-only", Token: "tok-effort", Grants: []Grant{GrantRead, GrantEffort}},
	}})

	for _, tc := range []struct{ token, verb, body string }{
		{"tok-other", "model", `{"model":"opus"}`},
		{"tok-other", "effort", `{"effort":"low"}`},
		{"tok-model", "effort", `{"effort":"low"}`},
		{"tok-effort", "model", `{"model":"opus"}`},
	} {
		code, raw := swRequest(t, srv, tc.token, tc.verb, tc.body)
		if code != http.StatusUnauthorized || !strings.Contains(raw, "grant") {
			t.Errorf("%s on %s → %d %s, want 401 naming the grant", tc.token, tc.verb, code, raw)
		}
	}
	if len(d.calls) != 0 {
		t.Fatalf("a refused call reached the driver: %v", d.calls)
	}
	if code, raw := swRequest(t, srv, "tok-model", "model", `{"model":"opus"}`); code != http.StatusOK {
		t.Errorf("model grant → %d %s, want 200", code, raw)
	}
	if code, raw := swRequest(t, srv, "tok-effort", "effort", `{"effort":"low"}`); code != http.StatusOK {
		t.Errorf("effort grant → %d %s, want 200", code, raw)
	}
}

func TestSwitch_LegacyModeReportsTheGrantsOnlyUnderLocalMutations(t *testing.T) {
	for _, allow := range []bool{false, true} {
		srv := rcServer(t, &stub.Driver{DeadlineMs: 1000}, Config{Token: testToken, AllowLocalMutations: allow})
		_, report := whoami(t, srv, testToken, "")
		for _, g := range []Grant{GrantModel, GrantEffort} {
			if got := hasGrant(report.Grants, g); got != allow {
				t.Errorf("AllowLocalMutations=%v: whoami lists %s = %v", allow, g, got)
			}
		}
	}
}

// The runtime's advertisement reaches GET /v1/runtimes.
func TestSwitch_CapabilityIsAdvertisedOnRuntimes(t *testing.T) {
	srv := rcServer(t, newSwDriver(), Config{Token: testToken, AllowLocalMutations: true})
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/v1/runtimes", nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(raw), `"switch":{"model":{"values":["opus","sonnet"]},"effort":{"values":["low","high"]}}`) {
		t.Fatalf("runtimes = %s, want capabilities.switch", raw)
	}
}

// dataSwitcher is a driver that hands a value to its runtime as data (muster
// #936).
type dataSwitcher struct{ *swDriver }

func (dataSwitcher) SwitchesByData() {}

// What is typed into a session stays a plain token, also when such a value is
// listed. A runtime that takes a value as data is given what it lists, and only
// that; a model switch that dropped the effort level leaves none reported.
func TestSwitch_AProviderModelID(t *testing.T) {
	listed := &fleet.SwitchSupport{Model: &fleet.SwitchValues{Values: []string{"x/y", "a b"}}}
	cfg := Config{Token: testToken, AllowLocalMutations: true}

	typed := newSwDriver()
	typed.support = listed
	code, raw := swRequest(t, rcServer(t, typed, cfg), testToken, "model", `{"model":"x/y"}`)
	if code != http.StatusBadRequest || !strings.Contains(raw, string(fleet.ReasonSwitchValueNotOffered)) || len(typed.calls) != 0 {
		t.Fatalf("a typed runtime answered x/y with %d %s, driver saw %v", code, raw, typed.calls)
	}

	data := dataSwitcher{newSwDriver()}
	data.support = listed
	srv := rcServer(t, data, cfg)
	if code, raw := swRequest(t, srv, testToken, "model", `{"model":"x/y"}`); code != http.StatusOK {
		t.Fatalf("x/y → %d %s", code, raw)
	}
	for _, value := range []string{"x/z", "a b", ""} {
		if code, raw := swRequest(t, srv, testToken, "model", `{"model":`+strconv.Quote(value)+`}`); code != http.StatusBadRequest {
			t.Fatalf("%q → %d %s, want 400", value, code, raw)
		}
	}
	if len(data.calls) != 1 || data.calls[0] != "model:x/y" {
		t.Fatalf("driver saw %v", data.calls)
	}
}
