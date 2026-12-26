package keeper

import (
	"bufio"
	"bytes"
	"net"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"
)

// conn is one service connection. Only one is attached at a time; a second
// valid attach replaces the first (ADR 890 § 7).
type conn struct {
	k    *keeper
	c    net.Conn
	w    *bufio.Writer
	mu   sync.Mutex
	done chan struct{}
	once sync.Once

	from     uint64
	attached bool
}

func newConn(k *keeper, c net.Conn) *conn {
	return &conn{k: k, c: c, w: bufio.NewWriter(c), done: make(chan struct{})}
}

func (cn *conn) send(f Frame, body, rec []byte) error {
	cn.mu.Lock()
	defer cn.mu.Unlock()
	if err := writeFrame(cn.w, f, body, rec); err != nil {
		return err
	}
	return cn.w.Flush()
}

func (cn *conn) close() {
	cn.once.Do(func() {
		close(cn.done)
		_ = cn.c.Close()
	})
}

// serve runs the keeper: accept connections, and end on stop or 30 s after the
// agent exits. The listener was made before the agent started.
func (k *keeper) serve() error {
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, syscall.SIGTERM)
	signal.Ignore(syscall.SIGHUP, syscall.SIGPIPE)
	go func() {
		<-sigs
		k.doStop(k.cfg.GraceMs)
		k.shutdown()
	}()

	go k.writeLoop()
	go k.readAgent()
	go k.readStderr()
	go k.waitAgent()

	done := make(chan struct{})
	go func() {
		for {
			c, err := k.ln.Accept()
			if err != nil {
				close(done)
				return
			}
			go k.handle(c)
		}
	}()
	<-done
	return nil
}

func filepathDir(p string) string {
	for i := len(p) - 1; i >= 0; i-- {
		if p[i] == '/' {
			return p[:i]
		}
	}
	return "."
}

// shutdown ends every connection, closes the listener (so serve returns) and
// removes the socket. It is safe to call more than once.
func (k *keeper) shutdown() {
	k.shutOnce.Do(func() {
		k.mu.Lock()
		k.closed = true
		for cn := range k.streams {
			cn.send(Frame{K: kBye, Reason: "stopping"}, nil, nil)
			cn.close()
		}
		k.streams = map[*conn]struct{}{}
		ln := k.ln
		k.mu.Unlock()
		if ln != nil {
			_ = ln.Close()
		}
		_ = os.Remove(k.socket)
	})
}

func (k *keeper) handle(c net.Conn) {
	cn := newConn(k, c)
	defer cn.close()
	if err := cn.send(k.hello(), nil, nil); err != nil {
		return
	}

	br := bufio.NewReader(c)
	// Until a valid attach, only attach is allowed, and the connection is
	// short-lived.
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	f, _, _, err := readFrame(br)
	if err != nil {
		return
	}
	if f.K != kAttach {
		_ = cn.send(Frame{K: kBye, Reason: "bad-message"}, nil, nil)
		return
	}
	if !offers(f.Protocol) {
		_ = cn.send(Frame{K: kBye, Reason: "bad-message"}, nil, nil)
		return
	}
	if f.From > k.j.last()+1 {
		_ = cn.send(Frame{K: kBye, Reason: "bad-cursor"}, nil, nil)
		return
	}
	_ = c.SetReadDeadline(time.Time{})
	k.attach(cn, f.From)

	for {
		f, body, rec, err := readFrame(br)
		if err != nil {
			return
		}
		if k.dispatch(cn, f, body, rec) {
			return
		}
	}
}

func offers(v int) bool { return v == Protocol }

// attach makes cn the live connection, cutting off whatever was there.
func (k *keeper) attach(cn *conn, from uint64) {
	k.mu.Lock()
	for prev := range k.streams {
		_ = prev.send(Frame{K: kBye, Reason: "replaced"}, nil, nil)
		prev.close()
	}
	k.streams = map[*conn]struct{}{cn: {}}
	k.drainQueueLocked()
	last := k.j.last()
	writing := k.writing
	k.mu.Unlock()

	cn.from = from
	cn.attached = true
	_ = cn.send(Frame{K: kAttached, Last: last, Writing: writing}, nil, nil)
	if tail := k.stderrMasked(); tail != nil {
		_ = cn.send(Frame{K: kStderr}, tail, nil)
	}
	go k.stream(cn)
}

