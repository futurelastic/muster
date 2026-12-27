package codex

import (
	"cmp"
	"context"
	"encoding/json"
	"maps"
	"slices"
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/grant"
	"github.com/futurelastic/muster/internal/logtext"
	"github.com/futurelastic/muster/internal/state"
)

// What an account has used of its plan, and whether it refuses work now (ADR 901 § 9).
// Every session of the account tells something of it, each at its own time and each
// again when its journal is read again. So everything here has the time of the frame it
// came in, and the newest time wins.

const (
	// planLimit is Codex's id of the plan's own limit. Others are of one model.
	planLimit = "codex"
	// causeUsageLimit is the server's word for a turn that a usage limit ended.
	causeUsageLimit = "usageLimitExceeded"

	plansName    = "limits" // limits.json
	plansVersion = 1
)

// wireLimit is one limit as the server says it.
type wireLimit struct {
	ID        *string     `json:"limitId"`
	Name      *string     `json:"limitName"`
	Primary   *wireWindow `json:"primary"`
	Secondary *wireWindow `json:"secondary"`
}

type wireWindow struct {
	Used     *float64 `json:"usedPercent"`
	Minutes  *int64   `json:"windowDurationMins"`
	ResetsAt *int64   `json:"resetsAt"`
}

// limitNotice is what was said of one limit. One that names none is the plan's own.
type limitNotice struct {
	Limit   string        `json:"limit"`
	Name    string        `json:"name,omitempty"`
	Windows []limitWindow `json:"windows,omitempty"`
}

// limitWindow is one window of a limit. Minutes and ResetsAt, a Unix time, are 0 when they
// were not said.
type limitWindow struct {
	Minutes  int64   `json:"minutes,omitempty"`
	Used     float64 `json:"used"`
	ResetsAt int64   `json:"resetsAt,omitempty"`
}

// notice is the limit, called id unless it has a name of its own.
func (w wireLimit) notice(id string) limitNotice {
	n := limitNotice{Limit: id}
	if w.ID != nil && *w.ID != "" {
		n.Limit = *w.ID
	}
	n.Limit = clip(cmp.Or(n.Limit, planLimit), 80)
	if w.Name != nil {
		n.Name = clip(*w.Name, 80)
	}
	for _, x := range []*wireWindow{w.Primary, w.Secondary} {
		if x == nil || x.Used == nil {
			continue
		}
		one := limitWindow{Used: *x.Used}
		if x.Minutes != nil {
			one.Minutes = max(0, *x.Minutes)
		}
		if x.ResetsAt != nil {
			one.ResetsAt = max(0, *x.ResetsAt)
		}
		n.Windows = append(n.Windows, one)
	}
	return n
}

// planRecord is what is known of one account.
type planRecord struct {
	Limits map[string]*limitRecord `json:"limits,omitempty"`
	// Block is there while the account refuses work.
	Block *planBlock `json:"block,omitempty"`
	// Served is when the newest request was answered: a refusal before it is history.
	Served time.Time `json:"served,omitzero"`
}

type limitRecord struct {
	Name string `json:"name,omitempty"`
	// Windows are by their length in minutes: a notice can leave one out.
	Windows map[int64]windowRecord `json:"windows"`
}

type windowRecord struct {
	Used     float64   `json:"used"`
	ResetsAt int64     `json:"resetsAt,omitempty"`
	At       time.Time `json:"at"`
}

// planBlock runs from the first refusal nobody was served after to the newest.
type planBlock struct {
	Since    time.Time  `json:"since"`
	Newest   time.Time  `json:"newest"`
	ResetsAt *time.Time `json:"resetsAt,omitempty"`
}

type plansDoc struct {
	Version  int                    `json:"version"`
	Accounts map[string]*planRecord `json:"accounts"`
}

// plans keeps all accounts' figures, by the account's opaque id. A caller can have a
// session's lock; plans never takes one.
type plans struct {
	store *state.Store
	logf  func(string, ...any)
	now   func() time.Time
	grace time.Duration

	saving sync.Mutex // the file is written by one at a time
	mu     sync.Mutex
	doc    plansDoc
	dirty  bool
}

// openPlans reads what an earlier run of the service kept. What cannot be read is no
// figure yet, and stops nothing.
func openPlans(store *state.Store, logf func(string, ...any), now func() time.Time, grace time.Duration) *plans {
	p := &plans{store: store, logf: logf, now: now, grace: grace}
	_, err := store.Load(plansName, &p.doc)
	if err != nil || p.doc.Version != plansVersion {
		if err != nil || p.doc.Version != 0 {
			logf("codex: the plan figures of an earlier run cannot be read, and are asked for again")
		}
		p.doc = plansDoc{}
	}
	p.doc.Version = plansVersion
	if p.doc.Accounts == nil {
		p.doc.Accounts = map[string]*planRecord{}
	}
	maps.DeleteFunc(p.doc.Accounts, func(_ string, a *planRecord) bool { return a == nil })
	return p
}

