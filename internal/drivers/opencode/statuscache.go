package opencode

import (
	"context"
	"fmt"
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
)

// What an idle server costs (muster #419).
//
// An opencode server that nobody talks to is cheap: measured on one machine, one
// with no client costs about 1 % of a core, and about 1.5–2 % with this driver's
// event stream attached and a finished turn behind it. What made seven idle
// sessions cost most of a core between them was traffic. Every listing the
// service makes — one per dashboard refresh, one per supervisor poll — asks every
// live server for GET /session/status, so the cost of one listing is one request
// per server, and a server paid roughly 2 % of a core for every request per second
// it was asked (the same endpoint at 2 and at 10 requests per second: about 5 %
// and 10 %). A steady 1.5 listings per second kept every idle server at several
// percent for as long as it ran.
//
// The status map is therefore read once per window and shared:
//
//   - A read that is fresh enough is served from memory.
//   - Callers that arrive while a read is in flight wait for that read instead of
//     starting their own, so N concurrent listings make one request per server.
//   - A read that failed is never kept: an error is reported to every caller that
//     was waiting on it and the next call asks again (§5.7: a failed read stays an
//     error, it is not turned into the last good answer).
//
// How long "fresh enough" is depends on whether anything would tell this driver
// the answer changed. With an event stream attached to the server (a subscription
// holds one; subscribe.go) every change of status, every permission ask and every
// message record arrives as an event, and the event drops what was read — so a
// change the runtime makes on its own is seen at once, and the window is only a
// ceiling that bounds the damage of a stream that went quiet while staying open
// (the risk subscribe.go accepts). With no stream attached nothing says anything
// changed, so the window is short.
//
// Writes this driver makes drop what was read too, and hold the cache closed for a
// moment (writeSettle): the runtime accepts a prompt before it reports the session
// working, and a read inside that gap would otherwise be kept for the whole window.
//
// What a reader can lose: a status read through this cache may be older than the
// window by the length of one request. A caller that needs a fresh answer about a
// change this driver did not cause and no stream announced waits at most the
// window for it — 2 s with no stream, 30 s with a silent one.
//
// A listing gives one server's read a budget shorter than the driver's deadline
// (#549). A server that misses it is marked, and later listings serve its last
// state at once while a read refreshes it behind them (#572): without that mark a
// server that is merely slow — a fresh runtime pins a core for a minute or two —
// would cost every listing the full budget for as long as it stayed slow. A
// listing waits only for a server it has no state for at all.
const (
	// statusTTLBus is the longest a status read is reused while an event stream is
	// attached to the server.
	statusTTLBus = 30 * time.Second
	// statusTTLBare is the longest it is reused with no stream attached.
	statusTTLBare = 2 * time.Second
	// writeSettle is how long after a write of this driver's own nothing is kept.
	writeSettle = 2 * time.Second
)

// statusTTLs are the two windows. Fields of the driver, not constants, so a test
// that flips the fake runtime's status without any write or event still reads
// what it flipped (withStatusTTL).
type statusTTLs struct {
	bus, bare time.Duration
}

// withStatusTTL sets the two windows. Unexported: a test seam, and the zero value
// turns the cache off while keeping its single flight.
func withStatusTTL(bus, bare time.Duration) Option {
	return func(d *Driver) { d.statusTTL = statusTTLs{bus: bus, bare: bare} }
}

// statusCache is what one server's reads are kept in. The zero value is ready.
// mu is a leaf lock: nothing that can block (a request, another lock) is done
// while it is held.
type statusCache struct {
	mu sync.Mutex
	// gen counts drops. A read stores its result only if the count is the one it
	// started under, so a read that raced a drop cannot put an old answer back.
	gen uint64
	// buses is how many event streams are attached to this server.
	buses int
	// holdUntil is when the last write's settling ends; nothing is stored before.
	holdUntil time.Time

	status readCell[statusMap]
	asks   readCell[[]wirePermissionAsk]
	// questions is GET /question, kept the same way (muster #812).
	questions readCell[[]wireQuestionAsk]
	idle      map[string]*idleMemo

	// recGen counts the moments a record read may have gone out of date: every
	// drop, and every bus event that says a record moved. record holds, per
	// session, the one empty answer a `since` read last got (muster #558).
	recGen uint64
	record map[string]*recordMemo

	// msgSlots are the message-list reads of this server that are running or
	// waiting to run, by path (engineflight.go, muster #562).
	msgSlots map[string]*msgSlot

	// lastStatus and lastAt are the most recent status read that succeeded,
	// kept even when the cache drops it or its window expires. A listing that
	// cannot get an answer may still report what it last knew (muster #549);
	// only a listing does this, and only when its budget ran out or an earlier
	// listing's did — an answered failure stays a failure (§5.7).
	lastStatus statusMap
	lastAt     time.Time

	// missedBudget is set when a listing's status read ran out its budget before
	// answering. While it is set and lastStatus holds a state, a listing serves
	// that state at once and starts a refresh behind it (muster #572), so one
	// slow server costs one listing its budget rather than every listing after
	// it. A read that concludes — succeeds, or answers with an error — clears the
	// mark; only a read that is still too slow keeps it.
	missedBudget bool
}

