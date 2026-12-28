package acp

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/guardfiles"
	"github.com/futurelastic/muster/internal/refresh"
	"github.com/futurelastic/muster/internal/sessionenv"
)

// probeRig is a rig whose driver reads the models, again after each of waits.
func probeRig(t *testing.T, waits ...time.Duration) (*rig, Config) {
	t.Helper()
	r, cfg := sessionRig(t)
	cfg.limits.probe, cfg.limits.probeAge = waits, time.Hour
	return r, cfg
}

func waitModels(t *testing.T, d *Driver) fleet.RuntimeModels {
	t.Helper()
	eventually(t, "the models are read", func() bool {
		m := d.Models()
		return m.Source == fleet.ModelsFromRuntime && !m.Stored
	})
	return d.Models()
}

func (r *rig) waitLog(text string) {
	r.t.Helper()
	eventually(r.t, "the log says "+text, func() bool { return strings.Contains(r.logged(), text) })
}

// noModels fails unless the driver has no list to give.
func noModels(t *testing.T, d *Driver) {
	t.Helper()
	if m := d.Models(); m.Source != fleet.ModelsNone || len(m.IDs) != 0 || m.IDs == nil {
		t.Errorf("the models are %+v, want none", m)
	}
}

// muster #919: a start reads the models from a scratch session, and nothing of
// that session stays or is shown.
func TestProbe_ListsTheModels(t *testing.T) {
	r, cfg := probeRig(t, time.Hour)
	before := time.Now().Add(-time.Second)
	d := open(t, cfg)
	m := waitModels(t, d)
	if !slices.Equal(m.IDs, standInModels) || m.ReadAt == nil || m.ReadAt.Before(before) || m.Default != nil || m.Efforts != nil {
		t.Errorf("the models are %+v", m)
	}
	r.nothingLeft(d, "the probe")
	// Each model is chosen once, to read its effort levels (muster #936).
	if got := r.methods(); !slices.Equal(got, []string{"initialize", "session/new", "session/set_config_option", "session/set_config_option"}) {
		t.Errorf("the agent was asked %v", got)
	}
	starts := r.starts()
	if len(starts) != 1 {
		t.Fatalf("the agent started %d times", len(starts))
	}
	// Its folder is its own, and the session is as one that asks a person.
	if !strings.HasPrefix(starts[0].Cwd, r.state) || filepath.Base(starts[0].Cwd) != workName || starts[0].Config["permission"] != nil {
		t.Errorf("started in %s with %v", starts[0].Cwd, starts[0].Config)
	}
	// The caller's own copy cannot change the list.
	m.IDs[0] = "changed"
	if got := d.Models().IDs; !slices.Equal(got, standInModels) {
		t.Errorf("the list became %v", got)
	}
}

// While the probe runs no session is listed, the list is answered at once and a
// create goes on beside it.
func TestProbe_NeverListed(t *testing.T) {
	r, cfg := probeRig(t, time.Hour)
	r.script(script{MuteAt: "session/new"})
	d := open(t, cfg)
	eventually(t, "the probe asks for a session", func() bool { return slices.Contains(r.methods(), "session/new") })
	noModels(t, d)
	if got := sessions(t, d); len(got) != 0 {
		t.Errorf("the list has %+v", got)
	}
	// What a killed service would leave has no id, so the next start removes it.
	entries, err := filepath.Glob(filepath.Join(d.records.Dir(), "*.json"))
	must(t, err)
	if len(entries) != 1 {
		t.Fatalf("there are %d records", len(entries))
	}
	var rec record
	raw, err := os.ReadFile(entries[0])
	must(t, err)
	must(t, json.Unmarshal(raw, &rec))
	if rec.ID != "" || filepath.Base(rec.Cwd) != workName {
		t.Errorf("the record is %+v", rec)
	}
	r.script(script{})
	s := mustCreate(t, d, in(t.TempDir()))
	if got := sessions(t, d); len(got) != 1 || got[0].ID != s.ID {
		t.Errorf("the list has %+v", got)
	}
	mustClose(t, d, s)
}

