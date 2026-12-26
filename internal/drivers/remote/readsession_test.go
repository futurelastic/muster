package remote

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// ReadSession carries the peer's WHOLE row, not just its state (muster #876).
// It is one GET to the peer's own single-session route, and the answer decodes
// back whole: the driver's half of "a relayed read answers with the id it
// resolved and its startedAt", which a State read cannot carry.
func TestReadSessionReturnsThePeersWholeRow(t *testing.T) {
	started := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	payload := fleet.Session{
		SessionRef: fleet.SessionRef{
			Machine:       "peerbox",
			ID:            "s-new",
			Name:          "plan",
			PreviousNames: []string{"old-name"},
		},
		Runtime:   "rt",
		Cwd:       "/w",
		StartedAt: &started,
		State:     fleet.SessionState{Status: fleet.StatusWorking, Confidence: fleet.ConfidenceObserved},
	}
	var rec capture
	srv := peerServing(t, http.StatusOK, payload, &rec)

	got, err := New("peerbox", srv.URL).ReadSession(
		context.Background(), caller, fleet.SessionRef{ID: "s-new"}, []string{"some-other-id"})
	if err != nil {
		t.Fatal(err)
	}
	if rec.method != http.MethodGet {
		t.Fatalf("method = %q, want GET", rec.method)
	}
	if rec.path != "/v1/machines/peerbox/sessions/s-new" {
		t.Errorf("path = %q, want the peer's single-session route", rec.path)
	}
	if rec.query != "" {
		t.Errorf("query = %q; also must not reach the peer", rec.query)
	}
	if got.Session == nil {
		t.Fatal("Session is nil; the whole row must come back")
	}
	if got.Session.ID != "s-new" || got.Session.Name != "plan" || got.Session.Runtime != "rt" {
		t.Errorf("Session = %+v", got.Session)
	}
	if got.Session.Cwd != "/w" {
		t.Errorf("cwd = %q, want /w", got.Session.Cwd)
	}
	if got.Session.StartedAt == nil || !got.Session.StartedAt.Equal(started) {
		t.Errorf("startedAt = %v, want %v", got.Session.StartedAt, started)
	}
	if len(got.Session.PreviousNames) != 1 || got.Session.PreviousNames[0] != "old-name" {
		t.Errorf("previousNames = %v", got.Session.PreviousNames)
	}
	if got.Session.State.Status != fleet.StatusWorking {
		t.Errorf("state = %+v", got.Session.State)
	}
	if got.Also != nil {
		t.Errorf("Also = %v; the route answers one id, so it must stay nil", got.Also)
	}
	if got.State.Status != "" {
		t.Errorf("State = %q; a live session answers in Session, not State", got.State.Status)
	}
}

// A 404 arrives from d.do already decoded, with the peer's reason intact: a
// relayed old name must be answered with what the peer refused it as, not
// flattened into a bare not_found.
func TestReadSessionKeepsThePeersNotFoundReason(t *testing.T) {
	srv := peerServing(t, http.StatusNotFound, fleet.ErrorEnvelope{
		Error: fleet.Error{
			Kind:    fleet.ErrorNotFound,
			Reason:  fleet.ReasonConversationId,
			Message: "no such session",
			Machine: "peerbox",
		},
	}, nil)

	_, err := New("peerbox", srv.URL).ReadSession(
		context.Background(), caller, fleet.SessionRef{ID: "gone"}, nil)
	if err == nil {
		t.Fatal("expected a not_found error")
	}
	var fe *fleet.Error
	if !errors.As(err, &fe) {
		t.Fatalf("error lost its type: %v", err)
	}
	if fe.Kind != fleet.ErrorNotFound {
		t.Errorf("kind = %q, want not_found", fe.Kind)
	}
	if fe.Reason != fleet.ReasonConversationId {
		t.Errorf("reason = %q, want %q (the peer's reason must survive the relay)",
			fe.Reason, fleet.ReasonConversationId)
	}
}

// The runtime hint reaches the peer on this route too, the same way it does on
// State: the peer resolves an id among its OWN runtimes (§13.1).
func TestReadSessionForwardsTheRuntimeHint(t *testing.T) {
	var rec capture
	srv := peerServing(t, http.StatusOK, fleet.Session{
		State: fleet.SessionState{Status: fleet.StatusWorking, Confidence: fleet.ConfidenceObserved},
	}, &rec)

	req := caller
	req.RuntimeHint = "beta"
	_, _ = New("peerbox", srv.URL).ReadSession(
		context.Background(), req, fleet.SessionRef{ID: "s1"}, nil)
	if rec.query != "runtime=beta" {
		t.Errorf("query = %q, want runtime=beta", rec.query)
	}
}
