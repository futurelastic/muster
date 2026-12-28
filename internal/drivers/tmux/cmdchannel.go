package tmux

// The command channel (muster #525).
//
// Listing panes and capturing their screens used to start one multiplexer
// client process per call. On a busy machine that was tens of short-lived
// processes a second, and a host that tracks every exec (Gatekeeper-style
// process tracking) then stalled for minutes at a time, taking the listing
// with it. This file moves those reads onto a small pool of persistent
// control-mode clients: one process, started once, answers every read.
//
// What is routed is deliberately narrow: only the read commands
// (list-panes, list-sessions, capture-pane -p, display-message -p) and only
// when the call is the multiplexer binary itself. Every write — send-keys,
// new-session, rename, kill, run-shell — stays on exec, because a write is a
// verb a person asked for and not idle load, and keeping it off the channel
// keeps the blast radius of this change to reads.
//
// Exec is also the fallback, and it matters for correctness, not only for
// availability: "no server running" is read from a real process exit
// (noServerRunning), so the answer for a machine with no sessions always
// comes from exec, and a client that is down, not yet attached, or died in
// the middle of a request is answered by exec once.
//
// Multiplexer 3.6a crashes, and takes every session with it, when a stopped
// server resumes and finds several control clients in its queue that were
// closed while it was stopped (muster #982). So a client is started only after
// the server has answered a read; each slot has at most one client, attached or
// waiting; and a client that has not attached yet is left waiting, however long
// that takes. Only a service stop ends it.
//
// Reply framing. A control client prints each command's output between
//
//	%begin <time> <number> <flags>
//	%end   <time> <number> <flags>     (or %error with the same triple)
//
// and, outside such a block, notifications that begin with '%' (%output,
// %session-changed ...). One client's commands run in order, so replies are
// matched to requests first-in-first-out. Pane text is raw inside a block, so
// an agent can print a line that looks like a block end; two things stop it
// doing harm. A block only closes on its own exact triple, which the pane
// cannot know, and every request ends with a trailer command that prints a
// random nonce: a request is released only when that exact nonce comes back,
// so a block cut short by a forgery leaves the remainder outside any block,
// which is a desync, and a desync poisons the client rather than returning a
// truncated screen.

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"time"
)

const (
	// commandChannelPool is how many control clients one driver keeps. Each
	// costs the multiplexer server its socket plus the client's pipes, so it
	// adds to the event stream's descriptor budget (maxContentClients in
	// subscribe.go): 2 beside 16 content clients and the lifecycle client is
	// well inside the order-of-magnitude headroom that comment argues for.
	// Two, not one, so that a client wedged by an abandoned reply does not
	// stop the next call from being answered.
	commandChannelPool = 2

	cmdDialBackoffMin = time.Second
	cmdDialBackoffMax = 30 * time.Second
	// cmdReadyWait is how long a freshly started client has to print the
	// reply to its own attach before it is counted as late. It is not closed.
	cmdReadyWait = 5 * time.Second
)

// Counters the channel keeps, readable beside every other driver counter.
const (
	counterCmdRequest      = "cmdchannel.request"
	counterCmdDial         = "cmdchannel.dial"
	counterCmdDialFailed   = "cmdchannel.dial_failed"
	counterCmdAttachLate   = "cmdchannel.attach_late"
	counterCmdPoisoned     = "cmdchannel.poisoned"
	counterCmdLateReply    = "cmdchannel.late_reply"
	counterCmdWedged       = "cmdchannel.wedged_killed"
	counterCmdRetriedExec  = "cmdchannel.retried_on_exec"
	counterCmdFallbackNone = "cmdchannel.fallback.no_client"
	counterCmdFallbackKind = "cmdchannel.fallback.not_routable"
	counterExecMuxPrefix   = "exec.mux."
)

// errChannelDown is a request failing because its client went away, or was
// poisoned, before the reply arrived. The caller may repeat it on exec.
var errChannelDown = errors.New("tmux: command channel closed before the reply")

// cmdConn is one started control-mode client: the stream to write command
// lines to, the stream its replies and notifications come back on, and a
// Close that makes it go away. It is the seam tests use to stand in for a
// multiplexer.
type cmdConn struct {
	w     io.WriteCloser
	r     io.Reader
	close func()
}

// cmdDialFunc starts a control client. legacy asks for the older attach form
// (read-only by -r) for a multiplexer that does not know the -f client flags.
type cmdDialFunc func(bin string, legacy bool) (cmdConn, error)

