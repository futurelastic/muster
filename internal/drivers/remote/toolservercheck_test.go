package remote

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// muster #1040: a relaying driver forwards a tool server check to its peer,
// reads the answer as outside text through a 64 KiB limit, validates it against
// the request, and maps every failure to a fixed machine-* reason code.

const checkReqBody = `{"agentSpec":{"name":"reviewer","access":"ask","mcpServers":["docs","search"],"plugins":["guard"]}}`

func checkRequest() fleet.ToolServerCheckRequest {
	return fleet.ToolServerCheckRequest{
		AgentSpec: &fleet.AgentSpec{
			Name:       "reviewer",
			Access:     fleet.AgentAccessAsk,
			McpServers: []string{"docs", "search"},
			Plugins:    []string{"guard"},
		},
	}
}

// relayDriver is a peer that answers its own capability probe separately from h:
// a successful check triggers a background GET /v1/runtimes, and a stand-in
// that records every request would let that read overwrite the check's.
func relayDriver(t *testing.T, h http.HandlerFunc) *Driver {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/runtimes" && r.Method == http.MethodGet:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(peerRuntimesBody(
				availableRuntime("opencode", fleet.DriverCapabilities{DeadlineMs: 5000}, nil)))
		case r.URL.Path == "/v1/health" && r.Method == http.MethodGet:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"build": fleet.Build{}, "maxInputBytes": 1024})
		default:
			h(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return New("peerbox", srv.URL, WithIdentity("peer-token"), WithDeadline(2*time.Second))
}

