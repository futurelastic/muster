package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/createpolicy"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/drivers/remote"
	"github.com/futurelastic/muster/internal/drivers/stub"
	"github.com/futurelastic/muster/internal/sessionenv"
)

// muster #1040: POST /v1/machines/{machine}/runtimes/{runtime}/tool-servers/check
// behind the real mux. Stub drivers stand in for a runtime that can answer a
// check; the remote driver and a second service stand in for a peer.

// tscDriver is a runtime that translates a portable definition, optionally
// confines, and answers tool server checks. Its markers and per-session results
// are the test's to set.
type tscDriver struct {
	confinedDriver
	markers  []string
	parts    *fleet.AgentSpecParts // nil: every optional part declared
	weak     bool                  // cannot confine a session
	mu       sync.Mutex
	calls    int
	sessions []fleet.SessionSpec
	results  func([]fleet.SessionSpec) []driver.ToolServerCheckResult
}

func newTSCDriver() *tscDriver {
	return &tscDriver{confinedDriver: confinedDriver{carryDriverImpl{Driver: stub.Driver{DeadlineMs: 1000}}}}
}

func (d *tscDriver) Capabilities() fleet.DriverCapabilities {
	var c fleet.DriverCapabilities
	if d.weak {
		c = d.confinedDriver.carryDriverImpl.Capabilities()
		c.Source = fleet.CapabilitiesObserved
	} else {
		c = d.confinedDriver.Capabilities()
	}
	c.SupportsAgentSpec = fleet.Declared(true)
	if d.parts != nil {
		c.AgentSpecParts = d.parts
	} else {
		c.AgentSpecParts = &fleet.AgentSpecParts{Commands: true, McpServers: true, Plugins: true}
	}
	return c
}

func (d *tscDriver) ToolServerCheckMarkers() []string { return d.markers }

func (d *tscDriver) CheckToolServers(_ context.Context, sessions []fleet.SessionSpec) []driver.ToolServerCheckResult {
	d.mu.Lock()
	d.calls++
	d.sessions = append(d.sessions, sessions...)
	fn := d.results
	d.mu.Unlock()
	if fn != nil {
		return fn(sessions)
	}
	out := make([]driver.ToolServerCheckResult, len(sessions))
	for i, s := range sessions {
		var names []string
		if s.AgentSpec != nil {
			names = s.AgentSpec.McpServers
		}
		rows := make([]fleet.ToolServerRow, len(names))
		for j, n := range names {
			rows[j] = fleet.ToolServerRow{
				Name:      n,
				Available: fleet.ToolServerJudgement{State: fleet.ToolServerStateYes},
				Reachable: fleet.ToolServerJudgement{State: fleet.ToolServerStateYes, Evidence: fleet.ToolServerEvidenceAnswered},
			}
		}
		out[i] = driver.ToolServerCheckResult{Rows: rows}
	}
	return out
}

func (d *tscDriver) recorded() (int, []fleet.SessionSpec) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.calls, append([]fleet.SessionSpec(nil), d.sessions...)
}

// agentOnlyDriver translates a definition but has no tool server check: the
// service answers `runtime-cannot-tell`.
type agentOnlyDriver struct{ carryDriverImpl }

func (d *agentOnlyDriver) Capabilities() fleet.DriverCapabilities {
	c := d.carryDriverImpl.Capabilities()
	c.Source = fleet.CapabilitiesObserved
	c.SupportsAgentSpec = fleet.Declared(true)
	c.AgentSpecParts = &fleet.AgentSpecParts{Commands: true, McpServers: true, Plugins: true}
	return c
}

// tscRelay is a peer driver that records the forwarded check and answers the
// outcome the test configures.
type tscRelay struct {
	stub.Driver
	mu      sync.Mutex
	got     []fleet.ToolServerCheckRequest
	outcome driver.ToolServerRelayOutcome
}

func (r *tscRelay) RelayToolServerCheck(_ context.Context, _ fleet.Request, _ fleet.RuntimeId, req fleet.ToolServerCheckRequest) driver.ToolServerRelayOutcome {
	r.mu.Lock()
	r.got = append(r.got, req)
	out := r.outcome
	r.mu.Unlock()
	return out
}

func (r *tscRelay) forwarded() []fleet.ToolServerCheckRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]fleet.ToolServerCheckRequest(nil), r.got...)
}

func tscStart(t *testing.T, svc *Service, ps []Principal, policy createpolicy.Policy) *httptest.Server {
	t.Helper()
	if policy != nil {
		if err := svc.SetCreatePolicy(policy); err != nil {
			t.Fatal(err)
		}
	}
	cfg := Config{Principals: ps}
	if len(ps) == 0 {
		cfg = Config{Token: testToken, AllowLocalMutations: true}
	}
	srv := httptest.NewServer(NewMux(svc, cfg))
	t.Cleanup(srv.Close)
	return srv
}

func tscPost(t *testing.T, srv *httptest.Server, token, machine, runtime, body string, hdr map[string]string) (int, []byte) {
	t.Helper()
	url := srv.URL + "/v1/machines/" + machine + "/runtimes/" + runtime + "/tool-servers/check"
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, raw
}

func tscAnswer(t *testing.T, raw []byte) fleet.ToolServerCheck {
	t.Helper()
	var c fleet.ToolServerCheck
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatalf("decode answer %s: %v", raw, err)
	}
	return c
}

func tscRow(t *testing.T, c fleet.ToolServerCheck, name string) fleet.ToolServerRow {
	t.Helper()
	for _, r := range c.Servers {
		if r.Name == name {
			return r
		}
	}
	t.Fatalf("no row named %q in %+v", name, c.Servers)
	return fleet.ToolServerRow{}
}

func tscAll(rows []fleet.ToolServerRow, state fleet.ToolServerState, reason fleet.ToolServerReason) error {
	for _, r := range rows {
		if r.Available.State != state || r.Available.Reason != reason {
			return fmt.Errorf("%s available = %+v, want %s/%s", r.Name, r.Available, state, reason)
		}
		if r.Reachable.State != state || r.Reachable.Reason != reason {
			return fmt.Errorf("%s reachable = %+v, want %s/%s", r.Name, r.Reachable, state, reason)
		}
	}
	return nil
}

const tscBaseSpec = `"agentSpec":{"name":"pilot","mcpServers":["cards"]}`

func tscBody(extra string) string { return "{" + tscBaseSpec + extra + "}" }

