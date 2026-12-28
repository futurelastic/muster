//go:build unix

package opencode

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/keeper"
)

// muster #913: a tool server that ignores its closed input and shows no
// environment is still ended when its engine died first. The engine is killed
// outright here, by its pid alone, so no parent link is left for a stop to read;
// only the list kept while it lived names what it started.

// finishTurn runs one turn in a session and lets the driver learn that it ended,
// the moment the list is read again. It returns once every pid is on the list.
func finishTurn(t *testing.T, d *Driver, ref fleet.SessionRef, pids ...int) {
	t.Helper()
	known, ok := d.wasSeen(ref.ID)
	if !ok || known.srv == nil {
		t.Fatalf("session %s is not known to the driver", ref.ID)
	}
	data := filepath.Join(known.srv.dir, "xdg", "data")
	reply := []byte(`[{"info":{"role":"assistant","time":{"completed":1}}}]`)
	if err := os.WriteFile(filepath.Join(data, "fake-messages.json"), reply, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := sendText(t, d, ref, "go"); err != nil {
		t.Fatalf("Send: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		parkState(t, d, ref) // a read that finds the turn over
		f, _ := loadTrail(d.store.trailPath(ref.ID))
		missing := slices.DeleteFunc(slices.Clone(pids), func(pid int) bool {
			return slices.ContainsFunc(f.Procs, func(p procID) bool { return p.Pid == pid })
		})
		if len(missing) == 0 {
			return
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("pids %v were never listed; the list holds %v", missing, f.Procs)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func killEngine(t *testing.T, engine int) {
	t.Helper()
	if err := syscall.Kill(engine, syscall.SIGKILL); err != nil {
		t.Fatalf("killing the engine: %v", err)
	}
}

func waitNoFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(path); os.IsNotExist(err) {
			return
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("%s is still there", path)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestEngineDeath_AHiddenToolServerAndItsChildAreStopped(t *testing.T) {
	needsProcessScan(t)
	d := newStateDriver(t, t.TempDir(), withStraySweep())
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{})
	engine := inside(t, d, sess.ID).Pid
	leakGuard(t, engine)
	child, grand := hiddenDescendantAt(t, d, sess.ID)
	finishTurn(t, d, sess.SessionRef, child, grand)

	killEngine(t, engine)

	waitGone(t, "the tool server of the engine that died", child)
	waitGone(t, "the child of that tool server", grand)
	waitNoFile(t, d.store.trailPath(sess.ID))
}

// The engine of a session dies while the service is not running: the next start
// reads the list beside the record.
func TestEngineDeath_WhileTheServiceIsDownTheNextStartStopsThem(t *testing.T) {
	needsProcessScan(t)
	state := t.TempDir()
	d1, _ := adoptDriver(t, state, withStraySweep())
	sess := mustCreate(t, d1, "k1", fleet.SessionSpec{Name: "keeper"})
	engine := inside(t, d1, sess.ID).Pid
	leakGuard(t, engine)
	child, grand := hiddenDescendantAt(t, d1, sess.ID)
	finishTurn(t, d1, sess.SessionRef, child, grand)
	if err := d1.Shutdown(); err != nil {
		t.Fatal(err)
	}
	if !alive(child) {
		t.Fatal("a clean stop that left the engine running stopped its tool server")
	}
	killEngine(t, engine)
	waitGone(t, "the engine", engine)

	d2, _ := adoptDriver(t, state, withStraySweep())
	t.Cleanup(func() { _ = d2.Shutdown() })
	waitGone(t, "the tool server of the engine that died", child)
	waitGone(t, "the child of that tool server", grand)
}

// An adopted engine that dies: the list read before the restart is carried on.
func TestEngineDeath_AnAdoptedEnginesToolServersAreStopped(t *testing.T) {
	needsProcessScan(t)
	state := t.TempDir()
	d1, _ := adoptDriver(t, state, withStraySweep())
	sess := mustCreate(t, d1, "k1", fleet.SessionSpec{Name: "keeper"})
	engine := inside(t, d1, sess.ID).Pid
	leakGuard(t, engine)
	child, grand := hiddenDescendantAt(t, d1, sess.ID)
	finishTurn(t, d1, sess.SessionRef, child, grand)
	if err := d1.Shutdown(); err != nil {
		t.Fatal(err)
	}

	d2, _ := adoptDriver(t, state, withStraySweep())
	t.Cleanup(func() { _ = d2.Shutdown() })
	if after := inside(t, d2, sess.ID); after.Pid != engine {
		t.Fatalf("pid %d after the restart, %d before: the engine was not adopted", after.Pid, engine)
	}
	killEngine(t, engine)

	waitGone(t, "the tool server of the adopted engine that died", child)
	waitGone(t, "the child of that tool server", grand)
}

// A process whose own parent has exited since it was listed is no longer a
// descendant of the live engine; the kept list still names it at the stop.
func TestClose_StopsAListedProcessWhoseParentHasExited(t *testing.T) {
	needsProcessScan(t)
	d := newStateDriver(t, t.TempDir(), withStraySweep())
	sess := mustCreate(t, d, "k1", fleet.SessionSpec{})
	child, grand := hiddenDescendantAt(t, d, sess.ID)
	finishTurn(t, d, sess.SessionRef, child, grand)
	if err := killProc(child); err != nil {
		t.Fatal(err)
	}
	waitGone(t, "the tool server", child)
	path := d.store.trailPath(sess.ID)

	if _, err := d.Close(t.Context(), testReq, sess.SessionRef); err != nil {
		t.Fatalf("Close: %v", err)
	}
	waitGone(t, "the re-parented child of the tool server", grand)
	waitNoFile(t, path)
}

// A listed pid that now belongs to another process is not signalled, nor is
// anything on a list from another boot, or while the engine is running.
func TestEndRecorded_SignalsOnlyWhatStillMatches(t *testing.T) {
	needsProcessScan(t)
	d := newStateDriver(t, t.TempDir(), withStraySweep())
	boot, err := keeper.BootID()
	if err != nil {
		t.Skipf("no boot identity here: %v", err)
	}
	identity := func(pid int) procID {
		e, ok := entryOf(pid)
		if !ok {
			t.Fatalf("pid %d is not in the process table", pid)
		}
		return procID{Pid: pid, Start: e.start}
	}
	// An engine that has ended: a process run to its end.
	done := exec.Command("/bin/sh", "-c", "exit 0")
	if err := done.Run(); err != nil {
		t.Fatal(err)
	}
	ended := procID{Pid: done.Process.Pid, Start: "1"}

	stranger := spawnStray(t, strayAt{})
	rec := &sessionRecord{ID: "ses_trail", Dir: filepath.Join(d.sessionRoot, "muster-opencode-1")}
	path := d.store.trailPath(rec.ID)
	run := func(f trailFile) {
		t.Helper()
		raw, err := json.Marshal(f)
		if err != nil {
			t.Fatal(err)
		}
		if err := writeFileAtomic(d.store.dir, path, raw); err != nil {
			t.Fatal(err)
		}
		d.endRecorded(rec)
	}
	mustBeAlive := func(what string) {
		t.Helper()
		if !alive(stranger) {
			t.Fatalf("%s: the process was signalled", what)
		}
	}

	reused := identity(stranger)
	reused.Start += "0"
	run(trailFile{Boot: boot, Engine: ended, Procs: []procID{reused}})
	mustBeAlive("a pid that now belongs to another process")

	run(trailFile{Boot: "another boot", Engine: ended, Procs: []procID{identity(stranger)}})
	mustBeAlive("a list from another boot")
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("the list from another boot was kept: %v", err)
	}

	run(trailFile{Boot: boot, Engine: identity(os.Getpid()), Procs: []procID{identity(stranger)}})
	mustBeAlive("an engine that is still running")

	// The same entry with its engine gone is ended: the three above were held back
	// by what they name and not by the harness.
	run(trailFile{Boot: boot, Engine: ended, Procs: []procID{identity(stranger)}})
	waitGone(t, "the listed process of an engine that ended", stranger)
	waitNoFile(t, path)
}

// The same against a REAL runtime (opt-in, like the rest of the family): the
// tool server ignores SIGTERM, keeps a child and has no environment, and the
// engine is killed with no turn ever run, so the list read at the start is what
// names them.
//
//	FLEET_OPENCODE_INTEGRATION=1     the family gate
//	FLEET_OPENCODE_V1_BIN=<path>     a 1.19.x binary
//	FLEET_OPENCODE_V2_BIN=<path>     a 2.x binary
func TestV2Wire_ADeadEnginesToolServerIsStopped(t *testing.T) {
	if os.Getenv("FLEET_OPENCODE_INTEGRATION") != "1" {
		t.Skip("set FLEET_OPENCODE_INTEGRATION=1 to run against a real opencode server")
	}
	for name, require := range map[string]func(*testing.T) string{"1.x": requireV1Probe, "2.x": requireV2Probe} {
		t.Run(name, func(t *testing.T) {
			d, marker, root := sweepToolServerDriver(t, require(t), "dead-engine-"+name, true, false)
			defer func() { _ = d.Shutdown() }()
			sess := mustCreate(t, d, "dead-engine", fleet.SessionSpec{})
			shell, grand := findToolServer(t, marker)
			watch := recordToolServer(t, root, shell, grand, "dead_engine/"+name, true)
			known, ok := d.wasSeen(sess.ID)
			if !ok || known.srv == nil {
				t.Fatal("the session is not running")
			}

			killEngine(t, known.srv.proc.pid())

			watch.assertGone(t)
		})
	}
}
