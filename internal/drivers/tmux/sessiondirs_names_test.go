package tmux

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// What a create of this name keeps its directories under when the name's own id
// is free (muster #755). The driver itself never finds a directory by name.

func newSandboxLayout(root, session string) sandboxLayout {
	return sandboxLayoutAt(root, nameDirID(session))
}

func agentSpecDirFor(root, session string) string { return filepath.Join(root, nameDirID(session)) }

func statusLineDirFor(root, session string) string { return filepath.Join(root, nameDirID(session)) }

// sandboxStateFor is the report kept under the name's own id. A test of what a
// session is listed with lists it instead.
func (d *Driver) sandboxStateFor(session string) *fleet.SandboxState {
	if rec := d.sandboxReportOf(nameDirID(session)); rec != nil {
		return copySandboxState(rec.State)
	}
	return nil
}

// sweepListed runs the sweep over what the multiplexer lists now, as List does.
func sweepListed(t *testing.T, d *Driver) {
	t.Helper()
	rows, err := d.enumerateRows(context.Background(), driver.PassList)
	if err != nil {
		t.Fatal(err)
	}
	d.sweepSessionDirs(context.Background(), rows)
}

// closeStarted puts the session the last create started on the multiplexer, with
// the command it was started with, and closes it.
func closeStarted(t *testing.T, d *Driver, f *fakeMux) string {
	t.Helper()
	argv := newSessionArgv(f)
	name := sessionNameOf(argv)
	f.addSession(fakeSession{name: name, paneID: "%" + name, cwd: "/work/x", pid: 900, created: 1785760000,
		title: "2_1_220", startCmd: strings.Join(agentArgv(argv), " ")}, idleFixtureFor(name))
	started := time.Unix(1785760000, 0)
	req := testCaller
	req.Expect.StartedAt = &started
	if _, err := d.Close(context.Background(), req, fleet.SessionRef{Machine: "testbox", ID: name, Name: name}); err != nil {
		t.Fatal(err)
	}
	return name
}