func TestProbe_CutShort(t *testing.T) {
	for _, at := range []string{"initialize", "session/new"} {
		t.Run(at, func(t *testing.T) {
			r, cfg := probeRig(t, time.Hour)
			r.script(script{MuteAt: at, Stubborn: true})
			d := open(t, cfg)
			eventually(t, "the probe asks "+at, func() bool { return slices.Contains(r.methods(), at) })
			must(t, d.Shutdown())
			r.nothingLeft(d, "the shutdown")
			noModels(t, d)
		})
	}
}

// A service that is killed during a probe leaves a keeper and its agent; the next
// start ends them.
func TestProbe_LeftByAKilledService(t *testing.T) {
	r, cfg := probeRig(t, time.Hour)
	r.script(script{MuteAt: "session/new", Stubborn: true})
	open(t, cfg)
	eventually(t, "the probe asks for a session", func() bool { return slices.Contains(r.methods(), "session/new") })

	next := r.config() // no probe of its own
	d := open(t, next)
	eventually(t, "the record is gone", func() bool {
		e, _ := os.ReadDir(d.records.Dir())
		return len(e) == 0
	})
	r.nothingLeft(d, "the next start")
}

// With no guard or another version no agent is started at all.
func TestProbe_RefusedStartsNoAgent(t *testing.T) {
	for name, c := range map[string]struct {
		change func(*rig, *Config)
		says   string
	}{
		"no guard":        {func(_ *rig, c *Config) { c.Guard = guardfiles.Set{} }, "no guard is configured"},
		"another version": {func(r *rig, _ *Config) { r.script(script{Version: "1.19.5"}) }, "version 1.19.5"},
	} {
		t.Run(name, func(t *testing.T) {
			r, cfg := probeRig(t, 5*time.Millisecond)
			c.change(r, &cfg)
			d := open(t, cfg)
			r.waitLog(c.says)
			time.Sleep(100 * time.Millisecond) // several tries
			noModels(t, d)
			if n := len(r.starts()); n != 0 {
				t.Errorf("the agent was started %d times", n)
			}
			if n := strings.Count(r.logged(), "could not be read"); n != 1 {
				t.Errorf("the same failure was logged %d times:\n%s", n, r.logged())
			}
			r.nothingLeft(d, "the refusals")
		})
	}
}

// The probe is under the guard's rule: without the proof there is no list.
func TestProbe_GuardNotProved(t *testing.T) {
	for name, c := range map[string]struct {
		plugin string
		sc     script
		says   string
	}{
		"it does not load":  {plugin: brokenPlugin, says: "did not load"},
		"it has no hook":    {plugin: watcherPlugin, says: "would check no tool call"},
		"an old receipt":    {plugin: guardPlugin, sc: script{StaleReceipt: true}, says: "not the one of this start"},
		"the agent refuses": {plugin: guardPlugin, sc: script{RefuseAt: "session/new"}, says: "refused while a session was opened"},
	} {
		t.Run(name, func(t *testing.T) {
			r, cfg := probeRig(t, time.Hour)
			r.plugin(c.plugin)
			r.script(c.sc)
			d := open(t, cfg)
			r.waitLog(c.says)
			noModels(t, d)
			r.nothingLeft(d, "the failed probe")
			if strings.Contains(r.logged(), "/some/private/path") {
				t.Errorf("the log repeats the agent:\n%s", r.logged())
			}
		})
	}
}

// A runtime that is repaired while the service runs gets its list.
func TestProbe_TriesAgain(t *testing.T) {
	r, cfg := probeRig(t, 20*time.Millisecond)
	r.plugin(brokenPlugin)
	d := open(t, cfg)
	r.waitLog("did not load")
	r.plugin(guardPlugin)
	waitModels(t, d)
	r.nothingLeft(d, "the probe")
}

