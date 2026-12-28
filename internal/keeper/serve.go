package keeper

import (
	"bufio"
	"bytes"
	"errors"
	"io/fs"
	"net"
	"os"
	"slices"
	"sync"
	"time"
)

const (
	// attachWait is how long a connection may stay without a valid attach, and
	// maxOpened how many of those there may be.
	attachWait = 10 * time.Second
	maxOpened  = 16
	// maxAnswers is how many answers may wait for a service that does not read
	// them before its own messages are left unread.
	maxAnswers = 64
	// partWait bounds the last words to a connection that is being ended.
	partWait = 2 * time.Second
	// exitWait is how long a keeper stays after the agent's exit for a service
	// that has not been sent it.
	exitWait = 30 * time.Second
	// retryEvery is how often a record that could not be written is tried again.
	retryEvery = 100 * time.Millisecond
	// recordWait is how long a stopped keeper goes on trying to record the exit.
	recordWait = 3 * time.Second
)

// Why a connection is ended (`bye`).
const (
	byeReplaced   = "replaced"
	byeBadCursor  = "bad-cursor"
	byeBadMessage = "bad-message"
	byeStopping   = "stopping"
)

// serve runs the keeper until its agent is gone and the last word is said.
func (k *keeper) serve(term <-chan os.Signal) {
	go func() {
		<-term
		k.stop(0)
	}()

	lines, tail, written := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() { defer close(lines); k.readAgent() }()
	go func() { defer close(tail); k.readStderr() }()
	go func() { defer close(written); k.writeLoop() }()
	go k.waitAgent(lines, tail, written)
	go k.accept()
	<-k.done
}

func (k *keeper) accept() {
	for {
		c, err := k.ln.Accept()
		if err != nil {
			select {
			case <-k.done:
				return
			case <-time.After(retryEvery): // out of files, for one
				if errors.Is(err, net.ErrClosed) {
					return
				}
				continue
			}
		}
		go k.handle(c)
	}
}

// ---- One connection.

// conn is one service connection. Once attached, a goroutine of its own is the
// only one that writes to it, so nothing else in the keeper ever waits for a
// service to read.
type conn struct {
	c net.Conn

	mu      sync.Mutex
	answers []Frame // messages that are not journal records
	blocked *bool   // the newest journal state it has not been told
	bye     string  // why it is being ended, "" while it is not

	wake chan struct{} // something above changed
	room chan struct{} // answers were taken
	over chan struct{} // closed when the writer has ended
}

func newConn(c net.Conn) *conn {
	return &conn{c: c, wake: make(chan struct{}, 1), room: make(chan struct{}, 1), over: make(chan struct{})}
}

