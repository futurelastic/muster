//go:build linux || darwin

package codex

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// Usage, plan limits and a refusal by one, with the real keeper and the real sandbox.
// sayPlan has the stand-in say what its requests cost.

func ofRequests(n int64) string { return ofFigures(in100(n).figures()) }

// events collects what a stream says from now on.
func (a *aTurn) events(f driver.SubscribeFilter) func(fleet.EventKind) []fleet.Event {
	a.t.Helper()
	stream, err := a.d.Subscribe(a.t.Context(), fleet.Request{}, f)
	must(a.t, err)
	a.t.Cleanup(func() { _ = stream.Close() })
	all := make(chan fleet.Event, 1000)
	go func() {
		for {
			e, err := stream.Next(context.Background())
			if err != nil {
				return
			}
			all <- e
		}
	}()
	var got []fleet.Event
	return func(kind fleet.EventKind) (out []fleet.Event) {
		for len(all) > 0 {
			got = append(got, <-all)
		}
		for _, e := range got {
			if e.Kind == kind {
				out = append(out, e)
			}
		}
		return out
	}
}

func (a *aTurn) account() fleet.RuntimeAccount {
	a.t.Helper()
	return accounts(a.t, a.d)[0]
}

func (a *aTurn) figures(want string) {
	a.t.Helper()
	eventually(a.t, "the plan reads "+want, func() bool { return windows(a.account().PlanLimits) == want })
}

// another starts one more session, which takes a seat of the same account.
func (a *aTurn) another() *aTurn {
	a.t.Helper()
	b := &aTurn{t: a.t, r: a.r, cfg: a.cfg, d: a.d, cwd: a.t.TempDir()}
	b.s = mustCreate(a.t, a.d, in(b.cwd))
	return b
}

func TestSession_UsageFollowsEachTurn(t *testing.T) {
	a := turnRig(t)
	if u := a.now().Usage; u != nil {
		t.Errorf("before its first request it has %+v", u)
	}
	c := a.d.Capabilities()
	if !c.ReportsUsage || !c.ReportsContext {
		t.Error("it does not say that it reports usage and context")
	}
	states := a.states()
	a.sent("plan use 1; use 2", fleet.OutcomeSubmitted)
	eventually(t, "the first turn's usage", func() bool { u := a.now().Usage; return u != nil && u.LastTurn != nil })
	u := a.now().Usage
	if sums(u) != ofRequests(2) || ofFigures(u.LastTurn.Figures()) != ofRequests(2) || u.Context == nil || u.Context.Tokens != 100 {
		t.Errorf("after the first turn it has %s, %+v", sums(u), u)
	}
	eventually(t, "the event of the turn's end", func() bool {
		all := states()
		return len(all) > 0 && all[len(all)-1].Status == fleet.StatusIdle
	})
	for _, st := range states() {
		if st.Status == fleet.StatusIdle && (sums(st.Usage) != ofRequests(2) || st.Usage.LastTurn == nil) {
			t.Errorf("the event that says idle has the usage %+v", st.Usage)
		}
	}
	first := u.LastTurn.At
	a.sent("plan use 3; sub 1; sub 2", fleet.OutcomeSubmitted)
	eventually(t, "the second turn's usage", func() bool { return a.now().Usage.LastTurn.At.After(first) })
	if u := a.now().Usage; sums(u) != ofRequests(5) || ofFigures(u.LastTurn.Figures()) != ofRequests(3) {
		t.Errorf("after the second turn it has %s, and the turn %+v", sums(u), u.LastTurn)
	}
	if got := sums(sessions(t, a.d)[0].State.Usage); got != ofRequests(5) {
		t.Errorf("the list says %s", got)
	}
	a.down()
	a.up()
	a.reads(fleet.StatusIdle)
	if got := sums(a.now().Usage); got != ofRequests(5) {
		t.Errorf("after a restart it has %s", got)
	}

	// The next server counts on from the file of the conversation, and the sum goes on.
	server := a.server()
	a.killServer()
	a.runs(server)
	a.sent("plan again 3; use 4", fleet.OutcomeSubmitted)
	eventually(t, "what the next server spent", func() bool { return sums(a.now().Usage) == ofRequests(6) })
}

