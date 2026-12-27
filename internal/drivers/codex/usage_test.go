package codex

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// What a session spent and who refused it, from written-out journals. The messages have
// the fields of release 0.180.0's source.

// spent writes a thread's count: its total, and the newest request.
func (j *aJournal) spent(thread string, total, last tokens) {
	j.out("%s", spentNotice(thread, "t", total, last))
}

func spentNotice(thread, turn string, total, last tokens) string {
	count := func(t tokens, all int64) string {
		return fmt.Sprintf(`{"totalTokens":%d,"inputTokens":%d,"cachedInputTokens":%d,"cacheWriteInputTokens":%d,"outputTokens":%d,"reasoningOutputTokens":0}`,
			all, t.Input, t.Cached, t.Written, t.Output)
	}
	all := total.Input + total.Output
	if total == (tokens{}) {
		all = 272000 // a context that is full
	}
	return fmt.Sprintf(`{"method":"thread/tokenUsage/updated","params":{"threadId":%q,"turnId":%q,"tokenUsage":{"total":%s,"last":%s,"modelContextWindow":272000}}}`,
		thread, turn, count(total, all), count(last, last.Input+last.Output))
}

// aWindow is one window of a limit on the wire. resets 0 is one that is not said.
func aWindow(used, minutes, resets int64) string {
	return fmt.Sprintf(`{"usedPercent":%d,"windowDurationMins":%d,"resetsAt":%s}`, used, minutes, orNull(resets))
}

func orNull(n int64) string {
	if n == 0 {
		return "null"
	}
	return fmt.Sprint(n)
}

func aLimit(id string, windows ...string) string {
	for len(windows) < 2 {
		windows = append(windows, "null")
	}
	name := "null"
	if id != "" {
		name = fmt.Sprintf("%q", id)
	}
	return fmt.Sprintf(`{"limitId":%s,"limitName":null,"primary":%s,"secondary":%s,"credits":null,"planType":"free"}`, name, windows[0], windows[1])
}

func (j *aJournal) limits(id string, windows ...string) { j.out("%s", limitsNotice(id, windows...)) }

func limitsNotice(id string, windows ...string) string {
	return fmt.Sprintf(`{"method":"account/rateLimits/updated","params":{"rateLimits":%s}}`, aLimit(id, windows...))
}

func (j *aJournal) begins(turn string) { j.turn("turn/started", mainThread, turn, "inProgress") }

func (j *aJournal) refuses(thread, turn string) {
	j.out(`{"method":"turn/completed","params":{"threadId":%q,"turn":{"id":%q,"status":"failed","error":{"message":"m","codexErrorInfo":"usageLimitExceeded"}}}}`, thread, turn)
}

func in100(n int64) tokens {
	return tokens{Input: 100 * n, Cached: 50 * n, Written: 10 * n, Output: 5 * n}
}

// sums are the figures a client reads: input, cache read, cache write, output.
func sums(u *fleet.Usage) string {
	if u == nil {
		return "none"
	}
	return ofFigures(u.Figures())
}

func ofFigures(f fleet.UsageFigures) string {
	return fmt.Sprintf("%d %d %d %d", *f.Input, *f.CacheRead, *f.CacheWrite, *f.Output)
}