// stderrMasked returns the agent's standard-error tail, masked and cut, or nil
// if the agent has not exited. Replacement comes before the cut (ADR 890 § 4).
func (k *keeper) stderrMasked() []byte {
	k.mu.Lock()
	exited := k.exited != nil
	raw := append([]byte(nil), k.stderr...)
	k.mu.Unlock()
	if !exited || len(raw) == 0 {
		return nil
	}
	masked := maskBytes(raw, k.snapshotMasks())
	const keep = 4096
	if len(masked) > keep {
		masked = masked[len(masked)-keep:]
	}
	return masked
}

func (k *keeper) drainQueueLocked() {
	for {
		select {
		case <-k.sends:
		default:
			return
		}
	}
}

// dispatch handles one message on an attached connection. It returns true when
// the connection should end.
func (k *keeper) dispatch(cn *conn, f Frame, body, rec []byte) bool {
	switch f.K {
	case kSend:
		k.handleSend(cn, f, body, rec)
	case kTrim:
		last := k.j.last()
		if f.Through > last {
			_ = cn.send(Frame{K: kBye, Reason: "bad-cursor"}, nil, nil)
			return true
		}
		ec := ""
		if err := k.j.trim(f.Through); err != nil {
			ec = "journal"
		}
		_ = cn.send(Frame{K: kTrimmed, Through: f.Through, Error: ec}, nil, nil)
	case kStop:
		k.doStop(f.GraceMs)
		_ = cn.send(Frame{K: kBye, Reason: "stopping"}, nil, nil)
		k.shutdown()
		return true
	default:
		if f.ID != "" {
			_ = cn.send(Frame{K: kResult, ID: f.ID, Error: "unknown"}, nil, nil)
		}
	}
	return false
}

func (k *keeper) handleSend(cn *conn, f Frame, body, rec []byte) {
	fail := func(code string) { _ = cn.send(Frame{K: kResult, ID: f.ID, Error: code}, nil, nil) }
	switch {
	case bytes.IndexByte(body, '\n') >= 0:
		fail("bad-line")
		return
	case int64(len(body)) > k.cfg.MaxLine:
		fail("too-large")
		return
	}
	if !k.checkMask(f.Mask, rec) {
		fail("mask")
		return
	}
	if k.isClosed() {
		fail("closed")
		return
	}
	p := &pending{id: f.ID, line: append([]byte(nil), body...), mask: f.Mask}
	if rec != nil {
		p.rec = append([]byte(nil), rec...)
	}
	select {
	case k.sends <- p:
	default:
		fail("busy")
	}
}

// checkMask refuses a recorded form that still contains one of the send's own
// values (ADR 890 § 4, fails closed).
func (k *keeper) checkMask(masks []Mask, rec []byte) bool {
	if rec == nil {
		return true
	}
	for _, m := range masks {
		if len(m.Value) < minMaskLen || m.Value == "" {
			continue
		}
		if bytes.Contains(rec, []byte(m.Value)) {
			return false
		}
	}
	return true
}

func (k *keeper) isClosed() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.closed
}

// writeLoop moves waiting lines to the agent, one at a time, recording each
// turn's outcome. The `in` record is appended under the state lock, so a
// cut-off sees either a recorded line or a dropped one, never a gap.
func (k *keeper) writeLoop() {
	for p := range k.sends {
		k.writeOne(p)
	}
}

func (k *keeper) writeOne(p *pending) {
	k.addMasks(p.mask)
	body := k.recordMasked(p.rec, p.line)
	seq, err := k.appendRetry(kIn, Frame{ID: p.id}, body)
	if err != nil {
		// The journal could not be written; the line is dropped rather than
		// forwarded unrecorded.
		return
	}
	k.mu.Lock()
	k.writing = &seq
	agent := k.agent
	k.mu.Unlock()
	if agent == nil {
		return
	}
	_, werr := agent.stdin.Write(append(append([]byte(nil), p.line...), '\n'))
	k.mu.Lock()
	if werr != nil {
		k.j.append(kFail, Frame{Of: seq, Error: werr.Error()}, nil)
	} else {
		k.j.append(kSent, Frame{Of: seq}, nil)
	}
	k.writing = nil
	k.mu.Unlock()
}

// appendRetry appends a record, retrying while the journal cannot be written
// and reporting `status blocked` in the meantime.
func (k *keeper) appendRetry(kind string, head Frame, body []byte) (uint64, error) {
	for {
		seq, err := k.j.appendErr(kind, head, body)
		if err == nil {
			k.setBlocked(false)
			return seq, nil
		}
		k.setBlocked(true)
		time.Sleep(100 * time.Millisecond)
		if k.isClosed() {
			return 0, err
		}
	}
}

