package service

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/futurelastic/muster/internal/drivers/stub"
)

// GET /v1/machines dates each value it did not learn on the read itself
// (muster #592), and never invents a date.

func machinesJSON(t *testing.T, base, path string, into any) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, base+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+testToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s = %d", path, resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(into); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
}

func machineEntry(t *testing.T, base, machine string) map[string]any {
	t.Helper()
	var body struct {
		Items []map[string]any `json:"items"`
	}
	machinesJSON(t, base, "/v1/machines", &body)
	for _, it := range body.Items {
		if it["machine"] == machine {
			return it
		}
	}
	t.Fatalf("no %q entry in /v1/machines", machine)
	return nil
}

func TestMachinesOmitsTimesNobodyLearned(t *testing.T) {
	svc := New("homebox")
	if err := svc.RegisterPeerDriver("peerbox", &stub.Driver{}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewMux(svc, Config{Token: testToken}))
	t.Cleanup(srv.Close)

	peer := machineEntry(t, srv.URL, "peerbox")
	build, ok := peer["build"].(map[string]any)
	if !ok {
		t.Fatalf("peer build = %v, want an object", peer["build"])
	}
	if at, has := build["observedAt"]; has {
		t.Errorf("build.observedAt = %v for a driver that learned nothing, want it absent", at)
	}
	if at, has := peer["maxInputBytesObservedAt"]; has {
		t.Errorf("maxInputBytesObservedAt = %v for a driver that learned nothing, want it absent", at)
	}
}

func TestMachinesSelfValuesAreObservedNow(t *testing.T) {
	svc := New("homebox")
	srv := httptest.NewServer(NewMux(svc, Config{Token: testToken}))
	t.Cleanup(srv.Close)

	self := machineEntry(t, srv.URL, "homebox")
	build, _ := self["build"].(map[string]any)
	if at := self["observedAt"]; at == nil || build["observedAt"] != at || self["maxInputBytesObservedAt"] != at {
		t.Errorf("observedAt = %v, build.observedAt = %v, maxInputBytesObservedAt = %v, want all three the same",
			at, build["observedAt"], self["maxInputBytesObservedAt"])
	}

	var health struct {
		Build map[string]any `json:"build"`
	}
	machinesJSON(t, srv.URL, "/v1/health", &health)
	if at, has := health.Build["observedAt"]; has || health.Build == nil {
		t.Errorf("/v1/health build = %v (observedAt %v), want a build with no observedAt", health.Build, at)
	}
}
