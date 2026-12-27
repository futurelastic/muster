package service

// muster #611: one record, one run. A session's id is its name and names are
// used again, so these pin that nothing kept about one run ever reaches another,
// and that an end which did not happen gives everything back.

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/state"
)

const runKind fleet.RuntimeId = "rt"

// runRig is a history store on a clock the test moves.
type runRig struct {
	*historyStore
	clock time.Time
}

func newRunRig() *runRig {
	r := &runRig{historyStore: newHistoryStore("testbox"), clock: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)}
	r.historyStore.now = func() time.Time { return r.clock }
	return r
}

// tick moves the clock and returns the new time.
func (r *runRig) tick() time.Time {
	r.clock = r.clock.Add(2 * time.Second)
	return r.clock
}

func runRow(id string, started time.Time) fleet.Session {
	return fleet.Session{SessionRef: fleet.SessionRef{ID: id, Name: id}, Cwd: "/work", StartedAt: &started}
}

func asked(model, effort string) *launchFacts {
	return &launchFacts{Recipe: &launchRecipe{Model: model, Effort: effort}}
}

// make creates a session now and returns its row.
func (r *runRig) make(id, model string) fleet.Session {
	at := r.tick()
	row := runRow(id, r.tick())
	by, from := openedAs(model)
	effort := "high"
	if model == "old" {
		effort = "low" // so an effort carried over from the old run shows
	}
	r.created(runKind, row, createdFacts{launch: asked(model, effort), at: at, openedBy: by, parent: from})
	return row
}

// openedAs names an opener and a parent after tag, to tell one run's from
// another's.
func openedAs(tag string) (*fleet.Opener, *fleet.ParentSession) {
	return &fleet.Opener{Kind: fleet.OpenerService, ID: tag}, &fleet.ParentSession{Machine: "testbox", ID: tag}
}

// said is what the service would report about a row.
func (r *runRig) said(row fleet.Session) fleet.Session {
	r.describe(runKind, &row)
	return row
}

func (r *runRig) list(complete bool, began time.Time, rows ...fleet.Session) []revivedRun {
	back, _ := r.observe(runKind, rows, complete, began, nil)
	return back
}

func (r *runRig) listMoved(complete bool, began time.Time, rows ...fleet.Session) []movedRun {
	_, moved := r.observe(runKind, rows, complete, began, nil)
	return moved
}

func exitOf(row fleet.Session, at time.Time) []driver.CapturedExit {
	return []driver.CapturedExit{{ID: row.ID, StartedAt: row.StartedAt, Exit: fleet.SessionExit{Status: 1, At: at}}}
}

