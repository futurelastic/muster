package opencode

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// Event subscription over the runtime's own event bus (muster #284).
//
// # What the substrate offers
//
// Every opencode server publishes a server-sent-events stream at GET /event:
// one JSON object per event, {"type": ..., "properties": {...}}, covering every
// session that server holds. Unlike the multiplexer driver's control mode, it
// pushes the change itself (a status, a failure) rather than a hint to go and
// look, so this driver maps it directly instead of re-reading state on every
// notification.
//
// # One connection per session process, owned by the server, not the subscription
//
// Each session has its own server (muster #280), and each server has ONE bus
// connection, kept by the driver for as long as the server lives (bus.go, muster
// #563). A subscription follows every server that has a session the filter admits
// by joining that connection, and fans them into one stream; ending the
// subscription, or a consumer falling behind, never drops a runtime's connection.
// Sessions created while the subscription is open attach the moment they exist
// (announceCreated, before the opening prompt is sent), so nothing the new session
// does is missed. In shared mode — the test seam — there is one connection for all.
//
// A server that cannot be attached does not end the subscription: it is retried on
// its own, with a back-off, and when it attaches the sessions on it are reported as
// they stand (resync), because what they did meanwhile was not seen.
//
// # Mapping (§5.6: map what has an honest analogue, drop the rest)
//
//	session.created   by Create itself, not the bus          -> session.created
//	session.status    busy | retry | idle                     -> session.state
//	session.idle      the older spelling of idle              -> session.state
//	session.error     the runtime's own failure account       -> the LastTurn of the
//	                                                             idle state it ends in
//	session.deleted   gone on the runtime                     -> session.closed
//	permission.*      an ask raised, answered or withdrawn    -> session.state (see below)
//	question.*        a question raised, answered, dismissed  -> session.state (see below)
//	Close, process exit                                       -> session.closed
//
//	message.updated, message.part.updated, message.part.delta,
//	message.removed, message.part.removed                  -> session.record, coalesced
//	                                                         (recordevent.go, muster #444)
//
// Everything else the bus publishes — file and LSP events, session.updated (a
// title change; the service holds a renamed session's name, muster #872),
// heartbeats — is DROPPED, and none of it is invented into an
// existing kind. Events about a session this
// driver did not create (a child session the runtime started for itself) are
// dropped too: they are not in this driver's session universe.
//
// # A permission ask is a hint to look, not a payload to decode (muster #289)
//
// A session parked on a tool-permission ask is `waiting_input` to State and List
// (muster #283). The stream says the same, through the same reader: any event
// whose type is in permissionEvents makes this driver re-read the session's
// state (readState, the very function State calls) and report what it finds.
// So the stream and a poll agree by construction, and nothing here depends on
// the shape of an ask, which differs between runtime releases.
//
// The event names are the part that differs. The releases this driver has been
// written against raise `permission.updated` (older) or `permission.asked`
// (newer) when an ask appears, and `permission.replied` when it is answered or
// withdrawn; all three are treated alike, since every one means "the list of
// asks changed". Reading the list rather than the event is also what makes an
// unfamiliar spelling harmless: it costs one read, never a wrong state.
//
// Cost: one state read per permission event, none otherwise. An idle session,
// and a busy one nobody asks anything of, generate no permission read at all.
//
// A runtime that raises NO event for an ask cannot be heard here, and this
// driver does not poll to cover for it: such a session keeps its last reported
// state on the stream while State, asked directly, still says `waiting_input`.
// That is the gap issue #289 allowed for; it was not found on any release
// available when this was written, and a poll would charge every healthy
// session to cover a runtime nobody has seen.
//
// A state is emitted only when it CHANGES. The runtime reports a turn's end
// twice (session.status idle, then session.idle); the second is not news.
//
// # What a turn's end also feeds (muster #426)
//
// A listing shows how a session's last turn ended without asking per session, from
// the record lastturn.go keeps. A busy or retry status opens that record (the turn
// that was last is no longer the newest) and the idle state a turn ends in, or a
// failure reported outside a turn, closes it with what the stream learned. A
// subscription is only one of the places the record is fed from: a listing nobody
// streams to reads the end of a turn itself.
//
// # A dropped bus is a gap, never silence (§5.7)
//
// When a bus connection ends while its server is still alive, every stream
// following it ends with an error (the feed opens the next connection itself, at a
// bounded rate). The service reads that as a gap — it announces control.resync
// with feed_gap and subscribes again from a fresh baseline — so a consumer is
// told it missed something rather than left to take quiet for idleness. The same
// happens to a consumer that falls behind its buffer, and to it alone.
//
// Not detected: a connection that stays open but stops delivering. The runtime
// sends a periodic heartbeat that would expose it, but not every release does,
// and a timeout tuned on a release that does would call a quiet session on the
// others a gap. Over loopback to a child process this driver started, it is a
// risk accepted knowingly, not a case overlooked.
//
// Cursor and Epoch are left zero: the service stamps them (§7.3).

