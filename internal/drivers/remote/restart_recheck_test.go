package remote

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// The hints, the retries and their cap, and the times GET /v1/machines puts
// beside what a probe learned (muster #592).

func TestAPeerStreamReconnectChecksTheProcess(t *testing.T) {
	for _, tc := range []struct {
		name      string
		restarted bool
	}{
		{"a new process", true},
		{"the same process", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newRestartablePeer(t)
			d, _ := newRestartDriver(t, p)
			d.streamBackoffMin = time.Millisecond
			learnOldBuild(t, d)

			stream, err := d.Subscribe(context.Background(), caller, driver.SubscribeFilter{})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = stream.Close() })
			eventually(t, 2*time.Second, "the first stream", func() bool { return p.streams.Load() == 1 })
			health, runtimes := p.health.Load(), p.runtimes.Load()

			if tc.restarted {
				p.restart("new")
			}
			p.endStreams() // no other call reaches the peer

			eventually(t, 2*time.Second, "a health read after the reconnect", func() bool { return p.health.Load() > health })
			if tc.restarted {
				eventually(t, 2*time.Second, "the new build and a fresh capability read", func() bool {
					return d.Build().Revision == "new" && p.runtimes.Load() > runtimes
				})
				return
			}
			waitRefreshIdle(t, d)
			if got := p.runtimes.Load(); got != runtimes {
				t.Errorf("an unchanged process cost %d capability reads, want none", got-runtimes)
			}
		})
	}
}

func TestAFailedRecheckKeepsTheOldValueAndItsTime(t *testing.T) {
	p := newRestartablePeer(t)
	d, clock := newRestartDriver(t, p)
	d.recheckWaits = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}
	learnOldBuild(t, d)
	was := *d.Build().ObservedAt
	health := p.health.Load()

	p.restart("new")
	p.healthStatus.Store(503)
	d.hintRestart(caller)
	waitRefreshIdle(t, d)

	if got := p.health.Load() - health; got != 4 {
		t.Errorf("health was asked %d times, want 4: one and three retries", got)
	}
	if b := d.Build(); b.Revision != "old" || b.ObservedAt == nil || !b.ObservedAt.Equal(was) {
		t.Errorf("build = %q at %v, want old at %v", b.Revision, b.ObservedAt, was)
	}
	if down, _, f := d.PeerDown(); down || f != 0 {
		t.Errorf("a failed recheck counted against the peer: down=%v failures=%d", down, f)
	}

	p.healthStatus.Store(0)
	clock.advance(6 * time.Second)
	listOnce(t, d)
	eventually(t, 2*time.Second, "the new build with a new time", func() bool {
		b := d.Build()
		return b.Revision == "new" && b.ObservedAt.After(was)
	})
}