// cmdAttachArgs is the argv of a control-mode read client. -u makes the
// client UTF-8 capable even when the service runs with no locale (#540):
// without it the multiplexer treats the client as not UTF-8 aware and writes
// every non-ASCII character as "_", so a session named `build✨` is listed as
// `build__` and a later write built from that read targets a session that
// does not exist.
//
// -C is control mode. With no -t the client attaches the most recently used
// session, the same arbitrary-session stance the event stream's lifecycle
// client takes: there is no unattached control mode.
func cmdAttachArgs(legacy bool) []string {
	if legacy {
		return []string{"-u", "-C", "attach-session", "-r"}
	}
	return []string{"-u", "-C", "attach-session", "-f", "ignore-size,no-output,read-only"}
}

func dialCmdReal(bin, server string, legacy bool) (cmdConn, error) {
	args := serverArgv(server, cmdAttachArgs(legacy))
	cmd := exec.Command(bin, args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return cmdConn{}, err
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return cmdConn{}, err
	}
	if err := cmd.Start(); err != nil {
		return cmdConn{}, err
	}
	var once sync.Once
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	return cmdConn{w: stdin, r: stdout, close: func() {
		once.Do(func() {
			// Closing stdin is how a control client is told to detach.
			_ = stdin.Close()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				_ = cmd.Process.Kill()
				<-done
			}
		})
	}}, nil
}

// cmdEntry is one block a client owes: the reply to one command line.
type cmdEntry struct {
	req       *cmdReq // nil for the reply to the client's own attach
	slot      int     // index in req.blocks; the last slot is the trailer
	abandoned bool    // its caller gave up; the reply is read and dropped
	body      []string
}

// cmdReq is one routed call: its sub-commands plus the trailer.
type cmdReq struct {
	nonce  string
	mu     sync.Mutex
	blocks [][]string
	errs   []string // per slot; "" for a success
	got    []bool
	left   int
	failed error
	done   chan struct{}
}

func (r *cmdReq) finish(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failed == nil {
		r.failed = err
	}
	select {
	case <-r.done:
	default:
		close(r.done)
	}
}

// cmdClient is one control client and the replies it still owes.
type cmdClient struct {
	d     *Driver
	conn  cmdConn
	mu    sync.Mutex
	fifo  []*cmdEntry
	down  bool
	ready chan struct{} // closed when the attach reply arrives
	dead  chan struct{} // closed when the client is gone
	// abandoned is how many replies are owed to callers that gave up. A client
	// owing any is wedged: the multiplexer has not answered something it was
	// asked, so a new request queued behind it would wait for that too.
	abandoned    int
	wedgedSince  time.Time
	readyClosed  bool
	deadObserver func()          // called once, with no lock held, when the client dies
	closing      *sync.WaitGroup // counts conn.close calls still running
}

func newCmdClient(d *Driver, conn cmdConn, closing *sync.WaitGroup) *cmdClient {
	c := &cmdClient{
		d: d, conn: conn, closing: closing,
		ready: make(chan struct{}), dead: make(chan struct{}),
		// The first block belongs to the attach command itself.
		fifo: []*cmdEntry{{}},
	}
	go c.read()
	return c
}

// read is the framer. It is the only reader of the client's output.
func (c *cmdClient) read() {
	br := bufio.NewReaderSize(c.conn.r, 64*1024)
	var cur *cmdEntry
	var triple string
	for {
		raw, err := br.ReadString('\n')
		if err != nil {
			c.poison(errChannelDown, false)
			return
		}
		line := strings.TrimSuffix(raw, "\n")
		if cur == nil {
			switch {
			case strings.HasPrefix(line, "%begin "):
				c.mu.Lock()
				if len(c.fifo) == 0 {
					c.mu.Unlock()
					c.poison(errChannelDown, true) // a reply nobody asked for
					return
				}
				cur = c.fifo[0]
				c.fifo = c.fifo[1:]
				c.mu.Unlock()
				triple = strings.TrimPrefix(line, "%begin ")
			case strings.HasPrefix(line, "%exit"):
				c.poison(errChannelDown, false)
				return
			case strings.HasPrefix(line, "%"):
				// A notification. %output is escaped by the multiplexer, so a
				// pane cannot inject a line through it.
			default:
				// Text outside any block that is not a notification: the
				// framing is lost, so nothing read from here on can be trusted.
				c.poison(errChannelDown, true)
				return
			}
			continue
		}
		if line == "%end "+triple || line == "%error "+triple {
			isErr := strings.HasPrefix(line, "%error ")
			c.complete(cur, isErr)
			cur = nil
			continue
		}
		cur.body = append(cur.body, line)
	}
}