const (
	// subBuffer is how many events a stream holds for a consumer that is not
	// reading. Past it the stream ends with a gap rather than drop one.
	subBuffer = 256
	// busConnectTimeout bounds opening one bus connection.
	busConnectTimeout = 5 * time.Second
	// busExitWait is how long, after a bus connection ends, the driver waits to
	// learn whether the process behind it exited before calling it a gap.
	busExitWait = 2 * time.Second
	// errorNameWait bounds how long a failure waits for the runtime's log line
	// that names it.
	errorNameWait = 400 * time.Millisecond
	// busReadTimeout bounds the read a state event may make of its own.
	busReadTimeout = 5 * time.Second
)

// busMaxEventBytes bounds one event's data. An event past it (a large tool
// output in a message part) is skipped, never decoded: nothing this driver maps
// is anywhere near that large. A constant: the framing functions take the bound
// as a parameter, so a test lowers it for one call without writing shared state
// a leftover reader goroutine could be reading (muster #290).
const busMaxEventBytes = 8 << 20

// Subscribe opens a stream of this driver's session events (§3, §5.5). The
// filter decides which servers it connects to and which sessions' events pass.
func (d *Driver) Subscribe(ctx context.Context, req fleet.Request, filter driver.SubscribeFilter) (driver.EventStream, error) {
	d.mu.RLock()
	closed := d.closed
	d.mu.RUnlock()
	if closed {
		return nil, &fleet.Error{Kind: fleet.ErrorUnreachable, Message: "subscribe: this driver has been shut down", Machine: d.machine}
	}

	sctx, cancel := context.WithCancel(ctx)
	s := &subscription{
		d:        d,
		filter:   filter,
		ctx:      sctx,
		cancel:   cancel,
		out:      make(chan fleet.Event, subBuffer),
		failed:   make(chan struct{}),
		attached: map[*server]*busTap{},
		retrying: map[*server]struct{}{},
		track:    map[string]*sessionTrack{},
	}
	d.subMu.Lock()
	d.subs[s] = struct{}{}
	d.subMu.Unlock()

	// Registered before attaching, so a session created in between is seen by
	// announceCreated rather than falling in the gap between the two.
	servers := map[*server]struct{}{}
	for id, info := range d.knownIDs() {
		if !filter.Matches(id, string(info.cwd)) {
			continue
		}
		if d.phaseOf(info.srv) != phaseRunning {
			continue // a dead, parked (muster #421) or unlaunched session has no bus to listen to
		}
		servers[info.srv] = struct{}{}
	}
	// Each server on its own, and at once: one that cannot be reached must neither
	// end the feed of the others (muster #563) nor make them wait for it in turn.
	var wg sync.WaitGroup
	var mu sync.Mutex
	var hard, soft error
	followed := 0
	for srv := range servers {
		wg.Add(1)
		go func(srv *server) {
			defer wg.Done()
			sErr, hErr := s.attachOrRetry(srv)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case hErr != nil:
				hard = hErr
			case sErr != nil:
				soft = sErr
			default:
				followed++
			}
		}(srv)
	}
	wg.Wait()
	// Not even one server is followed, and one could not be: this subscription would
	// be silent, and the service must be told so it announces the feed as down. A
	// subscription that follows any of them goes on, the others retried on their own.
	if hard == nil && followed == 0 {
		hard = soft
	}
	if hard != nil {
		_ = s.Close()
		return nil, hard
	}
	return s, nil
}

// sessionTrack is what one subscription remembers about one session: the last
// state it emitted (so a repeat is not news) and a failure the runtime reported
// that the session's next idle state should carry.
type sessionTrack struct {
	last    string
	pending *fleet.TurnEnd

	// recordArmed is true while a session.record window is open for this session
	// (muster #444, recordevent.go); recordLast is the cursor the last event of
	// this subscription carried, "" before the first.
	recordArmed bool
	recordLast  string

	// recordReading is true while the read a window ended in is in flight, and
	// recordDirty that a hint arrived during it (muster #562): the read's end opens
	// one more window instead of every hint opening its own. recordDelay is how
	// long the next window waits, grown while reads take longer than the window.
	recordReading bool
	recordDirty   bool
	recordDelay   time.Duration

	// kids maps each sub-task session this session has running to the server it
	// was last seen running on (muster #700): while it has any, its own turn does
	// not end the record, so its idle is held and released when the last one ends.
	// A child counts only on that server: when the driver replaces a runtime
	// (muster #513), the children of the old server died with it, so an entry
	// naming another server is stale and is dropped, not held.
	// heldIdle is true while such an idle is being held. Both are empty until a
	// session.created or a record read names a sub-task's parent (recordchild.go),
	// so nothing is held before there is one to hold for.
	kids     map[string]*server
	heldIdle bool
}

type subscription struct {
	d      *Driver
	filter driver.SubscribeFilter
	ctx    context.Context
	cancel context.CancelFunc
	out    chan fleet.Event

	failOnce sync.Once
	failed   chan struct{}
	failErr  error

	mu sync.Mutex
	// attached is the follow this subscription has of each server's bus feed
	// (bus.go); retrying holds the servers whose attach is being retried on its own.
	attached map[*server]*busTap
	retrying map[*server]struct{}
	track    map[string]*sessionTrack

	// watch, when set, is the whole of what this follow does with an event: it
	// is not a subscription anyone reads (muster #749, nextturn.go).
	watch func(busEvent)
}

