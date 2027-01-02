package remote

import (
	"context"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// muster #935: a peer's old `marker` field is dropped and the name keeps the
// icon.
func TestPeerSessionDropsItsMarkerThroughTheRelay(t *testing.T) {
	var rec capture
	srv := peerServing(t, 200, map[string]any{
		"items": []map[string]any{{
			"machine": "peerbox", "id": "s1💬", "name": "s1💬", "runtime": "tmux", "cwd": "/work",
			"marker": "💬",
			"state":  map[string]any{"status": "idle", "observedAt": "2027-01-01T00:00:00Z"},
		}},
		"sources":  []fleet.SourceStatus{{Machine: "peerbox", Status: fleet.SourceOK, ObservedAt: time.Now()}},
		"complete": true,
	}, &rec)
	d := New("peerbox", srv.URL)

	col, err := d.List(context.Background(), caller, driver.ListFilter{})
	if err != nil {
		t.Fatal(err)
	}
	items := col.Items()
	if len(items) != 1 {
		t.Fatalf("got %d sessions, want 1", len(items))
	}
	if items[0].Name != "s1💬" {
		t.Errorf("relayed name = %q, want %q", items[0].Name, "s1💬")
	}
}
