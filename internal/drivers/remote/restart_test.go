package remote

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// A peer that restarts (muster #592). The values this driver learned by probing
// the peer — its build, its input limit — describe the process that answered the
// probe. Once another process answers on the same address they are about a
// program that no longer runs, and the peer's startedAt on /v1/health is what
// says so.

// peerFace is what the peer process currently running says about itself.
type peerFace struct {
	startedAt string
	revision  string
	maxInput  int
	labels    bool
}

// restartablePeer is an HTTP peer whose process can be swapped under its
// address: the same URL, another startedAt and build. The switches make it
// misbehave the ways a restarting peer does, and the counters say what it was
// asked.
type restartablePeer struct {
	srv  *httptest.Server
	face atomic.Pointer[peerFace]

	refuse           atomic.Bool  // drop every connection without answering
	healthStatus     atomic.Int32 // non-zero: /v1/health answers this instead
	dropWhoami       atomic.Bool  // drop only /v1/whoami
	noRuntimes       atomic.Bool  // list no runtime
	closeAfterAnswer atomic.Bool  // send Connection: close on every answer

	health, runtimes, whoami, streams atomic.Int64

	mu     sync.Mutex
	stream chan struct{} // closed to end the event streams now open
}

func newRestartablePeer(t *testing.T) *restartablePeer {
	t.Helper()
	p := &restartablePeer{stream: make(chan struct{})}
	p.face.Store(&peerFace{startedAt: "2026-01-01T00:00:00.000000001Z", revision: "old", maxInput: 1024, labels: true})
	p.srv = httptest.NewServer(http.HandlerFunc(p.serve))
	t.Cleanup(p.srv.Close)
	// Registered after Close, so it runs first: an open stream must be let go
	// before the server can finish closing.
	t.Cleanup(p.endStreams)
	return p
}

// restart swaps in another process: a new startedAt and a new build.
func (p *restartablePeer) restart(revision string) {
	next := *p.face.Load()
	next.startedAt, next.revision = "2026-01-02T00:00:00.000000002Z", revision
	p.face.Store(&next)
}

func (p *restartablePeer) endStreams() {
	p.mu.Lock()
	defer p.mu.Unlock()
	close(p.stream)
	p.stream = make(chan struct{})
}

func drop(w http.ResponseWriter) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		panic("test server cannot hijack")
	}
	conn, _, err := hj.Hijack()
	if err != nil {
		return
	}
	if tcp, ok := conn.(*net.TCPConn); ok {
		_ = tcp.SetLinger(0)
	}
	_ = conn.Close()
}

func (p *restartablePeer) serve(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/v1/health":
		p.health.Add(1)
	case "/v1/runtimes":
		p.runtimes.Add(1)
	case "/v1/whoami":
		p.whoami.Add(1)
	}
	if p.refuse.Load() || (r.URL.Path == "/v1/whoami" && p.dropWhoami.Load()) {
		drop(w)
		return
	}
	if p.closeAfterAnswer.Load() {
		w.Header().Set("Connection", "close")
	}
	w.Header().Set("Content-Type", "application/json")
	face := *p.face.Load()
	sources := []fleet.SourceStatus{{Machine: "peerbox", Status: fleet.SourceOK, ObservedAt: time.Now()}}
	switch {
	case r.URL.Path == "/v1/health":
		if code := p.healthStatus.Load(); code != 0 {
			w.WriteHeader(int(code))
			return
		}
		body := map[string]any{
			"startedAt":     face.startedAt,
			"build":         fleet.Build{Known: true, Revision: face.revision},
			"maxInputBytes": face.maxInput,
		}
		if face.labels {
			body["labels"] = fleet.SelfLabelLimits()
		}
		_ = json.NewEncoder(w).Encode(body)
	case r.URL.Path == "/v1/runtimes":
		items := []fleet.RuntimeInfo{}
		if !p.noRuntimes.Load() {
			items = append(items, fleet.RuntimeInfo{
				Machine: "peerbox", Runtime: "claude-code-tmux",
				Capabilities: fleet.DriverCapabilities{DeadlineMs: 5000, Source: fleet.CapabilitiesObserved},
			})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": items, "sources": sources, "complete": true})
	case r.URL.Path == "/v1/whoami":
		_ = json.NewEncoder(w).Encode(map[string]any{"listsYou": true, "grants": []string{"read"}})
	case r.URL.Path == "/v1/events":
		p.mu.Lock()
		end := p.stream
		p.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		p.streams.Add(1)
		select {
		case <-end:
		case <-r.Context().Done():
		}
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/sessions"):
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(fleet.Session{
			SessionRef: fleet.SessionRef{Machine: "peerbox", ID: "s1"},
			State:      fleet.ObservedState(fleet.StatusIdle, "fixture", nil),
		})
	case r.URL.Path == "/v1/sessions":
		_ = json.NewEncoder(w).Encode(map[string]any{"items": []fleet.Session{}, "sources": sources, "complete": true})
	default:
		http.NotFound(w, r)
	}
}