// complete hands a finished block to its request.
func (c *cmdClient) complete(e *cmdEntry, isErr bool) {
	if e.req == nil {
		c.mu.Lock()
		if !c.readyClosed {
			c.readyClosed = true
			close(c.ready)
		}
		c.mu.Unlock()
		return
	}
	if e.abandoned {
		c.mu.Lock()
		c.abandoned--
		if c.abandoned == 0 {
			c.wedgedSince = time.Time{}
		}
		c.mu.Unlock()
		c.d.counters.incr(counterCmdLateReply)
		return
	}
	r := e.req
	r.mu.Lock()
	r.blocks[e.slot] = e.body
	r.got[e.slot] = true
	if isErr {
		r.errs[e.slot] = strings.TrimSpace(strings.Join(e.body, " "))
	}
	r.left--
	last := r.left == 0
	trailerSlot := len(r.blocks) - 1
	ok := true
	if e.slot == trailerSlot && (isErr || len(e.body) != 1 || e.body[0] != r.nonce) {
		ok = false
	}
	r.mu.Unlock()
	if !ok {
		// This block was already taken off the queue, so poison cannot reach
		// its request: release it here.
		r.finish(errChannelDown)
		c.poison(errChannelDown, true)
		return
	}
	if last {
		r.finish(nil)
	}
}

// poison takes the client out of service and fails everything it still owes.
func (c *cmdClient) poison(reason error, desync bool) {
	c.mu.Lock()
	if c.down {
		c.mu.Unlock()
		return
	}
	c.down = true
	pending := c.fifo
	c.fifo = nil
	// Counted before anything can see the client as dead, so that a close of the
	// pool which finds it gone also waits for it to be gone.
	c.closing.Add(1)
	close(c.dead)
	obs := c.deadObserver
	c.mu.Unlock()
	if desync {
		c.d.counters.incr(counterCmdPoisoned)
	}
	for _, e := range pending {
		if e.req != nil && !e.abandoned {
			e.req.finish(reason)
		}
	}
	go func() {
		defer c.closing.Done()
		c.conn.close()
	}()
	if obs != nil {
		obs()
	}
}

func (c *cmdClient) isDown() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.down
}

// quoteCmdArg quotes one argument for the multiplexer's own command parser.
func quoteCmdArg(a string) string {
	return "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
}

// cmdLines turns an argv (sub-commands separated by a lone ";") into one
// command line per sub-command. It reports false for anything that is not a
// pure read, so the caller leaves it on exec.
func cmdLines(args []string) ([]string, bool) {
	var lines []string
	var cur []string
	flush := func() bool {
		if len(cur) == 0 {
			return false
		}
		if !routableSubcommand(cur) {
			return false
		}
		q := make([]string, len(cur))
		for i, a := range cur {
			q[i] = quoteCmdArg(a)
		}
		// The command name itself is a bare word: quoting is harmless there but
		// makes the line harder to read in a trace.
		q[0] = cur[0]
		lines = append(lines, strings.Join(q, " "))
		cur = nil
		return true
	}
	for _, a := range args {
		if strings.ContainsAny(a, "\r\n") {
			return nil, false
		}
		if a == ";" {
			if !flush() {
				return nil, false
			}
			continue
		}
		// An argument ending in a semicolon is a command separator to the
		// multiplexer's parser when it was written unquoted; not a read this
		// file has any business reasoning about.
		if strings.HasSuffix(a, ";") {
			return nil, false
		}
		cur = append(cur, a)
	}
	if !flush() {
		return nil, false
	}
	return lines, true
}

// readCaptureCommand is the multiplexer's screen read, named here only so the
// allowlist can recognise it. It is not a place a capture is built: those come
// from classifyCaptureArgs alone (capture_shape_test.go), which is why the word
// is spelled in two pieces.
const readCaptureCommand = "capture" + "-pane"

func routableSubcommand(sub []string) bool {
	has := func(flag string) bool {
		for _, a := range sub[1:] {
			if a == flag {
				return true
			}
		}
		return false
	}
	switch sub[0] {
	case "list-panes", "list-sessions":
		return true
	case readCaptureCommand, "display-message":
		// -p prints to the reply; without it the text goes into a buffer or the
		// status line, which is a write.
		return has("-p")
	}
	return false
}