// What the server says when it is stopped is in the journal alone.
func TestClose_KeepsTheUsage(t *testing.T) {
	a := turnRig(t)
	none := a.another2(t)
	a.sent("plan use 1", fleet.OutcomeSubmitted)
	a.reads(fleet.StatusIdle)
	a.file(lastUseFile, true, "3")
	events := a.events(driver.SubscribeFilter{})
	mustClose(t, a.d, a.s)
	mustClose(t, none.d, none.s)
	var closed []fleet.Event
	eventually(t, "both are said to be closed", func() bool { closed = events(fleet.EventSessionClosed); return len(closed) == 2 })
	u := closed[0].Payload.(fleet.SessionStatePayload).FinalUsage
	if u == nil || ofFigures(u.Figures()) != ofRequests(3) || u.Provider != "openai" || u.Credential != fleet.CredentialSubscription {
		t.Errorf("the event has the usage %+v", u)
	}
	if u := closed[1].Payload.(fleet.SessionStatePayload).FinalUsage; u != nil {
		t.Errorf("a session that spent nothing is closed with %+v", u)
	}
	got := a.d.DrainFinalUsage()
	if len(got) != 1 || got[0].ID != a.s.ID || ofFigures(got[0].Usage.Figures()) != ofRequests(3) || a.d.DrainFinalUsage() != nil {
		t.Errorf("the closed record gets %+v", got)
	}
}

// another2 is another, with its seat signed in first.
func (a *aTurn) another2(t *testing.T) *aTurn {
	t.Helper()
	a.addSeat("one@example.test")
	return a.another()
}

// A close that a start of the service finishes: the figure is there before the first
// listing can ask for it.
func TestRestart_AFinishedCloseHasItsUsage(t *testing.T) {
	a := turnRig(t)
	a.sent("plan use 1; wait; use 2", fleet.OutcomeSubmitted)
	eventually(t, "the first request", func() bool { return a.now().Usage != nil })
	key := a.held().key
	a.down()
	a.finish() // the last request ends while nobody is there
	eventually(t, "the turn's end is in the journal", func() bool {
		return strings.Contains(a.journal(), `"turn/completed","params":{"threadId":"`+a.s.ID)
	})
	var rec record
	_, err := a.d.records.Load(key, &rec)
	must(t, err)
	rec.Ending = true
	must(t, a.d.records.Save(key, rec))
	a.up()
	if got := a.d.DrainFinalUsage(); len(got) != 1 || got[0].ID != a.s.ID || ofFigures(got[0].Usage.Figures()) != ofRequests(2) {
		t.Errorf("once the driver is there the closed record gets %+v", got)
	}
	eventually(t, "the close is finished", func() bool { return !thereIs(a.d.sessionDir(key) + ".json") })
	if got := a.d.DrainFinalUsage(); got != nil {
		t.Errorf("it is told twice: %+v", got)
	}
}

func TestRoutes_PlanLimits(t *testing.T) {
	a := turnRig(t, func(c *Config, _ *fleet.SessionSpec) {
		c.limits.askGap = time.Hour // the first question only
	})
	a.figures("5h:1 weekly:2")
	b := a.another2(t)
	a.sent("plan use 1; limit codex 5h=40 weekly=10", fleet.OutcomeSubmitted)
	a.figures("5h:40 weekly:10")
	b.sent("plan use 1; limit codex 5h=55", fleet.OutcomeSubmitted)
	a.figures("5h:55 weekly:10")
	// The first one's context is full, and its server sends what it had stored.
	a.sent("plan again 1; limit codex 5h=40 weekly=10", fleet.OutcomeSubmitted)
	a.reads(fleet.StatusIdle)
	a.sent("plan limit codex", fleet.OutcomeSubmitted) // no window: not said
	a.reads(fleet.StatusIdle)
	if got := windows(a.account().PlanLimits); got != "5h:55 weekly:10" {
		t.Errorf("after a repeat the plan reads %s", got)
	}
	was := *a.account().PlanLimits.FetchedAt
	mustClose(t, a.d, a.s)
	mustClose(t, b.d, b.s)
	a.down()

	c := serve(t, a.cfg)
	row := c.row()
	if len(row.Credentials) != 1 {
		t.Fatalf("the credentials view has %+v", row.Credentials)
	}
	got := row.Credentials[0]
	if windows(got.PlanLimits) != "5h:55 weekly:10" || !got.PlanLimits.Available || !got.PlanLimits.FetchedAt.Equal(was) ||
		got.PlanLimits.Windows[0].ResetsAt.Unix() != reset5h || got.PlanLimits.Windows[1].ResetsAt.Unix() != resetWeekly {
		t.Errorf("the plan's figures are %+v", got.PlanLimits)
	}
	if got.Provider != "openai" || got.Kind != fleet.CredentialSubscription || got.Source != fleet.SourceEngineStore ||
		got.State != fleet.CredentialUsable || got.Account == nil || got.Account.Email != "one@example.test" {
		t.Errorf("the row reads %+v", got)
	}
	if got := windows(c.accounts()[0].PlanLimits); got != "5h:55 weekly:10" {
		t.Errorf("the account list says %s", got)
	}
}

