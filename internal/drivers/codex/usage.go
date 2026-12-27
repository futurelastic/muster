package codex

import (
	"encoding/json"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/keeper"
	"github.com/futurelastic/muster/internal/logtext"
)

// What a session spent, and the refusal of its last request by a usage limit (ADR 901 § 9).
// All of it is read by the view, from the same frames as everything else.
//
// Codex counts per thread and gives a running total. A sub-agent is a thread of its own,
// and in one history mode it starts with a copy of its parent's count. So the totals of
// the threads are not added up: the sum grows by what each total grew by.

// tokens are Codex's counts of one thread. Input holds the cached and the written ones too.
type tokens struct {
	Input   int64 `json:"input,omitempty"`
	Cached  int64 `json:"cached,omitempty"`
	Written int64 `json:"written,omitempty"`
	Output  int64 `json:"output,omitempty"`
}

func (t tokens) plus(o tokens) tokens {
	return tokens{t.Input + o.Input, t.Cached + o.Cached, t.Written + o.Written, t.Output + o.Output}
}

// since is what t grew by from o, figure by figure. One that is lower has begun again.
func (t tokens) since(o tokens) tokens {
	return tokens{max(0, t.Input-o.Input), max(0, t.Cached-o.Cached), max(0, t.Written-o.Written), max(0, t.Output-o.Output)}
}

func (t tokens) figures() fleet.UsageFigures {
	return fleet.Sums(max(0, t.Input-t.Cached-t.Written), t.Output, t.Cached, t.Written)
}

// ledger is what the session spent. It goes on over a new keeper run, which reads the
// journal from its beginning again, and also when the oldest part of that is gone.
type ledger struct {
	// Threads are the newest totals, by thread.
	Threads map[string]tokens `json:"threads,omitempty"`
	Sum     tokens            `json:"sum,omitzero"`
	// AsOf is when the newest count came that made the sum grow, zero while none has.
	AsOf time.Time `json:"asOf,omitzero"`
	// AtTurn is the sum when a turn last ended, and Turn what the last turn that spent
	// anything added to it.
	AtTurn tokens     `json:"atTurn,omitzero"`
	Turn   *turnSpent `json:"turn,omitempty"`
	// Context is of the newest request of the session's own thread.
	Context *fleet.ContextSize `json:"context,omitempty"`

	// Seq and At are of the newest frame that was looked at for all this.
	Seq uint64    `json:"seq,omitempty"`
	At  time.Time `json:"at,omitzero"`
}

type turnSpent struct {
	Spent tokens    `json:"spent"`
	At    time.Time `json:"at"`
}

// counts reports whether the frame is a new one, and notes it. After a power cut the
// numbers of a lost tail are used again (ADR 890 § 7), for frames that came later: so an
// old frame is one whose number and whose time are both known.
func (l *ledger) counts(seq uint64, at time.Time) bool {
	if seq <= l.Seq && !at.After(l.At) {
		return false
	}
	l.Seq = max(l.Seq, seq)
	if at.After(l.At) {
		l.At = at
	}
	return true
}

func (l *ledger) clone() *ledger {
	if l == nil {
		return nil
	}
	c := *l
	c.Threads = maps.Clone(l.Threads)
	return &c
}

// limitRefusal is a request of the session that a usage limit refused, with none served since.
type limitRefusal struct {
	At time.Time `json:"at"`
	// ResetsAt is when the limit that refused it lifts, nil when that was not said.
	ResetsAt *time.Time `json:"resetsAt,omitempty"`
	// Limit is set when another limit than the plan's own refused it, which holds up only
	// what runs on that one. Else it is the account's.
	Limit string `json:"limit,omitempty"`
}

// learned is what one frame said that is not the session's alone, but its account's.
type learned struct {
	at time.Time
	// said is a notice of one limit, and all is every limit the account has.
	said *limitNotice
	all  []limitNotice
	// served: a request was answered. refused: the account refuses.
	served  bool
	refused *limitRefusal
	// ask: the account's figures are not known well enough and should be asked for.
	ask bool
	// marks are the entries of the record the frame has (record.go).
	marks []mark
}

func (l learned) nothing() bool {
	return l.said == nil && l.all == nil && !l.served && l.refused == nil
}

// pairing says of the newest count what the limits notice after it needs to know. Codex
// sends the two together, the count first.
type pairing int