// Next implements driver.EventStream. Events already buffered are delivered
// before a failure is reported, so the gap is announced after what preceded it.
func (s *subscription) Next(ctx context.Context) (fleet.Event, error) {
	select {
	case ev := <-s.out:
		return ev, nil
	default:
	}
	select {
	case ev := <-s.out:
		return ev, nil
	case <-ctx.Done():
		return fleet.Event{}, ctx.Err()
	case <-s.failed:
		return s.ended()
	case <-s.ctx.Done():
		return s.ended()
	}
}

// ended is Next's answer once the stream is over: what was buffered first, then
// the failure that ended it, or the cancellation that closed it.
func (s *subscription) ended() (fleet.Event, error) {
	select {
	case ev := <-s.out:
		return ev, nil
	default:
	}
	select {
	case <-s.failed:
		return fleet.Event{}, s.failErr
	default:
		return fleet.Event{}, s.ctx.Err()
	}
}

// Close implements driver.EventStream: it drops every bus connection.
func (s *subscription) Close() error {
	s.d.subMu.Lock()
	delete(s.d.subs, s)
	s.d.subMu.Unlock()
	s.cancel()
	s.leaveAll()
	return nil
}

// leaveAll stops following every server's bus. The connections stay with their
// feeds (bus.go).
func (s *subscription) leaveAll() {
	s.mu.Lock()
	taps := make([]*busTap, 0, len(s.attached))
	for _, t := range s.attached {
		taps = append(taps, t)
	}
	s.mu.Unlock()
	for _, t := range taps {
		t.feed.leave(s)
	}
}

// fail ends the stream with err, once. The service treats the end of a stream
// as a gap and announces it.
func (s *subscription) fail(err error) {
	s.failOnce.Do(func() {
		s.failErr = err
		close(s.failed)
		// A dead stream follows nothing: the service closes it, but a follow kept
		// until then is a queue nobody reads.
		s.cancel()
		s.leaveAll()
	})
}

// push delivers one event, or ends the stream if the consumer cannot keep up:
// an event dropped here would be a hole nobody could see.
func (s *subscription) push(ev fleet.Event) {
	select {
	case s.out <- ev:
	default:
		s.fail(&fleet.Error{
			Kind:      fleet.ErrorUnreachable,
			Message:   "the driver's event stream fell behind its consumer; events after this point were not delivered",
			Machine:   s.d.machine,
			Retryable: true,
		})
	}
}