func nudge(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (cn *conn) answer(f Frame) {
	cn.mu.Lock()
	cn.answers = append(cn.answers, f)
	cn.mu.Unlock()
	nudge(cn.wake)
}

func (cn *conn) refuse(id, code string) { cn.answer(Frame{K: kResult, ID: id, Error: code}) }

func (cn *conn) setBlocked(v bool) {
	cn.mu.Lock()
	cn.blocked = &v
	cn.mu.Unlock()
	nudge(cn.wake)
}

// end asks the writer to finish: at once when replaced or refused, after the rest
// of the journal when the keeper is stopping. The first reason stands.
func (cn *conn) end(reason string) {
	cn.mu.Lock()
	if cn.bye == "" {
		cn.bye = reason
		_ = cn.c.SetWriteDeadline(time.Now().Add(partWait))
	}
	cn.mu.Unlock()
	nudge(cn.wake)
}

// waitRoom holds the connection's own reading back while its answers pile up.
func (cn *conn) waitRoom() {
	for {
		cn.mu.Lock()
		full := len(cn.answers) >= maxAnswers
		cn.mu.Unlock()
		if !full {
			return
		}
		select {
		case <-cn.room:
		case <-cn.over:
			return
		}
	}
}

// takeOut hands the writer everything there is to say besides the journal.
func (cn *conn) takeOut() (out []Frame, bye string) {
	cn.mu.Lock()
	defer cn.mu.Unlock()
	out, cn.answers = cn.answers, nil
	if cn.blocked != nil {
		out = append(out, Frame{K: kStatus, Blocked: cn.blocked})
		cn.blocked = nil
	}
	nudge(cn.room)
	return out, cn.bye
}

// handle serves one connection. Connecting changes nothing: until a valid attach
// it is sent hello and can do nothing else, and ending it ends nothing else.
func (k *keeper) handle(c net.Conn) {
	cn := newConn(c)
	defer c.Close()
	k.mu.Lock()
	if k.closed || len(k.opened) >= maxOpened {
		k.mu.Unlock()
		return
	}
	k.opened[cn] = struct{}{}
	k.mu.Unlock()
	forget := func() {
		k.mu.Lock()
		delete(k.opened, cn)
		k.mu.Unlock()
	}

	_ = c.SetDeadline(time.Now().Add(attachWait))
	br := bufio.NewReader(c)
	refused := ""
	var from uint64
	if err := writeFrame(c, k.hello(), nil, nil); err != nil {
		forget()
		return
	}
	f, err := readHead(br)
	switch {
	case err != nil && !errors.Is(err, errBadFrame):
		forget()
		return // it went away, or never spoke
	case err != nil || f.K != kAttach || f.N != 0 || f.R != nil || !slices.Contains(protocols, f.Protocol):
		refused = byeBadMessage
	case f.From > k.j.last()+1:
		refused = byeBadCursor
	default:
		from = f.From
	}
	forget()
	if refused != "" {
		_ = writeFrame(c, Frame{K: kBye, Reason: refused}, nil, nil)
		return
	}
	_ = c.SetDeadline(time.Time{})
	if !k.attach(cn, from) {
		_ = writeFrame(c, Frame{K: kBye, Reason: byeStopping}, nil, nil)
		return
	}

	for {
		cn.waitRoom()
		f, body, rec, over, err := k.readMessage(br)
		if err != nil {
			if errors.Is(err, errBadFrame) {
				cn.end(byeBadMessage)
				<-cn.over
			}
			// The service went away. That discards nothing: what it sent is still
			// written, until another one attaches.
			return
		}
		if !k.dispatch(cn, f, body, rec, over) {
			<-cn.over
			return
		}
	}
}

// readMessage reads one message of an attached connection. A body longer than any
// line may be is passed over, not held.
func (k *keeper) readMessage(br *bufio.Reader) (f Frame, body, rec []byte, over bool, err error) {
	f, err = readHead(br)
	if err != nil {
		return f, nil, nil, false, err
	}
	if f.N > k.cfg.MaxLine || f.recLen() > k.cfg.MaxLine {
		return f, nil, nil, true, skipBody(br, f)
	}
	body, rec, err = readBody(br, f)
	return f, body, rec, false, err
}

// hello is the opening snapshot. Nothing about a line is decided from it.
func (k *keeper) hello() Frame {
	first, last := k.j.floorNow().Through+1, k.j.last()
	k.mu.Lock()
	defer k.mu.Unlock()
	return Frame{
		K: kHello, Protocols: protocols,
		Run: k.run.Run, Pid: os.Getpid(), Build: Build, Agent: k.run.Agent,
		First: first, Last: last, Exited: k.run.Exit,
	}
}

// attach makes cn the live connection. In this one step the old connection stops
// being read, its waiting lines are dropped, and the newest sequence number and
// the line being written are taken: a line is either in the journal up to `last`
// or will never be.
func (k *keeper) attach(cn *conn, from uint64) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.closed {
		return false
	}
	if k.cur != nil {
		k.cur.end(byeReplaced)
	}
	k.cur = cn
	k.waiting = nil
	first := Frame{K: kAttached, Last: k.j.last()}
	if k.writing != nil {
		seq := *k.writing
		first.Writing = &seq
	}
	if k.blocked {
		cn.setBlocked(true)
	}
	go k.stream(cn, first, from)
	return true
}