// take takes what a session's frame said, and reports whether the account's block is
// another one now.
func (p *plans) take(account string, l learned) (changed bool) {
	if account == "" || l.nothing() {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	a := p.doc.Accounts[account]
	if a == nil {
		a = &planRecord{}
		p.doc.Accounts[account] = a
	}
	p.dirty = true
	if l.said != nil {
		a.said(*l.said, l.at)
	}
	if l.all != nil {
		// All there are: what is not among them, and was not said since, is no more.
		for id, was := range a.Limits {
			maps.DeleteFunc(was.Windows, func(_ int64, w windowRecord) bool { return !w.At.After(l.at) })
			if len(was.Windows) == 0 {
				delete(a.Limits, id)
			}
		}
		for _, n := range l.all {
			a.said(n, l.at)
		}
	}
	if l.served && l.at.After(a.Served) {
		a.Served = l.at
		switch b := a.Block; {
		case b == nil:
		case !b.Newest.After(l.at):
			a.Block, changed = nil, true
		case !b.Since.After(l.at):
			a.Block, changed = &planBlock{Since: b.Newest, Newest: b.Newest, ResetsAt: b.ResetsAt}, true
		}
	}
	if r := l.refused; r != nil && r.At.After(a.Served) {
		switch b := a.Block; {
		case b == nil:
			a.Block, changed = &planBlock{Since: r.At, Newest: r.At, ResetsAt: r.ResetsAt}, true
		case r.At.After(b.Newest):
			a.Block, changed = &planBlock{Since: b.Since, Newest: r.At, ResetsAt: r.ResetsAt}, true
		case r.At.Before(b.Since):
			a.Block, changed = &planBlock{Since: r.At, Newest: b.Newest, ResetsAt: b.ResetsAt}, true
		}
	}
	return changed
}

func (a *planRecord) said(n limitNotice, at time.Time) {
	for _, w := range n.Windows {
		if w.Minutes == 0 {
			continue // it has no name to show it by
		}
		if a.Limits == nil {
			a.Limits = map[string]*limitRecord{}
		}
		l := a.Limits[n.Limit]
		if l == nil {
			l = &limitRecord{Windows: map[int64]windowRecord{}}
			a.Limits[n.Limit] = l
		}
		if l.Windows == nil {
			l.Windows = map[int64]windowRecord{}
		}
		if was, ok := l.Windows[w.Minutes]; !ok || at.After(was.At) {
			l.Name, l.Windows[w.Minutes] = n.Name, windowRecord{Used: w.Used, ResetsAt: w.ResetsAt, At: at.UTC()}
		}
	}
}

// save writes the figures down. It comes before a view is saved: what the view has read
// is not read again.
func (p *plans) save() {
	p.saving.Lock()
	defer p.saving.Unlock()
	p.mu.Lock()
	raw, err := json.Marshal(p.doc)
	dirty := p.dirty
	p.dirty = false
	p.mu.Unlock()
	if !dirty {
		return
	}
	if err == nil {
		err = p.store.Save(plansName, json.RawMessage(raw))
	}
	if err != nil {
		p.mu.Lock()
		p.dirty = true
		p.mu.Unlock()
		p.logf("codex: the plan figures could not be written down: %s", logtext.Text(bareCause(err), logMax))
	}
}

// block is the account's, nil for none.
func (p *plans) block(account string) *fleet.QuotaBlock {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.blockLocked(account)
}

func (p *plans) blockLocked(account string) *fleet.QuotaBlock {
	a := p.doc.Accounts[account]
	if a == nil || a.Block == nil {
		return nil
	}
	return p.quota(account, a.Block.Since, a.Block.ResetsAt)
}

// quota is a block in the contract's words. That its reset time has passed does not end it.
func (p *plans) quota(account string, since time.Time, resetsAt *time.Time) *fleet.QuotaBlock {
	q := &fleet.QuotaBlock{Credential: account, Since: since.UTC()}
	if resetsAt != nil {
		at := resetsAt.UTC()
		q.ResetsAt = &at
		if !p.now().Before(at.Add(p.grace)) {
			q.State = fleet.QuotaResetDue
		}
	}
	return q
}

// blocks are all there are, by account.
func (p *plans) blocks() []fleet.QuotaBlock {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []fleet.QuotaBlock
	for _, account := range slices.Sorted(maps.Keys(p.doc.Accounts)) {
		if q := p.blockLocked(account); q != nil {
			out = append(out, *q)
		}
	}
	return out
}

// figures is what an account view shows of the plan. A window whose reset has passed says
// nothing any more, and one without a reset cannot be shown. The time is of the newest
// figure among them, as on the other runtimes. none is said when there is none.
func (p *plans) figures(account, none string) *fleet.PlanLimits {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := &fleet.PlanLimits{Reason: none}
	a := p.doc.Accounts[account]
	if a == nil {
		return out
	}
	now := p.now()
	ids := slices.SortedFunc(maps.Keys(a.Limits), func(a, b string) int {
		if (a == planLimit) != (b == planLimit) {
			if a == planLimit {
				return -1
			}
			return 1
		}
		return cmp.Compare(a, b)
	})
	for _, id := range ids {
		l := a.Limits[id]
		if l == nil {
			continue
		}
		for _, minutes := range slices.Sorted(maps.Keys(l.Windows)) {
			w := l.Windows[minutes]
			resets := time.Unix(w.ResetsAt, 0).UTC()
			if w.ResetsAt == 0 || !resets.After(now) {
				continue
			}
			name := grant.WindowName(minutes * 60)
			if id != planLimit {
				name = grant.Slug(cmp.Or(l.Name, id)) + "-" + name
			}
			out.Windows = append(out.Windows, fleet.PlanWindow{Window: name, UsedPercent: w.Used, ResetsAt: resets})
			if out.FetchedAt == nil || w.At.After(*out.FetchedAt) {
				at := w.At
				out.FetchedAt = &at
			}
		}
	}
	if len(out.Windows) > 0 {
		out.Available, out.Reason = true, ""
	}
	return out
}

// ---- telling --------------------------------------------------------------------

// quotaChanged tells of an account's block that began, changed or ended: the sessions on
// it, but for the one that has said so already, and then the machine. The caller holds no
// session's lock.
func (d *Driver) quotaChanged(account string, but *session) {
	d.mu.Lock()
	var all []*session
	for _, s := range d.sessions {
		if s != but {
			all = append(all, s)
		}
	}
	d.mu.Unlock()
	for _, s := range all {
		s.mu.Lock()
		if s.account == account && !s.gone && (s.told || s.down) {
			d.announceNow(s)
		}
		s.mu.Unlock()
	}

	// What is so now is said, and not what the caller saw: two of them can come here in
	// another order than their frames, and the last event must be the last word.
	d.quotaMu.Lock()
	defer d.quotaMu.Unlock()
	now, was := d.plans.block(account), d.quotaSaid[account]
	if t := d.quotaDue[account]; t != nil {
		t.Stop()
		delete(d.quotaDue, account)
	}
	if now != nil && now.ResetsAt != nil && now.State == "" {
		d.quotaDue[account] = time.AfterFunc(now.ResetsAt.Add(d.limits.resetGrace).Sub(d.now()), func() {
			if d.ctx.Err() == nil {
				d.quotaChanged(account, nil)
			}
		})
	}
	if sameBlock(now, was) {
		return
	}
	d.quotaSaid[account] = now
	d.watchers.PublishAll(d.quotaEvent(account, now))
}

func sameBlock(a, b *fleet.QuotaBlock) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Since.Equal(b.Since) && a.State == b.State && (a.ResetsAt == nil) == (b.ResetsAt == nil) &&
		(a.ResetsAt == nil || a.ResetsAt.Equal(*b.ResetsAt))
}