const (
	noCount    pairing = iota // none came: the thread has had no request yet
	countStood                // it said what it had said before
	countGrew                 // a request was served
	countFull                 // the context is full, and the stored limits are sent again
)

// money are the notices the ledger reads, of any thread.
func (v *view) money(method string, params json.RawMessage, at time.Time) {
	if !v.fresh {
		return
	}
	switch method {
	case "thread/tokenUsage/updated":
		v.counted(params, at)
	case "account/rateLimits/updated":
		var p struct {
			Limits wireLimit `json:"rateLimits"`
		}
		if json.Unmarshal(params, &p) == nil {
			v.limitSaid(p.Limits.notice(""))
		}
	}
}

// counted takes a thread's count.
func (v *view) counted(params json.RawMessage, at time.Time) {
	type count struct {
		Total   int64 `json:"totalTokens"`
		Input   int64 `json:"inputTokens"`
		Cached  int64 `json:"cachedInputTokens"`
		Written int64 `json:"cacheWriteInputTokens"`
		Output  int64 `json:"outputTokens"`
	}
	var p struct {
		ThreadID string `json:"threadId"`
		Usage    *struct {
			Total  count  `json:"total"`
			Last   count  `json:"last"`
			Window *int64 `json:"modelContextWindow"`
		} `json:"tokenUsage"`
	}
	if json.Unmarshal(params, &p) != nil || p.ThreadID == "" || p.Usage == nil {
		return
	}
	of := func(c count) tokens { return tokens{c.Input, c.Cached, c.Written, c.Output}.since(tokens{}) }
	l, total, last := v.Spent, of(p.Usage.Total), of(p.Usage.Last)
	own := p.ThreadID == v.Thread
	was, known := l.Threads[p.ThreadID]
	grew := total.since(was)
	if !own && !known {
		grew = last // the rest can be its parent's, which is counted
	}
	if l.Threads == nil {
		l.Threads = map[string]tokens{}
	}
	l.Threads[p.ThreadID] = total
	switch {
	case grew != tokens{}:
		v.pair = countGrew
		l.Sum, l.AsOf = l.Sum.plus(grew), at
		if own || known {
			// The first count of another thread can repeat one that no request was served for.
			v.Refused, v.learnt.served = nil, true
		}
	case total == tokens{} && p.Usage.Total.Total > 0:
		v.pair = countFull
	default:
		v.pair = countStood
	}
	// Without an input it is an estimate after a compaction, and no request.
	if own && last.Input > 0 && (grew != tokens{} || l.Context == nil) {
		l.Context = &fleet.ContextSize{Tokens: last.Input, Window: p.Usage.Window, Model: v.Model, At: at.UTC()}
	}
}

// limitSaid takes the notice of one limit.
func (v *view) limitSaid(n limitNotice) {
	v.notice, v.noticeOwn, v.pair = &n, v.pair == noCount || v.pair == countStood, noCount
	if len(n.Windows) == 0 {
		return
	}
	v.planSaid = v.planSaid || n.Limit == planLimit
	// The same as before can be the stored one, sent again: it says nothing of now.
	if was, ok := v.Said[n.Limit]; ok && slices.Equal(was.Windows, n.Windows) {
		return
	}
	if v.Said == nil {
		v.Said = map[string]limitNotice{}
	}
	v.Said[n.Limit] = n
	v.learnt.said = &n
}

// limitsRead takes the answer to a question for every limit.
func (v *view) limitsRead(result json.RawMessage) {
	var a struct {
		One *wireLimit           `json:"rateLimits"`
		All map[string]wireLimit `json:"rateLimitsByLimitId"`
	}
	if !v.fresh || len(result) == 0 || json.Unmarshal(result, &a) != nil || a.One == nil {
		return // the answer to something else
	}
	for id, w := range a.All {
		v.learnt.all = append(v.learnt.all, w.notice(id))
	}
	if len(a.All) == 0 {
		v.learnt.all = []limitNotice{a.One.notice("")}
	}
	slices.SortFunc(v.learnt.all, func(a, b limitNotice) int { return strings.Compare(a.Limit, b.Limit) })
}

