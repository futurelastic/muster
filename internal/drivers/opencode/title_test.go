package opencode

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// muster #872: the service holds a renamed session's name, and this driver sets
// the runtime's title to match, on both wire lines.

func titleOf(t *testing.T, d *Driver, id string) string {
	t.Helper()
	known, ok := d.wasSeen(id)
	if !ok {
		t.Fatalf("session %s is not known", id)
	}
	return known.name
}

func syncTitleTo(d *Driver, id, title string) fleet.TitleSync {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return d.SyncTitle(ctx, testReq, fleet.SessionRef{ID: id, Name: title})
}

func TestSyncTitle(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	lines := map[string]func(t *testing.T) *Driver{
		"1.x": func(t *testing.T) *Driver {
			d := newStateDriver(t, t.TempDir())
			t.Cleanup(func() { _ = d.Shutdown() })
			return d
		},
		"2.x": func(t *testing.T) *Driver { d, _ := newWire2StartDriver(t); return d },
	}
	for line, start := range lines {
		t.Run(line, func(t *testing.T) {
			d := start(t)
			cwd := t.TempDir()
			sess := mustCreate(t, d, "k-"+line, fleet.SessionSpec{Name: "before", Cwd: fleet.AbsolutePath(cwd)})

			got := syncTitleTo(d, sess.ID, "after 💬")
			if got.Status != fleet.TitleSynced || got.Receipt != nil {
				t.Fatalf("sync = %+v", got)
			}
			if name := titleOf(t, d, sess.ID); name != "after 💬" {
				t.Errorf("the driver lists %q", name)
			}
			if d.store != nil {
				if rec := d.store.load(sess.ID); rec == nil || rec.Name != "after 💬" {
					t.Errorf("the record keeps %+v", rec)
				}
			}
			// A read right after shows the new title, not a kept older answer.
			if _, err := d.State(context.Background(), testReq, sess.SessionRef); err != nil {
				t.Fatal(err)
			}
			if name := titleOf(t, d, sess.ID); name != "after 💬" {
				t.Errorf("after a read the driver lists %q", name)
			}

			marker := filepath.Join(cwd, ".fake-title")
			if err := os.WriteFile(marker, []byte("ignore"), 0o600); err != nil {
				t.Fatal(err)
			}
			if got := syncTitleTo(d, sess.ID, "ignored"); got.Status != fleet.TitleFailed {
				t.Errorf("a title the runtime did not keep = %+v, want failed", got)
			}
			if err := os.WriteFile(marker, []byte("hang"), 0o600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if got := d.SyncTitle(ctx, testReq, fleet.SessionRef{ID: sess.ID, Name: "late"}); got.Status != fleet.TitlePending {
				t.Errorf("a runtime that did not answer = %+v, want pending", got)
			}
		})
	}
}

func TestSyncTitle_AParkedSessionIsNotStarted(t *testing.T) {
	skipOnWindows(t, "starts the stand-in runtime as a real child process")
	d, clock, _, _ := newParkDriver(t)
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{Name: "idler"})
	srv := parkSession(t, d, clock, sess.ID)

	if got := syncTitleTo(d, sess.ID, "new"); got.Status != fleet.TitleFailed {
		t.Errorf("sync of a parked session = %+v, want failed", got)
	}
	if got := d.phaseOf(srv); got != phaseParked {
		t.Errorf("phase after the sync = %d, want still parked", got)
	}
}

func TestSyncTitle_UnknownSession(t *testing.T) {
	d := newTestDriver(t, newFakeServer(t))
	if got := syncTitleTo(d, "ses_absent", "x"); got.Status != fleet.TitleFailed {
		t.Errorf("sync of an unknown session = %+v, want failed", got)
	}
}