// The list is there right after a restart, marked as an earlier run's.
func TestProbe_Stored(t *testing.T) {
	r, cfg := probeRig(t, time.Hour)
	d := open(t, cfg)
	first := waitModels(t, d)
	must(t, d.Shutdown())

	r.script(script{RefuseAt: "session/new"})
	d = open(t, cfg)
	stored := func() {
		t.Helper()
		m := d.Models()
		if !m.Stored || m.Source != fleet.ModelsFromRuntime || !slices.Equal(m.IDs, first.IDs) || !m.ReadAt.Equal(*first.ReadAt) {
			t.Errorf("the models are %+v, were %+v", m, first)
		}
	}
	stored()
	r.waitLog("refused while a session was opened")
	stored() // a probe that fails keeps it
	must(t, d.Shutdown())

	// Another binary's list is not this one's.
	other := r.config()
	link := filepath.Join(r.own, standInName)
	self, err := os.Executable()
	must(t, err)
	must(t, os.Symlink(self, link))
	other.Binary = link
	d = open(t, other)
	noModels(t, d)
}

// A session that offers no model empties an earlier list, also for the next run.
func TestProbe_NoModelOption(t *testing.T) {
	r, cfg := probeRig(t, time.Hour)
	d := open(t, cfg)
	waitModels(t, d)
	must(t, d.Shutdown())

	r.script(script{Offers: []any{}})
	d = open(t, cfg)
	eventually(t, "the list is emptied", func() bool { return d.Models().Source == fleet.ModelsNone })
	noModels(t, d)
	must(t, d.Shutdown())
	d = open(t, r.config())
	noModels(t, d)
}

// Groups are read, a model is listed once, and an id that holds a value of the
// session's environment is left out.
func TestProbe_GroupsAndMaskedIds(t *testing.T) {
	r, cfg := probeRig(t, time.Hour)
	value := func(id string) map[string]any { return map[string]any{"value": id, "name": id} }
	r.script(script{Offers: []any{map[string]any{"id": "model", "category": "model", "type": "select", "options": []any{
		map[string]any{"group": "a", "name": "A", "options": []any{value("a/one"), value("a/two")}},
		value("a/two"), value("hidden-provider/x"),
	}}}})
	cfg.SessionEnv = []sessionenv.Entry{{Name: "PROVIDER_NAME", FromFile: write(t, "hidden-provider")}}
	d := open(t, cfg)
	if m := waitModels(t, d); !slices.Equal(m.IDs, []string{"a/one", "a/two"}) {
		t.Errorf("the models are %v", m.IDs)
	}
	r.waitLog("1 model ids")
}

// A create that works has a list that could not be read read at once, and leaves
// a fresh one alone.
func TestProbe_AfterACreate(t *testing.T) {
	r, cfg := probeRig(t, time.Hour)
	r.script(script{RefuseAt: "session/new"})
	d := open(t, cfg)
	r.waitLog("refused while a session was opened")
	r.script(script{})
	s := mustCreate(t, d, in(t.TempDir()))
	waitModels(t, d)
	mustClose(t, d, s)
	if n := len(r.starts()); n != 3 {
		t.Fatalf("the agent started %d times, want the two probes and the create", n)
	}
	s = mustCreate(t, d, in(t.TempDir()))
	time.Sleep(200 * time.Millisecond)
	if n := len(r.starts()); n != 4 {
		t.Errorf("the agent started %d times: a fresh list was read again", n)
	}
	mustClose(t, d, s)
}

