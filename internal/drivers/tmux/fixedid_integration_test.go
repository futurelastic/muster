//go:build !windows

package tmux

// muster #873 against a real multiplexer, on private servers (see serverRig):
// what a fake cannot show is that the option survives a rename, that a listing
// reads it, and that the driver's own commands are accepted.

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/state"
)

func TestFixedIDSurvivesARenameAndARestartLiveLinux(t *testing.T) {
	r := newServerRig(t)
	dir, cwd := t.TempDir(), t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	start := func() *Driver {
		t.Helper()
		st, err := state.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		return New("testbox", WithState(st), WithFixedIDs(), WithBinary(r.wrapper), WithServer(r.name),
			WithBareExec(), WithCommandBuilder(func(fleet.SessionSpec, string) []string { return []string{"sleep", "600"} }))
	}
	// named is the listed session the multiplexer calls name.
	named := func(d *Driver, name string) fleet.Session {
		t.Helper()
		col, err := d.List(ctx, testCaller, driver.ListFilter{})
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range col.Items() {
			if s.Name == name {
				return s
			}
		}
		t.Fatalf("no session named %q: %+v", name, col.Items())
		return fleet.Session{}
	}
	option := func(name string) string {
		t.Helper()
		out, err := r.mux("-L", r.name, "list-panes", "-t", "="+name+":", "-F", "#{"+sessionIDOption+"}")
		if err != nil {
			t.Fatalf("reading the option of %q: %v %s", name, err, out)
		}
		if len(out) > 0 && out[len(out)-1] == '\n' {
			out = out[:len(out)-1]
		}
		return out
	}

	d := start()
	made, err := d.Create(ctx, testCaller, "k1", fleet.SessionSpec{Name: "plan", Cwd: fleet.AbsolutePath(cwd)})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	id := made.ID
	if !driver.ValidSessionID(id) || made.Name != "plan" {
		t.Fatalf("created id %q name %q", id, made.Name)
	}
	if got := option("plan"); got != id {
		t.Fatalf("the session's own copy = %q, want %q", got, id)
	}
	if got := named(d, "plan"); got.ID != id {
		t.Fatalf("listed under %q, want %q", got.ID, id)
	}

	ack, err := d.Rename(ctx, testCaller, fleet.SessionRef{Machine: "testbox", ID: id}, "plan two")
	if err != nil || ack.ID != id {
		t.Fatalf("rename = %+v, %v", ack, err)
	}
	if got := option("plan two"); got != id {
		t.Errorf("after the rename the session's copy = %q", got)
	}
	if got := named(d, "plan two"); got.ID != id {
		t.Errorf("after the rename listed under %q", got.ID)
	}
	ref := fleet.SessionRef{Machine: "testbox", ID: id}
	if !d.ProbeSession(ctx, testCaller, ref) {
		t.Error("the one-session probe did not find the id")
	}
	if _, err := d.State(ctx, testCaller, ref); err != nil {
		t.Errorf("state by id: %v", err)
	}

	// Either copy finds it again after a restart.
	if err := os.Remove(filepath.Join(dir, sessionIDsFile+".json")); err != nil {
		t.Fatal(err)
	}
	if got := named(start(), "plan two"); got.ID != id {
		t.Errorf("with the state lost, listed under %q", got.ID)
	}
	if out, err := r.mux("-L", r.name, "set-option", "-u", "-t", "plan two", sessionIDOption); err != nil {
		t.Fatalf("unsetting the option: %v %s", err, out)
	}
	d = start()
	if got := named(d, "plan two"); got.ID != id {
		t.Errorf("with the option lost, listed under %q", got.ID)
	}
	if got := option("plan two"); got != id {
		t.Errorf("the session's copy was not written again: %q", got)
	}

	// A session this service did not start is given an id, and the copy is
	// written by the multiplexer's own session id.
	if out, err := r.mux("-L", r.name, "new-session", "-d", "-s", "outside", "sleep", "600"); err != nil {
		t.Fatalf("starting a session by hand: %v %s", err, out)
	}
	// Asked for by name before anything has listed it.
	found, _, ok := d.SessionOfHandle(ctx, "outside")
	adopted := named(d, "outside")
	if !ok || found != adopted.ID {
		t.Errorf("by name before a listing = %q %v, listed under %q", found, ok, adopted.ID)
	}
	if !driver.ValidSessionID(adopted.ID) || option("outside") != adopted.ID {
		t.Errorf("adopted id %q, the session's copy %q", adopted.ID, option("outside"))
	}

	if _, err := d.Close(ctx, testCaller, ref); err != nil {
		t.Fatalf("close by id: %v", err)
	}
	if out, err := r.mux("-L", r.name, "has-session", "-t", "=plan two"); err == nil {
		t.Errorf("the session is still there: %s", out)
	}
}