func (k *keeper) setBlocked(v bool) {
	k.mu.Lock()
	was := k.blocked
	k.blocked = v
	conns := make([]*conn, 0, len(k.streams))
	for cn := range k.streams {
		conns = append(conns, cn)
	}
	k.mu.Unlock()
	if was == v {
		return
	}
	for _, cn := range conns {
		_ = cn.send(Frame{K: kStatus, Blocked: &v}, nil, nil)
	}
}

// readAgent reads the agent's standard output and records every line, masked.
func (k *keeper) readAgent() {
	if k.agent == nil {
		return
	}
	br := bufio.NewReaderSize(k.agent.stdout, 64*1024)
	for {
		data, over, size, err := readLine(br, k.cfg.MaxLine)
		if err != nil {
			return
		}
		if over {
			if _, err := k.appendRetry(kCut, Frame{Size: size}, maskBytes(data, k.snapshotMasks())); err != nil {
				return
			}
		} else {
			if _, err := k.appendRetry(kOut, Frame{}, maskBytes(data, k.snapshotMasks())); err != nil {
				return
			}
		}
	}
}

// stderrTail bounds how much of the agent's standard error is kept to send to a
// service that asks after the exit. It is never on disk (ADR 890 § 4).
const stderrTail = 8 << 10

// readStderr drains the agent's standard error, keeping a masked tail. Draining
// it also keeps the agent from blocking on a full pipe.
func (k *keeper) readStderr() {
	if k.agent == nil || k.agent.stderr == nil {
		return
	}
	buf := make([]byte, 4096)
	for {
		n, err := k.agent.stderr.Read(buf)
		if n > 0 {
			k.mu.Lock()
			k.stderr = append(k.stderr, buf[:n]...)
			if len(k.stderr) > stderrTail {
				k.stderr = k.stderr[len(k.stderr)-stderrTail:]
			}
			k.mu.Unlock()
		}
		if err != nil {
			return
		}
	}
}

// waitAgent reaps the agent, records its exit, and keeps the keeper up to 30 s
// for a service that has not yet been sent it.
func (k *keeper) waitAgent() {
	if k.agent == nil {
		return
	}
	werr := k.agent.wait()
	exit := exitOf(werr)
	k.mu.Lock()
	k.exited = &exit
	k.run.Exit = &exit
	run := k.run
	k.mu.Unlock()
	_ = writeRun(k.dir, run)
	k.j.append(kExit, Frame{Exited: &exit}, nil)
	time.Sleep(30 * time.Second)
	k.shutdown()
}

// stream sends journal records to cn, old first then new, emitting `live` after
// the replay and `drop` when the floor has overtaken the cursor.
func (k *keeper) stream(cn *conn) {
	cursor := cn.from
	live := false
	for {
		ch := k.j.changed()
		v := k.j.versionNow()

		fl := k.j.floorSnapshot()
		if cursor <= fl.Through {
			_ = cn.send(Frame{K: kDrop, Through: fl.Through, Trimmed: fl.Trimmed, Lines: fl.Lines, Bytes: fl.Bytes}, nil, nil)
			cursor = fl.Through + 1
		}
		recs, _ := k.j.since(cursor)
		for _, r := range recs {
			if err := cn.send(recordFrame(r), r.Body, nil); err != nil {
				return
			}
			cursor = r.Seq + 1
		}
		if !live {
			_ = cn.send(Frame{K: kLive, Last: k.j.last()}, nil, nil)
			live = true
		}
		if k.j.versionNow() != v {
			continue
		}
		select {
		case <-ch:
		case <-cn.done:
			return
		}
	}
}

// doStop closes the agent's input, then stops its group, waiting is the caller's
// business. It is safe to call more than once.
func (k *keeper) doStop(graceMs int) {
	k.mu.Lock()
	agent := k.agent
	k.mu.Unlock()
	if agent == nil {
		return
	}
	if agent.stdin != nil {
		_ = agent.stdin.Close()
	}
	_ = killGroupTerm(agent.pgrp)
	if graceMs <= 0 {
		graceMs = k.cfg.GraceMs
	}
	deadline := time.Now().Add(time.Duration(graceMs) * time.Millisecond)
	for time.Now().Before(deadline) {
		if !groupAlive(agent.pgrp) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = killGroupKill(agent.pgrp)
}
