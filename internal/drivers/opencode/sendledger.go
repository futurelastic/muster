package opencode

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// sendledger is this driver's in-memory record of the sends it has in flight
// (muster #670).
//
// # The defect it fixes
//
// opencode's `prompt_async` starts a turn the moment the runtime accepts the
// request. The runtime does that before it answers 204, so a caller whose clock
// runs out after the request was written, but before the 204 came back, has no
// way to know whether the message landed. The pre-ledger driver answered such a
// caller `unreachable`, and a client that reads `unreachable` as "try again"
// sent the same text a second and third time — and each delivery that had
// actually landed started its own turn. Three attempts, three turns, one
// intended message.
//
// # What it does
//
// A send is posted DETACHED from the caller's context, and the driver keeps an
// entry for it. A caller that runs out of time after the request may have been
// written is answered `unknown` — never `unreachable`, and never a 5xx — and a
// repeat of the same text from the same sender joins that entry instead of
// reaching the runtime again. `unknown` means "handed to the runtime, may
// arrive, do not send again"; it is not `unreachable`, whose remedy is to retry.
//
// The entry is in-memory only. It dies with the service, and so does the record
// of what the runtime was handed; persisting it is out of scope (the plan's
// stated limit).
type sendLedger struct {
	d  *Driver
	mu sync.Mutex
	// ents is keyed by the send key (or the opening key for a create's opening
	// prompt). A lookup happens under mu and touches no session lock, so a repeat
	// never blocks behind a pending post.
	ents map[string]*sendEntry
	// wg counts the detached post goroutines. Shutdown cancels every entry and
	// waits for them, so none outlives the driver.
	wg sync.WaitGroup
	// closed is set by shutdown under mu. Once set, submit refuses outright: the
	// runtime is being paused, so a send must not open a new post that shutdown
	// has already swept (muster #670 rework).
	closed bool
}

// sendState is where an entry is in its life: pending while the post runs, then
// either accepted (a 204 nobody was waiting for) or unresolved (handed to the
// runtime with no answer).
type sendState int

const (
	sendPending sendState = iota
	sendAccepted
	sendUnresolved
)

// sendStage is where a pending entry is: waiting for the session's lifecycle
// lock (lockWait), or past it and posting (posting). The lock itself is not
// remembered here; only which side of `liveFor` the post goroutine is on.
type sendStage int

const (
	sendLockWait sendStage = iota
	sendPosting
)

// sendEntry is one in-flight (or recently settled) send.
type sendEntry struct {
	// key is the map key this entry is stored under: the full send key for an
	// ordinary send, the opening key for a create's opening prompt.
	key string
	id  string

	state sendState
	stage sendStage
	// cancelled is set by the last waiter leaving while the entry is still in
	// lockWait: the post goroutine, when it reaches enterPosting, must not post.
	// interrupted is set by Close via interrupt: the same, plus a cancel when the
	// post is already under way in the posting stage.
	cancelled   bool
	interrupted bool
	// settled guards finish: the detached post goroutine and forget/shutdown may
	// both try to end the same entry, and done must be closed exactly once.
	settled bool

	// waiters is how many callers are waiting on this entry (or being handed its
	// result). The last one leaving is the only one that cancels the post.
	waiters int

	probe *sendProbe
	// ctx is the detached context the post runs under (the caller's values, no
	// caller deadline, bounded by sendPostBound) and cancel ends it.
	ctx    context.Context
	cancel context.CancelFunc

	done chan struct{}

	result fleet.DeliveryReceipt
	err    error
	// unsent is the failure of a post that reached none of the wire. err is then
	// only the post's own view of it; answer says it again for each waiter.
	unsent error

	createdAt  time.Time
	acceptedAt time.Time
}

// finish closes done exactly once. Callers hold l.mu.
func (e *sendEntry) finish() {
	if !e.settled {
		e.settled = true
		close(e.done)
	}
}

