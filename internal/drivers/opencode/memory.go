package opencode

import (
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
)

// Reporting a session's resident memory (muster #535).
//
// The driver measures the processes that make up a session's runtime for the
// memory limit (#534, memguard.go). This is the same figure on the state a client
// already polls: Bytes is what groupRSS returns, so a reader sees a session grow
// toward exactly the number the limit stops it at. On the 1.x line that is the
// runtime's process group; on the 2.x line it is the group plus the descendants
// down to the terminal daemon, because each tool server there is in a group of its
// own (muster #770, rss_linux.go).
//
// A measurement walks /proc for those processes, which is cheap but not free, and
// a listing asks about every session it returns. So a server keeps its last figure
// and a read reuses it for rssRefresh before walking again; a read that finds
// nothing measured yet measures once, synchronously, so a first state read carries
// a figure rather than "not yet". Nothing runs on the request path that a
// background sweep could do better: this measurement does not touch the runtime and
// takes microseconds, so it does not need the scratch walk's off-path discipline.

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
		srv.proc.pid() == 0 {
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

	// The processes that make up the session's runtime (rss_linux.go, muster
	// #770): its own process group, plus, on the 2.x line, the descendants down to
	// the terminal daemon — so the tool servers, each in a group of its own, are
	// counted too.
	rss, ok := d.measureRSS(srv)
	if !ok {
		return nil
	}
	m.mu.Lock()
	m.have, m.at, m.bytes = true, now, rss
	m.mu.Unlock()
	return &fleet.ResidentMemory{Bytes: rss, AsOf: now.UTC(), Limit: d.memLimit}
}