// readCell is one kept read of one server, with the read in flight for it.
type readCell[T any] struct {
	have   bool
	at     time.Time
	val    T
	flight *readFlight[T]
}

// readFlight is a read in progress. done is closed once val and err are set.
type readFlight[T any] struct {
	done chan struct{}
	val  T
	err  error
}

func (c *readCell[T]) reset() {
	var zero T
	c.have, c.val, c.flight = false, zero, nil
}

// keepLast records a status read that succeeded, whatever the cache's windows
// say. at is the driver's clock, not the wall clock. A success clears the
// missed-budget mark (muster #572): the server answered, so the next listing may
// wait on it again.
func (c *statusCache) keepLast(m statusMap, at time.Time) {
	c.mu.Lock()
	c.lastStatus, c.lastAt = m, at
	c.missedBudget = false
	c.mu.Unlock()
}

// last is the most recent status read that succeeded. ok is false until one has.
func (c *statusCache) last() (statusMap, time.Time, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastStatus, c.lastAt, c.lastStatus != nil
}

// noteMissedBudget marks this server as one that missed a listing's budget
// (muster #572).
func (c *statusCache) noteMissedBudget() {
	c.mu.Lock()
	c.missedBudget = true
	c.mu.Unlock()
}

// clearMissedBudget drops the mark because a read concluded: it answered, even
// if the answer was an error, so waiting again is cheap (§5.7).
func (c *statusCache) clearMissedBudget() {
	c.mu.Lock()
	c.missedBudget = false
	c.mu.Unlock()
}

// missedSnapshot is the last state to serve at once because an earlier listing's
// read missed its budget (muster #572). ok is false when there is no mark or no
// state to serve at all — a server the cache has never read still has to be
// waited for. If the cache has meanwhile become fresh again, the mark is cleared
// and ok is false, so the caller serves that answer as current.
func (c *statusCache) missedSnapshot(now time.Time, w statusTTLs) (statusMap, time.Time, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.missedBudget || c.lastStatus == nil {
		return nil, time.Time{}, false
	}
	if ttl := c.ttlLocked(w); c.status.have && ttl > 0 && now.Sub(c.status.at) < ttl {
		c.missedBudget = false
		return nil, time.Time{}, false
	}
	return c.lastStatus, c.lastAt, true
}

// idleMemo is what confirming one idle session read: the session's own record, the
// newest message's verdict, and the usage figures State attached. All of it is
// valid only for the generation it was read under.
type idleMemo struct {
	gen       uint64
	at        time.Time
	sess      wireSession
	lastTurn  *fleet.TurnEnd
	usage     *fleet.Usage
	haveUsage bool
}

// ttlLocked is the window in force now.
func (c *statusCache) ttlLocked(w statusTTLs) time.Duration {
	if c.buses > 0 {
		return w.bus
	}
	return w.bare
}

// drop forgets everything read from the server. A read in flight is let finish
// for the callers already waiting on it, but its result is not kept and a caller
// arriving afterwards starts a read of its own.
func (c *statusCache) drop() {
	c.gen++
	c.recGen++
	c.record = nil
	c.status.reset()
	c.asks.reset()
	c.questions.reset()
	c.idle = nil
}

// invalidate drops what was read because the runtime said something changed.
func (c *statusCache) invalidate() {
	c.mu.Lock()
	c.drop()
	c.mu.Unlock()
}

// invalidateAfterWrite drops what was read because this driver changed something,
// and keeps nothing for writeSettle: the runtime may not report the change yet.
func (c *statusCache) invalidateAfterWrite(now time.Time) {
	c.mu.Lock()
	c.drop()
	c.holdUntil = now.Add(writeSettle)
	c.mu.Unlock()
}