// Send windows. A test shortens them; production reads these.
const (
	// defaultSendPostBound is how long the detached POST stays open. It holds one
	// of the runtime's request slots, so it is deliberately not generous.
	defaultSendPostBound = 3 * time.Minute
	// defaultSendHold is how long an unresolved entry keeps answering repeats
	// `unknown` with no new post, when the driver has no wedge spans to derive it
	// from. The live value is wedgeBusySpan + wedgeTimeoutSpan: the longest this
	// driver leaves a silent runtime alone before replacing it.
	defaultSendHold = 15*time.Minute + 45*time.Second
	// defaultAbandonedSendRetention is how long an accepted entry nobody was
	// waiting for keeps answering a repeat `queued` before it is dropped.
	defaultAbandonedSendRetention = 2 * time.Minute
)

func (d *Driver) sendPostBound() time.Duration {
	if d.sendBound > 0 {
		return d.sendBound
	}
	return defaultSendPostBound
}

func (d *Driver) sendHold() time.Duration {
	if d.sendHoldFor > 0 {
		return d.sendHoldFor
	}
	if hold := d.wedgeBusySpan + d.wedgeTimeoutSpan; hold > 0 {
		return hold
	}
	return defaultSendHold
}

func (d *Driver) abandonedSendRetention() time.Duration {
	if d.abandonRetain > 0 {
		return d.abandonRetain
	}
	return defaultAbandonedSendRetention
}

// unknownReceipt is the answer for a message the runtime was handed and did not
// answer for. The text is deliberately explicit: a caller that reads `unknown`
// as `unreachable` and retries is the defect this exists to prevent.
func unknownReceipt(id string) fleet.DeliveryReceipt {
	return fleet.DeliveryReceipt{
		Outcome: fleet.OutcomeUnknown,
		Reason: fmt.Sprintf("opencode: session %q was handed this message and the runtime did not "+
			"answer in time; it may still run, so do not send the same text again", id),
	}
}

const acceptedEarlierReason = "opencode: this exact message was already accepted by the runtime; it was not sent again"

// nothingSentError is the answer for a send that never reached the wire — a
// refused connection, a wait for a free request slot, a 2.x pre-request that
// failed, or the last waiter giving up before the connection was obtained. It is
// the unchanged, retryable unreachable; the message says plainly that nothing
// was written, because a caller's remedy here really is to try again.
//
// It is built through d.silent, so on the wire it carries `runtime-silent` —
// the runtime behind the session, not the machine, is the part that is silent —
// unless ctx was CANCELLED, in which case (the caller hung up, or the service is
// stopping) it is the old bare unreachable. cause, when non-nil, is kept in the
// message: the caller may want to know why the post failed.
func (d *Driver) nothingSentError(ctx context.Context, id string, cause error) *fleet.Error {
	msg := fmt.Sprintf("opencode: nothing was sent to session %q: the runtime did not receive this request", id)
	if cause != nil {
		msg = fmt.Sprintf("%s: %v", msg, cause)
	}
	return d.silent(ctx, msg)
}

// sendKey is the identity of one send: the session, the sender's authority (its
// principal and proven person), the label the sender put on the message
// (From's agent, session and machine), and the text itself. Two callers that
// differ in any of these are two senders, and each one's "continue" is
// delivered; a caller repeating itself matches its own earlier entry.
//
// replyTo (muster #638) is the request a reply answers, and is part of the key
// only when there is one: the same words answering two requests are two
// messages. The text is the caller's own, never the labelled form that is posted,
// so a reply number can never make a repeat look like a new message.
//
// muster #738: the proven person's id comes last, behind its own marker and only
// when a proof verified, so two people's identical words are two messages and a
// key without a proof is what it was. A send whose proof lapsed is stored apart
// (lapsedKey): a valid proof never finds it, and a lapsed one looks under both.
func sendKey(id string, caller fleet.Caller, from *fleet.MessageFrom, text, replyTo, provenPerson string) string {
	agent, session, machine := "", "", ""
	if from != nil {
		agent = from.Agent
		session = from.Session
		machine = string(from.Machine)
	}
	parts := []string{
		"send", id, caller.Principal, personID(caller),
		agent, session, machine, textHash(text),
	}
	if replyTo != "" {
		parts = append(parts, "request", replyTo)
	}
	if provenPerson != "" {
		parts = append(parts, "person", provenPerson)
	}
	return strings.Join(parts, "\x00")
}