// Notices that name only another limit say nothing of the plan, so it is asked for.
func TestSession_ThePlansFigureStaysCurrent(t *testing.T) {
	const gap = 1500 * time.Millisecond
	a := turnRig(t, func(c *Config, _ *fleet.SessionSpec) { c.limits.askGap = gap })
	a.figures("5h:1 weekly:2")
	reads := func() int { return len(a.lines(limitReads)) }
	for n := int64(1); n <= 3; n++ {
		a.file(planFile, true, fmt.Sprintf("codex 5h=%d weekly=%d;codex_other 5h=7", 10*n, n))
		before := time.Now()
		a.sent(fmt.Sprintf("plan use %d; limit codex_other 5h=7", 2*n-1), fleet.OutcomeSubmitted)
		a.reads(fleet.StatusIdle)
		a.sent(fmt.Sprintf("plan use %d; limit codex_other 5h=7", 2*n), fleet.OutcomeSubmitted)
		a.reads(fleet.StatusIdle)
		if time.Since(before) > gap/2 {
			t.Skip("this machine is too slow to have two turns in the gap")
		}
		a.figures(fmt.Sprintf("5h:%d weekly:%d codex-other-5h:7", 10*n, n))
		if got := reads(); got != int(n)+1 {
			t.Errorf("after %d turns it was asked %d times", 2*n, got)
		}
	}
	if raw := a.lines(limitReads)[0]; !strings.Contains(raw, `"excludeResetCreditDetails":true`) {
		t.Errorf("it is asked with %s", raw)
	}
}

// identities are what may be in no log and no journal: the address, and the provider's ids
// of the person and of the account.
var identities = []string{"one@example.test", testUser, testProvider + "ONE-AT-EXAMPLE.TEST"}

func (a *aTurn) noIdentity(what string) {
	a.t.Helper()
	logged, folder := a.r.logged(), a.d.sessionDir(a.held().key)
	for _, id := range identities {
		if strings.Contains(logged, id) {
			a.t.Errorf("%s: the log holds %q", what, id)
		}
		if got := holds(a.t, id, folder); got != nil {
			a.t.Errorf("%s: %q is in %v", what, id, got)
		}
		for _, name := range []string{plansName, "sessions/" + a.held().key} {
			raw, err := os.ReadFile(filepath.Join(a.cfg.StateDir, folderName, name+".json"))
			if err != nil || strings.Contains(string(raw), id) {
				a.t.Errorf("%s: %s.json holds %q, or: %v", what, name, id, err)
			}
		}
	}
}

