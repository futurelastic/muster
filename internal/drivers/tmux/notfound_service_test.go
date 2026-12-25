package tmux

// muster #845: a close or an interrupt of a session that does not exist is
// `404 not_found`, as a read of the same id already was. It was `400 invalid`,
// which tells a client its request was wrong when the session is simply gone.

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/drivers/remote"
	"github.com/futurelastic/muster/internal/service"
)

func TestCloseAndInterrupt_AnUnknownSessionIsNotFoundOverHTTPAndThroughAPeer(t *testing.T) {
	const token = "t845"
	serve := func(svc *service.Service) *httptest.Server {
		srv := httptest.NewServer(service.NewMux(svc, service.Config{Token: token, AllowLocalMutations: true, AllowPeerRelay: true}))
		t.Cleanup(srv.Close)
		return srv
	}

	owner := service.New("testbox")
	if err := owner.RegisterLocalDriver("tmux", newTestDriver(twoSessions())); err != nil {
		t.Fatal(err)
	}
	ownerSrv := serve(owner)

	relay := service.New("relaybox")
	if err := relay.RegisterPeerDriver("testbox", remote.New("testbox", ownerSrv.URL,
		remote.WithSelf("relaybox"), remote.WithIdentity(token))); err != nil {
		t.Fatal(err)
	}
	relaySrv := serve(relay)

	const session = "/v1/machines/testbox/sessions/no-such-session"
	for _, via := range []struct {
		name string
		url  string
	}{{"on its own machine", ownerSrv.URL}, {"through a peer", relaySrv.URL}} {
		for _, call := range []struct{ method, path string }{
			{http.MethodGet, session},
			{http.MethodDelete, session},
			// Again: a client that closes twice reads the same answer twice.
			{http.MethodDelete, session},
			{http.MethodPost, session + "/interrupt"},
		} {
			req, err := http.NewRequest(call.method, via.url+call.path, nil)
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
				t.Fatalf("%s %s %s: decoding %s: %v", via.name, call.method, call.path, raw, err)
			}
			if resp.StatusCode != http.StatusNotFound || env.Error.Kind != fleet.ErrorNotFound || env.Error.Retryable {
				t.Errorf("%s: %s %s = %d %s, want 404 not_found, not retryable",
					via.name, call.method, call.path, resp.StatusCode, raw)
			}
		}
	}
}