// lapsedKey is the key a send with a lapsed proof is stored under, so that the
// person's own later send with a valid proof is not answered from it.
func lapsedKey(key string) string { return key + "\x00lapsed" }

// openingSendKey is the identity of a create's opening prompt, which has no
// sender label of its own (SessionSpec carries none). An ordinary Send looks its
// full key up first and falls back to this, so a caller sending exactly the
// opening prompt's text on the creating principal is answered from it.
func openingSendKey(id string, caller fleet.Caller, text string) string {
	return strings.Join([]string{"open", id, caller.Principal, personID(caller), textHash(text)}, "\x00")
}

func personID(caller fleet.Caller) string {
	if caller.Person == nil {
		return ""
	}
	return caller.Person.ID
}

func textHash(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// send is Send's entry point: it joins an existing entry or starts one, and
// waits for its answer under ctx (the caller's own bounded context).
func (l *sendLedger) send(ctx context.Context, req fleet.Request, id, text string, opts driver.SendOptions) (fleet.DeliveryReceipt, error) {
	// A reply is never answered from a create's opening prompt with the same
	// words: that prompt answered no request.
	openKey := openingSendKey(id, req.Caller, text)
	if opts.ReplyTo != "" {
		openKey = ""
	}
	// muster #158, #638: the message opens with its sender's label, carrying the
	// reply number when it records a request. Only the post reads the labelled
	// text; both keys come from the caller's.
	posted := text
	if line := driver.FromLine(opts.From, opts.ReplyNumber); line != "" {
		posted = line + "\n" + text
	}
	link := postLink{delivery: opts.DeliveryID, labelled: posted != text, writing: opts.OnWrite}
	key := sendKey(id, req.Caller, opts.From, text, opts.ReplyTo, opts.PersonID)
	join := []string{openKey}
	if opts.PersonLapsed {
		// The retry of a send may repeat one whose proof was still good, or one
		// whose proof had already lapsed.
		join, key = []string{key, openKey}, lapsedKey(key)
	}
	return l.submit(ctx, id, posted, key, link, join...)
}

// opening is Create's opening prompt: an opening entry keyed by the session, the
// creating principal and the text.
func (l *sendLedger) opening(ctx context.Context, caller fleet.Caller, id, text string, report *openingReport) (fleet.DeliveryReceipt, error) {
	return l.submit(ctx, id, text, openingSendKey(id, caller, text), postLink{opening: report})
}

// postLink is what a post's delivery link is made from (muster #738); the zero
// value links nothing. A repeat answered from the ledger posts nothing, so the
// first delivery's link stays.
type postLink struct {
	delivery string
	labelled bool
	// opening is set for a create's opening prompt, to report how its post ends
	// (muster #751). It is not a delivery link's.
	opening *openingReport
	// writing is the SendOptions.OnWrite of the call that posts (muster #605).
	// A call that joins the post never announces.
	writing func()
}

// submit joins the entry stored under key, or else the first under join ("" is
// none), and posts under key when there is no such entry.
func (l *sendLedger) submit(ctx context.Context, id, text, key string, link postLink, join ...string) (fleet.DeliveryReceipt, error) {
	l.mu.Lock()
	// Shutdown empties the ledger and cancels every post; a send that arrives
	// after that must not open a new post the sweep has already passed. Refuse
	// outright: nothing was sent, and it is plain retryable (the runtime is not
	// the silent part — the service is stopping) (muster #670 rework).
	if l.closed {
		l.mu.Unlock()
		return fleet.DeliveryReceipt{}, &fleet.Error{
			Kind:      fleet.ErrorUnreachable,
			Message:   fmt.Sprintf("opencode: this service is stopping; the message was not sent to session %q", id),
			Machine:   l.d.machine,
			Retryable: true,
		}
	}
	l.expireLocked(l.d.now())
	e := l.ents[key]
	for _, other := range join {
		if e == nil && other != "" {
			e = l.ents[other]
		}
	}
	if e != nil {
		switch e.state {
		case sendAccepted:
			// An accepted entry nobody was waiting for: answer once, then claim it
			// so the next identical send is a new message.
			rec := e.result
			rec.Reason = acceptedEarlierReason
			rec.NothingWritten = true // muster #605
			l.removeLocked(e)
			l.mu.Unlock()
			return rec, nil
		case sendUnresolved:
			rec := e.result
			rec.NothingWritten = true // muster #605
			l.mu.Unlock()
			return rec, nil
		}
		// pending: join it.
		e.waiters++
		l.mu.Unlock()
		rec, err := l.await(ctx, e)
		if err == nil {
			rec.NothingWritten = true // muster #605: the post is another call's
		}
		return rec, err
	}
	// The post is detached from ctx: the caller giving up must not abort a request
	// the runtime may already have read. It is bounded by sendPostBound instead.
	postCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), l.d.sendPostBound())
	e = &sendEntry{
		key:       key,
		id:        id,
		state:     sendPending,
		stage:     sendLockWait,
		probe:     &sendProbe{},
		ctx:       postCtx,
		cancel:    cancel,
		done:      make(chan struct{}),
		waiters:   1,
		createdAt: l.d.now(),
	}
	l.ents[key] = e
	// Add under mu, before the goroutine is started and before unlock: shutdown
	// takes mu, so it cannot miss a post that is about to run (a work counter added
	// after unlock would let the goroutine outlive the driver).
	l.wg.Add(1)
	l.mu.Unlock()
	go l.run(e, text, link)
	return l.await(ctx, e)
}