// A create and a resume have an old list read again.
func TestProbe_AnOldList(t *testing.T) {
	_, cfg := probeRig(t, time.Hour)
	cfg.limits.probeAge = time.Nanosecond
	d := open(t, cfg)
	first := waitModels(t, d)
	newer := func(than fleet.RuntimeModels) fleet.RuntimeModels {
		t.Helper()
		eventually(t, "the models are read again", func() bool { return d.Models().ReadAt.After(*than.ReadAt) })
		return d.Models()
	}
	s := mustCreate(t, d, in(t.TempDir()))
	second := newer(first)
	kill(t, d, s)
	newer(second)
	mustClose(t, d, s)
}

func TestProbe_ProductionReads(t *testing.T) {
	l := defaultLimits()
	if len(l.probe) == 0 || l.probeAge <= 0 || slices.Min(l.probe) < time.Second {
		t.Errorf("the bounds are %v and %v", l.probe, l.probeAge)
	}
	if s := l.list; s != refresh.Daily() || s.Every+s.Check >= 24*time.Hour {
		t.Errorf("the schedule is %+v", s)
	}
}

// muster #997: each model carries the name the agent sends and, from its id, who
// made it; a model sent no name has no name key; both are kept for the next
// start, and a list kept before them still loads.
func TestProbe_NamesAndMakers(t *testing.T) {
	r, cfg := probeRig(t, time.Hour)
	r.script(script{Offers: []any{map[string]any{"id": "model", "category": "model", "type": "select",
		"currentValue": "a/one", "options": []any{
			map[string]any{"value": "a/one", "name": "A/One"},
			map[string]any{"group": "g", "name": "A group", "options": []any{
				map[string]any{"value": "a/two"},
				map[string]any{"value": "openrouter/~maker/three", "name": "Three"},
				map[string]any{"value": "a/odd", "name": 7},
				map[string]any{"value": "plain", "name": "Plain"},
			}},
		}}}})
	d := open(t, cfg)
	m := waitModels(t, d)
	labels := map[string]string{"a/one": "A/One", "openrouter/~maker/three": "Three", "plain": "Plain"}
	makers := map[string]string{"a/one": "a", "a/two": "a", "openrouter/~maker/three": "maker", "a/odd": "a"}
	if !maps.Equal(m.Labels, labels) || !maps.Equal(m.Makers, makers) {
		t.Fatalf("labels = %v, makers = %v (ids %v)", m.Labels, m.Makers, m.IDs)
	}
	m.Labels["a/one"], m.Makers["a/one"] = "tampered", "tampered"
	if again := d.Models(); !maps.Equal(again.Labels, labels) || !maps.Equal(again.Makers, makers) {
		t.Errorf("a caller reached the driver's maps: %v, %v", again.Labels, again.Makers)
	}
	must(t, d.Shutdown())

	next := r.config() // no probe of its own
	d = open(t, next)
	if got := d.Models(); !got.Stored || !maps.Equal(got.Labels, labels) || !maps.Equal(got.Makers, makers) {
		t.Errorf("after a start: %+v", got)
	}
	var kept keptModels
	_, err := d.modelStore.Load(modelsName, &kept)
	must(t, err)
	kept.Models.Labels, kept.Models.Makers = nil, nil
	must(t, d.modelStore.Save(modelsName, kept))
	d.loadModels()
	if got := d.Models(); !got.Stored || len(got.IDs) != 5 || got.Labels != nil || got.Makers != nil {
		t.Errorf("a list kept without them: %+v", got)
	}
}

// testClock is the service's clock, moved forward by a test.
type testClock struct{ ahead atomic.Int64 }

func (c *testClock) now() time.Time       { return time.Now().Add(time.Duration(c.ahead.Load())) }
func (c *testClock) pass(d time.Duration) { c.ahead.Add(int64(d)) }

// dailyRig is a probeRig with a clock the test moves and a look at it every few
// milliseconds.
func dailyRig(t *testing.T, waits ...time.Duration) (*rig, Config, *testClock) {
	t.Helper()
	r, cfg := probeRig(t, waits...)
	c := &testClock{}
	cfg.limits.list.Check, cfg.now = 5*time.Millisecond, c.now
	return r, cfg, c
}