// spentTurn is called when a turn of any thread ends, with why it failed.
func (v *view) spentTurn(own bool, cause string, at time.Time) {
	if !v.fresh {
		return
	}
	if cause == causeUsageLimit {
		r, bare := v.whoRefused(at)
		v.learnt.ask = bare
		if own {
			v.Refused = &r
		}
		if r.Limit == "" {
			v.learnt.refused = &r
		}
		v.notice = nil // it is this refusal's, and no other's
	}
	if !own {
		return
	}
	l := v.Spent
	if spent := l.Sum.since(l.AtTurn); spent != (tokens{}) {
		l.Turn, l.AtTurn = &turnSpent{Spent: spent, At: at}, l.Sum
	}
	v.learnt.ask = v.learnt.ask || !v.planSaid
	v.beginTurn()
}

// beginTurn forgets what is of one turn only.
func (v *view) beginTurn() { v.notice, v.planSaid, v.pair = nil, false, noCount }

// whoRefused judges a turn that a usage limit ended. The server has one word for three
// errors, and only one of them comes with a notice of its own, for the limit that refused.
// bare says that there was none: then the account refuses, and until when is not known.
func (v *view) whoRefused(at time.Time) (r limitRefusal, bare bool) {
	r.At = at.UTC()
	if v.notice == nil || !v.noticeOwn {
		return r, true
	}
	full := false
	for _, w := range v.notice.Windows {
		if w.Used < 100 {
			continue
		}
		full = true
		if w.ResetsAt == 0 {
			r.ResetsAt = nil
			break
		}
		// Before the latest of them the limit still refuses.
		if t := time.Unix(w.ResetsAt, 0).UTC(); r.ResetsAt == nil || t.After(*r.ResetsAt) {
			r.ResetsAt = &t
		}
	}
	if full && v.notice.Limit != planLimit {
		r.Limit = v.notice.Limit
	}
	return r, false
}

// usage is what the session spent, nil while nothing is known.
func (v *view) usage() *fleet.Usage {
	l := v.Spent
	if l == nil || l.AsOf.IsZero() {
		return nil
	}
	var last *fleet.TurnUsage
	if l.Turn != nil {
		last = fleet.NewTurnUsage(l.Turn.Spent.figures(), l.Turn.At.UTC())
	}
	u := fleet.NewUsage(l.Sum.figures(), fleet.ConfidenceObserved, l.AsOf.UTC(), last)
	u.Credential, u.Context = fleet.CredentialSubscription, l.Context
	return u
}

// lastUsage is usage for the record of a closed session.
func (v *view) lastUsage() *fleet.ClosedUsage {
	u := v.usage()
	if u == nil {
		return nil
	}
	c := fleet.NewClosedUsage(u.Figures(), u.Source, u.AsOf)
	c.Credential, c.Provider = u.Credential, provider
	if u.Context != nil {
		c.Model = u.Context.Model
	}
	return c
}

// ---- after the session ----------------------------------------------------------

// maxFinals bounds the figures nobody has fetched yet, as on the opencode runtime. The
// oldest goes first.
const maxFinals = 256

func (d *Driver) keepFinal(id string, u *fleet.ClosedUsage) {
	if u == nil { // no figure is not zero
		return
	}
	d.finalMu.Lock()
	defer d.finalMu.Unlock()
	d.finals = append(d.finals, driver.CapturedUsage{ID: id, Usage: *u})
	if over := len(d.finals) - maxFinals; over > 0 {
		d.finals = slices.Clone(d.finals[over:])
	}
}

// DrainFinalUsage implements driver.FinalUsageReporter.
func (d *Driver) DrainFinalUsage() []driver.CapturedUsage {
	d.finalMu.Lock()
	defer d.finalMu.Unlock()
	out := d.finals
	d.finals = nil
	return out
}

// readRest has the view take what the journal in the session's folder holds that it has not
// seen. The journal goes with the folder, so this is the last that is read of it. It speaks
// to no keeper. The caller holds no session's lock.
func (d *Driver) readRest(v *view, key, run, account string) {
	dir := filepath.Join(d.sessionDir(key), keeperName)
	kept, err := keeper.OpenJournal(dir)
	if err != nil {
		d.logf("codex: the end of a closed session's journal could not be read, so its usage can be short: %s", logtext.Text(bareCause(err), logMax))
		return
	}
	if run != "" {
		v.startRun(run)
	}
	if kept.Through > v.Seq {
		v.apply(keeper.Frame{K: frameDrop, Through: kept.Through}, nil)
	}
	changed := false
	for _, r := range kept.Records {
		changed = d.plans.take(account, v.apply(r.Head, r.Body)) || changed
	}
	d.plans.save()
	if changed {
		d.quotaChanged(account, nil)
	}
}