// quotaEvent holds every block there is. The caller has quotaMu until it is published.
func (d *Driver) quotaEvent(account string, now *fleet.QuotaBlock) fleet.Event {
	all := d.plans.blocks()
	if all == nil {
		all = []fleet.QuotaBlock{}
	}
	return fleet.Event{Machine: d.machine, Kind: fleet.EventMachineQuota,
		Payload: fleet.MachineQuotaPayload{Machine: d.machine, Credential: account, Blocked: now != nil, Quota: now, Quotas: all}}
}

// QuotaBlocks implements driver.QuotaReporter.
func (d *Driver) QuotaBlocks() []fleet.QuotaBlock { return d.plans.blocks() }

// withQuota adds to a session's state that a usage limit refused it, or that its account
// refuses work. The caller has the session's lock.
func (d *Driver) withQuota(s *session, st fleet.SessionState) fleet.SessionState {
	if st.Status == fleet.StatusDead {
		return st
	}
	block, mine := d.plans.block(s.account), s.view.Refused
	if mine == nil || st.Status == fleet.StatusWorking {
		if st.Quota = block; block != nil {
			st.Evidence += "; the account it runs on is at a usage limit"
		}
		return st
	}
	at := mine.At
	switch {
	case block != nil:
	case mine.Limit != "": // of this session alone
		block = d.plans.quota(s.account, mine.At, mine.ResetsAt)
	default:
		block = &fleet.QuotaBlock{Credential: s.account, Since: mine.At, Lifted: true}
	}
	block.CutOffAt = &at
	st.Quota = block
	if st.Status == fleet.StatusIdle {
		st.Status = fleet.StatusQuotaBlocked
		st.Evidence = "a usage limit refused the session's last request, and none was answered since"
		if block.Lifted {
			st.Evidence += "; its account is served again, so a message goes on with it"
		}
		st.Evidence += s.view.mayHaveLost()
	}
	return st
}