func TestSession_TheAccountIsInNoFile(t *testing.T) {
	a := turnRig(t)
	provider := identities[2]
	if got := a.d.seats.view().Seats[0].ProviderID; got != provider {
		t.Fatalf("the sign-in left the provider's id %q", got)
	}
	a.figures("5h:1 weekly:2")
	a.sent("plan use 1; limit codex 5h=3", fleet.OutcomeSubmitted)
	a.reads(fleet.StatusIdle)
	eventually(t, "the turn is saved", func() bool { v := a.held().record().View; return v != nil && v.Spent != nil && !v.Spent.AsOf.IsZero() })
	a.noIdentity("a new session")
	if !strings.Contains(a.journal(), masked(providerMask)) {
		t.Error("the journal does not show the mask, so nothing was asked")
	}

	// A seat of an older build: its first session learns the id, and shows it once.
	mustClose(t, a.d, a.s)
	must(t, a.d.seats.knowProvider(a.d.seats.view().Seats[0].ID, ""))
	a.figures("5h:3 weekly:2") // read before the next session asks, whose answer takes its place
	b := a.another()
	eventually(t, "the figures were asked for", func() bool { return len(b.lines(limitReads)) > 0 })
	b.figures("5h:1 weekly:2")
	b.sent("hello", fleet.OutcomeSubmitted)
	b.reads(fleet.StatusIdle)
	if n := strings.Count(b.journal(), provider); n != 1 {
		t.Errorf("the first session of an old seat shows the provider's id %d times", n)
	}
	if got := b.d.seats.view().Seats[0].ProviderID; got != provider {
		t.Errorf("the seat has learned %q", got)
	}
	mustClose(t, b.d, b.s)
	c := a.another()
	eventually(t, "the figures were asked for", func() bool { return len(c.lines(limitReads)) > 0 })
	c.sent("plan use 1; limit codex 5h=4", fleet.OutcomeSubmitted)
	c.figures("5h:4 weekly:2")
	c.reads(fleet.StatusIdle)
	c.noIdentity("the next session of that seat")
}

// The first session on a seat of an older build learns the id from an answer that is in its
// journal. The next answer that names it is masked, also with no other question between.
func TestSession_AnOldSeatShowsTheIdOnce(t *testing.T) {
	a := turnRig(t, func(c *Config, _ *fleet.SessionSpec) { c.limits.askGap = time.Hour })
	a.figures("5h:1 weekly:2")
	mustClose(t, a.d, a.s)
	must(t, a.d.seats.knowProvider(a.d.seats.view().Seats[0].ID, ""))
	b := a.another()
	b.sent(`fail "unauthorized"`, fleet.OutcomeSubmitted)
	eventually(t, "it is asked again whose sign-in it has", func() bool { return strings.Count(b.journal(), `"method":"account/read"`) > 1 })
	eventually(t, "the answer is there", func() bool { return strings.Count(b.journal(), `"chatgptAccountId"`) > 1 })
	if n := strings.Count(b.journal(), identities[2]); n != 1 {
		t.Errorf("the journal shows the provider's id %d times", n)
	}
	if got := b.lines(limitReads); got != nil {
		t.Errorf("the figures were asked for inside the gap, so the case is not made: %v", got)
	}
}

// Without the provider's id its answer could not be masked, so nothing is asked.
func TestSession_AnAccountWithoutAProviderId(t *testing.T) {
	r, cfg := sessionRig(t)
	r.script(script{NoProviderID: true})
	a := &aTurn{t: t, r: r, cfg: cfg, cwd: t.TempDir(), d: open(t, cfg)}
	addAccount(t, r, a.d, "one@example.test")
	a.s = mustCreate(t, a.d, in(a.cwd))
	a.sent("plan use 1; limit codex_other 5h=3", fleet.OutcomeSubmitted)
	a.figures("codex-other-5h:3")
	time.Sleep(5 * a.cfg.limits.askGap)
	if got := a.lines(limitReads); got != nil {
		t.Errorf("the figures were asked for: %v", got)
	}
	a.r.script(script{})
	mustClose(t, a.d, a.s)
	if l := a.d.plans.figures("another", "none"); l.Available {
		t.Errorf("another account reads %+v", l)
	}
	if l := a.account().PlanLimits; !l.Available {
		t.Errorf("the notices' figures are gone: %+v", l)
	}
}

func quotas(t *testing.T, d *Driver) []fleet.QuotaBlock {
	t.Helper()
	list, err := d.List(t.Context(), fleet.Request{}, driver.ListFilter{})
	must(t, err)
	return list.Sources()[0].Quotas
}