// attach follows srv's bus for this subscription, once per server: it joins the
// server's feed, which holds the one connection (bus.go).
func (s *subscription) attach(srv *server) error {
	s.mu.Lock()
	if _, ok := s.attached[srv]; ok {
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()
	if s.ctx.Err() != nil {
		return s.ctx.Err()
	}
	tap, err := s.d.joinBus(s.ctx, srv, s)
	if err != nil {
		return err
	}
	s.mu.Lock()
	if s.ctx.Err() != nil {
		s.mu.Unlock()
		tap.feed.leave(s)
		return s.ctx.Err()
	}
	s.attached[srv] = tap
	s.mu.Unlock()
	return nil
}

// attachOrRetry is attach for one server among others: a server that cannot be
// reached now is retried on its own, and the subscription goes on without it
// (muster #563). It returns soft, the reason a server is not followed yet (nil when
// it is, or when there is nothing to follow), and hard, an error that asking again
// cannot change — a runtime with no event bus at all.
func (s *subscription) attachOrRetry(srv *server) (soft, hard error) {
	err := s.attach(srv)
	if err == nil || s.ctx.Err() != nil {
		return nil, nil
	}
	if p := s.d.phaseOf(srv); p != phaseRunning {
		return nil, nil // parked (muster #421) or replaced (muster #513) between the snapshot and the connect: nothing to follow
	}
	if errors.Is(err, driver.ErrUnsupported) {
		return nil, err
	}
	s.mu.Lock()
	if _, ok := s.retrying[srv]; ok {
		s.mu.Unlock()
		return err, nil
	}
	s.retrying[srv] = struct{}{}
	s.mu.Unlock()
	s.d.say("opencode: the event bus of session %s could not be attached (%v); it is retried on its own and the other sessions' feed goes on",
		s.d.runtimeName(srv), err)
	go s.retryAttach(srv)
	return err, nil
}

// retryAttach attaches one server that could not be, with a back-off of its own,
// and then tells the consumer where that server's sessions stand: whatever they did
// before the attach was not seen.
func (s *subscription) retryAttach(srv *server) {
	defer func() {
		s.mu.Lock()
		delete(s.retrying, srv)
		s.mu.Unlock()
	}()
	// muster #816: a panic ends this follower's stream as a gap: it may have said
	// only part of where the server's sessions stand.
	defer func() {
		if p := recover(); p != nil {
			s.d.sayPanic("attaching late to the event bus of session "+s.d.runtimeName(srv), p)
			s.fail(s.d.gapAfterPanic("attaching late to the runtime's event bus"))
		}
	}()
	wait := busReopenMin
	for {
		t := time.NewTimer(wait)
		select {
		case <-s.ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		if s.d.phaseOf(srv) != phaseRunning {
			return
		}
		err := s.attach(srv)
		if err == nil {
			s.resync(srv)
			return
		}
		if errors.Is(err, driver.ErrUnsupported) {
			return
		}
		wait = doubled(wait)
	}
}

// resync reports the current state and record head of every session on srv this
// subscription follows, as news: the stream was not attached while they changed.
func (s *subscription) resync(srv *server) {
	for id, info := range s.d.knownIDs() {
		if info.srv != srv || !s.filter.Matches(id, string(info.cwd)) {
			continue
		}
		ref := fleet.SessionRef{Machine: s.d.machine, ID: id, Name: info.name}
		s.mu.Lock()
		if t := s.track[id]; t != nil {
			t.last = ""
		}
		s.mu.Unlock()
		s.reportState(ref, srv, true)
		s.recordGrew(ref)
	}
}

// parseBusEvent decodes one event's data. An event with no type is not one.
func parseBusEvent(data []byte) (busEvent, bool) {
	var ev busEvent
	if json.Unmarshal(data, &ev) != nil || ev.Type == "" {
		return busEvent{}, false
	}
	return ev, true
}

// openBus connects to srv's event stream and returns its body once the runtime
// has accepted the connection.
func (d *Driver) openBus(ctx context.Context, srv *server) (io.ReadCloser, error) {
	rctx, cancel := context.WithCancel(ctx)
	timer := time.AfterFunc(d.busConnect, cancel)
	// muster #700, docs/adr/575: a 2.x server's stream lives under /api.
	evPath := "/event"
	if srv.wire == wire2 {
		evPath = "/api/event"
	}
	req, err := http.NewRequestWithContext(rctx, http.MethodGet, srv.baseURL+evPath, nil)
	if err != nil {
		timer.Stop()
		cancel()
		return nil, fmt.Errorf("opencode: building the event request: %w", err)
	}
	req.SetBasicAuth(srv.username, srv.password)
	req.Header.Set("Accept", "text/event-stream")
	started := time.Now()
	resp, err := d.client.Do(req)
	timer.Stop()
	if err != nil {
		// A connection that was accepted and never answered is the signature of a
		// runtime that is alive and stuck (muster #563); the caller leaving is not.
		if ctx.Err() == nil && (rctx.Err() != nil || isTimeout(err)) {
			d.noteTimeout(srv, time.Since(started))
		}
		cancel()
		return nil, &fleet.Error{
			Kind:      fleet.ErrorUnreachable,
			Message:   fmt.Sprintf("no answer from the local opencode server's event bus: %v", err),
			Machine:   d.machine,
			Retryable: true,
		}
	}
	d.noteAnswered(srv) // muster #563: the runtime answered; whatever it said
	switch {
	case resp.StatusCode == http.StatusOK:
		return &busBody{ReadCloser: resp.Body, cancel: cancel}, nil
	case resp.StatusCode == http.StatusUnauthorized:
		resp.Body.Close()
		cancel()
		return nil, &fleet.Error{
			Kind:    fleet.ErrorUnauthorized,
			Message: "opencode: the local server rejected this driver's own credential on its event bus",
			Machine: d.machine,
		}
	case resp.StatusCode == http.StatusNotFound:
		resp.Body.Close()
		cancel()
		// A runtime release with no event bus cannot be asked again into
		// having one: a statement about the substrate (§5.6), not the moment.
		return nil, fmt.Errorf("%w: this opencode server has no event bus (GET %s answered 404)", driver.ErrUnsupported, evPath)
	default:
		resp.Body.Close()
		cancel()
		return nil, &fleet.Error{
			Kind:      fleet.ErrorUnreachable,
			Message:   fmt.Sprintf("opencode: GET %s answered %d", evPath, resp.StatusCode),
			Machine:   d.machine,
			Retryable: true,
		}
	}
}

// busBody ties a response body to the cancel of its request context.
type busBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *busBody) Close() error {
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}

// busEvent is one bus event's envelope.
type busEvent struct {
	Type       string          `json:"type"`
	Properties json.RawMessage `json:"properties"`
}

// busProps is the union of the properties of the events this driver maps. Each
// event type reads only the fields it documents; the rest stay zero.
type busProps struct {
	SessionID string `json:"sessionID"`
	// ParentID rides a session.created whose session is a sub-task's (muster #700):
	// 2.x names the parent on the event, where the 1.x stream left it to a record
	// read to find (recordchild.go).
	ParentID string `json:"parentID"`
	Info     *struct {
		ID string `json:"id"`
	} `json:"info"`
	Status *wireStatus         `json:"status"`
	Error  *wireAssistantError `json:"error"`
}

// readSSE parses a server-sent-events body, calling emit once per event with its
// data. Fields other than data are ignored. An event whose data exceeds
// limit bytes is skipped. It returns when the body ends or errors; a clean
// end is io.EOF.
func readSSE(r io.Reader, limit int, emit func(data []byte)) error {
	br := bufio.NewReaderSize(r, 64<<10)
	var data []byte
	over := false
	for {
		line, err := readBoundedLine(br, limit)
		if err != nil {
			return err
		}
		if len(line) == 0 { // blank line: the event is complete
			if !over && len(data) > 0 {
				emit(data)
			}
			data, over = data[:0], false
			continue
		}
		if line[0] == ':' {
			continue // comment
		}
		field, value, _ := strings.Cut(string(line), ":")
		if field != "data" {
			continue
		}
		value = strings.TrimPrefix(value, " ")
		if over || len(data)+len(value)+1 > limit {
			over = true
			continue
		}
		if len(data) > 0 {
			data = append(data, '\n')
		}
		data = append(data, value...)
	}
}

// readBoundedLine reads one line without its terminator. A line longer than
// limit bytes is consumed in full but returned truncated, so one huge event
// cannot grow memory without bound.
func readBoundedLine(br *bufio.Reader, limit int) ([]byte, error) {
	var line []byte
	for {
		chunk, err := br.ReadSlice('\n')
		if len(line) < limit {
			line = append(line, chunk...)
		}
		switch {
		case err == nil:
			return []byte(strings.TrimRight(string(line), "\r\n")), nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		default:
			return nil, err
		}
	}
}

// handle maps one bus event. It runs on the reader goroutine of its server.
func (s *subscription) handle(srv *server, ev busEvent) {
	if s.watch != nil {
		s.watch(ev)
		return
	}
	// What the driver has read of the server (the status cache, the record head, the
	// server's activity) is the server's, not the subscription's, and was moved by the
	// feed before this event reached any follower (bus.go, dispatch).
	var p busProps
	if len(ev.Properties) > 0 {
		_ = json.Unmarshal(ev.Properties, &p)
	}
	id := p.SessionID
	if strings.HasPrefix(ev.Type, "session.") && id == "" && p.Info != nil {
		id = p.Info.ID // session.* events carry the session as info; message.* carry a MESSAGE here
	}
	if id == "" {
		return
	}
	// muster #700: a sub-task's session is the parent's own work. 2.x names the
	// parent on the child's session.created (docs/adr/575), so the parent can be
	// known without a record read; while the sub-task runs the parent is not idle,
	// whatever the parent's own turn says, and its idle is held until the sub-task
	// ends (subagent, holdIdle). A session with no sub-task is untouched, which is
	// every session until a record read or a session.created has named one.
	if ev.Type == "session.created" && p.ParentID != "" && p.ParentID != id {
		s.d.kids.note(id, p.ParentID)
	}
	if root, moved := s.d.kids.root(id); moved && id != root {
		if s.subagent(srv, id, root, ev, p) {
			return
		}
	}
	known, ok := s.d.wasSeen(id)
	if !ok && busEventMovesRecord(ev.Type) {
		// A sub-task's session is not one this driver holds, and its events name only
		// it. When a record read has found whose sub-task it is, its growth is the
		// growth of the record that holds the call (muster #531).
		if root, moved := s.d.kids.root(id); moved {
			id = root
			known, ok = s.d.wasSeen(id)
		}
	}
	if !ok || known.srv != srv || !s.filter.Matches(id, string(known.cwd)) {
		return
	}
	ref := fleet.SessionRef{Machine: s.d.machine, ID: id, Name: known.name}

	switch ev.Type {
	case "session.status":
		if p.Status == nil {
			return
		}
		switch p.Status.Type {
		case "busy", "retry":
			// A turn that starts supersedes an idle held for a sub-task (muster
			// #700): the session is working again, so the held idle is stale and
			// must not be released when the sub-task ends.
			s.clearHeld(ref)
			key := p.Status.Type
			if p.Status.Type == "retry" {
				key = fmt.Sprintf("retry:%d", p.Status.Attempt)
			}
			st := s.d.stampSince(id, classify(true, *p.Status)) // muster #733
			s.d.sawWorking(id)                                  // muster #426
			s.d.observeStatus(srv, id, true, *p.Status)         // muster #458
			s.state(ref, srv, key, st)
		case "idle":
			if !s.holdIdle(ref, srv) {
				s.idle(ref, srv)
			}
		default:
			// A status type this driver does not know is not mapped into a
			// guessed one; classify would call it unknown, which would claim a
			// change nobody can name.
		}
	case "session.idle":
		if !s.holdIdle(ref, srv) {
			s.idle(ref, srv)
		}
	case "session.error":
		s.failure(ref, srv, p.Error)
	case "permission.asked", "permission.updated", "permission.replied",
		"question.asked", "question.replied", "question.rejected":
		s.permissionChanged(ref, srv)
	case "message.updated", "message.removed", "message.part.updated", "message.part.removed", "message.part.delta":
		// The runtime's record changed (muster #444). A hint to look, never a
		// payload to decode: recordGrew opens a window and the event is minted at
		// its end from the same read Record makes (recordevent.go).
		s.recordGrew(ref)
	case "session.deleted":
		// The runtime's own word that the session is gone, the same authority
		// Close's 404 path acts on (#78).
		s.d.forgetSeen(id)
		if s.d.shared == nil {
			srv.gone.Store(true)
		}
		s.d.discardServer(srv)
		s.d.publish(known, ref, fleet.Event{
			Machine: s.d.machine,
			Kind:    fleet.EventSessionClosed,
			Payload: fleet.SessionStatePayload{Ref: ref, State: s.d.stampSince(id, fleet.InferredState(fleet.StatusDead,
				"the runtime reported the session deleted", nil)), FinalUsage: s.d.finalFor(id)},
		})
	}
}

// subagent handles one event of a sub-task's session, the child of root. The
// sub-task's running and its end are the parent's business, not its own: the
// parent's idle is held while it runs and released when its last sub-task ends
// (muster #700). It reports whether the event was the sub-task's running or its
// end (true) or one the record-reattach below should still see (false), so a
// sub-task's own record growth is reported as the parent's, as before (#531).
func (s *subscription) subagent(srv *server, child, root string, ev busEvent, p busProps) bool {
	switch ev.Type {
	case "session.status":
		if p.Status == nil {
			return false
		}
		switch p.Status.Type {
		case "busy", "retry":
			s.mu.Lock()
			t := s.track[root]
			if t == nil {
				t = &sessionTrack{}
				s.track[root] = t
			}
			if t.kids == nil {
				t.kids = map[string]*server{}
			}
			t.kids[child] = srv
			s.mu.Unlock()
			s.d.endIdleStretch(root) // muster #733: its sub-task is its own work
			return true
		case "idle":
			return s.releaseIdle(srv, root, child)
		}
	case "session.idle":
		return s.releaseIdle(srv, root, child)
	}
	return false
}

// releaseIdle drops a sub-task from root's running set and, when it was the last
// one and root's idle was held for it, releases that idle. A child counts only on
// the server it was seen on (muster #700): the end of a sub-task on another server
// releases nothing, and every entry naming another server is dropped, not held. It
// always reports true: the sub-task's own end is never news of its own.
func (s *subscription) releaseIdle(srv *server, root, child string) bool {
	s.mu.Lock()
	t := s.track[root]
	release := false
	if t != nil {
		if t.kids[child] == srv {
			delete(t.kids, child)
		}
		t.dropStaleKids(srv)
		if len(t.kids) == 0 && t.heldIdle {
			t.heldIdle = false
			release = true
		}
	}
	s.mu.Unlock()
	if !release {
		return true
	}
	if known, ok := s.d.wasSeen(root); ok && known.srv == srv && s.filter.Matches(root, string(known.cwd)) {
		s.idle(fleet.SessionRef{Machine: s.d.machine, ID: root, Name: known.name}, srv)
	}
	return true
}

// holdIdle decides whether an idle state for ref must wait: a session with a
// sub-task still running is not idle, whatever its own turn says, so its idle is
// held until the sub-task's last session ends (releaseIdle). A sub-task counts
// only on the server it was seen on, so a child that died with a replaced runtime
// (muster #513) does not hold the session's idle for ever: entries naming another
// server are dropped here, and only the ones seen on srv remain (muster #700). It
// reports false for a session with no sub-task still running on srv, which is every
// session until a record read or a session.created has named one.
func (s *subscription) holdIdle(ref fleet.SessionRef, srv *server) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.track[ref.ID]
	if t == nil {
		return false
	}
	t.dropStaleKids(srv)
	if len(t.kids) == 0 {
		return false
	}
	t.heldIdle = true
	return true
}

