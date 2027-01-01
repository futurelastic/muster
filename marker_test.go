package fleet

import (
	"encoding/json"
	"strings"
	"testing"
)

// muster #935: `marker` is gone from the session wire — a service that still
// sends it has the key dropped — and a label keyed "marker" is still just a
// label.
func TestSessionMarkerWireShape(t *testing.T) {
	state := ObservedState(StatusIdle, "fixture", nil)

	labelled, err := json.Marshal(Session{
		SessionRef: SessionRef{ID: "b"}, Labels: map[string]string{"marker": "x"}, State: state,
	})
	if err != nil {
		t.Fatal(err)
	}
	var back Session
	if err := json.Unmarshal(labelled, &back); err != nil {
		t.Fatal(err)
	}
	if back.Labels["marker"] != "x" {
		t.Errorf("label keyed marker lost: %v", back.Labels)
	}

	old := []byte(`{"id":"a","name":"work💬","marker":"💬","labels":{"marker":"x"}}`)
	if err := json.Unmarshal(old, &back); err != nil {
		t.Fatal(err)
	}
	if back.Name != "work💬" || back.Labels["marker"] != "x" {
		t.Errorf("an older service's marker corrupted the session: %+v", back)
	}
	again, err := json.Marshal(back)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(again), `"marker":"💬"`) {
		t.Errorf("a marker key was written back on the wire: %s", again)
	}
}