// stream is the one goroutine that writes to an attached connection. Records come
// from the journal's files, old ones first and new ones as they are written, so
// there is no gap between the two, no queue that grows, and a slow service slows
// only itself.
func (k *keeper) stream(cn *conn, first Frame, from uint64) {
	defer close(cn.over)
	defer cn.c.Close()
	w := bufio.NewWriterSize(cn.c, 32<<10)
	r := k.j.reader(from)
	defer r.close()
	if writeFrame(w, first, nil, nil) != nil {
		return
	}
	live, tailSent := false, false
	for {
		changed := k.j.changed()
		out, bye := cn.takeOut()
		for _, f := range out {
			if writeFrame(w, f, nil, nil) != nil {
				return
			}
		}
		caughtUp := false
		if bye == "" || bye == byeStopping {
			_, raw, gone, err := r.read()
			switch {
			case errors.Is(err, errCaughtUp):
				caughtUp = true
			case err != nil:
				return // the files cannot be read; the service sees the stream end
			case gone != nil:
				err = writeFrame(w, Frame{K: kDrop, Through: gone.Through, Trimmed: gone.Trimmed, Lines: gone.Lines, Bytes: gone.Bytes}, nil, nil)
			default:
				_, err = w.Write(raw)
			}
			if !caughtUp {
				if err != nil {
					return
				}
				continue
			}
			if !live {
				live = true
				if writeFrame(w, Frame{K: kLive, Last: r.next - 1}, nil, nil) != nil {
					return
				}
			}
			if exit := k.exitRecord(); exit != 0 && r.next > exit && !tailSent {
				tailSent = true
				if tail := k.stderrTail(); len(tail) > 0 && writeFrame(w, Frame{K: kStderr}, tail, nil) != nil {
					return
				}
				if w.Flush() != nil {
					return
				}
				k.tellOnce.Do(func() { close(k.told) })
			}
		}
		if bye != "" {
			_ = writeFrame(w, Frame{K: kBye, Reason: bye}, nil, nil)
			_ = w.Flush()
			return
		}
		if w.Flush() != nil {
			return
		}
		select {
		case <-changed:
		case <-cn.wake:
		}
	}
}

func (k *keeper) exitRecord() uint64 {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.exitSeq
}

// dispatch handles one message on an attached connection. It answers false when
// the connection is over. A replaced connection may still have messages in its
// buffer; each case looks again, under the state lock, whether it is the live one.
func (k *keeper) dispatch(cn *conn, f Frame, body, rec []byte, over bool) bool {
	switch f.K {
	case kSend:
		if f.ID == "" {
			cn.end(byeBadMessage)
			return false
		}
		return k.takeLine(cn, f, body, rec, over)
	case kTrim:
		return k.trim(cn, f.Through)
	case kStop:
		k.mu.Lock()
		live := k.cur == cn
		k.mu.Unlock()
		if live {
			go k.stop(f.GraceMs)
		}
		return live
	default:
		if f.ID != "" {
			cn.refuse(f.ID, "unknown")
		}
		return true
	}
}

func (k *keeper) trim(cn *conn, through uint64) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.cur != cn {
		return false
	}
	if through > k.j.last() {
		cn.end(byeBadCursor)
		return false
	}
	done := Frame{K: kTrimmed, Through: through}
	if err := k.j.trim(through); err != nil {
		done.Error = codeJournal
	}
	cn.answer(done)
	return true
}

// ---- Lines to the agent.

// takeLine puts one line behind the ones that wait, or refuses it. It is not in
// the journal until its turn comes.
func (k *keeper) takeLine(cn *conn, f Frame, body, rec []byte, over bool) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.cur != cn {
		return false
	}
	held := int64(len(body))
	for _, p := range k.waiting {
		held += int64(len(p.line))
	}
	switch {
	case over:
		cn.refuse(f.ID, "too-large")
	case bytes.IndexByte(body, '\n') >= 0 || bytes.IndexByte(rec, '\n') >= 0:
		cn.refuse(f.ID, "bad-line")
	case holdsSecret(rec, f.Mask):
		cn.refuse(f.ID, "mask")
	case k.ending:
		cn.refuse(f.ID, "closed")
	case len(k.waiting) >= k.cfg.MaxWaiting || (len(k.waiting) > 0 && held > k.cfg.MaxLine):
		cn.refuse(f.ID, "busy")
	default:
		k.waiting = append(k.waiting, &pending{from: cn, id: f.ID, line: body, rec: rec, mask: f.Mask})
		k.turn.Signal()
	}
	return true
}

// writeLoop gives the agent the waiting lines, one at a time. It ends when no
// more will be written.
func (k *keeper) writeLoop() {
	for {
		p, seq, ok := k.nextLine()
		if !ok {
			return
		}
		_, werr := k.agent.stdin.Write(append(p.line, '\n'))
		k.retry(func() error {
			k.mu.Lock()
			defer k.mu.Unlock()
			outcome, head := kSent, Frame{Of: seq}
			if werr != nil {
				outcome, head.Error = kFail, werr.Error()
			}
			if _, err := k.j.append(outcome, head, nil); err != nil {
				return err // it stays `writing` until its outcome is recorded
			}
			k.writing = nil
			return nil
		})
	}
}