// dropStaleKids removes every sub-task this session has that was seen on a server
// other than srv: those ran on a runtime that is gone, so they cannot be running
// now and must not hold this session's idle (muster #700). The caller holds s.mu.
func (t *sessionTrack) dropStaleKids(srv *server) {
	for child, on := range t.kids {
		if on != srv {
			delete(t.kids, child)
		}
	}
}

// clearHeld drops a held idle for ref: its own turn started again, so the idle
// that was waiting on a sub-task is superseded and must not be released when the
// sub-task ends (muster #700).
func (s *subscription) clearHeld(ref fleet.SessionRef) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t := s.track[ref.ID]; t != nil {
		t.heldIdle = false
	}
}

// permissionChanged answers a permission event for one session: it re-reads the
// session's state and reports it, keyed so that a repeat is not news. A session
// blocked on an ask is keyed by the ask itself (a second, different ask is a new
// fact; the same one re-announced is not). One that is no longer blocked reports
// whatever it is now: working again, or idle if its turn ended meanwhile.
func (s *subscription) permissionChanged(ref fleet.SessionRef, srv *server) {
	s.reportState(ref, srv, false)
}

// reportState is permissionChanged's read and report. announceIdle says whether a
// session found idle is news even though this stream has said nothing of it yet,
// which is the case after a late attach (resync).
func (s *subscription) reportState(ref fleet.SessionRef, srv *server, announceIdle bool) {
	ctx, cancel := context.WithTimeout(s.ctx, busReadTimeout)
	defer cancel()
	st, err := s.d.readState(ctx, ref)
	if err != nil {
		if s.ctx.Err() != nil {
			return
		}
		// Not "nothing changed" (§5.7): the stream cannot say what became of the
		// ask, so it ends as a gap and the service subscribes again from a fresh
		// baseline rather than leave a consumer on a state that may be stale.
		s.fail(&fleet.Error{
			Kind:      fleet.ErrorUnreachable,
			Message:   fmt.Sprintf("the runtime raised a permission or question event and its session state could not be read afterwards (%v); changes after this point were not seen", err),
			Machine:   s.d.machine,
			Retryable: true,
		})
		return
	}
	switch st.Status {
	case fleet.StatusWaitingInput:
		key := "ask"
		if st.Prompt != nil {
			key += ":" + st.Prompt.Nonce
		}
		// The figures State attaches to any live, non-idle session.
		uctx, ucancel := context.WithTimeout(s.ctx, busReadTimeout)
		st.Usage = s.d.usageOf(uctx, srv, ref.ID, false)
		ucancel()
		s.d.sawWorking(ref.ID) // muster #426
		s.state(ref, srv, key, st)
	case fleet.StatusWorking:
		s.d.sawWorking(ref.ID) // muster #426
		s.state(ref, srv, "busy", st)
	case fleet.StatusIdle:
		// Only the end of something this stream already reported. A permission
		// event for a session the stream has said nothing about, found idle, is
		// not a change to announce: there is no earlier state for it to follow.
		s.mu.Lock()
		t := s.track[ref.ID]
		seen := announceIdle || (t != nil && t.last != "")
		s.mu.Unlock()
		if seen {
			s.idle(ref, srv)
		}
	default:
		// dead or unknown: a permission event is not the authority for either,
		// and the events that are (session.deleted, the process ending) say so.
	}
}