func TestView_UsageOverThreads(t *testing.T) {
	// n requests of the same size.
	of := func(n int64) string { return fmt.Sprintf("%d %d %d %d", 40*n, 50*n, 10*n, 5*n) }
	for name, tc := range map[string]struct {
		journal func(j *aJournal)
		want    string
	}{
		"nothing was spent": {func(*aJournal) {}, "none"},
		"two requests": {func(j *aJournal) {
			j.spent(mainThread, in100(1), in100(1))
			j.spent(mainThread, in100(2), in100(1))
		}, of(2)},
		"the count comes again": {func(j *aJournal) {
			j.spent(mainThread, in100(2), in100(1))
			j.spent(mainThread, in100(2), in100(1))
		}, of(2)},
		"notices were lost in between": {func(j *aJournal) {
			j.spent(mainThread, in100(1), in100(1))
			j.spent(mainThread, in100(7), in100(1))
		}, of(7)},
		"the context was full": {func(j *aJournal) {
			j.spent(mainThread, in100(3), in100(1))
			j.spent(mainThread, tokens{}, tokens{})
			j.spent(mainThread, in100(1), in100(1))
		}, of(4)},
		"a sub-agent that counts from nothing": {func(j *aJournal) {
			j.spent(mainThread, in100(3), in100(1))
			j.spent(otherThread, in100(1), in100(1))
			j.spent(otherThread, in100(2), in100(1))
		}, of(5)},
		"a sub-agent that begins with its parent's count": {func(j *aJournal) {
			j.spent(mainThread, in100(3), in100(1))
			j.spent(otherThread, in100(4), in100(1))
			j.spent(otherThread, in100(6), in100(1))
		}, of(6)},
	} {
		j := probed()
		tc.journal(j)
		v := j.view(nil)
		if got := sums(v.usage()); got != tc.want {
			t.Errorf("%s: the session spent %s, want %s", name, got, tc.want)
		}
	}
}

func TestView_UsageOfATurn(t *testing.T) {
	j := probed()
	j.out(`{"method":"thread/settings/updated","params":{"threadId":%q,"threadSettings":{"model":"the-model"}}}`, mainThread)
	j.begins("t1")
	j.spent(mainThread, in100(1), in100(1))
	j.spent(mainThread, in100(2), in100(1))
	if u := j.view(nil).usage(); u.LastTurn != nil {
		t.Errorf("the turn has not ended and reads %+v", u.LastTurn)
	}
	j.turn("turn/completed", mainThread, "t1", "completed")
	ended := len(j.frames)
	j.begins("t2")
	j.spent(mainThread, in100(5), in100(3))
	j.turn("turn/completed", mainThread, "t2", "completed")
	// An estimate after a compaction, and a sub-agent's request, are not the context.
	j.spent(mainThread, in100(5), tokens{Output: 9})
	j.spent(otherThread, in100(1), in100(1))
	v := j.view(nil)
	u := v.usage()
	if got := ofFigures(u.LastTurn.Figures()); got != "120 150 30 15" {
		t.Errorf("the last turn spent %s", got)
	}
	if c := u.Context; c == nil || c.Tokens != 300 || c.Window == nil || *c.Window != 272000 || c.Model != "the-model" {
		t.Errorf("the context reads %+v", c)
	}
	if u.Source != fleet.ConfidenceObserved || u.Credential != fleet.CredentialSubscription || u.Reasoning != nil || u.Cost != nil {
		t.Errorf("the usage reads %+v", u)
	}
	if at := j.at(len(j.frames)); !u.AsOf.Equal(at) {
		t.Errorf("as of %s, want the newest count's %s", u.AsOf, at)
	}
	j.frames, j.bodies = j.frames[:ended], j.bodies[:ended]
	if u := j.view(nil).usage(); ofFigures(u.LastTurn.Figures()) != "80 100 20 10" || !u.LastTurn.At.Equal(j.at(ended)) {
		t.Errorf("the first turn reads %+v", u.LastTurn)
	}
}

// at is the time of the nth frame.
func (j *aJournal) at(n int) time.Time {
	at, _ := time.Parse(time.RFC3339Nano, j.frames[n-1].T)
	return at
}

// saved is the view as a start of the service finds it.
func saved(t *testing.T, v *view) *view {
	t.Helper()
	raw, err := json.Marshal(v.atRest())
	if err != nil {
		t.Fatal(err)
	}
	var back view
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	return &back
}

