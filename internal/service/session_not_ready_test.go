package service

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// #537: a send into a session whose lane is still coming up is a retryable
// conflict with its own reason — not the 400 `invalid` a caller reads as final.
func TestWriteDriverError_SessionNotReadyIsRetryableConflict(t *testing.T) {
	w := httptest.NewRecorder()
	writeDriverError(w, "m1", 0, fmt.Errorf("lane still coming up; nothing was written: %w", driver.ErrSessionNotReady))
	if w.Code != 409 {
		t.Fatalf("status = %d, want 409: %s", w.Code, w.Body)
	}
	var env fleet.ErrorEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	e := env.Error
	if e.Kind != fleet.ErrorConflict || !e.Retryable || e.Reason != fleet.ReasonSessionNotReady {
		t.Errorf("error = %+v", e)
	}
	if w.Header().Get("Retry-After") == "" {
		t.Error("no Retry-After header")
	}
}