// await waits for the entry's answer or the caller's own context. A caller that
// leaves hands off to leave, which decides whether the send goes on.
func (l *sendLedger) await(ctx context.Context, e *sendEntry) (fleet.DeliveryReceipt, error) {
	select {
	case <-e.done:
		return l.answer(ctx, e)
	case <-ctx.Done():
		return l.leave(ctx, e)
	}
}

// answer is what one waiter is told once the entry has ended.
//
// "Nothing was sent" is said again for THIS waiter (muster #740): whether it
// carries runtime-silent turns on why this caller left, and the post's own
// context cannot say that — the last caller to leave cancels it, so a deadline
// would read as a hang-up. A close of the session or a service stop cancelled the
// post for a reason of its own, and that answer stands.
func (l *sendLedger) answer(ctx context.Context, e *sendEntry) (fleet.DeliveryReceipt, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if e.unsent != nil && !e.interrupted && !l.closed {
		return fleet.DeliveryReceipt{}, l.d.nothingSentError(ctx, e.id, e.unsent)
	}
	return e.result, e.err
}

// leave is a waiter giving up. While others remain the send goes on and this
// caller is answered `unknown`. The last one out decides the send's fate: in
// lockWait nothing was posted, so it is `unreachable`; in posting it cancels the
// post only if the connection was not yet obtained, and then reports whatever
// the post settled as.
func (l *sendLedger) leave(ctx context.Context, e *sendEntry) (fleet.DeliveryReceipt, error) {
	l.mu.Lock()
	e.waiters--
	last := e.waiters == 0
	stage := e.stage
	mayHaveSent := e.probe.mayHaveSent()
	if !last {
		l.mu.Unlock()
		return unknownReceipt(e.id), nil
	}
	switch stage {
	case sendLockWait:
		// Nothing is on the wire and the post goroutine has not reached the prompt
		// yet. Mark the entry cancelled so it refuses to post, take it out, and
		// answer: nothing was sent. The goroutine settles only its own pointer.
		e.cancelled = true
		closed := e.interrupted
		l.removeLocked(e)
		l.mu.Unlock()
		// muster #770: a send that gave up while a move was starting its session is
		// answered "being moved", so the caller knows a retry joins the same move.
		var cause error
		if m := l.d.moveFor(e.id); m != nil {
			cause = l.d.beingMovedError(m.size)
		}
		unsent := l.d.nothingSentError(ctx, e.id, cause)
		if closed {
			unsent.Reason = "" // muster #987: as in enterPosting
		}
		return fleet.DeliveryReceipt{}, unsent
	default:
		if !mayHaveSent {
			// Past liveFor but before the connection: cancel the post and wait for
			// the goroutine, which re-reads the probe and settles accordingly.
			if e.cancel != nil {
				e.cancel()
			}
			l.mu.Unlock()
			<-e.done
			return l.answer(ctx, e)
		}
		// On the wire: let the post run to its answer or its bound, and leave with
		// unknown. The entry stays so a repeat joins it.
		l.mu.Unlock()
		return unknownReceipt(e.id), nil
	}
}