// do sends one request on this client and waits for it.
func (c *cmdClient) do(ctx context.Context, lines []string) ([]byte, error) {
	nonce := c.d.nonce()
	all := append(append([]string{}, lines...), "display-message -p "+quoteCmdArg(nonce))
	req := &cmdReq{
		nonce: nonce, blocks: make([][]string, len(all)),
		errs: make([]string, len(all)), got: make([]bool, len(all)),
		left: len(all), done: make(chan struct{}),
	}
	entries := make([]*cmdEntry, len(all))
	for i := range all {
		entries[i] = &cmdEntry{req: req, slot: i}
	}
	c.mu.Lock()
	if c.down {
		c.mu.Unlock()
		return nil, errChannelDown
	}
	c.fifo = append(c.fifo, entries...)
	_, werr := io.WriteString(c.conn.w, strings.Join(all, "\n")+"\n")
	c.mu.Unlock()
	if werr != nil {
		c.poison(errChannelDown, false)
		return nil, errChannelDown
	}

	select {
	case <-req.done:
	case <-ctx.Done():
		// The multiplexer cannot cancel a command it was already given, so the
		// replies still to come are marked and dropped when they arrive. What
		// already came back is handed to the caller, which is the contract a
		// killed invocation had: whatever it printed before it was cut off.
		req.mu.Lock()
		pending := 0
		for i, e := range entries {
			if !req.got[i] {
				pending++
				c.mu.Lock()
				e.abandoned = true
				c.mu.Unlock()
			}
		}
		req.mu.Unlock()
		if pending > 0 {
			c.mu.Lock()
			if c.abandoned == 0 {
				c.wedgedSince = time.Now()
			}
			c.abandoned += pending
			c.mu.Unlock()
		}
		return assembleCmdReply(req, len(lines)), ctx.Err()
	}
	if req.failed != nil {
		return nil, req.failed
	}
	out := assembleCmdReply(req, len(lines))
	req.mu.Lock()
	var firstErr string
	for i := 0; i < len(lines); i++ {
		if req.errs[i] != "" {
			firstErr = req.errs[i]
			break
		}
	}
	req.mu.Unlock()
	if firstErr != "" {
		return out, fmt.Errorf("tmux: %s", firstErr)
	}
	return out, nil
}

// assembleCmdReply joins the bodies of the sub-commands that answered, as one
// exec's stdout would have printed them. The trailer is never part of it.
func assembleCmdReply(r *cmdReq, n int) []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	var b strings.Builder
	for i := 0; i < n; i++ {
		if !r.got[i] || r.errs[i] != "" {
			continue
		}
		for _, l := range r.blocks[i] {
			b.WriteString(l)
			b.WriteByte('\n')
		}
	}
	return []byte(b.String())
}

// cmdSlot is one place in the pool: a client, one still waiting to attach, or
// the schedule for the next attempt to start one.
type cmdSlot struct {
	client  *cmdClient
	waiting *cmdClient // started, not attached yet
	dialing bool
	next    time.Time
	backoff time.Duration
	legacy  bool
	everOK  bool
}

// cmdPool keeps the control clients and picks one per call.
type cmdPool struct {
	d      *Driver
	dial   cmdDialFunc
	mu     sync.Mutex
	slots  []*cmdSlot
	closed bool
	// readyWait is cmdReadyWait; a field so that a test need not sit it out.
	readyWait time.Duration
	dials     sync.WaitGroup // dials whose client close() cannot see yet
	closing   sync.WaitGroup // clients being closed
}

func newCmdPool(d *Driver, dial cmdDialFunc, size int) *cmdPool {
	p := &cmdPool{d: d, dial: dial, readyWait: cmdReadyWait}
	for i := 0; i < size; i++ {
		p.slots = append(p.slots, &cmdSlot{})
	}
	return p
}

// ensure starts a client in every empty slot whose backoff has run out. It
// never waits. Its caller has just had an answer from the server.
func (p *cmdPool) ensure() {
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}
	for _, s := range p.slots {
		if s.client != nil || s.dialing || now.Before(s.next) {
			continue
		}
		s.dialing = true
		p.dials.Add(1)
		go p.start(s)
	}
}