// state emits a session.state if it differs from the last one emitted.
func (s *subscription) state(ref fleet.SessionRef, srv *server, key string, st fleet.SessionState) {
	s.mu.Lock()
	t := s.track[ref.ID]
	if t == nil {
		t = &sessionTrack{}
		s.track[ref.ID] = t
	}
	if t.last == key {
		s.mu.Unlock()
		return
	}
	t.last = key
	s.mu.Unlock()
	st.Sandbox = srv.sandbox
	st.MessagingTool = srv.messagingTool()
	s.push(fleet.Event{
		Machine: s.d.machine,
		Kind:    fleet.EventSessionState,
		Payload: fleet.SessionStatePayload{Ref: ref, State: st},
	})
}

// idle emits the idle state a turn ends in. Its LastTurn is the failure the
// runtime reported for that turn, if it did, else what the session's own message
// record says — an error or an answer cut at the model's output limit — the same
// read State makes.
func (s *subscription) idle(ref fleet.SessionRef, srv *server) {
	s.d.observeStatus(srv, ref.ID, false, wireStatus{}) // muster #458
	// muster #733: timed when the end was heard, before the reads below.
	st := s.d.stampSince(ref.ID, classify(false, wireStatus{}))
	s.mu.Lock()
	t := s.track[ref.ID]
	if t != nil && t.last == "idle" {
		s.mu.Unlock()
		return
	}
	var turn *fleet.TurnEnd
	if t != nil {
		turn, t.pending = t.pending, nil
	}
	s.mu.Unlock()

	// muster #426: what this turn's end turned out to be is kept for listings, under
	// the generation read before the reads below so a turn that starts meanwhile wins.
	gen := s.d.turnGen(ref.ID)
	res := turnRead{turn: turn, settled: true}
	if turn == nil {
		ctx, cancel := context.WithTimeout(s.ctx, busReadTimeout)
		res = s.d.turnVerdict(ctx, srv, ref.ID)
		cancel()
	}
	st.LastTurn = res.turn
	s.d.noteTurn(ref.ID, gen, res, true)
	// muster #285: the turn that just ended, with what it spent — this is the
	// turn-end event, and its figures are the same ones State reads.
	ctx, cancel := context.WithTimeout(s.ctx, busReadTimeout)
	st.Usage = s.d.usageOf(ctx, srv, ref.ID, true)
	cancel()
	s.state(ref, srv, "idle", st)
}