// run is the detached post goroutine. It owns the session's lifecycle lock from
// liveFor until the prompt POST's connection is obtained, then releases it — a
// silent runtime must not hold off the replacement or the park sweep for
// minutes.
func (l *sendLedger) run(e *sendEntry, text string, post postLink) {
	defer l.wg.Done()
	ctx := e.ctx

	release := func() {}
	// What a panic below has to settle: the delivery link and a create's opening
	// report, when the post had not yet said how it ended.
	var linked string
	var report *openingReport
	var srv *server
	// muster #816: a panic costs this send. Its waiters are answered as for any post
	// that failed — nothing sent, or unknown once the prompt may be on the wire — and
	// the session is left unlocked.
	defer func() {
		p := recover()
		if p == nil {
			return
		}
		l.d.sayPanic("sending to session "+e.id, p)
		release()
		sent := e.probe.mayHaveSent()
		if linked != "" && !sent {
			l.d.links.RemoveLink(linked)
		}
		if srv != nil {
			// As for a post that failed: what was read of the runtime may be out of
			// date, and a prompt on the wire may be running.
			if sent {
				l.d.endIdleStretch(e.id)
			}
			l.d.invalidateStatus(srv)
		}
		if report != nil {
			l.d.openingPosted(report, errPanicked("the send"), sent)
		}
		l.settlePost(e, errPanicked("the send"))
	}()

	known, unlock, err := l.d.liveFor(ctx, e.id)
	if err != nil {
		l.settleStart(e, err)
		return
	}
	release = sync.OnceFunc(unlock)
	srv = known.srv
	// The probe releases the lock the moment the prompt is on the wire. This must
	// be set after liveFor, while the lock is held.
	e.probe.onWritten = release

	if !l.enterPosting(e, post.opening) {
		release()
		return
	}
	report = post.opening
	// muster #749: what waits for this session's next turn is written first, so
	// the turn this prompt starts reads it.
	l.d.postNextTurn(ctx, known, e.id)
	// muster #738: the message's id is chosen and linked before the post.
	link := l.d.linkMessage(e.id, post.delivery, text, post.labelled)
	linked = link.ID
	if post.writing != nil {
		post.writing() // muster #605
	}
	perr := l.d.sendPrompt(withProbe(ctx, e.probe), known.srv, e.id, text, known.specAgent, known.context, known.specEffort, link.Message)
	switch {
	case link.ID == "":
	case perr == nil:
		link.Until = l.d.now()
		l.d.links.PutLink(link)
	case isNotFound(perr), isRuntimeRefusal(perr), !e.probe.mayHaveSent():
		l.d.links.RemoveLink(link.ID) // nothing was written
	}
	linked = ""
	if perr == nil {
		// A new turn supersedes the one a restart interrupted (muster #282), and is
		// one a listing will have to read the end of (muster #426).
		l.d.turnStarted(e.id)
	} else if e.probe.mayHaveSent() && !isNotFound(perr) && !isRuntimeRefusal(perr) {
		l.d.endIdleStretch(e.id) // muster #733: the runtime may be running it
	}
	l.d.invalidateStatus(known.srv)
	release()
	// Before the waiters wake, so a create's answer reads it (muster #751).
	if post.opening != nil {
		report = nil // told once: the recover above must not tell it again
		l.d.openingPosted(post.opening, perr, e.probe.mayHaveSent())
	}
	l.settlePost(e, perr)
}