func TestALateHealthAnswerDoesNotReplaceANewerOne(t *testing.T) {
	d := New("peerbox", "http://peer.invalid")
	answer := func(asked time.Time, startedAt, revision string) {
		d.mu.Lock()
		defer d.mu.Unlock()
		d.learnHealthLocked(peerHealthBody{
			askedAt: asked, StartedAt: startedAt,
			Build: fleet.Build{Known: true, Revision: revision},
		})
	}
	first := time.Now()
	answer(first.Add(time.Second), "b", "new")
	answer(first, "a", "old")

	if got := d.Build().Revision; got != "new" {
		t.Errorf("build = %q, want new: the late answer replaced it", got)
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.peerStartedAt != "b" || d.restarted {
		t.Errorf("startedAt = %q restarted = %v, want b and false", d.peerStartedAt, d.restarted)
	}
}

// requireLabels learns a build on its own read, and must date it too.
func TestALabelsCheckStampsTheBuildItLearns(t *testing.T) {
	p := newRestartablePeer(t)
	face := *p.face.Load()
	face.labels = false
	p.face.Store(&face)
	d, clock := newRestartDriver(t, p)
	learnOldBuild(t, d)
	was := *d.Build().ObservedAt

	face.labels = true
	p.face.Store(&face)
	p.restart("new")
	clock.advance(time.Minute)
	if _, err := d.Create(context.Background(), caller, "key-1", fleet.SessionSpec{
		Cwd: "/work", Labels: map[string]string{"k": "v"},
	}); err != nil {
		t.Fatal(err)
	}

	b := d.Build()
	if b.Revision != "new" || b.ObservedAt == nil || b.ObservedAt.Sub(was) < time.Minute {
		t.Errorf("build = %q at %v, want new, a minute or more after %v", b.Revision, b.ObservedAt, was)
	}
}

func TestStreamBackoffStartsAgainAfterAStableConnection(t *testing.T) {
	const floor = 500 * time.Millisecond
	for _, tc := range []struct {
		name               string
		prev, lasted, want time.Duration
	}{
		{"the first reconnect", 0, 0, floor},
		{"doubles", floor, 0, 2 * floor},
		{"doubles after a short connection", 2 * time.Second, streamStable - time.Second, 4 * time.Second},
		{"stops at the cap", 16 * time.Second, 0, 16 * time.Second},
		{"starts again after a stable one", 16 * time.Second, streamStable, floor},
	} {
		if got := nextStreamBackoff(tc.prev, tc.lasted, floor); got != tc.want {
			t.Errorf("%s: nextStreamBackoff(%v, %v) = %v, want %v", tc.name, tc.prev, tc.lasted, got, tc.want)
		}
	}
}

func TestMachinesDatesAPeersValuesByWhenTheyWereLearned(t *testing.T) {
	p := newRestartablePeer(t)
	// An identity, so that the service's own refresh (?verify=1) really sends.
	d, clock := newRestartDriver(t, p, WithIdentity(callerTok))
	svc := homeService(t, "homebox", "peerbox", d)

	learned := time.Now().Add(-2 * time.Minute).Round(0)
	clock.freeze(learned)
	learnOldBuild(t, d)
	p.healthStatus.Store(503)
	clock.freeze(time.Time{}) // with the clock behind, every call is already past its deadline

	check := func(when string) {
		t.Helper()
		col, err := svc.ListMachines(context.Background(), caller, 0)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(col)
		if err != nil {
			t.Fatal(err)
		}
		var wire struct {
			Items []struct {
				Machine    string    `json:"machine"`
				Status     string    `json:"status"`
				ObservedAt time.Time `json:"observedAt"`
				Build      struct {
					ObservedAt time.Time `json:"observedAt"`
				} `json:"build"`
				MaxInputBytesObservedAt time.Time `json:"maxInputBytesObservedAt"`
			} `json:"items"`
		}
		if err := json.Unmarshal(raw, &wire); err != nil {
			t.Fatal(err)
		}
		for _, m := range wire.Items {
			if m.Machine != "peerbox" {
				continue
			}
			if m.Status != "ok" {
				t.Errorf("%s: status = %q, want ok", when, m.Status)
			}
			if !m.Build.ObservedAt.Equal(learned) || !m.MaxInputBytesObservedAt.Equal(learned) {
				t.Errorf("%s: build.observedAt = %v, maxInputBytesObservedAt = %v, want %v",
					when, m.Build.ObservedAt, m.MaxInputBytesObservedAt, learned)
			}
			if m.ObservedAt.Sub(learned) < 2*time.Minute {
				t.Errorf("%s: observedAt = %v, want the time of this read", when, m.ObservedAt)
			}
			return
		}
		t.Fatalf("%s: the peer is not listed", when)
	}

	check("a plain read")

	runtimes := p.runtimes.Load()
	svc.RefreshPeers(context.Background(), 0)
	if p.runtimes.Load() == runtimes {
		t.Fatal("RefreshPeers sent nothing, so the check below would prove nothing")
	}
	check("after a refresh whose health read failed")
}

// A peer that drops one route and lists no runtime makes each probe end a
// failure streak of its own, which hints the next one. The run must still end.
func TestAPeerThatDropsOneRouteDoesNotLoopTheRecheck(t *testing.T) {
	p := newRestartablePeer(t)
	p.dropWhoami.Store(true)
	p.noRuntimes.Store(true)
	// No idle connection for the client to retry a dropped request from.
	p.closeAfterAnswer.Store(true)
	d, _ := newRestartDriver(t, p, WithIdentity(callerTok), WithSelf("homebox"))
	d.recheckWaits = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}

	listOnce(t, d)
	waitRefreshIdle(t, d)

	health, runtimes, whoami := p.health.Load(), p.runtimes.Load(), p.whoami.Load()
	if health > 4 || runtimes < 2 || runtimes > 4 || whoami > 4 {
		t.Errorf("one call cost health=%d runtimes=%d whoami=%d, want at most 4, 2 to 4, at most 4", health, runtimes, whoami)
	}
	time.Sleep(200 * time.Millisecond)
	if h, r, w := p.health.Load(), p.runtimes.Load(), p.whoami.Load(); h != health || r != runtimes || w != whoami {
		t.Errorf("still asking after the run ended: health=%d runtimes=%d whoami=%d", h, r, w)
	}
}