// failure records a turn failure the runtime reported. If the session is not
// mid-turn it is emitted at once as an idle state carrying it (a failure before
// any turn began, such as a model the provider does not know); otherwise it
// waits for the idle state that ends the turn.
func (s *subscription) failure(ref fleet.SessionRef, srv *server, e *wireAssistantError) {
	if e == nil {
		return
	}
	turn := s.d.turnFailure(s.ctx, srv, e, time.Now(), true)

	s.mu.Lock()
	t := s.track[ref.ID]
	if t == nil {
		t = &sessionTrack{}
		s.track[ref.ID] = t
	}
	midTurn := t.last == "busy" || strings.HasPrefix(t.last, "retry:")
	if midTurn {
		t.pending = turn
		s.mu.Unlock()
		return
	}
	t.last = "" // a failure is news even to a session already reported idle
	s.mu.Unlock()

	st := s.d.stampSince(ref.ID, classify(false, wireStatus{}))
	st.LastTurn = turn
	s.d.noteTurn(ref.ID, s.d.turnGen(ref.ID), turnRead{turn: turn, settled: true}, true) // muster #426
	s.state(ref, srv, "idle", st)
}

// turnFailure builds the TurnEnd for a failure the runtime reported. The
// runtime's API names a configuration or model error only "UnknownError"; its
// own log names the real one, so when the API's name is that placeholder the
// log's is carried instead (muster #284, session-abstraction §5.8: the
// runtime's account of itself). wait lets a live failure give the log a moment
// to catch up with the bus.
func (d *Driver) turnFailure(ctx context.Context, srv *server, e *wireAssistantError, at time.Time, wait bool) *fleet.TurnEnd {
	name := e.Name
	if name == "" || genericErrorNames[name] {
		var better string
		if wait {
			better = srv.logs.waitErrorName(ctx, at, errorNameWait)
		} else {
			better = srv.logs.errorName(at)
		}
		if better != "" {
			name = better
		}
	}
	reason := name
	if e.Data.Message != "" {
		reason += ": " + e.Data.Message
	}
	retryable := e.Name == "APIError" && e.Data.IsRetryable
	return &fleet.TurnEnd{Outcome: "failed", Reason: reason, Retryable: retryable}
}