// The next keeper run reads the journal from its beginning. What was spent is counted once,
// and what was refused, or was served since, stays so.
func TestView_UsageOverRuns(t *testing.T) {
	const full = 1900000000
	refused := func() *aJournal {
		j := probed()
		j.begins("t1")
		j.spent(mainThread, in100(3), in100(1))
		j.limits("codex", aWindow(99, 300, full))
		j.spent(mainThread, in100(3), in100(1))
		j.limits("codex", aWindow(100, 300, full))
		j.refuses(mainThread, "t1")
		return j
	}
	j := refused()
	v := saved(t, j.view(nil))
	v.startRun("next")
	if got := sums(v.usage()); got != "120 150 30 15" || v.Refused == nil {
		t.Errorf("the next run starts with %s and the refusal %+v", got, v.Refused)
	}
	if j.view(v); sums(v.usage()) != "120 150 30 15" || v.Refused == nil || v.Refused.ResetsAt == nil {
		t.Errorf("read again it has %s and the refusal %+v", sums(v.usage()), v.Refused)
	}

	// The oldest part is gone from the journal.
	v = saved(t, refused().view(nil))
	v.startRun("next")
	short := refused()
	short.spent(mainThread, in100(4), in100(1))
	short.frames, short.bodies = short.frames[6:], short.bodies[6:]
	if short.view(v); sums(v.usage()) != "160 200 40 20" || v.Refused != nil {
		t.Errorf("without its beginning it has %s and the refusal %+v", sums(v.usage()), v.Refused)
	}

	// Refused, then served, then another run: the old refusal is read again and is none.
	j = refused()
	j.begins("t2")
	j.spent(mainThread, in100(4), in100(1))
	j.turn("turn/completed", mainThread, "t2", "completed")
	served := j.view(nil)
	if served.Refused != nil {
		t.Fatalf("an answer leaves the refusal %+v", served.Refused)
	}
	v = saved(t, served)
	v.startRun("next")
	for i, f := range j.frames {
		if l := v.apply(f, []byte(j.bodies[i])); v.Refused != nil || !l.nothing() || l.ask {
			t.Fatalf("frame %d, which was counted, says %+v and leaves the refusal %+v", f.S, l, v.Refused)
		}
	}
	if got := sums(v.usage()); got != "160 200 40 20" {
		t.Errorf("read again it has %s", got)
	}

	// A power cut took the tail, and its numbers are given again to what came later.
	v = saved(t, served)
	v.startRun("next")
	j = refused()
	for i := range 4 {
		j.add(frameStart, `{}`)
		last := &j.frames[len(j.frames)-1]
		last.T = time.Date(2026, 1, 2, 4, 0, i, 0, time.UTC).Format(time.RFC3339Nano)
	}
	j.spent(mainThread, in100(9), in100(1))
	last := &j.frames[len(j.frames)-1]
	last.S, last.T = served.Seq, time.Date(2026, 1, 2, 4, 1, 0, 0, time.UTC).Format(time.RFC3339Nano)
	j.frames = append(j.frames[:len(j.frames)-5], *last)
	j.bodies = append(j.bodies[:len(j.bodies)-5], j.bodies[len(j.bodies)-1])
	if j.view(v); sums(v.usage()) != "360 450 90 45" {
		t.Errorf("a later frame with a number that was used is not counted: %s", sums(v.usage()))
	}
}

