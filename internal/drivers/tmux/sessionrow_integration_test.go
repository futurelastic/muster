//go:build !windows

package tmux

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/futurelastic/muster/internal/driver"
)

// Against a real multiplexer, with and without the command channel: the words it
// refuses an absent session with are what sends the read on to the default one.
func TestSessionRowOnBothRealServers(t *testing.T) {
	for _, channel := range []bool{false, true} {
		name := "one process per call"
		if channel {
			name = "command channel"
		}
		t.Run(name, func(t *testing.T) {
			r := newServerRig(t)
			if o, err := r.mux("-L", r.name, "new-session", "-d", "-s", "own", "sleep 600"); err != nil {
				t.Fatalf("own: %v %s", err, o)
			}
			if o, err := r.mux("new-session", "-d", "-s", "legacy", "sleep 600"); err != nil {
				t.Fatalf("legacy: %v %s", err, o)
			}
			opts := []Option{WithBinary(r.wrapper), WithServer(r.name)}
			if channel {
				opts = append(opts, WithCommandChannel())
			}
			d := New("testbox", opts...)
			t.Cleanup(d.CloseCommandChannel)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()

			own, ok, _ := d.sessionRow(ctx, driver.PassRecord, "own")
			if !ok || own.session != "own" || own.pid <= 0 || strings.HasPrefix(own.paneID, defaultPanePrefix) {
				t.Errorf("own: %+v ok=%v", own, ok)
			}
			legacy, ok, _ := d.sessionRow(ctx, driver.PassRecord, "legacy")
			if !ok || legacy.session != "legacy" || !strings.HasPrefix(legacy.paneID, defaultPanePrefix) {
				t.Errorf("legacy: %+v ok=%v", legacy, ok)
			}
			if row, ok, _ := d.sessionRow(ctx, driver.PassRecord, "nobody"); ok {
				t.Errorf("nobody: %+v", row)
			}
			// A prefix of a name is not the name.
			if row, ok, _ := d.sessionRow(ctx, driver.PassRecord, "leg"); ok {
				t.Errorf("a prefix found %+v", row)
			}
		})
	}
}
