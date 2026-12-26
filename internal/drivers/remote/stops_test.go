package remote

import (
	"context"
	"errors"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
)

// muster #718: a notice carries the reason alone, on the route of the machine that
// sent the request, and the final message is asked for with that same machine's
// name in the path.
func TestStops_CrossOnTheirOwnRoutes(t *testing.T) {
	var rec capture
	srv := peerServing(t, 200, fleet.Ack{Accepted: true}, &rec)
	d := New("peerbox", srv.URL)
	if err := d.RelayStop(context.Background(), caller, "0123456789abcdef", "finished"); err != nil {
		t.Fatal(err)
	}
	if rec.path != "/v1/machines/peerbox/requests/0123456789abcdef/stop" || strings.TrimSpace(rec.body) != `{"reason":"finished"}` {
		t.Fatalf("path = %q body = %q", rec.path, rec.body)
	}

	srv = peerServing(t, 200, fleet.FinalMessage{Status: fleet.FinalMessageAnswer, Text: "done", Truncated: true}, &rec)
	got, err := New("peerbox", srv.URL).FinalMessage(context.Background(), caller, "entrybox", "0123456789abcdef")
	if err != nil || got.Status != fleet.FinalMessageAnswer || got.Text != "done" || !got.Truncated {
		t.Fatalf("final message = %+v, %v", got, err)
	}
	if rec.path != "/v1/machines/entrybox/requests/0123456789abcdef/final-message" {
		t.Fatalf("path = %q", rec.path)
	}
}

// A peer that predates the routes is unsupported, never "no such request".
func TestStops_AnOlderPeerIsUnsupported(t *testing.T) {
	var rec capture
	srv := peerServing(t, 404, fleet.ErrorEnvelope{Error: fleet.Error{Kind: fleet.ErrorNotFound, Reason: fleet.ReasonNoSuchRoute, Message: "no such route"}}, &rec)
	d := New("peerbox", srv.URL)
	_, readErr := d.FinalMessage(context.Background(), caller, "entrybox", "0123456789abcdef")
	for _, err := range []error{d.RelayStop(context.Background(), caller, "0123456789abcdef", "finished"), readErr} {
		var ferr *fleet.Error
		if !errors.As(err, &ferr) || ferr.Kind != fleet.ErrorUnsupported {
			t.Fatalf("err = %v, want unsupported", err)
		}
	}
}