func TestSameRun(t *testing.T) {
	base := time.Date(2026, 1, 1, 12, 0, 0, 500_000_000, time.UTC)
	ts := func(d time.Duration) *fleet.Timestamp { v := base.Add(d); return &v }
	at := func(d time.Duration) time.Time { return base.Add(d) }
	var none time.Time
	cases := []struct {
		name  string
		rec   seenRecord
		start *fleet.Timestamp
		at    time.Time
		want  bool
	}{
		{"equal starts", seenRecord{StartedAt: ts(0)}, ts(0), none, true},
		{"different starts", seenRecord{StartedAt: ts(0)}, ts(time.Second), none, false},
		{"a start in the create's second", seenRecord{CreatedAt: base}, ts(-500 * time.Millisecond), none, true},
		{"a start before the create", seenRecord{CreatedAt: base}, ts(-time.Second), none, false},
		{"a start before the record was written", seenRecord{CreatedAt: base, FirstSeen: at(2 * time.Second)}, ts(time.Second), none, true},
		{"a whole-second start of the second it was written in", seenRecord{CreatedAt: base, FirstSeen: at(2 * time.Second)}, ts(1500 * time.Millisecond), none, true},
		{"a start after the record was written", seenRecord{CreatedAt: base, FirstSeen: at(2 * time.Second)}, ts(3 * time.Second), none, false},
		{"an event before the create", seenRecord{CreatedAt: base}, nil, at(-time.Millisecond), false},
		{"an event after the create", seenRecord{CreatedAt: base}, nil, at(0), true},
		{"an event before the start", seenRecord{StartedAt: ts(0)}, nil, at(-time.Millisecond), false},
		{"an event after the start", seenRecord{StartedAt: ts(0)}, nil, at(time.Millisecond), true},
		{"nothing known", seenRecord{}, nil, none, true},
		{"no time on the record", seenRecord{}, ts(0), at(0), true},
		{"an exit passes on both", seenRecord{StartedAt: ts(0), CreatedAt: base}, ts(0), at(-time.Second), false},
	}
	for _, c := range cases {
		if got := sameRun(&c.rec, c.start, c.at); got != c.want {
			t.Errorf("%s: sameRun = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestRecord_ReusedName(t *testing.T) {
	// want: the new session reads its own model and no other.
	onlyNew := func(t *testing.T, r *runRig, row fleet.Session) {
		t.Helper()
		if got := r.said(row); got.Model != "new" || got.Effort != "high" || got.ModelObserved != "" {
			t.Errorf("the new session reads model %q effort %q observed %q, want new, high and nothing", got.Model, got.Effort, got.ModelObserved)
		}
		if got := r.said(row); got.OpenedBy == nil || got.OpenedBy.ID != "new" || got.Parent == nil || got.Parent.ID != "new" {
			t.Errorf("the new session reads opener %+v parent %+v, want its own", got.OpenedBy, got.Parent)
		}
		if rec, ok := r.seenRecipe(runKind, row.ID); !ok || rec.Launch == nil || rec.Launch.Recipe.Model != "new" {
			t.Errorf("the live record is not the new session's: %+v %v", rec, ok)
		}
	}
	// The new run's own closed record has its own five, not the old one's.
	closesAsNew := func(t *testing.T, r *runRig, row fleet.Session) {
		t.Helper()
		r.closedByRequest(runKind, row.ID, r.tick())
		c := r.closed[len(r.closed)-1]
		got := fmt.Sprintf("%s %s %q %s %s", c.Model, c.Effort, c.ModelObserved, opened(c.OpenedBy), parented(c.Parent))
		if want := `new high "" service new@ on testbox/new`; got != want {
			t.Errorf("the new session's closed record = %s, want %s", got, want)
		}
	}
	oldModels := func(r *runRig) []string {
		var out []string
		for _, c := range r.closed {
			out = append(out, string(c.ClosedBy)+":"+c.Model)
		}
		return out
	}

	t.Run("the old one ended unseen", func(t *testing.T) {
		r := newRunRig()
		r.make("a", "old")
		row := r.make("a", "new")
		onlyNew(t, r, row)
		defer closesAsNew(t, r, row)
		if got := oldModels(r); len(got) != 1 || got[0] != "absent:old" {
			t.Errorf("closed = %v, want the old run, absent, with its own model", got)
		}
	})
	t.Run("a listing saw it during its own create", func(t *testing.T) {
		r := newRunRig()
		at := r.tick()
		row := runRow("a", r.tick())
		r.list(false, r.tick(), row)
		r.tick()
		by, from := openedAs("new")
		r.created(runKind, row, createdFacts{launch: asked("new", "high"), at: at, openedBy: by, parent: from})
		onlyNew(t, r, row)
		defer closesAsNew(t, r, row)
		if len(r.closed) != 0 {
			t.Errorf("closed = %v, want none", oldModels(r))
		}
	})
	t.Run("a listing that began before the create is folded after it", func(t *testing.T) {
		r := newRunRig()
		old := runRow("a", r.tick())
		began := r.tick()
		row := r.make("a", "new")
		r.tick()
		r.list(true, began, old)
		onlyNew(t, r, row)
		defer closesAsNew(t, r, row)
		if len(r.closed) != 0 {
			t.Errorf("closed = %v, want none", oldModels(r))
		}
	})
	t.Run("the old one's exit is captured after the new one is recorded", func(t *testing.T) {
		for _, withStart := range []bool{true, false} {
			r := newRunRig()
			old := runRow("a", r.tick())
			died := r.tick()
			row := r.make("a", "new")
			exits := exitOf(old, died)
			if !withStart {
				exits[0].StartedAt = nil
			}
			r.captured(runKind, exits)
			onlyNew(t, r, row)
			defer closesAsNew(t, r, row)
			if got := oldModels(r); len(got) != 1 || got[0] != "exit:" {
				t.Errorf("start=%v: closed = %v, want one thin exit record", withStart, got)
			}
		}
	})
	t.Run("the old one's exit is captured before the new one is recorded", func(t *testing.T) {
		r := newRunRig()
		old := r.make("a", "old")
		r.captured(runKind, exitOf(old, r.tick()))
		row := r.make("a", "new")
		onlyNew(t, r, row)
		defer closesAsNew(t, r, row)
		if got := oldModels(r); len(got) != 1 || got[0] != "exit:old" {
			t.Errorf("closed = %v, want the old run's exit with its own model", got)
		}
	})
	t.Run("the new one exits during its own create", func(t *testing.T) {
		r := newRunRig()
		r.make("a", "old")
		row := r.make("a", "new")
		r.captured(runKind, exitOf(row, r.tick()))
		if got := oldModels(r); len(got) != 2 || got[1] != "exit:new" {
			t.Errorf("closed = %v, want the new run's exit with its own model", got)
		}
	})
	t.Run("a close of the old one is recorded late", func(t *testing.T) {
		r := newRunRig()
		r.make("a", "old")
		asked := r.tick()
		row := r.make("a", "new")
		r.closedByRequest(runKind, "a", asked)
		onlyNew(t, r, row)
		defer closesAsNew(t, r, row)
	})
	t.Run("switched before it ended", func(t *testing.T) {
		r := newRunRig()
		first := r.make("a", "old")
		r.switched(runKind, "a", first.StartedAt, switchModel, "changed", r.tick())
		r.closedByRequest(runKind, "a", r.tick())
		row := r.make("a", "new")
		onlyNew(t, r, row)
		defer closesAsNew(t, r, row)
		if got := oldModels(r); len(got) != 1 || got[0] != "close:changed" {
			t.Errorf("closed = %v, want the switched value", got)
		}
	})
	// No runtime's create answer is promised to carry a start time, and until a
	// listing brings one the record has only the create's times.
	unlisted := func(r *runRig) {
		at := r.tick()
		row := fleet.Session{SessionRef: fleet.SessionRef{ID: "a", Name: "a"}, Cwd: "/work"}
		by, from := openedAs("old")
		r.tick()
		r.created(runKind, row, createdFacts{launch: asked("old", "low"), at: at, openedBy: by, parent: from})
	}
	t.Run("an outside session takes the name before any listing", func(t *testing.T) {
		r := newRunRig()
		unlisted(r)
		r.clock = r.clock.Add(3 * time.Hour)
		row := runRow("a", r.tick())
		if got := r.said(row); got.Model != "" || got.OpenedBy != nil || got.Parent != nil {
			t.Errorf("before any listing the outside session reads %+v, want nothing of the old one", got)
		}
		r.list(true, r.tick(), row)
		if got := r.said(row); got.Model != "" || got.Effort != "" || got.OpenedBy != nil || got.Parent != nil {
			t.Errorf("the outside session reads %+v, want nothing of the old one", got)
		}
		if got := oldModels(r); len(got) != 1 || got[0] != "absent:old" {
			t.Errorf("closed = %v, want the first run, absent, with its own model", got)
		}
	})
	t.Run("the first listing of a create that answered no start time", func(t *testing.T) {
		r := newRunRig()
		at := r.clock
		unlisted(r)
		row := runRow("a", at.Add(3*time.Second).Truncate(time.Second))
		r.list(true, r.tick(), row)
		if got := r.said(row); got.Model != "old" || got.OpenedBy == nil || len(r.closed) != 0 {
			t.Errorf("its own row reads %+v, closed %v, want the create's facts", got, oldModels(r))
		}
	})
	t.Run("both from outside this service", func(t *testing.T) {
		r := newRunRig()
		old := runRow("a", r.tick())
		old.ModelObserved, old.Labels = "old-observed", map[string]string{"job": "old"}
		r.list(true, r.tick(), old)
		row := runRow("a", r.tick())
		row.Labels = map[string]string{}
		r.list(true, r.tick(), row)
		got := r.said(row)
		if got.Model != "" || got.Effort != "" || got.ModelObserved != "" || got.OpenedBy != nil || got.Parent != nil {
			t.Errorf("the new session reads %+v, want nothing of the old one", got)
		}
		if len(r.closed) != 1 || r.closed[0].ModelObserved != "old-observed" || r.closed[0].Labels["job"] != "old" {
			t.Errorf("closed = %+v, want the old run's record with what was seen of it", r.closed)
		}
	})
}

func TestHistory_SwitchOfAnEarlierRunIsDropped(t *testing.T) {
	r := newRunRig()
	old := runRow("a", r.tick())
	began := r.tick()
	row := r.make("a", "new")
	r.switched(runKind, "a", old.StartedAt, switchModel, "changed", began)
	if got := r.said(row).Model; got != "new" {
		t.Errorf("model = %q: a switch confirmed on an earlier run reached this one", got)
	}
}

func TestHistory_SlowListingAfterAClose(t *testing.T) {
	r := newRunRig()
	row := r.make("a", "m1")
	began := r.tick()
	r.tick()
	r.closedByRequest(runKind, "a", r.clock)
	r.tick()
	if back := r.list(true, began, row); len(back) != 0 {
		t.Fatalf("revived = %v", back)
	}
	if len(r.closed) != 1 || len(r.seen) != 0 {
		t.Fatalf("closed %d, live %d: a listing that began before the close undid it", len(r.closed), len(r.seen))
	}
	if got := r.said(row).Model; got != "m1" {
		t.Errorf("the row still goes out with the ended session's model, got %q", got)
	}
}

// The listing began between the close request and the driver's answer, so it may
// have read the row.
func TestHistory_SlowListingBegunWhileTheCloseRan(t *testing.T) {
	r := newRunRig()
	row := r.make("a", "m1")
	asked := r.tick()
	began := r.tick()
	r.tick()
	r.closedByRequest(runKind, "a", asked)
	r.list(true, began, row)
	if len(r.closed) != 1 || len(r.seen) != 0 {
		t.Fatalf("closed %d, live %d: the close was undone", len(r.closed), len(r.seen))
	}
}

func TestHistory_ACloseUndoneAfterARestart(t *testing.T) {
	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	boot := func(clock time.Time) *runRig {
		t.Helper()
		r := newRunRig()
		r.clock = clock
		if err := r.load(st); err != nil {
			t.Fatal(err)
		}
		return r
	}
	r := boot(newRunRig().clock)
	row := r.make("a", "m1")
	r.switched(runKind, "a", row.StartedAt, switchModel, "m2", r.tick())
	r.closedByRequest(runKind, "a", r.tick())

	r = boot(r.tick())
	r.list(true, r.clock, row)
	if got := r.said(row); len(r.closed) != 0 || got.Model != "m2" || got.Effort != "high" {
		t.Fatalf("closed %d, model %q effort %q, want the run back with all it held", len(r.closed), got.Model, got.Effort)
	}
	if rec, ok := r.seenRecipe(runKind, "a"); !ok || rec.Launch == nil {
		t.Error("the recipe did not come back")
	}
}

func TestHistory_SlowListingAfterAnExit(t *testing.T) {
	r := newRunRig()
	row := r.make("a", "m1")
	began := r.tick()
	r.captured(runKind, exitOf(row, r.tick()))
	r.tick()
	r.list(true, began, row)
	if len(r.closed) != 1 || len(r.seen) != 0 {
		t.Fatalf("closed %d, live %d: a listing that began before the exit undid it", len(r.closed), len(r.seen))
	}
	// A later listing showing the row: the exit stands, the row is on its own.
	r.list(true, r.tick(), row)
	if len(r.closed) != 1 || r.closed[0].ClosedBy != fleet.ClosedByExit {
		t.Fatalf("closed = %+v, want the exit to stand", r.closed)
	}
	if got := r.said(row).Model; got != "" {
		t.Errorf("model = %q, want none on the row's own record", got)
	}
}
func TestHistory_ACloseThatDidNotTakeGivesItAllBack(t *testing.T) {
	ends := map[string]func(r *runRig){
		"closed here":            func(r *runRig) { r.closedByRequest(runKind, "a", r.tick()) },
		"missing from a listing": func(r *runRig) { r.list(true, r.tick()) },
	}
	for name, end := range ends {
		t.Run(name, func(t *testing.T) {
			r := newRunRig()
			row := r.make("a", "m1")
			r.switched(runKind, "a", row.StartedAt, switchEffort, "low", r.tick())
			seen := row
			seen.ModelObserved, seen.Labels = "vendor/m1", map[string]string{"job": "x"}
			r.list(true, r.tick(), seen)
			end(r)
			if len(r.closed) != 1 {
				t.Fatalf("closed = %+v", r.closed)
			}
			again := row
			again.Labels = map[string]string{} // the label store was cleared
			back := r.list(true, r.tick(), again)
			if len(r.closed) != 0 {
				t.Fatalf("closed = %+v, want the record withdrawn", r.closed)
			}
			if len(back) != 1 || back[0].labels["job"] != "x" {
				t.Fatalf("revived = %+v, want the labels back", back)
			}
			got := r.said(row)
			if got.Model != "m1" || got.Effort != "low" || got.ModelObserved != "vendor/m1" {
				t.Errorf("model %q effort %q observed %q, want m1, low, vendor/m1", got.Model, got.Effort, got.ModelObserved)
			}
			if who := opened(got.OpenedBy) + " " + parented(got.Parent); who != "service m1@ on testbox/m1" {
				t.Errorf("opener and parent = %s, want the create's", who)
			}
			if rec, ok := r.seenRecipe(runKind, "a"); !ok || rec.Launch == nil {
				t.Error("the recipe did not come back")
			}
		})
	}
}

// Past endedRetention, or after a record an earlier build wrote, the closed
// record is all there is.
func TestHistory_AnOldEndIsUndoneFromTheClosedRecord(t *testing.T) {
	r := newRunRig()
	row := r.make("a", "m1")
	r.list(true, r.tick())
	r.clock = r.clock.Add(endedRetention + time.Minute)
	r.list(true, r.clock, row)
	if len(r.closed) != 0 {
		t.Fatalf("closed = %+v", r.closed)
	}
	if got := r.said(row); got.Model != "m1" || got.Effort != "high" {
		t.Errorf("model %q effort %q, want what the closed record held", got.Model, got.Effort)
	}
	if rec, ok := r.seenRecipe(runKind, "a"); ok && rec.Launch != nil {
		t.Errorf("a recipe came from nowhere: %+v", rec.Launch)
	}
}

// A label write or a switch answers before any listing has restored a session
// recorded as ended.
func TestHistory_ASwitchOnASessionRecordedAsEndedRestoresIt(t *testing.T) {
	r := newRunRig()
	row := r.make("a", "m1")
	r.list(true, r.tick())
	began := r.tick()
	back := r.switched(runKind, "a", row.StartedAt, switchModel, "m2", began)
	if back == nil || len(r.closed) != 0 {
		t.Fatalf("revived %+v, closed %+v", back, r.closed)
	}
	if got := r.said(row); got.Model != "m2" || got.Effort != "high" {
		t.Errorf("model %q effort %q, want m2 and high", got.Model, got.Effort)
	}
}

func TestHistory_RenameMovesOnlyItsOwnRun(t *testing.T) {
	r := newRunRig()
	before := r.tick()
	r.make("a", "new")
	r.renamed(runKind, "a", "b", before)
	if _, moved := r.seen[labelKey{runKind, "b"}]; moved {
		t.Fatal("a rename asked before this session existed moved its record")
	}
	r.renamed(runKind, "a", "b", r.tick())
	if rec, ok := r.seenRecipe(runKind, "b"); !ok || rec.Launch == nil || rec.Launch.Recipe.Model != "new" {
		t.Fatalf("the record did not follow the rename: %+v %v", rec, ok)
	}
}

func TestHistory_LateExitCompletesTheClosedRecord(t *testing.T) {
	r := newRunRig()
	row := r.make("a", "m1")
	died := r.tick()
	r.list(true, r.tick())
	r.captured(runKind, exitOf(row, died))
	if len(r.closed) != 1 || r.closed[0].ClosedBy != fleet.ClosedByExit || r.closed[0].Exit == nil || r.closed[0].Model != "m1" {
		t.Fatalf("closed = %+v, want the one record, completed with the exit", r.closed)
	}
	// And the run stays ended.
	r.list(true, r.tick(), row)
	if len(r.closed) != 1 {
		t.Fatalf("closed = %+v: a captured exit was undone", r.closed)
	}
}

func TestSessionModel_ARepeatShowsNothing(t *testing.T) {
	r := newRunRig()
	row := runRow("a", r.tick())
	by, from := openedAs("repeater")
	r.created(runKind, row, createdFacts{launch: asked("m1", "high"), at: r.tick(), replayed: true, openedBy: by, parent: from})
	if got := r.said(row); got.Model != "" || got.Effort != "" || got.OpenedBy != nil || got.Parent != nil {
		t.Errorf("a repeated create reports model %q effort %q opener %+v parent %+v", got.Model, got.Effort, got.OpenedBy, got.Parent)
	}
	// It still relaunches like any other.
	if rec, ok := r.seenRecipe(runKind, "a"); !ok || rec.Launch == nil || rec.Launch.Recipe.Model != "m1" {
		t.Fatalf("no recipe after a repeat: %+v %v", rec.Launch, ok)
	}
	r.switched(runKind, "a", row.StartedAt, switchModel, "m2", r.tick())
	if got := r.said(row).Model; got != "m2" {
		t.Errorf("a confirmed switch after a repeat: model = %q, want m2", got)
	}

	// A repeat changes nothing already stored.
	first := r.make("b", "m1")
	r.created(runKind, first, createdFacts{launch: asked("other", "low"), at: r.tick(), replayed: true, openedBy: by, parent: from})
	if got := r.said(first); got.Model != "m1" || got.Effort != "high" || got.OpenedBy.ID != "m1" || got.Parent.ID != "m1" {
		t.Errorf("a repeat changed the session: model %q effort %q", got.Model, got.Effort)
	}
}

func TestLabels_AReusedIdInheritsNone(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	for _, start := range []*fleet.Timestamp{&t0, nil} {
		ls := newLabelStore()
		ls.setIfAbsent(runKind, "a", start, map[string]string{"k": "old"}, time.Time{})
		// The name is taken again, by a create with no labels.
		if got, _ := ls.setIfAbsent(runKind, "a", nil, nil, time.Now().Add(time.Second)); len(got) != 0 {
			t.Errorf("start=%v: the new session inherited %v", start, got)
		}
		if got := ls.get(runKind, "a", nil); len(got) != 0 {
			t.Errorf("start=%v: stored %v", start, got)
		}
	}

	// A close recorded late leaves the newer session's labels.
	ls := newLabelStore()
	asked := time.Now()
	ls.setIfAbsent(runKind, "a", nil, map[string]string{"k": "new"}, asked.Add(time.Second))
	ls.remove(runKind, "a", asked)
	if got := ls.get(runKind, "a", nil); got["k"] != "new" {
		t.Errorf("a close of the earlier session removed %v", got)
	}
	ls.remove(runKind, "a", asked.Add(time.Minute))
	if got := ls.get(runKind, "a", nil); len(got) != 0 {
		t.Errorf("a close of this session left %v", got)
	}
}

// A state directory written by an earlier build: no new field, no ended list.
func TestHistory_LoadsRecordsWithoutTheNewFields(t *testing.T) {
	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const doc = `{
	 "seen": [{"runtime":"rt","id":"a","name":"a","cwd":"/work","startedAt":"2026-01-01T12:00:00Z",
	   "lastSeen":"2026-01-01T12:05:00Z","launch":{"recipe":{"model":"m1","effort":"high"}}}],
	 "closed": [{"machine":"testbox","id":"b","name":"b","runtime":"rt","cwd":"/work",
	   "startedAt":"2026-01-01T11:00:00Z","lastSeenAt":"2026-01-01T11:30:00Z",
	   "closedAt":"2026-01-01T11:31:00Z","closedBy":"close","evidence":"closed through this service"}]
	}`
	if err := st.Save(historyStateName, json.RawMessage(doc)); err != nil {
		t.Fatal(err)
	}
	r := newRunRig()
	if err := r.load(st); err != nil {
		t.Fatal(err)
	}
	row := runRow("a", time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))
	if got := r.said(row); got.Model != "m1" || got.Effort != "high" || got.ModelObserved != "" {
		t.Errorf("model %q effort %q observed %q, want the recipe's and nothing", got.Model, got.Effort, got.ModelObserved)
	}
	if len(r.closed) != 1 || r.closed[0].Model != "" {
		t.Errorf("closed = %+v", r.closed)
	}
	// Its record counts as older than any create.
	next := r.make("a", "new")
	if got := r.said(next).Model; got != "new" {
		t.Errorf("model = %q", got)
	}
	if len(r.closed) != 2 || r.closed[1].Model != "m1" {
		t.Errorf("closed = %+v, want the loaded run ended with its own model", r.closed)
	}
}

// muster #871: the one mutator keeps the names a run held, newest first, drops
// the current one and duplicates, and caps the list.
func TestSeenRecordMoveName(t *testing.T) {
	r := seenRecord{ID: "a", Name: "a"}
	r.moveName("b", "b")
	r.moveName("a", "a")
	if len(r.PreviousNames) != 1 || r.PreviousNames[0] != "b" {
		t.Fatalf("a→b→a = %v, want [b]", r.PreviousNames)
	}
	r2 := seenRecord{ID: "s0", Name: "s0"}
	for i := 1; i <= maxPreviousNames+5; i++ {
		r2.moveName(fmt.Sprintf("s%d", i), fmt.Sprintf("s%d", i))
	}
	if len(r2.PreviousNames) != maxPreviousNames {
		t.Fatalf("a long rename history kept %d names, want the cap %d", len(r2.PreviousNames), maxPreviousNames)
	}
	if r2.PreviousNames[0] != fmt.Sprintf("s%d", maxPreviousNames+4) {
		t.Fatalf("newest name = %q, want the last one", r2.PreviousNames[0])
	}
}

// muster #928: a record made before any name was read takes its first name as
// its name, not as a rename, whichever write made the record. The id and the
// name differ here, as they do on a runtime whose ids never change.
func TestHistory_FirstNameIsNotARename(t *testing.T) {
	named := func(r *runRig, name string) fleet.Session {
		row := runRow("ses_1", r.tick())
		row.Name = name
		return row
	}
	for how, start := range map[string]func(r *runRig) fleet.Session{
		"a create": func(r *runRig) fleet.Session {
			at := r.tick()
			row := named(r, "one")
			r.created(runKind, row, createdFacts{at: at})
			return row
		},
		"a write before any listing": func(r *runRig) fleet.Session {
			row := named(r, "one")
			r.onRun(runKind, row.ID, row.StartedAt, r.tick(), func(*seenRecord) {})
			r.list(true, r.tick(), row)
			return row
		},
	} {
		t.Run(how, func(t *testing.T) {
			r := newRunRig()
			row := start(r)
			if got := r.said(row); got.Name != "one" || len(got.PreviousNames) != 0 {
				t.Fatalf("a new session reads %q %v, want one and no earlier name", got.Name, got.PreviousNames)
			}
			// A rename after that is still recorded.
			row.Name = "two"
			r.list(true, r.tick(), row)
			if got := r.said(row); got.Name != "two" || !slices.Equal(got.PreviousNames, []string{"one"}) {
				t.Errorf("after a rename it reads %q %v, want two and [one]", got.Name, got.PreviousNames)
			}
		})
	}
}

// A run renamed on the machine itself, not through this service: the next
// complete listing shows it under the new id, and the old record carries to it
// with the name it left.
func TestHistory_OutsideRenameCarriesTheOldName(t *testing.T) {
	r := newRunRig()
	row := r.make("a", "m1")
	r.list(true, r.tick(), row)

	moved := r.listMoved(true, r.tick(), runRow("b", *row.StartedAt))
	if len(moved) != 1 || moved[0].from != "a" || moved[0].to != "b" {
		t.Fatalf("moved = %+v, want a→b", moved)
	}
	if _, ok := r.seen[labelKey{runKind, "a"}]; ok {
		t.Fatal("the old id kept its record")
	}
	rec, ok := r.seenRecipe(runKind, "b")
	if !ok || len(rec.PreviousNames) != 1 || rec.PreviousNames[0] != "a" {
		t.Fatalf("b's record = %+v %v, want previousNames [a]", rec, ok)
	}
	if rec.Launch == nil || rec.Launch.Recipe.Model != "m1" {
		t.Fatalf("the carried record lost the older run's facts: %+v", rec)
	}
}

// The bug the carry fix closes: a filtered listing sights the new name first,
// giving it a record of its own; the next complete listing must still carry the
// old record's names onto it rather than ending the old record.
func TestHistory_FilteredListingSightsTheNewNameFirst(t *testing.T) {
	r := newRunRig()
	row := r.make("a", "m1")
	r.list(true, r.tick(), row)

	renamed := runRow("b", *row.StartedAt)
	r.list(false, r.tick(), renamed) // filtered: sights b, concludes nothing
	if _, ok := r.seen[labelKey{runKind, "b"}]; !ok {
		t.Fatal("the filtered listing did not sight b")
	}

	moved := r.listMoved(true, r.tick(), renamed)
	if len(moved) != 1 || moved[0].from != "a" || moved[0].to != "b" {
		t.Fatalf("moved = %+v, want a→b", moved)
	}
	rec, ok := r.seenRecipe(runKind, "b")
	if !ok || len(rec.PreviousNames) != 1 || rec.PreviousNames[0] != "a" {
		t.Fatalf("b's record = %+v %v, want previousNames [a]", rec, ok)
	}
}

// A name that comes back leaves the intermediate one, not itself: a→b→a is [b].
func TestHistory_ANameReturnsLeavesTheIntermediate(t *testing.T) {
	r := newRunRig()
	row := r.make("a", "m1")
	start := *row.StartedAt
	r.list(true, r.tick(), row)
	r.list(true, r.tick(), runRow("b", start))
	r.list(true, r.tick(), runRow("a", start))

	rec, ok := r.seenRecipe(runKind, "a")
	if !ok || len(rec.PreviousNames) != 1 || rec.PreviousNames[0] != "b" {
		t.Fatalf("a's record = %+v %v, want previousNames [b]", rec, ok)
	}
}

// A recycled id — a session that started at a different time — starts an empty
// history: the old run's names are the old run's.
func TestHistory_ARecycledIdStartsAnEmptyHistory(t *testing.T) {
	r := newRunRig()
	row := r.make("b", "m1")
	r.list(true, r.tick(), row)
	// b renamed to a: the record under a now carries a name it held.
	r.list(true, r.tick(), runRow("a", *row.StartedAt))
	if rec, _ := r.seenRecipe(runKind, "a"); len(rec.PreviousNames) != 1 {
		t.Fatalf("setup: a's record = %+v", rec)
	}
	// a is taken again by a session that started later.
	r.list(true, r.tick(), runRow("a", r.tick()))
	rec, ok := r.seenRecipe(runKind, "a")
	if !ok || len(rec.PreviousNames) != 0 {
		t.Fatalf("the recycled id inherited %v", rec.PreviousNames)
	}
}

// Two rows with the missing record's startedAt could each be it; guessing would
// give one session another's history, so nothing is carried and the old record
// ends.
func TestHistory_AnAmbiguousStartCarriesNothing(t *testing.T) {
	r := newRunRig()
	row := r.make("a", "m1")
	r.list(true, r.tick(), row)
	start := *row.StartedAt
	r.list(true, r.tick(), runRow("b", start), runRow("c", start))

	if _, ok := r.seen[labelKey{runKind, "a"}]; ok {
		t.Fatal("an ambiguous carry kept the old record")
	}
	if len(r.closed) != 1 {
		t.Fatalf("closed = %+v, want the old run ended", r.closed)
	}
	for _, id := range []string{"b", "c"} {
		if rec, _ := r.seenRecipe(runKind, id); len(rec.PreviousNames) != 0 {
			t.Errorf("%s inherited %v from an ambiguous carry", id, rec.PreviousNames)
		}
	}
}

// A rename through this service of a run it never listed: renamed carries
// nothing, and the name it left is kept under the new id so it still resolves.
func TestHistory_RenameOfANeverListedSession(t *testing.T) {
	r := newRunRig()
	start := r.tick()
	if r.renamed(runKind, "ghost", "ghost2", r.tick()) {
		t.Fatal("renamed carried a record that does not exist")
	}
	r.renamedUnseen(runKind, "ghost", "ghost2", &start)

	rec, ok := r.seenRecipe(runKind, "ghost2")
	if !ok || len(rec.PreviousNames) != 1 || rec.PreviousNames[0] != "ghost" {
		t.Fatalf("thin record = %+v %v, want previousNames [ghost]", rec, ok)
	}
	got := r.named("ghost", runKind)
	if len(got) != 1 || got[0].Ref.ID != "ghost2" || got[0].Current {
		t.Fatalf("named(ghost) = %+v, want ghost2 as an earlier name", got)
	}
}

// renamedUnseen must not write over a record another run already holds under the
// new id, but a same-run rename still lands.
func TestHistory_RenamedUnseenDoesNotClobberAnotherRun(t *testing.T) {
	r := newRunRig()
	row := r.make("b", "m1")
	r.list(true, r.tick(), row)

	other := r.tick()
	r.renamedUnseen(runKind, "a", "b", &other)
	rec, ok := r.seenRecipe(runKind, "b")
	if !ok || len(rec.PreviousNames) != 0 {
		t.Fatalf("b's record was clobbered: %+v %v", rec, ok)
	}
	if rec.Launch == nil || rec.Launch.Recipe.Model != "m1" {
		t.Fatalf("b's record lost its facts: %+v", rec)
	}

	r.renamedUnseen(runKind, "a", "b", row.StartedAt)
	if rec, _ := r.seenRecipe(runKind, "b"); len(rec.PreviousNames) != 1 || rec.PreviousNames[0] != "a" {
		t.Fatalf("a same-run rename was not recorded: %+v", rec)
	}
}

// The move a carry makes is reported so the caller can move what it keys by id;
// an ordinary end reports none.
func TestHistory_CarryReportsTheMove(t *testing.T) {
	r := newRunRig()
	row := r.make("a", "m1")
	r.list(true, r.tick(), row)
	moved := r.listMoved(true, r.tick(), runRow("b", *row.StartedAt))
	if len(moved) != 1 {
		t.Fatalf("moved = %+v, want one", moved)
	}
	if m := moved[0]; m.runtime != runKind || m.from != "a" || m.to != "b" {
		t.Fatalf("moved[0] = %+v, want rt a→b", m)
	}

	r2 := newRunRig()
	r2.make("a", "m1")
	r2.list(true, r2.tick())
	if moved := r2.listMoved(true, r2.tick()); len(moved) != 0 {
		t.Fatalf("an end reported moves: %+v", moved)
	}
}