// nextLine waits for a line's turn and records it. Taking it from the queue and
// recording it are one step under the state lock, so no cut-off falls between
// them. A line that cannot be recorded is refused and never written.
func (k *keeper) nextLine() (*pending, uint64, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	for {
		for len(k.waiting) == 0 && !k.ending {
			k.turn.Wait()
		}
		if k.ending {
			return nil, 0, false
		}
		p := k.waiting[0]
		k.waiting = k.waiting[1:]
		k.addMasksLocked(p.mask)
		record := p.rec
		if record == nil {
			record = p.line
		}
		seq, err := k.j.append(kIn, Frame{ID: p.id}, maskBytes(record, k.masks))
		if err == nil {
			k.setBlockedLocked(false)
			k.writing = &seq
			return p, seq, true
		}
		if errors.Is(err, errBodyTooLarge) {
			p.from.refuse(p.id, "too-large")
			continue
		}
		p.from.refuse(p.id, codeJournal)
		k.setBlockedLocked(true)
	}
}

// ---- The journal cannot be written.

// retry tries to record something until it succeeds, the service being told that
// the journal is blocked meanwhile. It answers false when the keeper is ending
// and has waited long enough.
func (k *keeper) retry(record func() error) bool {
	k.retrying.Add(1)
	defer k.retrying.Add(-1)
	for {
		since := k.refusalsSoFar()
		err := record()
		k.mu.Lock()
		if err != nil {
			k.setBlockedLocked(true)
		} else {
			k.unblockLocked(since)
		}
		k.mu.Unlock()
		if err == nil {
			return true
		}
		if k.deserted() {
			return false
		}
		select {
		case <-k.giveUp:
			return false
		case <-time.After(retryEvery):
		}
	}
}

func (k *keeper) setBlockedLocked(v bool) {
	if v {
		k.refusals++ // counted while blocked too: see unblockLocked
	}
	if k.blocked == v {
		return
	}
	k.blocked = v
	if k.cur != nil {
		k.cur.setBlocked(v)
	}
	if v && !k.watching {
		k.watching = true
		go k.watchDisk()
	}
}

// refusalsSoFar is read before the disk is tried, and handed to unblockLocked
// when the try succeeded.
func (k *keeper) refusalsSoFar() uint64 {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.refusals
}

// unblockLocked takes a success as news that the journal can be written, unless
// something was refused since `since` was read: the lock is not held while the
// disk is tried, so the success may be the older of the two. The keeper then stays
// blocked and watchDisk looks again.
func (k *keeper) unblockLocked(since uint64) {
	if k.refusals == since {
		k.setBlockedLocked(false)
	}
}

// deserted says the agent has ended and the keeper's directory was deleted. A
// full disk has room again some day; this never comes back, and with the lock and
// run.json gone nobody can find this keeper to stop it.
func (k *keeper) deserted() bool {
	select {
	case <-k.agentGone:
	default:
		return false
	}
	_, err := os.Stat(k.dir)
	return errors.Is(err, fs.ErrNotExist)
}

// watchDisk notices that the journal can be written again when nothing waits to
// be recorded: a refused line is not tried a second time.
func (k *keeper) watchDisk() {
	for {
		select {
		case <-k.done:
			return
		case <-time.After(2 * retryEvery):
		}
		k.mu.Lock()
		if !k.blocked {
			k.watching = false
			k.mu.Unlock()
			return
		}
		k.mu.Unlock()
		k.lookAgain(k.j.probe)
	}
}

// lookAgain tries the disk once, unless a record is waiting for it: that one
// tries by itself.
func (k *keeper) lookAgain(probe func() error) {
	since := k.refusalsSoFar()
	if k.retrying.Load() > 0 || probe() != nil {
		return
	}
	k.mu.Lock()
	k.unblockLocked(since)
	k.mu.Unlock()
}

// ---- Lines from the agent.

// readAgent records every line the agent writes, masked. While the journal
// cannot be written it holds the line and does not read on.
func (k *keeper) readAgent() {
	br := bufio.NewReaderSize(k.agent.stdout, 64<<10)
	keep := func() int { return keepCut + longestMask(k.secrets()) }
	for {
		data, size, err := readLine(br, k.cfg.MaxLine, keep)
		if err != nil {
			return
		}
		kind, head, body := kOut, Frame{}, []byte(nil)
		if size <= k.cfg.MaxLine {
			body = maskBytes(data, k.secrets())
		}
		if size > k.cfg.MaxLine || len(body) > maxFrameBody {
			kind, head.Size = kCut, size
			held := data[:min(len(data), keep())]
			body = maskHead(held, int64(len(held)) < size, k.secrets())
		}
		if !k.retry(func() error { _, err := k.j.append(kind, head, body); return err }) {
			return
		}
	}
}