func TestView_WhoseRefusal(t *testing.T) {
	const at = 1900000000
	for name, tc := range map[string]struct {
		journal func(j *aJournal)
		limit   string // of the session's refusal
		resets  bool
		thread  string // refused, the session's own when empty
	}{
		"the plan's limit": {journal: func(j *aJournal) {
			j.spent(mainThread, in100(1), in100(1))
			j.limits("codex", aWindow(100, 300, at))
		}, resets: true},
		"no limit is named": {journal: func(j *aJournal) {
			j.spent(mainThread, in100(1), in100(1))
			j.limits("", aWindow(100, 300, at))
		}, resets: true},
		"another limit, used up": {journal: func(j *aJournal) {
			j.spent(mainThread, in100(1), in100(1))
			j.limits("codex_other", aWindow(100, 300, at))
		}, limit: "codex_other", resets: true},
		"another limit with room": {journal: func(j *aJournal) {
			j.spent(mainThread, in100(1), in100(1))
			j.limits("codex_other", aWindow(40, 300, at))
		}},
		"no notice": {journal: func(j *aJournal) {}},
		"only the notice of an earlier request, which was served": {journal: func(j *aJournal) {
			j.spent(mainThread, in100(2), in100(1))
			j.limits("codex_other", aWindow(100, 300, at))
		}},
		"the context was full before": {journal: func(j *aJournal) {
			j.spent(mainThread, tokens{}, tokens{})
			j.limits("codex_other", aWindow(100, 300, at))
		}},
		"served first, then refused": {journal: func(j *aJournal) {
			j.spent(mainThread, in100(2), in100(1))
			j.limits("codex", aWindow(99, 300, at))
			j.spent(mainThread, in100(2), in100(1))
			j.limits("codex_other", aWindow(100, 300, at))
		}, limit: "codex_other", resets: true},
		"a sub-agent's": {journal: func(j *aJournal) {
			j.spent(otherThread, in100(1), in100(1))
			j.limits("codex", aWindow(99, 300, at))
			j.spent(otherThread, in100(1), in100(1))
			j.limits("codex", aWindow(100, 300, at))
		}, resets: true, thread: otherThread},
	} {
		j := probed()
		j.begins("t1")
		j.spent(mainThread, in100(1), in100(1))
		j.limits("codex", aWindow(98, 300, at))
		j.turn("turn/completed", mainThread, "t1", "completed")
		j.begins("t2")
		tc.journal(j)
		v := j.view(nil)
		if tc.thread == "" {
			tc.thread = mainThread
		}
		j.refuses(tc.thread, "t2")
		n := len(j.frames) - 1
		l := v.apply(j.frames[n], []byte(j.bodies[n]))
		r := v.Refused
		if own := tc.thread == mainThread; own != (r != nil) {
			t.Errorf("%s: the session's refusal is %+v", name, r)
			continue
		} else if !own {
			r = l.refused
		}
		if r == nil || r.Limit != tc.limit || (r.ResetsAt != nil) != tc.resets {
			t.Errorf("%s: refused by %+v", name, r)
		}
		if (l.refused != nil) != (tc.limit == "") {
			t.Errorf("%s: the account's refusal is %+v", name, l.refused)
		}
	}

	// The first request there ever was has no count.
	j := probed()
	j.begins("t1")
	j.limits("codex", aWindow(100, 300, at))
	j.refuses(mainThread, "t1")
	if v := j.view(nil); v.Refused == nil || v.Refused.ResetsAt == nil || v.Refused.Limit != "" {
		t.Errorf("the first request ever was refused by %+v", v.Refused)
	}
}

func TestView_ResetTimeOfARefusal(t *testing.T) {
	const early, late = 1900000000, 1900500000
	for name, tc := range map[string]struct {
		windows []string
		want    int64
	}{
		"one is used up":                  {[]string{aWindow(100, 300, early), aWindow(80, 10080, late)}, early},
		"two are":                         {[]string{aWindow(100, 300, early), aWindow(103, 10080, late)}, late},
		"the later one first":             {[]string{aWindow(100, 10080, late), aWindow(100, 300, early)}, late},
		"one of two has no reset time":    {[]string{aWindow(100, 300, early), aWindow(100, 10080, 0)}, 0},
		"the first of two has no time":    {[]string{aWindow(100, 300, 0), aWindow(100, 10080, late)}, 0},
		"none is used up":                 {[]string{aWindow(80, 300, early), aWindow(80, 10080, late)}, 0},
		"the notice has no window at all": {nil, 0},
	} {
		j := probed()
		j.begins("t1")
		j.spent(mainThread, in100(1), in100(1))
		j.spent(mainThread, in100(1), in100(1))
		j.limits("codex", tc.windows...)
		j.refuses(mainThread, "t1")
		v := j.view(nil)
		var got int64
		if v.Refused != nil && v.Refused.ResetsAt != nil {
			got = v.Refused.ResetsAt.Unix()
		}
		if v.Refused == nil || got != tc.want {
			t.Errorf("%s: the reset time is %d, want %d (%+v)", name, got, tc.want, v.Refused)
		}
		// None of these is an answer.
		j.begins("t2")
		j.turn("turn/completed", mainThread, "t2", "completed") // the guard blocked it
		j.begins("t3")
		j.spent(otherThread, in100(4), in100(1)) // it can repeat its parent's
		j.turn("turn/completed", mainThread, "t3", "interrupted")
		if v := j.view(nil); v.Refused == nil {
			t.Errorf("%s: what was no answer ended the refusal", name)
		}
		j.spent(otherThread, in100(5), in100(1))
		if v := j.view(nil); v.Refused != nil {
			t.Errorf("%s: an answer to a sub-agent leaves %+v", name, v.Refused)
		}
	}
}

