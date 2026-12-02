package remote

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
)

// The model and effort switches across a federation hop (muster #526).

func TestSwitchesRelayTheValueToThePeerRoute(t *testing.T) {
	for _, tc := range []struct {
		kind string
		call func(d *Driver) (fleet.DeliveryReceipt, error)
	}{
		{"model", func(d *Driver) (fleet.DeliveryReceipt, error) {
			return d.SwitchModel(context.Background(), caller, fleet.SessionRef{Machine: "peerbox", ID: "s1"}, "sonnet")
		}},
		{"effort", func(d *Driver) (fleet.DeliveryReceipt, error) {
			return d.SwitchEffort(context.Background(), caller, fleet.SessionRef{Machine: "peerbox", ID: "s1"}, "high")
		}},
	} {
		var rec capture
		srv := peerServing(t, 200, fleet.DeliveryReceipt{Outcome: fleet.OutcomeQueued, Reason: "peer said so"}, &rec)
		got, err := tc.call(New("peerbox", srv.URL))
		if err != nil || got.Outcome != fleet.OutcomeQueued || got.Reason != "peer said so" {
			t.Fatalf("%s: receipt %+v err %v, want the peer's own receipt", tc.kind, got, err)
		}
		if rec.method != http.MethodPost || rec.path != "/v1/machines/peerbox/sessions/s1/"+tc.kind {
			t.Errorf("%s: request = %s %s", tc.kind, rec.method, rec.path)
		}
		want := `"` + tc.kind + `":`
		if !strings.Contains(rec.body, want) {
			t.Errorf("%s: body = %q, want %s", tc.kind, rec.body, want)
		}
	}
}

func TestSwitchOnAPeerWithoutTheRouteIsUnsupported(t *testing.T) {
	bare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) }))
	t.Cleanup(bare.Close)
	_, err := New("oldbox", bare.URL).SwitchModel(context.Background(), caller, fleet.SessionRef{Machine: "oldbox", ID: "s1"}, "opus")
	fe, ok := err.(*fleet.Error)
	if !ok || fe.Kind != fleet.ErrorUnsupported || fe.Reason != fleet.ReasonSwitchUnsupported {
		t.Fatalf("bare 404 → %v, want unsupported %s", err, fleet.ReasonSwitchUnsupported)
	}
}

// The peer's own refusal keeps its kind and reason.
func TestSwitchAdoptsThePeersRefusal(t *testing.T) {
	srv := peerServing(t, 400, fleet.ErrorEnvelope{Error: fleet.Error{Kind: fleet.ErrorInvalid,
		Reason: fleet.ReasonSwitchValueNotOffered, Message: "not offered"}}, nil)
	_, err := New("peerbox", srv.URL).SwitchEffort(context.Background(), caller, fleet.SessionRef{Machine: "peerbox", ID: "s1"}, "max")
	fe, ok := err.(*fleet.Error)
	if !ok || fe.Kind != fleet.ErrorInvalid || fe.Reason != fleet.ReasonSwitchValueNotOffered {
		t.Fatalf("→ %v, want the peer's invalid / %s", err, fleet.ReasonSwitchValueNotOffered)
	}
}
