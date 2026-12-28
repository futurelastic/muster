package opencode

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/futurelastic/muster/internal/keeper"
)

// What names an engine's processes once the engine is gone (muster #913).
//
// A stop lists the engine's descendants by parent id before it stops the engine
// (#763, process.go). An engine that has already died, by itself or killed by the
// kernel, has no descendants left to list: its tool servers were re-parented, and
// one that ignores its closed input and hides its environment is then named by
// nothing. So the list is also read while the engine lives, and kept: at the end
// of a start, when the session's tool servers have been checked, and each time
// this driver learns that a turn ended. It is not read continuously (#763
// rejected that), so what started since the last of those moments, and before
// the engine died, is not on it.
//
// A kept entry is a pid and a start time, and the list carries the identity of
// the boot it was read in: a start time alone does not survive a reboot (Linux
// counts it from boot). What is ended is ended by stopListed, with every check it
// makes — this file adds only that the boot is the same one and that the engine
// is gone.
//
// The list is kept beside the session's record, in a file of its own rather than
// a field of it: it is written when a turn ends, and the record has writers of
// its own that such a write must not race. The name does not end in .json, so
// nothing that reads records sees it.

// procID names one process within one boot.
type procID struct {
	Pid   int    `json:"pid"`
	Start string `json:"start"`
}

// trailFile is the kept list on disk. It holds numbers only: no command line and
// no environment is read for it.
type trailFile struct {
	// Boot is the identity of the boot the list was read in.
	Boot string `json:"boot"`
	// Engine is the process the listed ones descend from.
	Engine procID   `json:"engine"`
	Procs  []procID `json:"procs"`
}

// trailSuffix is the file's extension beside the session records.
const trailSuffix = ".procs"

// procTrail is one server's kept list.
type procTrail struct {
	// path is the file the list is copied to, empty without a state directory.
	path string
	// dir is the scoped directory's name, for the log.
	dir    string
	boot   string
	engine procID

	// mu serialises reading the list again with ending what is on it, and guards
	// procs.
	mu    sync.Mutex
	procs []procID
	// queued is set while a read is waiting to start, so turn ends that arrive
	// together make one.
	queued atomic.Bool
}

func loadTrail(path string) (trailFile, bool) {
	var f trailFile
	raw, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(raw, &f) != nil {
		return trailFile{}, false
	}
	return f, true
}

// saveLocked copies the list to disk: the file is removed when there is nothing
// to name. A write that fails leaves the list in memory, which still serves
// every end this process sees.
func (t *procTrail) saveLocked() error {
	if t.path == "" {
		return nil
	}
	if len(t.procs) == 0 {
		if err := os.Remove(t.path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	raw, err := json.Marshal(trailFile{Boot: t.boot, Engine: t.engine, Procs: t.procs})
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Dir(t.path), t.path, raw)
}

// read lists the engine's descendants again and keeps them, with the earlier
// entries that are still running: one whose own parent has exited since is no
// longer a descendant and is still the session's. A read made when the engine is
// gone, or that fails, keeps what was there.
func (t *procTrail) read() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	procs, ok := trailOf(t.engine, t.procs)
	if !ok || slices.Equal(procs, t.procs) {
		return nil
	}
	t.procs = procs
	return t.saveLocked()
}

// listedLocked is the list in the form stopListed takes.
func (t *procTrail) listedLocked() []listedProc {
	out := make([]listedProc, 0, len(t.procs))
	for _, p := range t.procs {
		out = append(out, listedProc{pid: p.Pid, start: p.Start, dir: t.dir})
	}
	return out
}

// settleLocked keeps only what did not stop, so a later moment tries it again.
// The file is touched only while it is still this engine's: it may have been
// removed with the session's record, or be a newer server's by now.
func (t *procTrail) settleLocked(left []strayProc) {
	stuck := pidsSet(left)
	kept := t.procs[:0:0]
	for _, p := range t.procs {
		if stuck[p.Pid] {
			kept = append(kept, p)
		}
	}
	t.procs = kept
	if f, ok := loadTrail(t.path); ok && f.Engine == t.engine && f.Boot == t.boot {
		_ = t.saveLocked() // a file left behind names only processes that are checked again before any signal
	}
}