// attached and detached count event streams on the server. Either drops what was
// read: a read from before the stream attached may have missed changes the stream
// would have announced, and one from while it ran may have missed what happened
// as it ended; neither is entitled to the long window.
func (c *statusCache) attached() {
	c.mu.Lock()
	c.buses++
	c.drop()
	c.mu.Unlock()
}

func (c *statusCache) detached() {
	c.mu.Lock()
	if c.buses > 0 {
		c.buses--
	}
	c.drop()
	c.mu.Unlock()
}

// invalidateStatus is invalidate for the server of a driver's own write.
func (d *Driver) invalidateStatus(srv *server) {
	if srv != nil {
		srv.status.invalidateAfterWrite(d.now())
		// muster #421: every write of this driver's own is activity of the session.
		srv.touch(d.now())
	}
}

// busEventDrops reports whether a bus event of this type means a read of the
// server may be out of date. Unknown names drop nothing: the cost is a stale
// answer for at most the window, never a wrong one that stays.
func busEventDrops(typ string) bool {
	switch typ {
	case "session.status", "session.idle", "session.error", "session.deleted", "session.updated",
		"message.updated", "message.removed",
		"permission.asked", "permission.updated", "permission.replied",
		"question.asked", "question.replied", "question.rejected":
		return true
	}
	return false
}

// noAnswer is the error a caller gets when its own context ends while it waits for
// a shared read: the same one a request that never completed would have produced.
// It takes the context so a caller that hung up is told apart from a runtime that
// ran out of time (muster #673): only the latter is runtime-silent.
func (d *Driver) noAnswer(ctx context.Context, err error) error {
	return d.silent(ctx, fmt.Sprintf("no answer from the local opencode server: %v", err))
}

// readThrough serves one kept read of srv: from memory while it is fresh, from the
// read already in flight if there is one, from a new read otherwise. cell picks the
// slot; fetch makes the request.
//
// The read runs detached from the caller that starts it, under the driver's own
// deadline: if it ran under that caller's context, one caller giving up would fail
// every caller waiting on the same read. Each caller still honours its own context
// while it waits.
func readThrough[T any](ctx context.Context, d *Driver, srv *server, cell func(*statusCache) *readCell[T], fetch func(context.Context) (T, error)) (T, error) {
	v, err, _ := readThroughWait(ctx, d, srv, cell, fetch)
	return v, err
}

// readThroughWait is readThrough plus whether the caller's own context ended the
// wait before the shared read did. That is a "no answer yet", not a read that
// failed: the read is still in flight for whoever comes next.
func readThroughWait[T any](ctx context.Context, d *Driver, srv *server, cell func(*statusCache) *readCell[T], fetch func(context.Context) (T, error)) (T, error, bool) {
	c := &srv.status
	now := d.now()
	c.mu.Lock()
	cl := cell(c)
	if ttl := c.ttlLocked(d.statusTTL); cl.have && ttl > 0 && now.Sub(cl.at) < ttl {
		v := cl.val
		c.mu.Unlock()
		return v, nil, false
	}
	f := startReadLocked(ctx, d, c, cl, fetch)
	c.mu.Unlock()

	select {
	case <-f.done:
		return f.val, f.err, false
	case <-ctx.Done():
		var zero T
		return zero, d.noAnswer(ctx, ctx.Err()), true
	}
}

// startReadLocked starts a read of cl unless one is already in flight and returns
// that flight. c.mu must be held.
//
// The read runs detached from the caller that starts it, under the driver's own
// deadline: if it ran under that caller's context, one caller giving up would fail
// every caller waiting on the same read. A caller that does not want to wait for it
// can call this and return, which is the "revalidate" half of the stale-while-
// revalidate a listing does for a server that missed an earlier budget (#572).
func startReadLocked[T any](ctx context.Context, d *Driver, c *statusCache, cl *readCell[T], fetch func(context.Context) (T, error)) *readFlight[T] {
	if cl.flight != nil {
		return cl.flight
	}
	f := &readFlight[T]{done: make(chan struct{})}
	cl.flight = f
	g0 := c.gen
	go func() {
		v, err := fetchShared(ctx, d, fetch)
		at := d.now()
		c.mu.Lock()
		if err == nil && c.gen == g0 && !at.Before(c.holdUntil) {
			cl.have, cl.at, cl.val = true, at, v
		}
		if cl.flight == f {
			cl.flight = nil
		}
		f.val, f.err = v, err
		c.mu.Unlock()
		close(f.done)
	}()
	return f
}