// readStderr reads the agent's standard error, so the agent never blocks on it,
// and keeps its end for after the exit. It is never on disk.
func (k *keeper) readStderr() {
	buf := make([]byte, 4096)
	for {
		n, err := k.agent.stderr.Read(buf)
		k.mu.Lock()
		k.stderr = append(k.stderr, buf[:n]...)
		if spare := len(k.stderr) - 2*(keepCut+longestMask(k.masks)); spare > 0 {
			k.stderr = append([]byte(nil), k.stderr[spare:]...)
			k.cutErr = true
		}
		k.mu.Unlock()
		if err != nil {
			return
		}
	}
}

func (k *keeper) stderrTail() []byte {
	k.mu.Lock()
	defer k.mu.Unlock()
	return maskTail(k.stderr, k.cutErr, k.masks)
}

// ---- The end.

// endLocked stops taking lines. Those that wait are refused: they are in no
// journal and the agent never gets them.
func (k *keeper) endLocked() {
	k.ending = true
	for _, p := range k.waiting {
		p.from.refuse(p.id, "closed")
	}
	k.waiting = nil
	k.turn.Broadcast()
}

// waitAgent collects the agent, ends what it left where the keeper is the reaper,
// records the exit as the last record of the run, waits for a service to be told,
// and ends the keeper.
func (k *keeper) waitAgent(lines, tail, written <-chan struct{}) {
	var exit Exit
	if k.reap != nil {
		exit = <-k.reap.exited
	} else {
		exit = exitOf(k.agent.cmd.Wait())
	}
	k.mu.Lock()
	k.endLocked()
	k.mu.Unlock()
	close(k.agentGone)
	_ = k.agent.stdin.Close() // a line half written to an agent that is gone fails
	k.agent.stdout.agentGone()
	k.agent.stderr.agentGone()
	// Before the exit is recorded, so the two are one write and one answer.
	cleared := k.reap != nil && k.reap.clear()
	close(k.treeDone)
	<-written
	<-lines
	<-tail

	recorded := k.retry(func() error {
		k.mu.Lock()
		defer k.mu.Unlock()
		run := k.run
		run.Exit = &exit
		if cleared && run.Tree != treeLost {
			run.Tree = treeClear
		}
		if err := writeRun(k.dir, run); err != nil {
			return err
		}
		k.run = run
		seq, err := k.j.append(kExit, Frame{Code: exit.Code, Signal: exit.Signal}, nil)
		if err != nil {
			return err
		}
		k.exitSeq = seq
		return nil
	})
	if recorded {
		select {
		case <-k.told:
		case <-k.stopping:
		case <-time.After(exitWait):
		}
	}
	select {
	case <-k.stopping:
		<-k.stopped
	default:
	}
	k.shutdown()
}

// stop ends the agent and, with it, the keeper: its input is closed, then its
// group is asked to stop, then it is ended. Half of the grace is for the first
// step and half for the second. Nothing in it waits for the agent to read or for
// the journal's disk.
func (k *keeper) stop(graceMs int) {
	k.stopOnce.Do(func() {
		if graceMs <= 0 {
			graceMs = k.cfg.GraceMs
		}
		half := time.Duration(graceMs) * time.Millisecond / 2
		k.mu.Lock()
		k.endLocked()
		k.mu.Unlock()
		close(k.stopping)
		defer close(k.stopped)
		defer time.AfterFunc(recordWait, func() { close(k.giveUp) })

		_ = k.agent.stdin.Close()
		select {
		case <-k.agentGone:
		case <-time.After(half):
		}
		if k.reap != nil {
			// What the agent left behind is waitAgent's to end, group or not.
			select {
			case <-k.agentGone:
			default:
				endGroup(k.agent.info.Pgrp, half)
			}
			<-k.treeDone
			return
		}
		select {
		case <-k.agentGone:
			// Its number may be anyone's by now, so what is left is looked at first.
			if empty, err := leftBehind(k.agent.info); err != nil || empty {
				return
			}
		default:
		}
		endGroup(k.agent.info.Pgrp, half)
	})
}

// shutdown says goodbye to every connection and removes the socket. The lock is
// given up last, when the keeper returns.
func (k *keeper) shutdown() {
	k.mu.Lock()
	k.closed = true
	cur := k.cur
	for cn := range k.opened {
		_ = cn.c.Close()
	}
	k.mu.Unlock()
	if cur != nil {
		cur.end(byeStopping)
		<-cur.over
	}
	_ = k.ln.Close()
	_ = os.Remove(k.socket)
	_ = k.j.close()
	close(k.done)
}
