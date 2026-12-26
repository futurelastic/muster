package remote

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// nameMovedServing is a peer that answers every call with the given status and
// a Fleet-Name-Moved header carrying value. It is deliberately older-peer
// shaped: the header is on the wire whatever the status, which is exactly the
// case doWithHeaders must relay before it looks at the status.
func nameMovedServing(t *testing.T, status int, value string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/runtimes" || r.URL.Path == "/v1/health" || strings.HasPrefix(r.URL.Path, "/v1/whoami") {
			return
		}
		w.Header().Set(nameMovedHeader, value)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if status < 400 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state": map[string]any{"status": "working", "confidence": "observed"},
			})
		} else {
			_ = json.NewEncoder(w).Encode(fleet.ErrorEnvelope{
				Error: fleet.Error{Kind: fleet.ErrorNotFound, Message: "moved", Machine: "peerbox"},
			})
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// doWithHeaders relays the owner's Fleet-Name-Moved to the service's callback
// exactly as received — never decoded, never re-encoded — and does it before
// the status is examined, so a refusal carries it as well as a success.
//
// The bounds are re-checked here as the contract demands: this driver is a
// RELAY, and the peer is another machine's build. The value is the name already
// percent-encoded (so printable ASCII by construction), long enough at 512+
// bytes to prove the relay does not confuse that send-side limit with its own,
// and dropped above driver.MaxNameMovedBytes or on any raw byte outside
// printable ASCII.
func TestDoWithHeadersRelaysFleetNameMoved(t *testing.T) {
	long := strings.Repeat("a", 600) // >512, <= MaxNameMovedBytes
	tooLong := strings.Repeat("a", driver.MaxNameMovedBytes+1)
	cases := []struct {
		name   string
		status int
		value  string
		want   bool
	}{
		{"ordinary ASCII passes through", http.StatusOK, "plan-2", true},
		{"a refusal carries it too", http.StatusNotFound, "plan-2", true},
		{">512 bytes but under the bound passes", http.StatusOK, long, true},
		{"over MaxNameMovedBytes is dropped", http.StatusOK, tooLong, false},
		{"a raw byte outside printable ASCII is dropped", http.StatusOK, "plan\u00e9", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := nameMovedServing(t, tc.status, tc.value)
			var got []string
			ctx := driver.WithNameMoved(context.Background(), func(n string) { got = append(got, n) })

			_, _ = New("peerbox", srv.URL).State(ctx, caller, fleet.SessionRef{ID: "s1"})

			if tc.want {
				if len(got) != 1 || got[0] != tc.value {
					t.Fatalf("relayed %q (want exactly %q)", got, tc.value)
				}
			} else if len(got) != 0 {
				t.Fatalf("relayed %q, want nothing", got)
			}
		})
	}
}

// With no callback on the context, a peer's header changes nothing: it must
// never make a driver do anything the caller did not ask for.
func TestFleetNameMovedIsANoOpWithoutACallback(t *testing.T) {
	srv := nameMovedServing(t, http.StatusOK, "plan-2")
	if _, err := New("peerbox", srv.URL).State(context.Background(), caller, fleet.SessionRef{ID: "s1"}); err != nil {
		t.Fatal(err)
	}
}