func tscMachineRows(body []byte, t *testing.T) fleet.ToolServerCheck {
	t.Helper()
	c := tscAnswer(t, body)
	if c.CheckedAt != nil {
		t.Errorf("top-level checkedAt = %v, want absent when the owning machine did not answer", c.CheckedAt)
	}
	return c
}

// Request checks: a bad shape is a 400 with the create's own message, and the
// fields this route does not define are refused rather than ignored.
func TestToolServerCheck_RefusesWhatACreateRefuses(t *testing.T) {
	_, _, _, srv := agentSpecServer(t, nil, nil)

	base := `"agentSpec":{"name":"researcher","mcpServers":["cards"]}`
	cases := []struct {
		name   string
		fields string
	}{
		{"misspelt permissionMode", base + `,"permissionMode":"sometimes"`},
		{"bad sandbox", base + `,"sandbox":{"network":"sometimes"}`},
		{"bad posture", base + `,"posture":{"attendance":"sometimes"}`},
		{"posture with sandbox", base + `,"posture":{"attendance":"attended"},"sandbox":{}}`},
		{"posture with permissionMode", base + `,"posture":{"attendance":"attended"},"permissionMode":"plan"`},
		{"access with posture", `"agentSpec":{"name":"researcher","mcpServers":["cards"],"access":"sandboxed"},"posture":{"attendance":"attended"}`},
		{"access with sandbox", `"agentSpec":{"name":"researcher","mcpServers":["cards"],"access":"allow"},"sandbox":{}`},
		{"access with permissionMode", `"agentSpec":{"name":"researcher","mcpServers":["cards"],"access":"ask"},"permissionMode":"plan"`},
		{"bad definition", `"agentSpec":{"name":"Not Valid","mcpServers":["cards"]}`},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			createCode, createErr, createRaw := specCreate(t, srv, fmt.Sprintf("tsc-refuse-%d", i), "confined", tc.fields)
			if createCode != http.StatusBadRequest {
				t.Fatalf("create = %d %s, want 400", createCode, createRaw)
			}
			code, raw := tscPost(t, srv, testToken, "testbox", "confined", "{"+tc.fields+"}", nil)
			if code != http.StatusBadRequest {
				t.Fatalf("check = %d %s, want 400", code, raw)
			}
			got := postureErr(t, string(raw))
			if got.Kind != fleet.ErrorInvalid {
				t.Errorf("kind = %q, want invalid", got.Kind)
			}
			if got.Message != createErr.Message {
				t.Errorf("message = %q\nwant create's  %q", got.Message, createErr.Message)
			}
		})
	}

	own := []struct {
		name   string
		body   string
		want   string
		status int
	}{
		{"unknown field", tscBody(`,"handler":"x"`), "malformed JSON body", http.StatusBadRequest},
		{"marker", tscBody(`,"marker":"m"`), "malformed JSON body", http.StatusBadRequest},
		{"sleepAfter", tscBody(`,"sleepAfter":10`), "malformed JSON body", http.StatusBadRequest},
		{"malformed JSON", `{`, "malformed JSON body", http.StatusBadRequest},
		{"missing agentSpec", `{}`, "agentSpec is required", http.StatusBadRequest},
		{"empty servers", `{"agentSpec":{"name":"pilot","mcpServers":[]}}`, "must name at least one tool server", http.StatusBadRequest},
		{"missing servers", `{"agentSpec":{"name":"pilot"}}`, "must name at least one tool server", http.StatusBadRequest},
		{"oversized", `{"agentSpec":{"name":"pilot","mcpServers":["cards"],"prompt":"` +
			strings.Repeat("x", 1<<20+64) + `"}}`, "over the 1 MiB limit", http.StatusRequestEntityTooLarge},
	}
	for _, tc := range own {
		t.Run(tc.name, func(t *testing.T) {
			code, raw := tscPost(t, srv, testToken, "testbox", "confined", tc.body, nil)
			if code != tc.status {
				t.Fatalf("check = %d %s, want %d", code, raw, tc.status)
			}
			got := postureErr(t, string(raw))
			if got.Kind != fleet.ErrorInvalid || !strings.Contains(got.Message, tc.want) {
				t.Errorf("error = %+v, want invalid naming %q", got, tc.want)
			}
		})
	}
}