// testClock is the driver's clock: the real one plus an offset, or one frozen
// instant while set. Read from the driver's background work, so guarded.
type testClock struct {
	mu     sync.Mutex
	offset time.Duration
	frozen time.Time
}

func (c *testClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.frozen.IsZero() {
		return c.frozen
	}
	return time.Now().Add(c.offset)
}

func (c *testClock) advance(by time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.offset += by
}

func (c *testClock) freeze(at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.frozen = at
}

func newRestartDriver(t *testing.T, p *restartablePeer, opts ...Option) (*Driver, *testClock) {
	t.Helper()
	clock := &testClock{}
	d := New("peerbox", p.srv.URL, append([]Option{withClock(clock.now)}, opts...)...)
	t.Cleanup(d.Shutdown)
	return d, clock
}

func eventually(t *testing.T, within time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("not within %s: %s", within, what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// settled waits until a counter has stopped moving.
func settled(t *testing.T, n *atomic.Int64) int64 {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		was := n.Load()
		time.Sleep(100 * time.Millisecond)
		if n.Load() == was {
			return was
		}
		if time.Now().After(deadline) {
			t.Fatalf("still climbing after 5s: %d", n.Load())
		}
	}
}

func learnOldBuild(t *testing.T, d *Driver) {
	t.Helper()
	if err := d.RefreshCapabilities(context.Background(), caller); err != nil {
		t.Fatal(err)
	}
	if got := d.Build().Revision; got != "old" {
		t.Fatalf("setup: build = %q, want old", got)
	}
}

func TestARestartSeenAsAFailureThenAnAnswerIsReadAtOnce(t *testing.T) {
	p := newRestartablePeer(t)
	d, _ := newRestartDriver(t, p)
	learnOldBuild(t, d)

	p.refuse.Store(true)
	listOnce(t, d)
	p.restart("new")
	p.refuse.Store(false)
	before := p.runtimes.Load()
	listOnce(t, d)

	eventually(t, 2*time.Second, "the new build and a fresh capability read", func() bool {
		return d.Build().Revision == "new" && p.runtimes.Load() > before
	})
}

func TestARestartNoCallSawIsFoundOnTheNextContact(t *testing.T) {
	p := newRestartablePeer(t)
	d, clock := newRestartDriver(t, p)
	learnOldBuild(t, d)

	p.restart("new")
	clock.advance(6 * time.Second)
	listOnce(t, d)
	eventually(t, 2*time.Second, "the new build", func() bool { return d.Build().Revision == "new" })

	asked := settled(t, &p.health)
	for range 50 {
		listOnce(t, d)
	}
	if got := settled(t, &p.health); got != asked {
		t.Errorf("50 contacts with the clock still cost %d health reads, want none", got-asked)
	}
}

func TestMachinesShowsTheNewBuildAfterAPeerRestarts(t *testing.T) {
	p := newRestartablePeer(t)
	// A short policy: the refused window marks the peer down, and the probe
	// backoff must not eat the 2s below.
	d, _ := newRestartDriver(t, p, WithDownPolicy(3, 20*time.Millisecond, 40*time.Millisecond))
	svc := homeService(t, "homebox", "peerbox", d)
	learnOldBuild(t, d)

	entry := func() fleet.MachineInfo {
		col, err := svc.ListMachines(context.Background(), caller, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range col.Items() {
			if m.Machine == "peerbox" {
				return m
			}
		}
		t.Fatal("the peer is not listed")
		return fleet.MachineInfo{}
	}

	p.refuse.Store(true)
	eventually(t, 2*time.Second, "the peer marked down", func() bool {
		entry()
		down, _, _ := d.PeerDown()
		return down
	})
	if m := entry(); m.Status != fleet.SourceUnreachable || m.Build.Revision != "old" {
		t.Fatalf("while refused: status %s build %q, want unreachable and old", m.Status, m.Build.Revision)
	}

	p.restart("new")
	p.refuse.Store(false)
	eventually(t, 2*time.Second, "the peer ok on the new build", func() bool {
		m := entry()
		return m.Status == fleet.SourceOK && m.Build.Revision == "new"
	})
}