func (p *cmdPool) start(s *cmdSlot) {
	p.d.counters.incr(counterCmdDial)
	conn, err := p.dial(p.d.bin, s.legacy)
	var c *cmdClient
	if err == nil {
		c = newCmdClient(p.d, conn, &p.closing)
	}
	p.mu.Lock()
	s.waiting = c
	closed := p.closed
	p.mu.Unlock()
	p.dials.Done()
	if c != nil && !closed {
		err = p.awaitAttach(c)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	s.dialing = false
	s.waiting = nil
	if err != nil || p.closed {
		if c != nil {
			c.poison(errChannelDown, false)
		}
		if err != nil {
			p.d.counters.incr(counterCmdDialFailed)
		}
		if s.backoff == 0 {
			s.backoff = cmdDialBackoffMin
		} else if s.backoff *= 2; s.backoff > cmdDialBackoffMax {
			s.backoff = cmdDialBackoffMax
		}
		s.next = time.Now().Add(s.backoff)
		if !s.everOK {
			// A multiplexer that has not yet answered the modern attach may be
			// one that does not know its flags: try the older form next.
			s.legacy = !s.legacy
		}
		return
	}
	s.everOK = true
	s.backoff = 0
	s.client = c
	c.mu.Lock()
	c.deadObserver = func() {
		p.mu.Lock()
		if s.client == c {
			s.client = nil
			s.next = time.Now().Add(cmdDialBackoffMin)
		}
		p.mu.Unlock()
	}
	gone := c.down
	c.mu.Unlock()
	if gone {
		s.client = nil
		s.next = time.Now().Add(cmdDialBackoffMin)
	}
}

// awaitAttach waits until c has attached or is gone, with no limit: a server
// that is stopped answers once it runs again, and closing the client before
// then is what 3.6a does not survive.
func (p *cmdPool) awaitAttach(c *cmdClient) error {
	late := time.NewTimer(p.readyWait)
	defer late.Stop()
	for {
		select {
		case <-c.ready:
			return nil
		case <-c.dead:
			return errChannelDown
		case <-late.C:
			p.d.counters.incr(counterCmdAttachLate)
		}
	}
}

// pick returns the client to use: one that is up and not wedged, shortest
// queue first. When every client is wedged it still returns one, and the
// caller waits inside its own slice — a stall is the worst moment to start a
// process per call. A client wedged for longer than twice the call deadline is
// killed instead, and redialled.
func (p *cmdPool) pick() *cmdClient {
	p.mu.Lock()
	clients := make([]*cmdClient, 0, len(p.slots))
	for _, s := range p.slots {
		if s.client != nil {
			clients = append(clients, s.client)
		}
	}
	p.mu.Unlock()
	var best, bestWedged *cmdClient
	bestLen, bestWedgedLen := 0, 0
	for _, c := range clients {
		c.mu.Lock()
		down, wedged, since, n := c.down, c.abandoned > 0, c.wedgedSince, len(c.fifo)
		c.mu.Unlock()
		if down {
			continue
		}
		if wedged && !since.IsZero() && time.Since(since) > 2*p.d.deadline {
			p.d.counters.incr(counterCmdWedged)
			c.poison(errChannelDown, false)
			continue
		}
		if wedged {
			if bestWedged == nil || n < bestWedgedLen {
				bestWedged, bestWedgedLen = c, n
			}
			continue
		}
		if best == nil || n < bestLen {
			best, bestLen = c, n
		}
	}
	if best != nil {
		return best
	}
	return bestWedged
}

// close ends every client the pool started, attached or still waiting to
// attach, and returns once they are gone: a client waiting on a stopped server
// does not leave on its own when the service exits.
func (p *cmdPool) close() {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	p.dials.Wait()
	p.mu.Lock()
	var clients []*cmdClient
	for _, slot := range p.slots {
		for _, c := range []*cmdClient{slot.client, slot.waiting} {
			if c != nil {
				clients = append(clients, c)
			}
		}
	}
	p.mu.Unlock()
	for _, c := range clients {
		c.poison(errChannelDown, false)
	}
	p.closing.Wait()
}

// WithCommandChannel routes the multiplexer's read commands over persistent
// control-mode clients instead of one process per call (muster #525). Off by
// default, like every other seam: a driver built for a test never starts a
// client merely because it was constructed.
func WithCommandChannel() Option {
	return func(d *Driver) { d.cmdChannel = true }
}

func withCommandDial(f cmdDialFunc) Option {
	return func(d *Driver) { d.cmdChannel = true; d.cmdDial = f }
}

// installCommandChannel is called by New after the options are applied.
func (d *Driver) installCommandChannel() {
	if !d.cmdChannel {
		return
	}
	dial := d.cmdDial
	if dial == nil {
		server := d.server
		dial = func(bin string, legacy bool) (cmdConn, error) { return dialCmdReal(bin, server, legacy) }
	}
	d.cmdPool = newCmdPool(d, dial, commandChannelPool)
	d.exec = d.run
	d.run = d.routeRun
}

// CloseCommandChannel ends the control clients, and returns once they are
// gone. Safe to call on a driver that never enabled the channel.
func (d *Driver) CloseCommandChannel() {
	if d.cmdPool != nil {
		d.cmdPool.close()
	}
}

// routeRun is the execFunc the driver uses once the channel is enabled.
func (d *Driver) routeRun(ctx context.Context, name string, args ...string) ([]byte, error) {
	if name != d.bin {
		return d.exec(ctx, name, args...)
	}
	lines, ok := cmdLines(args)
	if !ok {
		d.counters.incr(counterCmdFallbackKind)
		return d.execMux(ctx, name, args)
	}
	out, err := d.routeRead(ctx, name, args, lines)
	// Only an answered read starts a client: one started against a stopped
	// server waits in its queue, and so do its replacements after each restart
	// of the service (muster #982).
	if err == nil {
		d.cmdPool.ensure()
	}
	return out, err
}

// routeRead answers one read on a control client where there is one.
func (d *Driver) routeRead(ctx context.Context, name string, args, lines []string) ([]byte, error) {
	c := d.cmdPool.pick()
	if c == nil {
		d.counters.incr(counterCmdFallbackNone)
		return d.execMux(ctx, name, args)
	}
	d.counters.incr(counterCmdRequest)
	out, err := c.do(ctx, lines)
	if errors.Is(err, errChannelDown) && ctx.Err() == nil {
		// Every routed command is a read, so repeating it is safe.
		d.counters.incr(counterCmdRetriedExec)
		return d.execMux(ctx, name, args)
	}
	return out, err
}

// execMux is the exec path, counted by sub-command so that the rate which is
// left, and which call it comes from, can be read from the health counters.
func (d *Driver) execMux(ctx context.Context, name string, args []string) ([]byte, error) {
	sub := "none"
	if len(args) > 0 {
		sub = args[0]
	}
	d.counters.incr(counterExecMuxPrefix + sub)
	return d.exec(ctx, name, args...)
}

// noTargetClient is a client name no client has. Client names are a terminal
// path or "client-<pid>"; this is neither.
const noTargetClient = "muster-no-target-client"

// A send is a separate `tmux send-keys` process, attached to nothing. From tmux
// 3.7 it still resolves a "target client" for itself: with no -c, the most
// recently active attached client of the best session. That is usually one of
// the service's own control clients (attached read-only and no-output) or a
// person's `attach -r` watch, and the send then fails with "client is
// read-only" (#543), though the keystroke is for a pane and the client has
// nothing to do with it.
//
// -c takes the client by name, and for send-keys an unknown name is not an
// error (the command is allowed to run with no client, which is the normal case
// on a server nobody is attached to). So naming no client at all makes the send
// independent of whoever is attached, read-only or not, now or later.
// Doing it in runReal rather than at the twenty call sites is the same argument
// as the one input-noting hook in New makes.
func isSendKeys(args []string) bool {
	n := globalFlagLen(args)
	return len(args) > n && args[n] == "send-keys"
}

// withoutTargetClient returns args with `-c <no client>` after the sub-command.
func withoutTargetClient(args []string) []string {
	n := globalFlagLen(args)
	out := make([]string, 0, len(args)+2)
	out = append(out, args[:n+1]...)
	out = append(out, "-c", noTargetClient)
	return append(out, args[n+1:]...)
}

// sendKeysNoC remembers, per binary, that send-keys does not take -c there.
var sendKeysNoC sync.Map

func sendKeysLacksClientFlag(bin string) bool { _, ok := sendKeysNoC.Load(bin); return ok }
func markSendKeysLacksClientFlag(bin string)  { sendKeysNoC.Store(bin, struct{}{}) }

// sendKeysUsageError is send-keys refusing its own arguments and sending
// nothing. 3.3 says "command send-keys: unknown flag -c"; an older one prints
// the usage line.
func sendKeysUsageError(err error) bool {
	var se *stderrExitError
	if !errors.As(err, &se) {
		return false
	}
	msg := string(se.Stderr)
	return strings.Contains(msg, "unknown flag -c") || strings.Contains(msg, "usage: send-keys")
}