func TestToolServerCheck_RuntimesThatCannotAnswer(t *testing.T) {
	t.Run("enabled runtime that is unavailable", func(t *testing.T) {
		svc := New("testbox")
		b := &lateBuild{}
		b.set(nil, &driver.UnavailableError{Cause: fleet.CauseNotInstalled, Err: errors.New("not found")})
		stop := svc.StartOptionalRuntime(context.Background(), optional(b))
		defer stop()
		srv := tscStart(t, svc, nil, nil)

		code, raw := tscPost(t, srv, testToken, "testbox", "rt-late",
			`{"agentSpec":{"name":"pilot","mcpServers":["cards"]}}`, nil)
		if code != http.StatusOK {
			t.Fatalf("status = %d %s", code, raw)
		}
		c := tscAnswer(t, raw)
		if err := tscAll(c.Servers, fleet.ToolServerStateNotKnown, fleet.ReasonToolServerRuntimeUnavailable); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("registered runtime that refuses", func(t *testing.T) {
		svc := New("testbox")
		if err := svc.RegisterLocalDriver("rt-refuse",
			&engineRefusalDriver{engineDriver{Driver: stub.Driver{DeadlineMs: 200}, engine: "codex"}}); err != nil {
			t.Fatal(err)
		}
		srv := tscStart(t, svc, nil, nil)

		code, raw := tscPost(t, srv, testToken, "testbox", "rt-refuse",
			`{"agentSpec":{"name":"pilot","mcpServers":["cards"]}}`, nil)
		if code != http.StatusOK {
			t.Fatalf("status = %d %s", code, raw)
		}
		c := tscAnswer(t, raw)
		if err := tscAll(c.Servers, fleet.ToolServerStateNotKnown, fleet.ReasonToolServerRuntimeUnavailable); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("unknown runtime and unknown machine", func(t *testing.T) {
		svc := New("testbox")
		if err := svc.RegisterLocalDriver("confined", newTSCDriver()); err != nil {
			t.Fatal(err)
		}
		srv := tscStart(t, svc, nil, nil)

		code, raw := tscPost(t, srv, testToken, "testbox", "nope",
			`{"agentSpec":{"name":"pilot","mcpServers":["cards"]}}`, nil)
		if code != http.StatusNotFound || postureErr(t, string(raw)).Kind != fleet.ErrorNotFound ||
			postureErr(t, string(raw)).Message != "unknown runtime" {
			t.Fatalf("unknown runtime = %d %s", code, raw)
		}
		code, raw = tscPost(t, srv, testToken, "elsewhere", "confined",
			`{"agentSpec":{"name":"pilot","mcpServers":["cards"]}}`, nil)
		if code != http.StatusNotFound || postureErr(t, string(raw)).Message != "unknown machine" {
			t.Fatalf("unknown machine = %d %s", code, raw)
		}
	})

	t.Run("runtime takes no agentSpec", func(t *testing.T) {
		svc := New("testbox")
		if err := svc.RegisterLocalDriver("stub", &stub.Driver{DeadlineMs: 1000}); err != nil {
			t.Fatal(err)
		}
		srv := tscStart(t, svc, nil, nil)

		code, raw := tscPost(t, srv, testToken, "testbox", "stub",
			`{"agentSpec":{"name":"pilot","mcpServers":["cards"]}}`, nil)
		if code != http.StatusOK {
			t.Fatalf("status = %d %s", code, raw)
		}
		c := tscAnswer(t, raw)
		if c.CheckedAt == nil {
			t.Error("local answer has no checkedAt")
		}
		row := tscRow(t, c, "cards")
		if row.Available.State != fleet.ToolServerStateNo || row.Available.Reason != fleet.ReasonToolServerRuntimeTakesNone {
			t.Errorf("available = %+v, want no/runtime-takes-none", row.Available)
		}
		if row.Reachable.State != fleet.ToolServerStateNotKnown || row.Reachable.Reason != fleet.ReasonToolServerNotAvailable {
			t.Errorf("reachable = %+v, want not-known/not-available", row.Reachable)
		}
	})

	t.Run("runtime translates definitions but cannot tell", func(t *testing.T) {
		svc := New("testbox")
		d := &agentOnlyDriver{carryDriverImpl{Driver: stub.Driver{DeadlineMs: 1000}}}
		if err := svc.RegisterLocalDriver("plain", d); err != nil {
			t.Fatal(err)
		}
		srv := tscStart(t, svc, nil, nil)

		code, raw := tscPost(t, srv, testToken, "testbox", "plain",
			`{"agentSpec":{"name":"pilot","mcpServers":["cards"]}}`, nil)
		if code != http.StatusOK {
			t.Fatalf("status = %d %s", code, raw)
		}
		c := tscAnswer(t, raw)
		if err := tscAll(c.Servers, fleet.ToolServerStateNotKnown, fleet.ReasonToolServerRuntimeCannotTell); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("plugins missing from the declaration", func(t *testing.T) {
		svc := New("testbox")
		d := newTSCDriver()
		d.parts = &fleet.AgentSpecParts{Commands: true, McpServers: true, Plugins: false}
		if err := svc.RegisterLocalDriver("confined", d); err != nil {
			t.Fatal(err)
		}
		srv := tscStart(t, svc, nil, nil)

		code, raw := tscPost(t, srv, testToken, "testbox", "confined",
			`{"agentSpec":{"name":"pilot","mcpServers":["cards"],"plugins":["guard"]}}`, nil)
		if code != http.StatusOK {
			t.Fatalf("status = %d %s", code, raw)
		}
		c := tscAnswer(t, raw)
		row := tscRow(t, c, "cards")
		if row.Available.State != fleet.ToolServerStateNo || row.Available.Reason != fleet.ReasonToolServerRuntimeTakesNone {
			t.Errorf("available = %+v, want no/runtime-takes-none", row.Available)
		}
		if row.Reachable.State != fleet.ToolServerStateNotKnown || row.Reachable.Reason != fleet.ReasonToolServerNotAvailable {
			t.Errorf("reachable = %+v, want not-known/not-available", row.Reachable)
		}
	})

	t.Run("driver refuses the create", func(t *testing.T) {
		svc := New("testbox")
		d := newTSCDriver()
		d.results = func(sessions []fleet.SessionSpec) []driver.ToolServerCheckResult {
			out := make([]driver.ToolServerCheckResult, len(sessions))
			for i := range out {
				out[i] = driver.ToolServerCheckResult{Refused: true}
			}
			return out
		}
		if err := svc.RegisterLocalDriver("confined", d); err != nil {
			t.Fatal(err)
		}
		srv := tscStart(t, svc, nil, nil)

		code, raw := tscPost(t, srv, testToken, "testbox", "confined",
			`{"agentSpec":{"name":"pilot","mcpServers":["cards"]}}`, nil)
		if code != http.StatusOK {
			t.Fatalf("status = %d %s", code, raw)
		}
		c := tscAnswer(t, raw)
		if err := tscAll(c.Servers, fleet.ToolServerStateNotKnown, fleet.ReasonToolServerCreateRefused); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("operator policy refuses the create", func(t *testing.T) {
		svc := New("testbox")
		d := newTSCDriver()
		d.weak = true
		if err := svc.RegisterLocalDriver("plain", d); err != nil {
			t.Fatal(err)
		}
		policy := createpolicy.Policy{{
			Sandbox: &createpolicy.SandboxRule{
				Mode: createpolicy.SandboxRequired,
				Spec: fleet.SandboxSpec{Network: fleet.SandboxNetworkClosed},
			},
		}}
		srv := tscStart(t, svc, nil, policy)

		code, raw := tscPost(t, srv, testToken, "testbox", "plain",
			`{"agentSpec":{"name":"pilot","mcpServers":["cards"]}}`, nil)
		if code != http.StatusOK {
			t.Fatalf("status = %d %s", code, raw)
		}
		c := tscAnswer(t, raw)
		if err := tscAll(c.Servers, fleet.ToolServerStateNotKnown, fleet.ReasonToolServerCreateRefused); err != nil {
			t.Fatal(err)
		}
		if calls, _ := d.recorded(); calls != 0 {
			t.Errorf("checker called %d time(s) for a refused create", calls)
		}
	})

	t.Run("every candidate invalid is the create's 400", func(t *testing.T) {
		svc := New("testbox")
		if err := svc.RegisterLocalDriver("confined", newTSCDriver()); err != nil {
			t.Fatal(err)
		}
		policy := createpolicy.Policy{{Access: fleet.AgentAccessAllow}}
		srv := tscStart(t, svc, nil, policy)

		code, raw := tscPost(t, srv, testToken, "testbox", "confined",
			`{"agentSpec":{"name":"pilot","mcpServers":["cards"]},"posture":{"attendance":"attended"}}`, nil)
		if code != http.StatusBadRequest {
			t.Fatalf("status = %d %s, want 400", code, raw)
		}
		e := postureErr(t, string(raw))
		if e.Kind != fleet.ErrorInvalid || !strings.Contains(e.Message, "createPolicy sets the access") {
			t.Errorf("error = %+v", e)
		}
	})
}

func TestToolServerCheck_MarkerCandidatesMerge(t *testing.T) {
	t.Run("a marker the driver names changes one row", func(t *testing.T) {
		svc := New("testbox")
		d := newTSCDriver()
		d.markers = []string{"m"}
		d.results = func(sessions []fleet.SessionSpec) []driver.ToolServerCheckResult {
			out := make([]driver.ToolServerCheckResult, len(sessions))
			for i, s := range sessions {
				avail := fleet.ToolServerJudgement{State: fleet.ToolServerStateNo, Reason: fleet.ReasonToolServerNotConfigured}
				if s.Marker == "m" {
					avail = fleet.ToolServerJudgement{State: fleet.ToolServerStateYes}
				}
				reach := fleet.ToolServerJudgement{State: fleet.ToolServerStateYes, Evidence: fleet.ToolServerEvidenceAnswered}
				out[i] = driver.ToolServerCheckResult{Rows: []fleet.ToolServerRow{
					{Name: "cards", Available: avail, Reachable: reach},
					{Name: "stable", Available: fleet.ToolServerJudgement{State: fleet.ToolServerStateYes}, Reachable: reach},
				}}
			}
			return out
		}
		if err := svc.RegisterLocalDriver("confined", d); err != nil {
			t.Fatal(err)
		}
		srv := tscStart(t, svc, nil, nil)

		code, raw := tscPost(t, srv, testToken, "testbox", "confined",
			`{"agentSpec":{"name":"pilot","mcpServers":["cards","stable"]}}`, nil)
		if code != http.StatusOK {
			t.Fatalf("status = %d %s", code, raw)
		}
		c := tscAnswer(t, raw)
		cards := tscRow(t, c, "cards")
		if cards.Available.State != fleet.ToolServerStateNotKnown || cards.Available.Reason != fleet.ReasonToolServerDependsOnMarker {
			t.Errorf("cards available = %+v, want depends-on-marker", cards.Available)
		}
		if cards.Reachable.State != fleet.ToolServerStateNotKnown || cards.Reachable.Reason != fleet.ReasonToolServerDependsOnMarker {
			t.Errorf("cards reachable = %+v, want depends-on-marker even though reachable agreed", cards.Reachable)
		}
		stable := tscRow(t, c, "stable")
		if stable.Available.State != fleet.ToolServerStateYes || stable.Reachable.State != fleet.ToolServerStateYes {
			t.Errorf("stable = %+v, want yes on both fields", stable)
		}
		if _, sessions := d.recorded(); len(sessions) != 3 {
			t.Fatalf("checker got %d sessions, want 3 (none, stand-in, m)", len(sessions))
		}
	})

	t.Run("a createPolicy rule scoped by marker changes one row", func(t *testing.T) {
		svc := New("testbox")
		d := newTSCDriver()
		d.weak = true
		if err := svc.RegisterLocalDriver("plain", d); err != nil {
			t.Fatal(err)
		}
		policy := createpolicy.Policy{{
			AppliesTo: sessionenv.Scope{Markers: []string{"m"}},
			Sandbox: &createpolicy.SandboxRule{
				Mode: createpolicy.SandboxRequired,
				Spec: fleet.SandboxSpec{Network: fleet.SandboxNetworkClosed},
			},
		}}
		srv := tscStart(t, svc, nil, policy)

		code, raw := tscPost(t, srv, testToken, "testbox", "plain",
			`{"agentSpec":{"name":"pilot","mcpServers":["cards"]}}`, nil)
		if code != http.StatusOK {
			t.Fatalf("status = %d %s", code, raw)
		}
		c := tscAnswer(t, raw)
		row := tscRow(t, c, "cards")
		if row.Available.State != fleet.ToolServerStateNotKnown || row.Available.Reason != fleet.ReasonToolServerDependsOnMarker {
			t.Errorf("available = %+v, want depends-on-marker", row.Available)
		}
		if row.Reachable.State != fleet.ToolServerStateNotKnown || row.Reachable.Reason != fleet.ReasonToolServerDependsOnMarker {
			t.Errorf("reachable = %+v, want depends-on-marker", row.Reachable)
		}
		_, sessions := d.recorded()
		if len(sessions) != 2 {
			t.Fatalf("checker got %d sessions, want 2 (the marker session was refused)", len(sessions))
		}
		for _, s := range sessions {
			if s.Marker == "m" {
				t.Fatalf("a refused candidate reached the checker: %+v", s)
			}
		}
	})

	t.Run("latest reachable check wins when all candidates agree", func(t *testing.T) {
		svc := New("testbox")
		d := newTSCDriver()
		d.markers = []string{"m"}
		t1 := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
		t2 := t1.Add(time.Minute)
		t3 := t1.Add(2 * time.Minute)
		at := map[string]*time.Time{"": &t1, "muster-tool-server-check-stand-in": &t2, "m": &t3}
		d.results = func(sessions []fleet.SessionSpec) []driver.ToolServerCheckResult {
			out := make([]driver.ToolServerCheckResult, len(sessions))
			for i, s := range sessions {
				yes := fleet.ToolServerJudgement{State: fleet.ToolServerStateYes}
				out[i] = driver.ToolServerCheckResult{Rows: []fleet.ToolServerRow{
					{Name: "cards", Available: yes, Reachable: fleet.ToolServerJudgement{
						State: fleet.ToolServerStateYes, Evidence: fleet.ToolServerEvidenceAnswered, CheckedAt: at[s.Marker],
					}},
					{Name: "silent", Available: yes, Reachable: fleet.ToolServerJudgement{
						State: fleet.ToolServerStateNotKnown, Reason: fleet.ReasonToolServerTimedOut,
					}},
				}}
			}
			return out
		}
		if err := svc.RegisterLocalDriver("confined", d); err != nil {
			t.Fatal(err)
		}
		srv := tscStart(t, svc, nil, nil)

		code, raw := tscPost(t, srv, testToken, "testbox", "confined",
			`{"agentSpec":{"name":"pilot","mcpServers":["cards","silent"]}}`, nil)
		if code != http.StatusOK {
			t.Fatalf("status = %d %s", code, raw)
		}
		c := tscAnswer(t, raw)
		cards := tscRow(t, c, "cards")
		if cards.Reachable.CheckedAt == nil || !cards.Reachable.CheckedAt.Equal(t3) {
			t.Errorf("reachable checkedAt = %v, want the latest %v", cards.Reachable.CheckedAt, t3)
		}
		silent := tscRow(t, c, "silent")
		if silent.Reachable.Reason != fleet.ReasonToolServerTimedOut || silent.Reachable.CheckedAt != nil {
			t.Errorf("silent reachable = %+v, want not-known/timed-out without checkedAt", silent.Reachable)
		}
	})

	t.Run("request keeps only what decides availability", func(t *testing.T) {
		svc := New("testbox")
		d := newTSCDriver()
		if err := svc.RegisterLocalDriver("confined", d); err != nil {
			t.Fatal(err)
		}
		srv := tscStart(t, svc, nil, nil)

		body := `{"agentSpec":{"name":"pilot","prompt":"SECRET","instructions":["a"],` +
			`"knowledge":{"index":"/srv/mem/MEMORY.md","home":"/srv/mem"},"model":"p/m",` +
			`"access":"ask","mcpServers":["cards"],"plugins":["guard"]}}`
		code, raw := tscPost(t, srv, testToken, "testbox", "confined", body, nil)
		if code != http.StatusOK {
			t.Fatalf("status = %d %s", code, raw)
		}
		_, sessions := d.recorded()
		if len(sessions) == 0 {
			t.Fatal("the checker got no session")
		}
		for _, s := range sessions {
			spec := s.AgentSpec
			if spec == nil {
				t.Fatal("session carried no agentSpec")
			}
			if spec.Name != "pilot" || spec.Access != fleet.AgentAccessAsk ||
				len(spec.McpServers) != 1 || spec.McpServers[0] != "cards" ||
				len(spec.Plugins) != 1 || spec.Plugins[0] != "guard" {
				t.Errorf("kept fields changed: %+v", spec)
			}
			if spec.Prompt != "" || len(spec.Instructions) != 0 || spec.Knowledge != nil || spec.Model != "" {
				t.Errorf("dropped fields reached the checker: %+v", spec)
			}
		}
	})
}

func TestToolServerCheck_GrantsAndPins(t *testing.T) {
	t.Run("read is enough including access allow", func(t *testing.T) {
		svc := New("testbox")
		if err := svc.RegisterLocalDriver("confined", newTSCDriver()); err != nil {
			t.Fatal(err)
		}
		srv := tscStart(t, svc, []Principal{
			{Name: "reader", Token: "tok-read", Grants: []Grant{GrantRead}},
			{Name: "nogrant", Token: "tok-none"},
		}, nil)

		body := `{"agentSpec":{"name":"pilot","mcpServers":["cards"],"access":"allow"}}`
		if code, raw := tscPost(t, srv, "tok-read", "testbox", "confined", body, nil); code != http.StatusOK {
			t.Fatalf("read grant = %d %s, want 200", code, raw)
		}
		code, raw := tscPost(t, srv, "tok-none", "testbox", "confined", body, nil)
		if code != http.StatusUnauthorized {
			t.Fatalf("no grant = %d %s, want 401", code, raw)
		}
		if e := postureErr(t, string(raw)); e.Kind != fleet.ErrorUnauthorized {
			t.Errorf("error = %+v, want unauthorized", e)
		}
	})

	t.Run("a pinned principal naming a peer is refused", func(t *testing.T) {
		_, _, _, srv := localOnlyService(t)
		body := `{"agentSpec":{"name":"pilot","mcpServers":["cards"]}}`

		code, raw := tscPost(t, srv, pinnedTok, "otherbox", "fake", body, nil)
		if code != http.StatusUnauthorized {
			t.Fatalf("pinned = %d %s, want 401", code, raw)
		}
		e := postureErr(t, string(raw))
		if e.Kind != fleet.ErrorUnauthorized || e.Reason != fleet.ReasonLocalOnly {
			t.Errorf("error = %+v, want unauthorized/local-only", e)
		}
		// The unrestricted principal reaches the peer; its stub driver has no
		// check relayer, which answers machine-predates-check.
		code, raw = tscPost(t, srv, fleetTok, "otherbox", "fake", body, nil)
		if code != http.StatusOK {
			t.Fatalf("wide = %d %s, want 200", code, raw)
		}
		c := tscMachineRows(raw, t)
		if err := tscAll(c.Servers, fleet.ToolServerStateNotKnown, fleet.ReasonToolServerMachinePredatesCheck); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("a session credential is refused", func(t *testing.T) {
		d := newTSCDriver()
		_, srv, store := sessionCredServer(t, d)
		token := mintBare(t, store, "sess-1")
		code, raw := tscPost(t, srv, token, "test-machine", "fake",
			`{"agentSpec":{"name":"pilot","mcpServers":["cards"]}}`, nil)
		if code != http.StatusUnauthorized {
			t.Fatalf("session credential = %d %s, want 401", code, raw)
		}
		e := postureErr(t, string(raw))
		if e.Kind != fleet.ErrorUnauthorized || e.Reason != fleet.ReasonSessionCredential {
			t.Errorf("error = %+v, want unauthorized/session-credential", e)
		}
	})
}

func TestToolServerCheck_ASilentPeerIsMachineUnreachable(t *testing.T) {
	body := `{"agentSpec":{"name":"pilot","mcpServers":["cards"]}}`

	t.Run("connection refused", func(t *testing.T) {
		closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		url := closed.URL
		closed.Close()

		svc := New("homebox")
		if err := svc.RegisterPeerDriver("peerbox", remote.New("peerbox", url, remote.WithIdentity("peer-token"))); err != nil {
			t.Fatal(err)
		}
		srv := tscStart(t, svc, nil, nil)

		code, raw := tscPost(t, srv, testToken, "peerbox", "opencode", body, nil)
		if code != http.StatusOK {
			t.Fatalf("status = %d %s", code, raw)
		}
		c := tscMachineRows(raw, t)
		if err := tscAll(c.Servers, fleet.ToolServerStateNotKnown, fleet.ReasonToolServerMachineUnreachable); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), url) || strings.Contains(string(raw), "peer-token") {
			t.Errorf("answer carries peer address or credential: %s", raw)
		}
	})

	t.Run("hanging peer", func(t *testing.T) {
		var hits atomic.Int32
		block := make(chan struct{})
		peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			select {
			case <-r.Context().Done():
			case <-block:
			}
		}))
		// Close runs LIFO: release the handler before the server waits for it.
		t.Cleanup(peer.Close)
		t.Cleanup(func() { close(block) })

		svc := New("homebox")
		if err := svc.RegisterPeerDriver("peerbox", remote.New("peerbox", peer.URL, remote.WithIdentity("peer-token"))); err != nil {
			t.Fatal(err)
		}
		srv := tscStart(t, svc, nil, nil)

		code, raw := tscPost(t, srv, testToken, "peerbox", "opencode", body, map[string]string{"Fleet-Deadline-Ms": "40"})
		if code != http.StatusOK {
			t.Fatalf("status = %d %s", code, raw)
		}
		c := tscMachineRows(raw, t)
		if err := tscAll(c.Servers, fleet.ToolServerStateNotKnown, fleet.ReasonToolServerMachineUnreachable); err != nil {
			t.Fatal(err)
		}
		if hits.Load() == 0 {
			t.Error("the peer was never contacted")
		}
	})

	t.Run("already marked down", func(t *testing.T) {
		var hits atomic.Int32
		peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			if hj, ok := w.(http.Hijacker); ok {
				conn, _, err := hj.Hijack()
				if err == nil {
					conn.Close()
					return
				}
			}
			w.WriteHeader(http.StatusBadGateway)
		}))
		t.Cleanup(peer.Close)

		svc := New("homebox")
		d := remote.New("peerbox", peer.URL, remote.WithIdentity("peer-token"),
			remote.WithDownPolicy(1, time.Hour, time.Hour))
		if err := svc.RegisterPeerDriver("peerbox", d); err != nil {
			t.Fatal(err)
		}
		srv := tscStart(t, svc, nil, nil)

		code, raw := tscPost(t, srv, testToken, "peerbox", "opencode", body, nil)
		if code != http.StatusOK {
			t.Fatalf("first status = %d %s", code, raw)
		}
		if err := tscAll(tscMachineRows(raw, t).Servers, fleet.ToolServerStateNotKnown, fleet.ReasonToolServerMachineUnreachable); err != nil {
			t.Fatalf("first: %v", err)
		}
		if down, _, _ := d.PeerDown(); !down {
			t.Fatal("the peer was not marked down after one transport failure")
		}
		before := hits.Load()

		code, raw = tscPost(t, srv, testToken, "peerbox", "opencode", body, nil)
		if code != http.StatusOK {
			t.Fatalf("second status = %d %s", code, raw)
		}
		if err := tscAll(tscMachineRows(raw, t).Servers, fleet.ToolServerStateNotKnown, fleet.ReasonToolServerMachineUnreachable); err != nil {
			t.Fatalf("second: %v", err)
		}
		if got := hits.Load(); got != before {
			t.Errorf("a marked-down peer was dialled: %d new request(s)", got-before)
		}
	})
}

func TestToolServerCheck_AnOlderPeerIsMachinePredatesCheck(t *testing.T) {
	body := `{"agentSpec":{"name":"pilot","mcpServers":["cards"]}}`

	t.Run("peer without a check relayer", func(t *testing.T) {
		svc := New("homebox")
		if err := svc.RegisterPeerDriver("oldbox", &stub.Driver{DeadlineMs: 1000}); err != nil {
			t.Fatal(err)
		}
		srv := tscStart(t, svc, nil, nil)
		code, raw := tscPost(t, srv, testToken, "oldbox", "opencode", body, nil)
		if code != http.StatusOK {
			t.Fatalf("status = %d %s", code, raw)
		}
		c := tscMachineRows(raw, t)
		if err := tscAll(c.Servers, fleet.ToolServerStateNotKnown, fleet.ReasonToolServerMachinePredatesCheck); err != nil {
			t.Fatal(err)
		}
	})

	cases := []struct {
		name   string
		status int
		body   string
	}{
		{"bare 404", http.StatusNotFound, "404 page not found\n"},
		{"marked 404", http.StatusNotFound, `{"error":{"kind":"not_found","reason":"no-such-route","message":"m","retryable":false}}`},
		{"marked 405", http.StatusMethodNotAllowed, `{"error":{"kind":"invalid","reason":"method-not-allowed","message":"m","retryable":false}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(peer.Close)

			svc := New("homebox")
			if err := svc.RegisterPeerDriver("peerbox", remote.New("peerbox", peer.URL, remote.WithIdentity("peer-token"))); err != nil {
				t.Fatal(err)
			}
			srv := tscStart(t, svc, nil, nil)
			code, raw := tscPost(t, srv, testToken, "peerbox", "opencode", body, nil)
			if code != http.StatusOK {
				t.Fatalf("status = %d %s", code, raw)
			}
			c := tscMachineRows(raw, t)
			if err := tscAll(c.Servers, fleet.ToolServerStateNotKnown, fleet.ReasonToolServerMachinePredatesCheck); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestToolServerCheck_APeersAnswerIsRebuilt(t *testing.T) {
	const mark = "SM0K3NMARK"
	body := `{"agentSpec":{"name":"pilot","mcpServers":["cards","docs"]}}`

	homeWithRawPeer := func(t *testing.T, handler http.HandlerFunc) (*httptest.Server, string) {
		t.Helper()
		peer := httptest.NewServer(handler)
		t.Cleanup(peer.Close)
		svc := New("homebox")
		if err := svc.RegisterPeerDriver("peerbox", remote.New("peerbox", peer.URL, remote.WithIdentity("peer-token"))); err != nil {
			t.Fatal(err)
		}
		return tscStart(t, svc, nil, nil), peer.URL
	}

	jsonOK := func(t *testing.T, payload string) (*httptest.Server, string) {
		return homeWithRawPeer(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(payload))
		})
	}

	t.Run("a valid answer is rebuilt in request order", func(t *testing.T) {
		srv, peerURL := jsonOK(t, `{"machine":"WRONG","runtime":"WRONG","checkedAt":"2027-01-01T10:00:00Z","servers":[
			{"name":"docs","available":{"state":"yes"},"reachable":{"state":"yes","evidence":"answered"}},
			{"name":"cards","available":{"state":"yes"},"reachable":{"state":"yes","evidence":"answered"}}]}`)
		code, raw := tscPost(t, srv, testToken, "peerbox", "opencode", body, nil)
		if code != http.StatusOK {
			t.Fatalf("status = %d %s", code, raw)
		}
		c := tscAnswer(t, raw)
		if c.Machine != "peerbox" || c.Runtime != "opencode" {
			t.Errorf("machine/runtime = %q/%q, want the request's", c.Machine, c.Runtime)
		}
		if c.CheckedAt == nil || !c.CheckedAt.Equal(time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)) {
			t.Errorf("checkedAt = %v, want the peer's checkedAt", c.CheckedAt)
		}
		if len(c.Servers) != 2 || c.Servers[0].Name != "cards" || c.Servers[1].Name != "docs" {
			t.Fatalf("rows not in request order: %+v", c.Servers)
		}
		if strings.Contains(string(raw), "WRONG") || strings.Contains(string(raw), peerURL) ||
			strings.Contains(string(raw), "peer-token") {
			t.Errorf("peer text or credential survived: %s", raw)
		}
	})

	t.Run("an answer without checkedAt keeps it absent", func(t *testing.T) {
		srv, _ := jsonOK(t, `{"servers":[
			{"name":"cards","available":{"state":"yes"},"reachable":{"state":"yes","evidence":"answered"}},
			{"name":"docs","available":{"state":"yes"},"reachable":{"state":"yes","evidence":"answered"}}]}`)
		code, raw := tscPost(t, srv, testToken, "peerbox", "opencode", body, nil)
		if code != http.StatusOK {
			t.Fatalf("status = %d %s", code, raw)
		}
		c := tscAnswer(t, raw)
		if c.CheckedAt != nil {
			t.Errorf("checkedAt = %v, want absent", c.CheckedAt)
		}
	})

	t.Run("an unknown reason with a valid state becomes other", func(t *testing.T) {
		srv, _ := jsonOK(t, `{"servers":[
			{"name":"cards","available":{"state":"no","reason":"future-reason"},"reachable":{"state":"not-known","reason":"future-reason"}},
			{"name":"docs","available":{"state":"yes"},"reachable":{"state":"yes","evidence":"answered"}}]}`)
		code, raw := tscPost(t, srv, testToken, "peerbox", "opencode", body, nil)
		if code != http.StatusOK {
			t.Fatalf("status = %d %s", code, raw)
		}
		c := tscAnswer(t, raw)
		cards := tscRow(t, c, "cards")
		if cards.Available.State != fleet.ToolServerStateNo || cards.Available.Reason != fleet.ReasonToolServerOther {
			t.Errorf("available = %+v, want no/other", cards.Available)
		}
		if cards.Reachable.State != fleet.ToolServerStateNotKnown || cards.Reachable.Reason != fleet.ReasonToolServerOther {
			t.Errorf("reachable = %+v, want not-known/other", cards.Reachable)
		}
	})

	bad := []struct {
		name    string
		payload string
	}{
		{"oversized body", `{"servers":[` + strings.Repeat(" ", 70<<10) + `]}`},
		{"unknown state", `{"servers":[
			{"name":"cards","available":{"state":"maybe"},"reachable":{"state":"yes","evidence":"answered"}},
			{"name":"docs","available":{"state":"yes"},"reachable":{"state":"yes","evidence":"answered"}}]}`},
		{"missing row", `{"servers":[
			{"name":"cards","available":{"state":"yes"},"reachable":{"state":"yes","evidence":"answered"}}]}`},
		{"repeated row", `{"servers":[
			{"name":"cards","available":{"state":"yes"},"reachable":{"state":"yes","evidence":"answered"}},
			{"name":"cards","available":{"state":"yes"},"reachable":{"state":"yes","evidence":"answered"}}]}`},
		{"marked text in every string", fmt.Sprintf(`{"machine":"%[1]s","runtime":"%[1]s","checkedAt":"%[1]s","servers":[
			{"name":"%[1]s","available":{"state":"%[1]s","reason":"%[1]s","evidence":"%[1]s"},"reachable":{"state":"%[1]s","reason":"%[1]s","evidence":"%[1]s"}}]}`, mark)},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			srv, peerURL := jsonOK(t, tc.payload)
			code, raw := tscPost(t, srv, testToken, "peerbox", "opencode", body, nil)
			if code != http.StatusOK {
				t.Fatalf("status = %d %s", code, raw)
			}
			c := tscMachineRows(raw, t)
			if err := tscAll(c.Servers, fleet.ToolServerStateNotKnown, fleet.ReasonToolServerMachineAnswerUnusable); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(raw), mark) || strings.Contains(string(raw), peerURL) ||
				strings.Contains(string(raw), "peer-token") {
				t.Errorf("answer leaked peer text or identity: %s", raw)
			}
		})
	}

	t.Run("relayer outcome mapping", func(t *testing.T) {
		r := &tscRelay{Driver: stub.Driver{DeadlineMs: 1000}}
		svc := New("homebox")
		if err := svc.RegisterPeerDriver("peerbox", r); err != nil {
			t.Fatal(err)
		}
		srv := tscStart(t, svc, nil, nil)

		// An outcome reason this build does not know is coerced.
		r.outcome = driver.ToolServerRelayOutcome{Reason: fleet.ToolServerReason("future-reason")}
		code, raw := tscPost(t, srv, testToken, "peerbox", "opencode", body, nil)
		if code != http.StatusOK {
			t.Fatalf("unknown outcome reason = %d %s", code, raw)
		}
		if err := tscAll(tscMachineRows(raw, t).Servers, fleet.ToolServerStateNotKnown, fleet.ReasonToolServerMachineAnswerUnusable); err != nil {
			t.Fatal(err)
		}

		// A peer's 404 that is not a missing route is this service's 404.
		r.outcome = driver.ToolServerRelayOutcome{NotFound: true}
		code, raw = tscPost(t, srv, testToken, "peerbox", "opencode", body, nil)
		if code != http.StatusNotFound {
			t.Fatalf("not found = %d %s, want 404", code, raw)
		}
		e := postureErr(t, string(raw))
		if e.Kind != fleet.ErrorNotFound || e.Message != "unknown runtime" || e.Machine != "peerbox" {
			t.Errorf("not found error = %+v", e)
		}

		// A relayed Check whose rows do not match the request is unusable.
		r.outcome = driver.ToolServerRelayOutcome{Check: fleet.ToolServerCheck{Servers: []fleet.ToolServerRow{{
			Name:      "cards",
			Available: fleet.ToolServerJudgement{State: fleet.ToolServerStateYes},
			Reachable: fleet.ToolServerJudgement{State: fleet.ToolServerStateYes, Evidence: fleet.ToolServerEvidenceAnswered},
		}}}}
		code, raw = tscPost(t, srv, testToken, "peerbox", "opencode", body, nil)
		if code != http.StatusOK {
			t.Fatalf("short check = %d %s", code, raw)
		}
		if err := tscAll(tscMachineRows(raw, t).Servers, fleet.ToolServerStateNotKnown, fleet.ReasonToolServerMachineAnswerUnusable); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("forwarded request is trimmed", func(t *testing.T) {
		r := &tscRelay{Driver: stub.Driver{DeadlineMs: 1000}}
		r.outcome = driver.ToolServerRelayOutcome{Reason: fleet.ReasonToolServerMachinePredatesCheck}
		svc := New("homebox")
		if err := svc.RegisterPeerDriver("peerbox", r); err != nil {
			t.Fatal(err)
		}
		srv := tscStart(t, svc, nil, nil)

		reqBody := `{"agentSpec":{"name":"pilot","prompt":"SECRET","instructions":["a"],` +
			`"knowledge":{"index":"/srv/mem/MEMORY.md","home":"/srv/mem"},"model":"p/m",` +
			`"access":"ask","mcpServers":["cards"],"plugins":["guard"]}}`
		code, raw := tscPost(t, srv, testToken, "peerbox", "opencode", reqBody, nil)
		if code != http.StatusOK {
			t.Fatalf("status = %d %s", code, raw)
		}
		reqBody2 := `{"agentSpec":{"name":"pilot","prompt":"SECRET","mcpServers":["cards"]},` +
			`"permissionMode":"plan","sandbox":{"network":"closed"}}`
		code, raw = tscPost(t, srv, testToken, "peerbox", "opencode", reqBody2, nil)
		if code != http.StatusOK {
			t.Fatalf("second status = %d %s", code, raw)
		}
		forwarded := r.forwarded()
		if len(forwarded) != 2 {
			t.Fatalf("relayer got %d request(s), want 2", len(forwarded))
		}
		got := forwarded[0]
		if got.AgentSpec == nil {
			t.Fatal("forwarded request has no agentSpec")
		}
		if got.AgentSpec.Name != "pilot" || got.AgentSpec.Access != fleet.AgentAccessAsk ||
			len(got.AgentSpec.McpServers) != 1 || got.AgentSpec.McpServers[0] != "cards" ||
			len(got.AgentSpec.Plugins) != 1 || got.AgentSpec.Plugins[0] != "guard" {
			t.Errorf("kept fields changed: %+v", got.AgentSpec)
		}
		if got.AgentSpec.Prompt != "" || len(got.AgentSpec.Instructions) != 0 ||
			got.AgentSpec.Knowledge != nil || got.AgentSpec.Model != "" {
			t.Errorf("dropped fields crossed to the peer: %+v", got.AgentSpec)
		}
		if got.PermissionMode != "" || got.Posture != nil || got.Sandbox != nil {
			t.Errorf("first forwarded request = %+v, want no posture/sandbox/permissionMode", got)
		}
		got = forwarded[1]
		if got.AgentSpec == nil || got.AgentSpec.Prompt != "" || got.AgentSpec.Name != "pilot" {
			t.Errorf("second forwarded agentSpec = %+v, want trimmed", got.AgentSpec)
		}
		if got.PermissionMode != "plan" || got.Posture != nil ||
			got.Sandbox == nil || got.Sandbox.Network != fleet.SandboxNetworkClosed {
			t.Errorf("second forwarded request = %+v, want permissionMode plan and closed sandbox", got)
		}
	})

	t.Run("a real service as peer", func(t *testing.T) {
		peerDriver := newTSCDriver()
		peerSvc := New("peerbox")
		if err := peerSvc.RegisterLocalDriver("opencode", peerDriver); err != nil {
			t.Fatal(err)
		}
		peerSrv := httptest.NewServer(NewMux(peerSvc, Config{Token: "peer-token"}))
		t.Cleanup(peerSrv.Close)

		home := New("homebox")
		d := remote.New("peerbox", peerSrv.URL, remote.WithIdentity("peer-token"))
		if err := home.RegisterPeerDriver("peerbox", d); err != nil {
			t.Fatal(err)
		}
		srv := tscStart(t, home, nil, nil)

		code, raw := tscPost(t, srv, testToken, "peerbox", "opencode",
			`{"agentSpec":{"name":"pilot","mcpServers":["cards"]}}`, nil)
		if code != http.StatusOK {
			t.Fatalf("status = %d %s", code, raw)
		}
		c := tscAnswer(t, raw)
		if c.Machine != "peerbox" || c.Runtime != "opencode" || c.CheckedAt == nil {
			t.Errorf("answer envelope = machine %q runtime %q checkedAt %v", c.Machine, c.Runtime, c.CheckedAt)
		}
		row := tscRow(t, c, "cards")
		if row.Available.State != fleet.ToolServerStateYes || row.Reachable.State != fleet.ToolServerStateYes {
			t.Errorf("row = %+v, want yes on both", row)
		}
		if calls, _ := peerDriver.recorded(); calls != 1 {
			t.Errorf("peer checker called %d time(s), want 1", calls)
		}

		code, raw = tscPost(t, srv, testToken, "peerbox", "missing-runtime",
			`{"agentSpec":{"name":"pilot","mcpServers":["cards"]}}`, nil)
		if code != http.StatusNotFound {
			t.Fatalf("unknown peer runtime = %d %s, want 404", code, raw)
		}
		if e := postureErr(t, string(raw)); e.Kind != fleet.ErrorNotFound || e.Message != "unknown runtime" {
			t.Errorf("error = %+v, want not_found/unknown runtime", e)
		}
	})
}

func TestToolServerCheck_DocsListEveryReason(t *testing.T) {
	raw, err := os.ReadFile("../../docs/api.md")
	if err != nil {
		t.Fatal(err)
	}
	doc := string(raw)
	for _, reason := range fleet.ToolServerReasons() {
		if !strings.Contains(doc, string(reason)) {
			t.Errorf("docs/api.md does not list reason %q", reason)
		}
	}
}

func TestListRuntimes_MakesNoToolServerCheck(t *testing.T) {
	svc := New("testbox")
	d := newTSCDriver()
	if err := svc.RegisterLocalDriver("opencode", d); err != nil {
		t.Fatal(err)
	}
	srv := tscStart(t, svc, nil, nil)

	code, body := send(t, srv, http.MethodGet, "/v1/runtimes", testToken)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/runtimes = %d %s", code, body)
	}
	if calls, sessions := d.recorded(); calls != 0 || len(sessions) != 0 {
		t.Errorf("runtimes listing called the checker %d time(s) with %d session(s)", calls, len(sessions))
	}
}