func TestSend_RefusedByALimit(t *testing.T) {
	a := turnRig(t, func(c *Config, _ *fleet.SessionSpec) {
		must(t, os.WriteFile(c.Guard.Program, []byte(aBlockingGuard), 0o755))
	})
	b := a.another2(t)
	account := a.account().ID
	events, filtered := a.events(driver.SubscribeFilter{}), a.events(driver.SubscribeFilter{Sessions: []string{"none"}})
	a.figures("5h:1 weekly:2")
	a.sent("plan use 1; limit codex 5h=99 weekly=30; again 1; limit codex 5h=100 weekly=31; refused", fleet.OutcomeSubmitted)
	a.reads(fleet.StatusQuotaBlocked)

	refused := func(when string) {
		t.Helper()
		st := a.now()
		q := st.Quota
		if st.Status != fleet.StatusQuotaBlocked || q == nil || q.CutOffAt == nil || q.Lifted || q.Credential != account ||
			q.ResetsAt == nil || q.ResetsAt.Unix() != reset5h || q.State != "" {
			t.Errorf("%s: the refused session reads %+v %+v", when, st, q)
		}
		other := b.now()
		if other.Status != fleet.StatusIdle || other.Quota == nil || other.Quota.CutOffAt != nil || other.Quota.Credential != account {
			t.Errorf("%s: the other session reads %+v %+v", when, other, other.Quota)
		}
		if all := quotas(t, a.d); len(all) != 1 || all[0].Credential != account || all[0].CutOffAt != nil || all[0].ResetsAt == nil {
			t.Errorf("%s: the list's quotas are %+v", when, all)
		}
		if acc := a.account(); acc.State != fleet.AccountLimited || acc.ResetsAt == nil || acc.ResetsAt.Unix() != reset5h {
			t.Errorf("%s: the account reads %+v", when, acc)
		}
		if row := a.d.Credentials()[0]; row.State != fleet.CredentialUsable {
			t.Errorf("%s: the credential reads %+v", when, row)
		}
	}
	refused("after the refusal")
	if last := a.now().LastTurn; last == nil || last.Reason != "the account's usage limit is reached" {
		t.Errorf("its last turn reads %+v", last)
	}
	for name, got := range map[string]func(fleet.EventKind) []fleet.Event{"open": events, "filtered": filtered} {
		eventually(t, "the "+name+" stream hears of it", func() bool { return len(got(fleet.EventMachineQuota)) == 1 })
		p := got(fleet.EventMachineQuota)[0].Payload.(fleet.MachineQuotaPayload)
		if !p.Blocked || p.Credential != account || p.Quota == nil || len(p.Quotas) != 1 || p.Machine != "testbox" {
			t.Errorf("the %s stream hears %+v", name, p)
		}
	}
	eventually(t, "the other session's change is told", func() bool {
		return slices.ContainsFunc(events(fleet.EventSessionState), func(e fleet.Event) bool {
			p := e.Payload.(fleet.SessionStatePayload)
			return p.Ref.ID == b.s.ID && p.State.Quota != nil && p.State.Status == fleet.StatusIdle
		})
	})
	late := a.events(driver.SubscribeFilter{Sessions: []string{"none"}})
	eventually(t, "a stream that opens now hears of it", func() bool { return len(late(fleet.EventMachineQuota)) == 1 })

	// The guard blocks this one, and its turn completes without an answer.
	a.sent("FORBIDDEN words", fleet.OutcomeRefused)
	a.reads(fleet.StatusQuotaBlocked)
	refused("after a message the guard blocked")
	a.down()
	a.up()
	b.d = a.d
	a.reads(fleet.StatusQuotaBlocked)
	b.reads(fleet.StatusIdle)
	refused("after a restart")

	// The other session is served: the block has ended, and the refused one can go on.
	events = a.events(driver.SubscribeFilter{})
	b.sent("plan use 1; limit codex 5h=3 weekly=31", fleet.OutcomeSubmitted)
	b.reads(fleet.StatusIdle)
	eventually(t, "the block has ended", func() bool { return len(quotas(t, a.d)) == 0 })
	if st := a.now(); st.Status != fleet.StatusQuotaBlocked || st.Quota == nil || !st.Quota.Lifted || st.Quota.CutOffAt == nil || st.Quota.ResetsAt != nil {
		t.Errorf("once another is served it reads %+v %+v", st, st.Quota)
	}
	if st := b.now(); st.Quota != nil {
		t.Errorf("the one that was served reads %+v", st.Quota)
	}
	eventually(t, "the end is told", func() bool {
		all := events(fleet.EventMachineQuota)
		if len(all) == 0 {
			return false
		}
		p := all[len(all)-1].Payload.(fleet.MachineQuotaPayload)
		return !p.Blocked && p.Quota == nil && p.Quotas != nil && len(p.Quotas) == 0
	})
	if got := a.account(); got.State != fleet.AccountOK {
		t.Errorf("the account reads %+v", got)
	}
	a.sent("plan use 2", fleet.OutcomeSubmitted)
	a.reads(fleet.StatusIdle)
	if st := a.now(); st.Quota != nil || st.LastTurn != nil {
		t.Errorf("after an answer it reads %+v %+v", st, st.Quota)
	}
	a.down()
	a.up()
	a.reads(fleet.StatusIdle)
	if len(quotas(t, a.d)) != 0 || a.now().Quota != nil {
		t.Error("after a restart the block is back")
	}
	// The next server's journal holds the old refusal still.
	server := a.server()
	a.killServer()
	a.runs(server)
	if len(quotas(t, a.d)) != 0 || a.now().Quota != nil {
		t.Errorf("with the next server the block is back: %+v", a.now())
	}
}