// When the account's figures are to be asked for.
func TestView_WhenToAsk(t *testing.T) {
	const at = 1900000000
	for name, tc := range map[string]struct {
		journal func(j *aJournal)
		want    bool
	}{
		"the plan's limit was named": {func(j *aJournal) {
			j.spent(mainThread, in100(1), in100(1))
			j.limits("codex", aWindow(10, 300, at))
			j.spent(mainThread, in100(2), in100(1))
			j.limits("codex_other", aWindow(10, 300, at))
			j.turn("turn/completed", mainThread, "t1", "completed")
		}, false},
		"only another limit was": {func(j *aJournal) {
			j.spent(mainThread, in100(1), in100(1))
			j.limits("codex_other", aWindow(10, 300, at))
			j.turn("turn/completed", mainThread, "t1", "completed")
		}, true},
		"refused, with only an earlier notice": {func(j *aJournal) {
			j.spent(mainThread, in100(1), in100(1))
			j.limits("codex", aWindow(10, 300, at))
			j.refuses(mainThread, "t1")
		}, true},
		"its server ended": {func(j *aJournal) { j.add(frameExit, `{}`) }, false},
	} {
		j := probed()
		j.begins("t1")
		v := j.view(nil)
		n := len(j.frames)
		tc.journal(j)
		asked := false
		for i := n; i < len(j.frames); i++ {
			asked = v.apply(j.frames[i], []byte(j.bodies[i])).ask
		}
		if asked != tc.want {
			t.Errorf("%s: to be asked for is %v", name, asked)
		}
	}
}

// An answer to another question is no answer about limits.
func TestView_AnAnswerWithoutLimits(t *testing.T) {
	j := probed()
	j.out(`{"id":77,"result":{"thread":{"id":"x"}}}`)
	v := j.view(nil)
	if !v.learnt.nothing() {
		t.Errorf("it says %+v", v.learnt)
	}
	j.out(`{"id":78,"result":{"rateLimits":%s,"rateLimitsByLimitId":{"codex":%s,"codex_other":%s}}}`,
		aLimit("codex", aWindow(1, 300, 9)), aLimit("codex", aWindow(1, 300, 9)), aLimit("codex_other", aWindow(2, 300, 9)))
	if j.view(v); len(v.learnt.all) != 2 {
		t.Errorf("the answer about limits says %+v", v.learnt)
	}
}

// ---- the accounts' store --------------------------------------------------------

func newPlans(t *testing.T, dir string) (*plans, *time.Time, *strings.Builder) {
	t.Helper()
	store, err := openRecords(dir)
	if err != nil {
		t.Fatal(err)
	}
	now, log := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC), &strings.Builder{}
	return openPlans(store, func(f string, a ...any) { fmt.Fprintf(log, f+"\n", a...) }, func() time.Time { return now }, 2*time.Minute), &now, log
}

func windows(l *fleet.PlanLimits) string {
	var out []string
	for _, w := range l.Windows {
		out = append(out, fmt.Sprintf("%s:%g", w.Window, w.UsedPercent))
	}
	return strings.Join(out, " ")
}