// newerOffers is a list the agent did not have at first.
func newerOffers() []any {
	return []any{map[string]any{"id": "model", "category": "model", "type": "select",
		"options": []any{map[string]any{"value": "a/newer", "name": "Newer"}}}}
}

// quiet fails unless the agent is not started for a while.
func quiet(t *testing.T, r *rig, what string) {
	t.Helper()
	before := len(r.starts())
	time.Sleep(200 * time.Millisecond)
	if got := len(r.starts()) - before; got != 0 {
		t.Errorf("the agent was started %d times %s", got, what)
	}
}

// muster #1003: a list half a day old is read again with no restart and no create.
func TestProbe_DailyRead(t *testing.T) {
	r, cfg, c := dailyRig(t, time.Hour)
	d := open(t, cfg)
	first := waitModels(t, d)
	r.script(script{Offers: newerOffers()})
	c.pass(11 * time.Hour)
	quiet(t, r, "for a list that is not old yet")

	c.pass(2 * time.Hour)
	eventually(t, "the list was read again", func() bool { return slices.Equal(d.Models().IDs, []string{"a/newer"}) })
	if got := d.Models(); !got.ReadAt.After(*first.ReadAt) || got.Stored {
		t.Errorf("the models are %+v, were %+v", got, first)
	}
	r.nothingLeft(d, "the daily read")
}

// muster #1003: a later read that fails keeps the list and is made again an hour
// later, not after the short waits of the first read, and it is said once however
// many tries fail.
func TestProbe_AFailedDailyReadWaitsAnHour(t *testing.T) {
	r, cfg, c := dailyRig(t, 5*time.Millisecond)
	d := open(t, cfg)
	first := waitModels(t, d)
	r.script(script{RefuseAt: "session/new"})
	before := len(r.starts())
	said := func() int { return strings.Count(r.logged(), "could not be read") }
	// The wait begins once the scratch session is gone, so the clock is not moved
	// before that.
	tried := func(n int) {
		t.Helper()
		eventually(t, "the list was tried", func() bool {
			e, err := os.ReadDir(d.records.Dir())
			return len(r.starts()) == before+n && err == nil && len(e) == 0 && said() > 0
		})
		quiet(t, r, "at once after one that failed")
	}
	c.pass(13 * time.Hour)
	tried(1)
	c.pass(50 * time.Minute)
	quiet(t, r, "within the hour after one that failed")

	c.pass(11 * time.Minute)
	tried(2)
	c.pass(61 * time.Minute)
	tried(3)
	if got := d.Models(); !slices.Equal(got.IDs, first.IDs) || !got.ReadAt.Equal(*first.ReadAt) {
		t.Errorf("the models are %+v, were %+v", got, first)
	}
	if said() != 1 {
		t.Errorf("the failure was said %d times:\n%s", said(), r.logged())
	}
	r.script(script{Offers: newerOffers()})
	c.pass(61 * time.Minute)
	eventually(t, "a read that works replaces the list", func() bool { return slices.Equal(d.Models().IDs, []string{"a/newer"}) })
}

// muster #1003: a create made while the daily read runs is not refused.
func TestProbe_ACreateBesideTheDailyRead(t *testing.T) {
	r, cfg, c := dailyRig(t, time.Hour)
	d := open(t, cfg)
	first := waitModels(t, d)
	asked := func() (n int) {
		for _, m := range r.methods() {
			if m == "session/new" {
				n++
			}
		}
		return n
	}
	r.script(script{MuteAt: "session/new"})
	c.pass(13 * time.Hour)
	eventually(t, "the daily read asks for a session", func() bool { return asked() == 2 })
	r.script(script{})
	s := mustCreate(t, d, in(t.TempDir()))
	if got := d.Models(); !got.ReadAt.Equal(*first.ReadAt) {
		t.Errorf("the read had already ended: %+v", got)
	}
	mustClose(t, d, s)
}