// statusOf is GET /session/status for srv, shared (see the package notes above).
// The map is shared too: a caller reads it and never writes to it.
func (d *Driver) statusOf(ctx context.Context, srv *server) (statusMap, error) {
	m, err, _ := d.statusRead(ctx, srv)
	return m, err
}

// statusForListing is statusOf for one server of a listing (muster #549). When the
// listing's own budget ends before the shared read answers, it returns the last
// status read that succeeded and when it was read, so the listing can report what
// it knew instead of waiting out the driver's whole deadline for one busy server.
//
// A server that missed the budget on an earlier listing is served from that last
// state at once, with a refresh started behind it (muster #572): the budget then
// bounds one listing per slow server, not every listing while it stays slow. Only
// a server with no state at all is waited for.
//
// refreshing reports that the answer came from that earlier miss and a background
// read is running for it, which is different evidence from a read that just missed
// this listing's budget.
//
// parent is the request's context: if IT ended, the caller or the request deadline
// gave up, and the listing answers that as an error rather than inventing a stale
// success. A read the runtime answered with an error is returned as that error:
// only the listing's own budget running out falls back (§5.7).
func (d *Driver) statusForListing(ctx, parent context.Context, srv *server) (m statusMap, at time.Time, stale, refreshing bool, err error) {
	if last, readAt, ok := srv.status.missedSnapshot(d.now(), d.statusTTL); ok {
		d.startStatusRefresh(ctx, srv)
		return last, readAt, true, true, nil
	}
	m, err, waited := d.statusRead(ctx, srv)
	if !waited || parent.Err() != nil {
		return m, time.Time{}, false, false, err
	}
	// The listing's own budget ended before the shared read answered. Mark it so
	// the next listing takes the last state at once instead of spending another
	// budget on a server that is still slow.
	srv.status.noteMissedBudget()
	if last, readAt, ok := srv.status.last(); ok {
		return last, readAt, true, false, nil
	}
	return m, time.Time{}, false, false, err
}

// startStatusRefresh starts or joins the shared status read for srv without waiting
// for it (muster #572). It is the stale-while-revalidate step: a listing that has a
// last state to serve lets the refresh happen behind it.
func (d *Driver) startStatusRefresh(ctx context.Context, srv *server) {
	c := &srv.status
	c.mu.Lock()
	startReadLocked(ctx, d, c, &c.status, func(ctx context.Context) (statusMap, error) {
		return d.fetchStatus(ctx, srv)
	})
	c.mu.Unlock()
}

// fetchStatus is GET /session/status for srv. A success is kept beyond the cache's
// window and its drops (muster #549); either way it clears the missed-budget mark,
// because the server answered and the next listing can afford to wait again — an
// answered failure stays that listing's answer, not a stale success (§5.7). Only a
// read that ran out of time (ctx ended) keeps the mark.
func (d *Driver) fetchStatus(ctx context.Context, srv *server) (statusMap, error) {
	var m statusMap
	answered := false
	defer func() {
		// muster #816: a read that panicked concluded too. It is not a slow server, so
		// no later listing may go on serving the last state in its place (§5.7).
		if !answered {
			srv.status.clearMissedBudget()
		}
	}()
	err := d.do(ctx, srv, "GET", "/session/status", nil, &m)
	answered = true
	if err == nil {
		// A read that raced a drop is still a true observation, so it is kept
		// here regardless of gen.
		srv.status.keepLast(m, d.now())
	} else if ctx.Err() == nil {
		srv.status.clearMissedBudget()
	}
	return m, err
}

func (d *Driver) statusRead(ctx context.Context, srv *server) (statusMap, error, bool) {
	return readThroughWait(ctx, d, srv,
		func(c *statusCache) *readCell[statusMap] { return &c.status },
		func(ctx context.Context) (statusMap, error) { return d.fetchStatus(ctx, srv) })
}

// asksOf is GET /permission for srv, shared the same way: a session parked on an
// ask is listed as working, and without this every listing would read the asks once
// per such session.
func (d *Driver) asksOf(ctx context.Context, srv *server) ([]wirePermissionAsk, error) {
	return readThrough(ctx, d, srv,
		func(c *statusCache) *readCell[[]wirePermissionAsk] { return &c.asks },
		func(ctx context.Context) ([]wirePermissionAsk, error) {
			var asks []wirePermissionAsk
			err := d.do(ctx, srv, "GET", "/permission", nil, &asks)
			return asks, err
		})
}