// ---- asking ---------------------------------------------------------------------

// asking is one account's question for its figures.
type asking struct {
	wanted, running bool
	last            time.Time
}

// wantLimits has a session of the account ask for the figures of all its limits: now, or
// when the last question is old enough. It waits for nothing.
func (d *Driver) wantLimits(account string) {
	if account == "" {
		return
	}
	d.askMu.Lock()
	defer d.askMu.Unlock()
	a := d.askings[account]
	if a == nil {
		a = &asking{}
		d.askings[account] = a
	}
	if a.wanted = true; a.running || !d.enter() {
		return
	}
	a.running = true
	go func() {
		defer d.wg.Done()
		for d.askWhenDue(account, a) {
		}
	}()
}

func (d *Driver) askWhenDue(account string, a *asking) (more bool) {
	d.askMu.Lock()
	if a.running = a.wanted && d.ctx.Err() == nil; !a.running {
		d.askMu.Unlock()
		return false
	}
	wait := time.Until(a.last.Add(d.limits.askGap))
	d.askMu.Unlock()
	if wait > 0 {
		select {
		case <-time.After(wait):
		case <-d.ctx.Done():
			return true
		}
	}
	d.askMu.Lock()
	a.wanted = false
	d.askMu.Unlock()
	began := time.Now()
	if d.askLimits(account) {
		d.askMu.Lock()
		a.last = began
		d.askMu.Unlock()
	}
	return true
}

// askLimits asks once, on any session of the account that can be asked. It answers false
// when there was none. What the server says comes to the account through that session's
// view, like everything else.
func (d *Driver) askLimits(account string) (asked bool) {
	s, l, seat := d.askable(account)
	if s == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(d.ctx, d.limits.answer)
	defer cancel()
	failed := func() bool {
		if d.ctx.Err() == nil && !l.over() {
			d.logf("codex: a session's server did not say how much of the plan is used; the figures stay as they are")
		}
		return true
	}
	doc := d.seats.view()
	row := doc.seat(seat)
	if row != nil && row.ProviderID == "" {
		// The answer to the question names the account by the provider's id, which is known
		// before it is asked, so that the journal does not get it.
		a, named, _, err := l.readAccount(ctx)
		if err != nil || !named || !isAccount(&doc, account, a.Email) {
			return failed()
		}
		d.learnProvider(l, seat, a.ProviderID)
		doc = d.seats.view()
		row = doc.seat(seat)
	}
	if row == nil || row.ProviderID == "" {
		return true // the account's row says so (noFigures)
	}
	if err := l.callAs(ctx, "account/rateLimits/read", map[string]any{"excludeResetCreditDetails": true}, nil,
		providerMasks(row.ProviderID), nil); err != nil {
		return failed()
	}
	return true
}

// askable is a session of the account whose server can be asked now.
func (d *Driver) askable(account string) (*session, *link, string) {
	d.mu.Lock()
	all := slices.Collect(maps.Values(d.sessions))
	d.mu.Unlock()
	for _, s := range all {
		s.mu.Lock()
		l, seat := s.link, s.rec.Seat
		can := s.account == account && l != nil && s.live && !s.gone && !s.proving && !s.lost && !s.view.Exited
		s.mu.Unlock()
		if can {
			return s, l, seat
		}
	}
	return nil, nil, ""
}

// learnProvider keeps the provider's id of the seat's account, so that no journal holds it:
// the keeper masks it from the next line on, and later servers of the seat from their
// start. An id that is masked is known.
func (d *Driver) learnProvider(l *link, seat, id string) {
	if id == "" || id == masked(providerMask) {
		return
	}
	l.hide(providerMasks(id))
	if err := d.seats.knowProvider(seat, id); err != nil {
		d.logf("codex: the provider's id of a signed-in home could not be written down: %s", logtext.Text(bareCause(err), logMax))
	}
}