// publish hands ev to every open subscription whose filter admits the session,
// and forgets what each remembered about a session that closed.
func (d *Driver) publish(known knownSession, ref fleet.SessionRef, ev fleet.Event) {
	d.subMu.Lock()
	subs := make([]*subscription, 0, len(d.subs))
	for s := range d.subs {
		subs = append(subs, s)
	}
	d.subMu.Unlock()
	for _, s := range subs {
		if !s.filter.Matches(ref.ID, string(known.cwd)) {
			continue
		}
		if ev.Kind == fleet.EventSessionClosed {
			s.mu.Lock()
			delete(s.track, ref.ID)
			s.mu.Unlock()
		}
		s.push(ev)
	}
}

// announceCreated is called by Create once a session exists and before its
// opening prompt is sent. Each admitting subscription connects to the session's
// server first, so the prompt's first change is not missed, then reports the
// session.
func (d *Driver) announceCreated(srv *server, info knownSession, ref fleet.SessionRef) {
	d.subMu.Lock()
	subs := make([]*subscription, 0, len(d.subs))
	for s := range d.subs {
		subs = append(subs, s)
	}
	d.subMu.Unlock()

	started := info.startedAt
	sess := fleet.Session{
		SessionRef: ref,
		StartedAt:  &started,
		Runtime:    d.runtime,
		Cwd:        info.cwd,
		Agent:      fleet.AgentId(info.agent),
		// muster #437: what the create response carries, so the announcement and the
		// response agree — requested, and unresolved until a turn's record shows it.
		Pins:  pinOutcomeFrom(info.specAgent, info.specModel, info.specEffort, turnEvidence{}, "", info.specEffortChecked),
		State: d.stampSince(ref.ID, classify(false, wireStatus{})),
		// muster #378.
		Conversation: info.conversationRef(),
		// muster #1026: the announcement agrees with the create response.
		SleepAfter: sleepAfterOf(info),
	}
	sess.State.Sandbox = srv.sandbox
	sess.State.MessagingTool = srv.messagingTool()
	for _, s := range subs {
		if !s.filter.Matches(ref.ID, string(info.cwd)) {
			continue
		}
		if _, err := s.attachOrRetry(srv); err != nil {
			// Not Create's failure: the session exists. A runtime with no event bus
			// is the one case the subscription cannot follow at all, and says so by
			// ending. A server that merely could not be reached is retried on its
			// own, and its sessions are reported as they stand once it attaches.
			s.fail(err)
			continue
		}
		s.push(fleet.Event{Machine: d.machine, Kind: fleet.EventSessionCreated, Payload: sess})
	}
}

// announceClosed reports a session this driver just closed.
func (d *Driver) announceClosed(srv *server, known knownSession, ref fleet.SessionRef) {
	if d.shared == nil {
		srv.gone.Store(true)
	}
	d.publish(known, ref, fleet.Event{
		Machine: d.machine,
		Kind:    fleet.EventSessionClosed,
		Payload: fleet.SessionStatePayload{Ref: ref, State: d.stampSince(ref.ID, fleet.InferredState(fleet.StatusDead,
			"the session was closed", nil)), FinalUsage: d.finalFor(ref.ID)},
	})
}

// announceProcessGone reports every session on srv as closed, once, when the
// process behind them exited without anyone closing it. The sessions stay in the
// driver's cache, as State and List already report them dead.
func (d *Driver) announceProcessGone(srv *server) {
	if srv.stoppedOnPurpose() {
		return // muster #421: parked on purpose, not gone; muster #513: being replaced
	}
	if !srv.gone.CompareAndSwap(false, true) {
		return
	}
	for id, info := range d.knownIDs() {
		if info.srv != srv {
			continue
		}
		ref := fleet.SessionRef{Machine: d.machine, ID: id, Name: info.name}
		// The process has exited, so nothing more is spent: what is remembered is
		// the figure, though the session stays listed until someone closes it.
		var cred fleet.CredentialKind
		if info.srv != nil {
			cred = info.srv.credential
		}
		d.publish(info, ref, fleet.Event{
			Machine: d.machine,
			Kind:    fleet.EventSessionClosed,
			Payload: fleet.SessionStatePayload{Ref: ref, State: fleet.InferredState(fleet.StatusDead,
				d.exitedEvidence(srv), d.exitTime(srv)), FinalUsage: d.finalOfLive(id, cred)},
		})
	}
}

// exitTime is when the process behind srv exited, for the Since of a dead session
// (muster #626): the client and any reader of the event can tell how long it has been
// gone. nil while the process is unknown or has not exited.
func (d *Driver) exitTime(srv *server) *fleet.Timestamp {
	if srv == nil || srv.proc == nil || !srv.proc.exited() {
		return nil
	}
	at := srv.proc.exitedAt
	return &at
}

// endSubscriptions ends every open stream; Shutdown calls it.
func (d *Driver) endSubscriptions() {
	d.stopFeeds() // muster #563: the connections belong to the driver, so they end with it
	d.subMu.Lock()
	subs := make([]*subscription, 0, len(d.subs))
	for s := range d.subs {
		subs = append(subs, s)
	}
	d.subMu.Unlock()
	for _, s := range subs {
		s.fail(&fleet.Error{Kind: fleet.ErrorUnreachable, Message: "this driver has been shut down", Machine: d.machine})
	}
}