// questionsOf is GET /question for srv, shared the same way (muster #812): it is
// read only for a busy session that holds no permission ask.
func (d *Driver) questionsOf(ctx context.Context, srv *server) ([]wireQuestionAsk, error) {
	return readThrough(ctx, d, srv,
		func(c *statusCache) *readCell[[]wireQuestionAsk] { return &c.questions },
		func(ctx context.Context) ([]wireQuestionAsk, error) { return d.fetchQuestions(ctx, srv) })
}

// generation is the count a read about to start must remember, so that what it
// reads is kept only if nothing dropped the cache meanwhile.
func (c *statusCache) generation() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.gen
}

// idleFor returns the kept confirmation of an idle session, if it is still fresh.
func (d *Driver) idleFor(srv *server, id string) (idleMemo, bool) {
	c := &srv.status
	now := d.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	m := c.idle[id]
	if ttl := c.ttlLocked(d.statusTTL); m == nil || m.gen != c.gen || ttl <= 0 || now.Sub(m.at) >= ttl {
		return idleMemo{}, false
	}
	return *m, true
}

// keepIdle stores a confirmation read under gen, unless a drop happened since.
func (d *Driver) keepIdle(srv *server, id string, gen uint64, m idleMemo) {
	c := &srv.status
	now := d.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gen != gen || now.Before(c.holdUntil) {
		return
	}
	if c.idle == nil {
		c.idle = map[string]*idleMemo{}
	}
	m.gen, m.at = gen, now
	c.idle[id] = &m
}

// keepIdleUsage adds the usage figures to a confirmation already kept.
func (d *Driver) keepIdleUsage(srv *server, id string, gen uint64, u *fleet.Usage) {
	c := &srv.status
	c.mu.Lock()
	defer c.mu.Unlock()
	if m := c.idle[id]; m != nil && m.gen == gen && c.gen == gen {
		m.usage, m.haveUsage = u, true
	}
}

// forgetIdle drops what is kept of one session, for a session that is gone.
func (d *Driver) forgetIdle(srv *server, id string) {
	if srv == nil {
		return
	}
	c := &srv.status
	c.mu.Lock()
	delete(c.idle, id)
	c.mu.Unlock()
}

// copyUsage returns a copy a caller may hold: the kept one is shared.
func copyUsage(u *fleet.Usage) *fleet.Usage {
	if u == nil {
		return nil
	}
	c := *u
	return &c
}

// recordMemo is what a `since` read of a session's record answered when it found
// nothing new: the cursor it was asked from, the cursor it answered, and when the
// session started (muster #558). It is valid only for the record generation it was
// read under.
type recordMemo struct {
	since   string
	next    string
	created time.Time
	at      time.Time
}

// recordMoved says a record on this server changed (a bus event named one), so no
// kept "nothing new" answer stands. Cheaper than drop: it leaves the status and
// ask reads alone, because a model streaming tokens is a record event per token and
// must not cost the status cache its window (#419).
func (c *statusCache) recordMoved() {
	c.mu.Lock()
	c.recGen++
	c.record = nil
	c.mu.Unlock()
}

// recordGeneration is the generation a record read starts under.
func (c *statusCache) recordGeneration() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.recGen
}

// recordUnchanged returns the kept empty answer for a session read from since, if
// it still stands. It stands only while an event stream is attached to the server
// (so a change would have been announced), nothing was announced or written since
// it was read, and it is younger than the bus window — the ceiling that bounds a
// stream that went quiet while staying open. With no stream, nothing is kept: a
// record read with no signal behind it is not safe to answer from memory.
func (c *statusCache) recordUnchanged(id, since string, now time.Time, ttl time.Duration) (recordMemo, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	m := c.record[id]
	if m == nil || c.buses == 0 || ttl <= 0 || m.since != since || now.Before(m.at) || now.Sub(m.at) >= ttl {
		return recordMemo{}, false
	}
	return *m, true
}

// keepRecord stores an empty answer, unless the record may have moved since the
// read began (gen is the generation it began under) or the server is settling
// after a write of this driver's own.
func (c *statusCache) keepRecord(id string, m recordMemo, gen uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.recGen != gen || c.buses == 0 || m.at.Before(c.holdUntil) {
		return
	}
	if c.record == nil {
		c.record = map[string]*recordMemo{}
	}
	c.record[id] = &m
}

// busEventMovesRecord reports whether a bus event means a session's record changed.
// The same five the stream's session.record event is minted from (recordevent.go).
func busEventMovesRecord(typ string) bool {
	switch typ {
	case "message.updated", "message.removed", "message.part.updated", "message.part.removed", "message.part.delta":
		return true
	}
	return false
}