func TestRelayToolServerCheck_SendsTheTrimmedRequestAndRebuildsTheAnswer(t *testing.T) {
	var gotPath, gotMethod string
	var gotBody map[string]any
	var mu sync.Mutex
	d := relayDriver(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		gotBody, gotPath, gotMethod = body, r.URL.Path, r.Method
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"machine":"another-machine","runtime":"other-runtime",
			"checkedAt":"2027-01-01T10:00:00Z",
			"servers":[
				{"name":"search","available":{"state":"yes"},"reachable":{"state":"yes","evidence":"answered","checkedAt":"2027-01-01T09:59:00Z"}},
				{"name":"docs","available":{"state":"yes"},"reachable":{"state":"not-known","reason":"future-reason"}}]}`))
	})
	out := d.RelayToolServerCheck(context.Background(), fleetCaller("peer-token"), "opencode", checkRequest())
	if out.Reason != "" || out.NotFound {
		t.Fatalf("outcome = %+v, want a rebuilt answer", out)
	}
	mu.Lock()
	path, method, body := gotPath, gotMethod, gotBody
	mu.Unlock()
	if method != http.MethodPost || path != "/v1/machines/peerbox/runtimes/opencode/tool-servers/check" {
		t.Fatalf("request went to %s %s", method, path)
	}
	spec, _ := body["agentSpec"].(map[string]any)
	if spec == nil || spec["name"] != "reviewer" || spec["access"] != "ask" {
		t.Fatalf("agentSpec forwarded = %v", body["agentSpec"])
	}
	if _, has := spec["prompt"]; has {
		t.Fatalf("a dropped field crossed the wire: %v", spec)
	}
	got := out.Check
	if got.Machine != "peerbox" || got.Runtime != "opencode" {
		t.Errorf("identity came from the peer's text: machine=%q runtime=%q", got.Machine, got.Runtime)
	}
	if got.CheckedAt == nil || !got.CheckedAt.Equal(time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)) {
		t.Errorf("checkedAt = %v, want the peer's parsed time", got.CheckedAt)
	}
	if len(got.Servers) != 2 || got.Servers[0].Name != "docs" || got.Servers[1].Name != "search" {
		t.Fatalf("rows were not rebuilt in request order: %+v", got.Servers)
	}
	if got.Servers[0].Reachable.Reason != fleet.ReasonToolServerOther {
		t.Errorf("unknown reason = %q, want other", got.Servers[0].Reachable.Reason)
	}
	if got.Servers[1].Reachable.State != fleet.ToolServerStateYes || got.Servers[1].Reachable.Evidence != fleet.ToolServerEvidenceAnswered {
		t.Errorf("reachable yes lost its evidence: %+v", got.Servers[1].Reachable)
	}
}

func TestRelayToolServerCheck_FailureReasonTable(t *testing.T) {
	cases := []struct {
		name     string
		status   int
		body     string
		reason   fleet.ToolServerReason
		notFound bool
	}{
		{"bare 404", 404, "404 page not found\n", fleet.ReasonToolServerMachinePredatesCheck, false},
		{"bare 405", 405, "Method Not Allowed\n", fleet.ReasonToolServerMachinePredatesCheck, false},
		{"marked 404", 404, `{"error":{"kind":"not_found","reason":"no-such-route","message":"m","retryable":false}}`, fleet.ReasonToolServerMachinePredatesCheck, false},
		{"marked 405", 405, `{"error":{"kind":"invalid","reason":"method-not-allowed","message":"m","retryable":false}}`, fleet.ReasonToolServerMachinePredatesCheck, false},
		{"marked 401", 401, `{"error":{"kind":"unauthorized","message":"no","retryable":false}}`, fleet.ReasonToolServerMachineRefused, false},
		{"404 not a missing route", 404, `{"error":{"kind":"not_found","message":"no such runtime","retryable":false}}`, "", true},
		{"500", 500, `{"error":{"kind":"internal","message":"boom","retryable":false}}`, fleet.ReasonToolServerMachineAnswerUnusable, false},
		{"400", 400, `{"error":{"kind":"invalid","message":"bad","retryable":false}}`, fleet.ReasonToolServerMachineAnswerUnusable, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := relayDriver(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			})
			out := d.RelayToolServerCheck(context.Background(), fleetCaller("peer-token"), "opencode", checkRequest())
			if out.Reason != tc.reason || out.NotFound != tc.notFound {
				t.Fatalf("outcome reason=%q notFound=%v, want reason=%q notFound=%v", out.Reason, out.NotFound, tc.reason, tc.notFound)
			}
		})
	}
}

func TestRelayToolServerCheck_HangingPeerIsMachineUnreachable(t *testing.T) {
	block := make(chan struct{})
	seen := make(chan struct{}, 1)
	d := relayDriver(t, func(w http.ResponseWriter, r *http.Request) {
		seen <- struct{}{}
		<-block
	})
	defer close(block)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-seen
		cancel()
	}()
	out := d.RelayToolServerCheck(ctx, fleetCaller("peer-token"), "opencode", checkRequest())
	if out.Reason != fleet.ReasonToolServerMachineUnreachable {
		t.Fatalf("reason = %q, want machine-unreachable", out.Reason)
	}
}

func TestRelayToolServerCheck_UnusableAnswers(t *testing.T) {
	good := `{"servers":[
		{"name":"docs","available":{"state":"yes"},"reachable":{"state":"yes","evidence":"answered"}},
		{"name":"search","available":{"state":"yes"},"reachable":{"state":"yes","evidence":"answered"}}]}`
	cases := []struct {
		name string
		body string
	}{
		{"oversized", `{"servers":[` + strings.Repeat(" ", 70<<10) + `]}`},
		{"malformed", `not json`},
		{"unknown state", strings.Replace(good, `"state":"yes"`, `"state":"maybe"`, 1)},
		{"unknown evidence", strings.Replace(good, `"evidence":"answered"`, `"evidence":"guessed"`, 1)},
		{"missing row", `{"servers":[{"name":"docs","available":{"state":"yes"},"reachable":{"state":"yes","evidence":"answered"}}]}`},
		{"repeated row", `{"servers":[
			{"name":"docs","available":{"state":"yes"},"reachable":{"state":"yes","evidence":"answered"}},
			{"name":"docs","available":{"state":"yes"},"reachable":{"state":"yes","evidence":"answered"}}]}`},
		{"no reason on no", `{"servers":[
			{"name":"docs","available":{"state":"yes"},"reachable":{"state":"no"}},
			{"name":"search","available":{"state":"yes"},"reachable":{"state":"yes","evidence":"answered"}}]}`},
		{"reason on yes", `{"servers":[
			{"name":"docs","available":{"state":"yes"},"reachable":{"state":"yes","evidence":"answered","reason":"cannot-connect"}},
			{"name":"search","available":{"state":"yes"},"reachable":{"state":"yes","evidence":"answered"}}]}`},
		{"bad time", `{"checkedAt":"yesterday","servers":[
			{"name":"docs","available":{"state":"yes"},"reachable":{"state":"yes","evidence":"answered"}},
			{"name":"search","available":{"state":"yes"},"reachable":{"state":"yes","evidence":"answered"}}]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := relayDriver(t, func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(tc.body))
			})
			out := d.RelayToolServerCheck(context.Background(), fleetCaller("peer-token"), "opencode", checkRequest())
			if out.Reason != fleet.ReasonToolServerMachineAnswerUnusable {
				t.Fatalf("reason = %q, want machine-answer-unusable", out.Reason)
			}
		})
	}
}