// endIfGone ends the listed processes, when the engine is seen to have ended. An
// engine that is running, or a table that cannot be read, ends nothing.
func (t *procTrail) endIfGone() (stopped, left []strayProc) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.procs) == 0 || !engineEnded(t.engine) {
		return nil, nil
	}
	stopped, left = stopListed(t.dir, t.listedLocked())
	t.settleLocked(left)
	return stopped, left
}

// mergeListed adds to live the kept entries for pids it does not already hold.
func mergeListed(live, kept []listedProc) []listedProc {
	have := make(map[int]bool, len(live))
	for _, p := range live {
		have[p.pid] = true
	}
	for _, p := range kept {
		if !have[p.pid] {
			live = append(live, p)
		}
	}
	return live
}

// startTrail begins the kept list of a server that has just come to serve the
// session id (a create, a relaunch, an adoption), and reads it once. Nothing is
// kept where the sweep is off, on a shared server, or where this boot or the
// engine cannot be identified.
func (d *Driver) startTrail(id string, srv *server) {
	if d.shared != nil || srv == nil || !srv.straySweep || srv.dir == "" || !srv.engineIsOurs() {
		return
	}
	boot, err := keeper.BootID()
	if err != nil || boot == "" {
		return
	}
	engine, ok := entryOf(srv.proc.pid())
	if !ok {
		return
	}
	t := &procTrail{dir: filepath.Base(srv.dir), boot: boot, engine: procID{Pid: engine.pid, Start: engine.start}}
	if d.store != nil && safeID(id) {
		t.path = d.store.trailPath(id)
		// An adopted engine's list from before the restart, and whatever an earlier
		// engine's end could not stop. Each is checked again before it is kept.
		if f, ok := loadTrail(t.path); ok && f.Boot == boot {
			t.procs = f.Procs
		}
	}
	srv.trail.Store(t)
	d.readTrail(t)
}

func (d *Driver) readTrail(t *procTrail) {
	if err := t.read(); err != nil {
		d.say("opencode: could not keep the list of processes a session started (dir %s): %v", t.dir, err)
	}
}

// turnOverTrail reads a session's list again, off the caller: the turn that ended
// may have started processes. Reads that are already waiting are not queued twice.
func (d *Driver) turnOverTrail(id string) {
	k, ok := d.wasSeen(id)
	if !ok || k.srv == nil {
		return
	}
	t := k.srv.trail.Load()
	if t == nil || !t.queued.CompareAndSwap(false, true) {
		return
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.closed {
		return
	}
	d.trailWG.Add(1) // under d.mu, so Shutdown, which sets closed first, waits for it
	go func() {
		defer d.trailWG.Done()
		t.queued.Store(false)
		d.readTrail(t)
	}()
}

// endTrail ends what srv's engine left running when it ended by itself.
func (d *Driver) endTrail(srv *server) {
	t := srv.trail.Load()
	if t == nil {
		return
	}
	stopped, left := t.endIfGone()
	d.sayStrays("left running when their session's runtime process ended", stopped, left)
}

// endRecorded ends what the engine of an earlier service's session left running,
// from the list beside its record: the start-up and the close of a session that
// was not relaunched, where that engine is no longer a server to stop. A list
// from another boot names nothing that can still be running; it is removed and
// nothing is signalled.
func (d *Driver) endRecorded(rec *sessionRecord) {
	if d.noStraySweep || d.store == nil || !safeID(rec.ID) {
		return
	}
	path := d.store.trailPath(rec.ID)
	f, ok := loadTrail(path)
	if !ok {
		return
	}
	boot, err := keeper.BootID()
	if err != nil || boot == "" {
		return
	}
	if f.Boot != boot {
		_ = os.Remove(path)
		return
	}
	t := &procTrail{path: path, dir: filepath.Base(rec.Dir), boot: boot, engine: f.Engine, procs: f.Procs}
	stopped, left := t.endIfGone()
	d.sayStrays("left running after their session's runtime process had ended", stopped, left)
}