// Another limit than the plan's holds up only the session on it.
func TestSend_RefusedByAnotherLimit(t *testing.T) {
	a := turnRig(t)
	b := a.another2(t)
	a.figures("5h:1 weekly:2")
	a.sent("plan use 1; again 1; limit codex_other 5h=100; refused", fleet.OutcomeSubmitted)
	a.reads(fleet.StatusQuotaBlocked)
	if q := a.now().Quota; q == nil || q.Lifted || q.CutOffAt == nil || q.ResetsAt == nil {
		t.Errorf("the refused session has %+v", q)
	}
	if st := b.now(); st.Quota != nil || len(quotas(t, a.d)) != 0 || a.account().State != fleet.AccountOK {
		t.Errorf("the account is held up too: %+v", st)
	}
}

// Once the reset time is past the block is due, which is told and does not end it.
func TestSession_AResetTimePasses(t *testing.T) {
	a := turnRig(t, func(c *Config, _ *fleet.SessionSpec) { c.limits.resetGrace = 0 })
	events := a.events(driver.SubscribeFilter{})
	account, now := a.account().ID, time.Now()
	resets := now.Add(300 * time.Millisecond)
	if !a.d.plans.take(account, learned{at: now, refused: &limitRefusal{At: now, ResetsAt: &resets}}) {
		t.Fatal("it is no block")
	}
	a.d.quotaChanged(account, nil)
	eventually(t, "both are told", func() bool { return len(events(fleet.EventMachineQuota)) == 2 })
	all := events(fleet.EventMachineQuota)
	for i, want := range []fleet.QuotaBlockState{"", fleet.QuotaResetDue} {
		p := all[i].Payload.(fleet.MachineQuotaPayload)
		if !p.Blocked || p.Quota == nil || p.Quota.State != want {
			t.Errorf("event %d says %+v", i, p.Quota)
		}
	}
	raw, err := json.Marshal(quotas(t, a.d))
	if must(t, err); !strings.Contains(string(raw), "reset_due") {
		t.Errorf("the list says %s", raw)
	}

	// Two changes that are told late, and in either order, are told as what is so.
	a.d.plans.take(account, learned{at: now.Add(time.Second), served: true})
	a.d.quotaChanged(account, nil)
	a.d.plans.take(account, learned{at: now, refused: &limitRefusal{At: now.Add(2 * time.Second)}})
	a.d.plans.take(account, learned{at: now.Add(3 * time.Second), served: true})
	a.d.quotaChanged(account, nil)
	a.d.quotaChanged(account, nil)
	eventually(t, "the end is told", func() bool { return len(events(fleet.EventMachineQuota)) >= 3 })
	time.Sleep(50 * time.Millisecond) // for one too many
	all = events(fleet.EventMachineQuota)
	if last := all[len(all)-1].Payload.(fleet.MachineQuotaPayload); len(all) != 3 || last.Blocked || len(last.Quotas) != 0 {
		t.Errorf("after the end there are %d events, the last %+v", len(all), last)
	}
}
