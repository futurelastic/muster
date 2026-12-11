package telemetry

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"time"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func newTest() (*Registry, *clock) {
	c := &clock{t: time.Unix(1_800_000_000, 0)}
	return newAt(c.now), c
}

func find(t *testing.T, s Snapshot, kind, name, principal string) Row {
	t.Helper()
	for _, r := range s.Rows {
		if r.Kind == kind && r.Name == name && r.Principal == principal {
			return r
		}
	}
	t.Fatalf("no row %s/%s/%s in %+v", kind, name, principal, s.Rows)
	return Row{}
}

func TestQuantilesAreWithinTheBinError(t *testing.T) {
	r, _ := newTest()
	for i := 1; i <= 100; i++ {
		r.Observe(KindRoute, "GET /x", "p", time.Duration(i)*10*time.Millisecond, false)
	}
	w := find(t, r.Snapshot(), KindRoute, "GET /x", "p").Day
	if w.Count != 100 || w.MaxMs != 1000 {
		t.Fatalf("count/max = %d/%v", w.Count, w.MaxMs)
	}
	// True p50 is 500 ms and p95 is 950 ms; the estimate is the bin's upper
	// edge, so it is at least the true value and under √2 times it.
	for _, c := range []struct {
		name      string
		got, want float64
	}{{"p50", w.P50Ms, 500}, {"p95", w.P95Ms, 950}} {
		if c.got < c.want || c.got > c.want*1.4143 {
			t.Errorf("%s = %v, want within [%v, %v]", c.name, c.got, c.want, c.want*1.4143)
		}
	}
	if w.P95Ms > w.MaxMs {
		t.Errorf("p95 %v exceeds max %v", w.P95Ms, w.MaxMs)
	}
	if w.MeanMs != 505 {
		t.Errorf("mean = %v, want 505", w.MeanMs)
	}
}

func TestWindowsAgeOut(t *testing.T) {
	r, c := newTest()
	r.Observe(KindRoute, "a", "p", 100*time.Millisecond, false)
	c.t = c.t.Add(2 * time.Hour)
	r.Observe(KindRoute, "a", "p", 200*time.Millisecond, false)
	row := find(t, r.Snapshot(), KindRoute, "a", "p")
	if row.Hour.Count != 1 || row.Day.Count != 2 {
		t.Fatalf("1h=%d 24h=%d, want 1 and 2", row.Hour.Count, row.Day.Count)
	}
	c.t = c.t.Add(23 * time.Hour)
	s := r.Snapshot()
	row = find(t, s, KindRoute, "a", "p")
	if row.Hour.Count != 0 || row.Day.Count != 1 {
		t.Fatalf("after 25h: 1h=%d 24h=%d, want 0 and 1", row.Hour.Count, row.Day.Count)
	}
	c.t = c.t.Add(2 * time.Hour)
	if got := r.Snapshot().Rows; len(got) != 0 {
		t.Fatalf("a key with nothing in the last day is reported: %+v", got)
	}
}

func TestRingCellReuseDoesNotCarryOldSamples(t *testing.T) {
	r, c := newTest()
	r.Observe(KindRoute, "a", "p", 5*time.Second, true)
	c.t = c.t.Add(Retention) // same ring cell, a day later
	r.Observe(KindRoute, "a", "p", time.Millisecond, false)
	w := find(t, r.Snapshot(), KindRoute, "a", "p").Day
	if w.Count != 1 || w.Errors != 0 || w.MaxMs != 1 {
		t.Fatalf("stale bucket leaked into the new one: %+v", w)
	}
}

func TestPrincipalsAreSeparateKeys(t *testing.T) {
	r, _ := newTest()
	r.Observe(KindRoute, "r", "alice", time.Second, false)
	r.Observe(KindRoute, "r", "bob", time.Millisecond, true)
	r.Observe(KindRoute, "r", "", time.Millisecond, false)
	s := r.Snapshot()
	if find(t, s, KindRoute, "r", "alice").Day.Count != 1 || find(t, s, KindRoute, "r", "bob").Day.Errors != 1 ||
		find(t, s, KindRoute, "r", "-").Day.Count != 1 {
		t.Fatalf("rows = %+v", s.Rows)
	}
	if s.Rows[0].Principal != "alice" {
		t.Errorf("slowest row should lead, got %+v", s.Rows[0])
	}
}

func TestKeyCapFoldsIntoOverflow(t *testing.T) {
	r, _ := newTest()
	for i := 0; i < maxKeys+50; i++ {
		r.Observe(KindRoute, "r", fmt.Sprintf("p%d", i), time.Millisecond, false)
	}
	s := r.Snapshot()
	if len(s.Rows) > maxKeys+1 {
		t.Fatalf("%d rows past the cap", len(s.Rows))
	}
	if o := find(t, s, KindRoute, OverflowName, "-").Day.Count; o != 50 {
		t.Fatalf("overflow counted %d, want 50", o)
	}
}

func TestLoopRecordsUnderDefaultStyleName(t *testing.T) {
	r, _ := newTest()
	end := r.Loop("tmux.enumerate")
	end()
	if find(t, r.Snapshot(), KindLoop, "tmux.enumerate", "-").Day.Count != 1 {
		t.Fatal("loop pass not recorded")
	}
}

func TestNilRegistryIsInert(t *testing.T) {
	var r *Registry
	r.Observe(KindRoute, "a", "p", time.Second, false) // must not panic
}

func TestPrometheusText(t *testing.T) {
	r, _ := newTest()
	r.Observe(KindRoute, `GET "x"`, "p", 250*time.Millisecond, true)
	var b bytes.Buffer
	if err := WritePrometheus(&b, r.Snapshot(), []Gauge{{Name: "muster_engine_processes", Help: "h", Value: 3}}); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	for _, want := range []string{
		`muster_work_count{kind="route",name="GET \"x\"",principal="p",window="24h"} 1`,
		`muster_work_errors{kind="route",name="GET \"x\"",principal="p",window="1h"} 1`,
		`quantile="0.95"`,
		"muster_engine_processes 3",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
}

func TestConcurrentObserve(t *testing.T) {
	r := New()
	done := make(chan struct{})
	for g := 0; g < 8; g++ {
		go func() {
			for i := 0; i < 500; i++ {
				r.Observe(KindRoute, "r", "p", time.Millisecond, false)
				_ = r.Snapshot()
			}
			done <- struct{}{}
		}()
	}
	for g := 0; g < 8; g++ {
		<-done
	}
	if got := find(t, r.Snapshot(), KindRoute, "r", "p").Day.Count; got != 4000 {
		t.Fatalf("count = %d, want 4000", got)
	}
}