// enterPosting moves the entry from lockWait to posting, or refuses when the
// entry was cancelled or interrupted while it waited for the lock. It settles
// the "nothing was sent" row itself when it refuses.
func (l *sendLedger) enterPosting(e *sendEntry, opening *openingReport) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if e.cancelled || e.interrupted || e.ctx.Err() != nil {
		if !e.settled {
			unsent := l.d.nothingSentError(e.ctx, e.id, nil)
			if e.interrupted {
				unsent = l.closedUnsentError(e)
			}
			e.err = unsent
			l.removeLocked(e)
			e.finish()
		}
		return false
	}
	e.stage = sendPosting
	if opening != nil {
		// Under l.mu, so forget and leave see the mark, or the post never starts.
		opening.markPosting()
	}
	return true
}

// closedUnsentError is the answer for a send a Close stopped before the wire.
func (l *sendLedger) closedUnsentError(e *sendEntry) *fleet.Error {
	unsent := l.d.nothingSentError(e.ctx, e.id, nil)
	// muster #987: a close stopped the send, which says nothing of the runtime,
	// and the post's context may not have been cancelled to say so.
	unsent.Reason = ""
	return unsent
}

// settleStart records a send that never reached the runtime because liveFor
// refused it: unknown session, a session being replaced, a failed revive. The
// error itself is the answer; nothing was sent, so no entry is kept.
func (l *sendLedger) settleStart(e *sendEntry, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if e.settled {
		return
	}
	e.err = err
	l.removeLocked(e)
	e.finish()
}

// settlePost records how the post ended, per the answer table.
func (l *sendLedger) settlePost(e *sendEntry, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if e.settled {
		return
	}
	now := l.d.now()
	switch {
	case err == nil:
		// 204: the runtime accepted the message and will process it. It is not
		// confirmation the agent has started reading it, so Queued is the honest
		// outcome. Claimed at once if anyone was waiting; else kept a short while so
		// a repeat is answered from it.
		e.result = fleet.DeliveryReceipt{Outcome: fleet.OutcomeQueued}
		if e.waiters == 0 {
			e.state = sendAccepted
			e.acceptedAt = now
		} else {
			l.removeLocked(e)
		}
	case isNotFound(err):
		// The runtime ANSWERED 404: the session is gone. Judged before the
		// nothing-was-sent row so a refusal is never mistaken for a retry.
		e.err = fmt.Errorf("%w: %q", fleet.ErrNoSuchSession, e.id)
		l.removeLocked(e)
	case isRuntimeFailure(err):
		// A 5xx: the runtime answered this request with a failure. It is the
		// unchanged retryable unreachable (muster #477); a broken runtime answers
		// every request 5xx and must stay retryable. Residual risk — a 5xx after the
		// runtime stored the text — is stated in the docs.
		e.err = err
		l.removeLocked(e)
	case isRuntimeRefusal(err):
		// A 4xx (other than 404): the runtime answered and refused. It carries its
		// own words. Judged before mayHaveSent so a refusal is not reported as
		// "nothing was sent, retry" (muster #670 rework).
		e.err = err
		l.removeLocked(e)
	case !e.probe.mayHaveSent():
		// Nothing reached the wire: a refused or dropped connection, a slot wait, a
		// 2.x pre-request that failed, or a cancel before the write. Retryable, and
		// nothing was written; the underlying cause is kept in the message.
		e.unsent = err
		e.err = l.d.nothingSentError(e.ctx, e.id, err)
		l.removeLocked(e)
	default:
		// On the wire with no answer: a dropped connection after the write, the post
		// bound lapsing, an interrupt after the write, the runtime stopped under it.
		// The message may arrive: unknown, and kept so a repeat does not post again.
		e.result = unknownReceipt(e.id)
		e.state = sendUnresolved
		e.acceptedAt = now
	}
	e.finish()
}

