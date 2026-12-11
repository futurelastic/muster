package opencode

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// muster #535: a session's resident memory is part of its state, so a client can
// see a session grow before the configured memory limit stops it. The figure is
// measured from the same process group the limit compares against; absent where
// there is no per-session process to measure, or the platform cannot measure.

func TestMemory_StateAndListReportTheProcessGroupsResidentMemory(t *testing.T) {
	var rss atomic.Int64
	rss.Store(1 << 30)
	clk := newParkClock()
	d := newStateDriver(t, t.TempDir(),
		withRSS(func(int) (int64, bool) { return rss.Load(), true }),
		withClock(clk.now))
	t.Cleanup(func() { _ = d.Shutdown() })

	sess := mustCreate(t, d, "k-memory", fleet.SessionSpec{Name: "grower"})
	ref := fleet.SessionRef{ID: sess.ID}

	st, err := d.State(context.Background(), testReq, ref)
	if err != nil {
		t.Fatal(err)
	}
	if st.Memory == nil {
		t.Fatal("state has no memory figure")
	}
	if st.Memory.Bytes != 1<<30 {
		t.Errorf("memory bytes = %d, want %d", st.Memory.Bytes, int64(1<<30))
	}
	if st.Memory.AsOf.IsZero() {
		t.Error("memory asOf is zero")
	}

	// A figure a few seconds old is reused rather than re-walked, and List reads
	// the same measurement State took.
	rss.Store(2 << 30)
	col, err := d.List(context.Background(), testReq, driver.ListFilter{})
	if err != nil {
		t.Fatal(err)
	}
	var listed *fleet.ResidentMemory
	for _, it := range col.Items() {
		if it.ID == sess.ID {
			listed = it.State.Memory
		}
	}
	if listed == nil || listed.Bytes != 1<<30 {
		t.Errorf("list memory = %+v, want the cached %d bytes", listed, int64(1<<30))
	}

	// Past the refresh, the read measures again and reports the growth.
	clk.advance(rssRefresh + time.Second)
	st, err = d.State(context.Background(), testReq, ref)
	if err != nil {
		t.Fatal(err)
	}
	if st.Memory == nil || st.Memory.Bytes != 2<<30 {
		t.Errorf("memory after the refresh = %+v, want %d bytes", st.Memory, int64(2<<30))
	}
}

func TestMemory_StateReportsTheEffectiveLimitNextToTheFigure(t *testing.T) {
	var rss, oom atomic.Int64
	rss.Store(1 << 30)
	d, _ := memDriver(t, t.TempDir(), &rss, &oom)
	sess := mustCreate(t, d, "k-memory", fleet.SessionSpec{Name: "grower"})

	st, err := d.State(context.Background(), testReq, sess.SessionRef)
	if err != nil {
		t.Fatal(err)
	}
	if st.Memory == nil {
		t.Fatal("state has no memory figure")
	}
	if st.Memory.Limit != testLimit {
		t.Errorf("memory limit = %d, want the effective %d", st.Memory.Limit, testLimit)
	}
}

func TestMemory_AStoppedSessionHasNoFigure(t *testing.T) {
	var rss, oom atomic.Int64
	d, _ := memDriver(t, t.TempDir(), &rss, &oom)
	sess := mustCreate(t, d, "k-memory", fleet.SessionSpec{Name: "grower"})

	rss.Store(testLimit + 1)
	d.checkMemory(nil)
	known, ok := d.wasSeen(sess.ID)
	if !ok {
		t.Fatal("the session is not known after the stop")
	}
	if got := d.phaseOf(known.srv); got != phaseParked {
		t.Fatalf("phase = %d, want parked", got)
	}
	st := parkState(t, d, sess.SessionRef)
	if st.Memory != nil {
		t.Errorf("a parked session reported resident memory: %+v", *st.Memory)
	}
}

func TestMemory_NotReportedInSharedMode(t *testing.T) {
	f := newFakeServer(t)
	d := newTestDriver(t, f)
	ref := createOne(t, d, "/work/x", "key-1")

	if got := d.Capabilities().ReportsMemory; got {
		t.Error("shared mode declares reportsMemory; one process serves every session, so no session has its own figure")
	}
	st, err := d.State(context.Background(), testReq, fleet.SessionRef{ID: ref.ID})
	if err != nil {
		t.Fatalf("State: %v", err)
	}
	if st.Memory != nil {
		t.Errorf("shared mode reported resident memory: %+v", *st.Memory)
	}
}

func TestMemory_CapabilitySaysWhetherTheFigureCanArrive(t *testing.T) {
	// The seam measures anywhere, so an isolated driver with it always reports
	// the capability, whatever the host's platform can do itself.
	d, _ := newIsolatedDriver(t, withRSS(func(int) (int64, bool) { return 1, true }))
	if !d.Capabilities().ReportsMemory {
		t.Error("ReportsMemory = false on a driver that measures; an absent figure then reads as never, not as no process")
	}
}

func TestMemory_MeasuresTheRealProcessGroupOnLinux(t *testing.T) {
	if !rssAvailable {
		t.Skip("resident memory is read from /proc; this host has none")
	}
	d, _ := newIsolatedDriver(t)
	sess := mustCreate(t, d, "k-memory", fleet.SessionSpec{Name: "grower"})

	st, err := d.State(context.Background(), testReq, fleet.SessionRef{ID: sess.ID})
	if err != nil {
		t.Fatal(err)
	}
	if st.Memory == nil || st.Memory.Bytes <= 0 {
		t.Errorf("real process group memory = %+v, want a positive figure", st.Memory)
	}
}
