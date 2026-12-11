package opencode

import (
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
)

// Reporting a session's resident memory (muster #535).
//
// The driver measures a session's whole process group for the memory limit
// (#534, memguard.go). This is the same figure on the state a client already
// polls: Bytes is what groupRSS returns, so a reader sees a session grow toward
// exactly the number the limit stops it at.
//
// A measurement walks /proc for the session's process group, which is cheap but
// not free, and a listing asks about every session it returns. So a server keeps
// its last figure and a read reuses it for rssRefresh before walking again; a
// read that finds nothing measured yet measures once, synchronously, so a first
// state read carries a figure rather than "not yet". Nothing runs on the request
// path that a background sweep could do better: this measurement does not touch
// the runtime and takes microseconds, so it does not need the scratch walk's
// off-path discipline.

// rssRefresh is how old a session's measured resident memory may get before a
// state read measures it again. It matches the limit's own sweep interval
// (defaultMemorySweepEvery), so a client sees roughly the same freshness the
// stop is decided on.
const rssRefresh = defaultMemorySweepEvery

// rssMemo is one server's last resident-memory measurement.
type rssMemo struct {
	mu    sync.Mutex
	have  bool
	at    time.Time
	bytes int64
}

// residentMemory is the figure State and List attach for srv. nil when there is
// no process of the session's own to measure — parked, exited, or shared mode,
// where one process serves every session — or the platform cannot measure it.
func (d *Driver) residentMemory(srv *server) *fleet.ResidentMemory {
	if d.shared != nil || srv == nil || d.phaseOf(srv) != phaseRunning ||
		srv.proc == nil || srv.proc.cmd == nil || srv.proc.cmd.Process == nil {
		return nil
	}
	m := &srv.rss
	now := d.now()
	m.mu.Lock()
	if m.have && now.Sub(m.at) < rssRefresh {
		bytes, at := m.bytes, m.at
		m.mu.Unlock()
		return &fleet.ResidentMemory{Bytes: bytes, AsOf: at.UTC(), Limit: d.memLimit}
	}
	m.mu.Unlock()

	// The process group leader's pid is the group id (procgroup sets Setpgid).
	rss, ok := d.measureRSS(srv.proc.cmd.Process.Pid)
	if !ok {
		return nil
	}
	m.mu.Lock()
	m.have, m.at, m.bytes = true, now, rss
	m.mu.Unlock()
	return &fleet.ResidentMemory{Bytes: rss, AsOf: now.UTC(), Limit: d.memLimit}
}
