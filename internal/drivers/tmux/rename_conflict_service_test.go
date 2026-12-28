package tmux

// muster #927: a rename onto a name another session holds is `409 conflict`, as
// the spec says and as a rename of a fixed-id session already answered. It was
// `400 invalid`, so a client had to treat one refusal two ways.

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/drivers/remote"
	"github.com/futurelastic/muster/internal/service"
)

func TestRename_ANameInUseIsAConflictOverHTTPAndThroughAPeer(t *testing.T) {
	const token = "t927"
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

	for _, via := range []struct {
		name string
		url  string
	}{{"on its own machine", ownerSrv.URL}, {"through a peer", relaySrv.URL}} {
		req, err := http.NewRequest(http.MethodPost, via.url+"/v1/machines/testbox/sessions/beta/rename",
			strings.NewReader(`{"name":"alpha💬"}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()

		var env fleet.ErrorEnvelope
		if err := json.Unmarshal(raw, &env); err != nil {
			t.Fatalf("%s: decoding %s: %v", via.name, raw, err)
		}
		if resp.StatusCode != http.StatusConflict || env.Error.Kind != fleet.ErrorConflict ||
			!strings.Contains(env.Error.Message, "already in use") {
			t.Errorf("%s: rename onto a name in use = %d %s, want 409 conflict", via.name, resp.StatusCode, raw)
		}
	}
}