func TestPlans_WhichFigureWins(t *testing.T) {
	dir := t.TempDir()
	p, now, _ := newPlans(t, dir)
	start := *now
	at := func(n int) time.Time { return start.Add(time.Duration(n) * time.Second) }
	soon, later := start.Add(time.Hour).Unix(), start.Add(100*time.Hour).Unix()
	say := func(n int, limit string, w ...limitWindow) {
		p.take("a", learned{at: at(n), said: &limitNotice{Limit: limit, Windows: w}})
	}
	reads := func(what, want string) {
		t.Helper()
		if got := windows(p.figures("a", "none")); got != want {
			t.Errorf("%s: %q, want %q", what, got, want)
		}
	}
	if l := p.figures("a", "none"); l.Available || l.Reason != "none" {
		t.Errorf("nothing is known and it reads %+v", l)
	}
	say(5, planLimit, limitWindow{300, 50, soon}, limitWindow{10080, 20, later})
	reads("both windows", "5h:50 weekly:20")
	say(3, planLimit, limitWindow{300, 10, soon})
	reads("an older notice", "5h:50 weekly:20")
	say(6, planLimit, limitWindow{300, 60, soon})
	reads("one window only", "5h:60 weekly:20")
	say(7, "Codex Other", limitWindow{300, 5, soon}, limitWindow{0, 5, soon}, limitWindow{60, 5, 0})
	reads("another limit", "5h:60 weekly:20 codex-other-5h:5")
	p.take("b", learned{at: at(9), said: &limitNotice{Limit: planLimit, Windows: []limitWindow{{300, 99, soon}}}})
	reads("another account", "5h:60 weekly:20 codex-other-5h:5")

	p.take("a", learned{at: at(5), all: []limitNotice{{Limit: planLimit, Windows: []limitWindow{{300, 1, soon}, {10080, 21, later}}}}})
	reads("an answer about all, older than the other limit", "5h:60 weekly:21 codex-other-5h:5")
	p.take("a", learned{at: at(10), all: []limitNotice{{Limit: planLimit, Windows: []limitWindow{{300, 70, soon}}}}})
	reads("a newer one that names fewer", "5h:70")

	p.save()
	again, clock, _ := newPlans(t, dir)
	if l := again.figures("a", "none"); windows(l) != "5h:70" || !l.Available || l.Reason != "" || !l.FetchedAt.Equal(at(10)) {
		t.Errorf("read back it is %+v", l)
	}
	*clock = start.Add(2 * time.Hour)
	if l := again.figures("a", "none"); l.Available || l.Reason != "none" {
		t.Errorf("after the reset it reads %+v", l)
	}
}

func TestPlans_ABlock(t *testing.T) {
	dir := t.TempDir()
	p, now, _ := newPlans(t, dir)
	start := *now
	at := func(n int) time.Time { return start.Add(time.Duration(n) * time.Second) }
	resets := start.Add(time.Hour)
	refuse := func(n int, r *time.Time) bool {
		return p.take("a", learned{at: at(n), refused: &limitRefusal{At: at(n), ResetsAt: r}})
	}
	serve := func(n int) bool { return p.take("a", learned{at: at(n), served: true}) }

	if !refuse(5, nil) || !refuse(8, &resets) || refuse(8, &resets) {
		t.Error("a new refusal is a change, and an old one is not")
	}
	b := p.block("a")
	if b == nil || !b.Since.Equal(at(5)) || !b.ResetsAt.Equal(resets) || b.State != "" || b.Credential != "a" {
		t.Fatalf("the block is %+v", b)
	}
	if !serve(6) || !p.block("a").Since.Equal(at(8)) {
		t.Errorf("an answer between the two leaves %+v", p.block("a"))
	}
	*now = resets.Add(2*time.Minute - time.Second)
	if p.block("a").State != "" {
		t.Error("it is due before the grace")
	}
	*now = resets.Add(2 * time.Minute)
	if b := p.block("a"); b == nil || b.State != fleet.QuotaResetDue {
		t.Errorf("after its reset time the block is %+v", b)
	}
	if !serve(9) || p.block("a") != nil || len(p.blocks()) != 0 {
		t.Error("an answer does not end it")
	}
	p.save()
	p, _, _ = newPlans(t, dir)
	if refuse(8, &resets) || p.block("a") != nil {
		t.Error("an old refusal that is read again brings the block back")
	}
}

func TestPlans_AFileThatCannotBeRead(t *testing.T) {
	dir := t.TempDir()
	p, _, _ := newPlans(t, dir)
	if err := p.store.Save(plansName, "no such thing"); err != nil {
		t.Fatal(err)
	}
	p, _, log := newPlans(t, dir)
	if l := p.figures("a", "none"); l.Available || !strings.Contains(log.String(), "cannot be read") {
		t.Errorf("it reads %+v and the log says %q", l, log)
	}
}
