package opencode

// muster #845: a close or an interrupt of a session that does not exist is
// `404 not_found` over HTTP, in both modes of this runtime.

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/service"
)

func TestCloseAndInterrupt_AnUnknownSessionIsNotFoundOverHTTP(t *testing.T) {
	const token = "t845"
	isolated, _ := newIsolatedDriver(t)
	for mode, d := range map[string]*Driver{"shared": newTestDriver(t, newFakeServer(t)), "isolated": isolated} {
		svc := service.New("test-machine")
		if err := svc.RegisterLocalDriver(DefaultRuntime, d); err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(service.NewMux(svc, service.Config{Token: token, AllowLocalMutations: true}))
		t.Cleanup(srv.Close)

		const session = "/v1/machines/test-machine/sessions/no-such-session"
		for _, call := range []struct{ method, path string }{
			{http.MethodDelete, session},
			{http.MethodPost, session + "/interrupt"},
		} {
			req, err := http.NewRequest(call.method, srv.URL+call.path, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+token)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			raw, _ := io.ReadAll(resp.Body)
			resp.Body.Close()

			var env fleet.ErrorEnvelope
			if err := json.Unmarshal(raw, &env); err != nil {
				t.Fatalf("%s: %s %s: decoding %s: %v", mode, call.method, call.path, raw, err)
			}
			if resp.StatusCode != http.StatusNotFound || env.Error.Kind != fleet.ErrorNotFound || env.Error.Retryable {
				t.Errorf("%s: %s %s = %d %s, want 404 not_found, not retryable",
					mode, call.method, call.path, resp.StatusCode, raw)
			}
		}
	}
}