// interrupt is Close's pre-lock call: for every pending entry of the session
// whose connection was not yet obtained, mark it interrupted (and cancel a post
// already under way). An entry whose connection WAS obtained is left alone —
// its lock is already free, and the runtime may be about to answer.
func (l *sendLedger) interrupt(id string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, e := range l.ents {
		if e.id != id || e.settled {
			continue
		}
		if e.probe.mayHaveSent() {
			continue
		}
		e.interrupted = true
		if e.stage == sendPosting && e.cancel != nil {
			e.cancel()
		}
	}
}

// pending reports whether the ledger holds an unsettled entry for session id
// (muster #1033): a send still waiting for the lifecycle lock or posting, an
// opening prompt included. A parked session with one is not parked after all.
func (l *sendLedger) pending(id string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, e := range l.ents {
		if e.id == id && !e.settled {
			return true
		}
	}
	return false
}

// forget removes every entry of id and answers its waiters ErrNoSuchSession. It
// is called from forgetSeen, the one place a session is really forgotten, so a
// refused Close leaves the entry — and its waiters — as they were.
//
// One send is answered differently: one a Close interrupted before the wire is
// "nothing was sent", as when its post settles first. Close does not wait for
// that post, so either may come first (muster #1012).
//
// EVERY entry of the id goes, settled or not: a settled entry (an `unknown` kept
// so a repeat joins it, or a `queued` nobody waited for) would otherwise keep
// answering a caller that asks about a session that is gone (muster #670
// rework). Only the "answer the waiters" part is skipped for a settled entry.
func (l *sendLedger) forget(id string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, e := range l.ents {
		if e.id != id {
			continue
		}
		if !e.settled {
			if e.cancel != nil {
				e.cancel()
			}
			if e.interrupted && !e.probe.mayHaveSent() {
				e.err = l.closedUnsentError(e)
			} else {
				e.err = fmt.Errorf("%w: %q", fleet.ErrNoSuchSession, id)
			}
			e.result = fleet.DeliveryReceipt{}
			e.finish()
		}
		l.removeLocked(e)
	}
}

// expireLocked drops entries whose window has passed. Lazy, on every lookup and
// submission: no timer of its own.
func (l *sendLedger) expireLocked(now time.Time) {
	for _, e := range l.ents {
		switch e.state {
		case sendUnresolved:
			if now.Sub(e.createdAt) >= l.d.sendHold() {
				l.removeLocked(e)
			}
		case sendAccepted:
			if now.Sub(e.acceptedAt) >= l.d.abandonedSendRetention() {
				l.removeLocked(e)
			}
		}
	}
}

// shutdown cancels every entry and waits for the post goroutines. It sets closed
// under the same lock, so a submit that arrives afterwards is refused rather than
// opening a post the sweep has already passed.
func (l *sendLedger) shutdown() {
	l.mu.Lock()
	l.closed = true
	for _, e := range l.ents {
		if e.cancel != nil {
			e.cancel()
		}
	}
	l.mu.Unlock()
	l.wg.Wait()
}

// removeLocked drops e from the map, but only if it is still the entry stored
// under its key (a newer send may have replaced it).
func (l *sendLedger) removeLocked(e *sendEntry) {
	if cur, ok := l.ents[e.key]; ok && cur == e {
		delete(l.ents, e.key)
	}
}

// isRuntimeFailure reports whether err is the 5xx the runtime answered with
// (muster #477). It is deliberately a different Go type from *fleet.Error, so
// isRuntimeRefusal does not match it.
func isRuntimeFailure(err error) bool {
	var rf *runtimeFailure
	return errors.As(err, &rf)
}

// isRuntimeRefusal reports whether err is a 4xx (other than 404) the runtime
// answered with: a refusal carrying its own words, or a 401.
func isRuntimeRefusal(err error) bool {
	fe, ok := err.(*fleet.Error)
	if !ok {
		return false
	}
	return fe.Kind == fleet.ErrorInvalid || fe.Kind == fleet.ErrorUnauthorized
}
