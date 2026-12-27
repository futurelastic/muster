package acp

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/futurelastic/muster/internal/keeper"
)

// A session's agent has its pipes held by a keeper (ADR 890), so the protocol is
// spoken over the keeper's socket: JSON-RPC 2.0, a message a line.

// The kinds of a keeper's frames this driver acts on. They are part of the
// keeper's frozen protocol (ADR 890 § 3).
const (
	frameStart  = "start"
	frameIn     = "in"
	frameSent   = "sent"
	frameFail   = "fail"
	frameOut    = "out"
	frameDrop   = "drop"
	frameExit   = "exit"
	frameLive   = "live"
	frameResult = "result"
)

// requestPermission is the one request of the agent's that is left open: a
// person is asked it (approval.go), the service answers it only as `cancelled`,
// for an interrupt or a close, and an unanswered one blocks the call, which is
// the safe side (ADR 805 § 4).
const requestPermission = "session/request_permission"

type message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// rpcError is a refusal by the agent. Its message is the agent's own text, which
// can hold a path: it is never passed on.
type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string { return fmt.Sprintf("the agent refused the call (%d)", e.Code) }

var errAgentGone = errors.New("the agent stopped")

// link is one connection to a session's keeper. done is closed when it ends; the
// keeper and the agent may go on, and ended says whether the agent did not.
type link struct {
	cl *keeper.Client
	// tag makes the ids of this link's lines unlike any other link's: an id is
	// never used twice in one keeper directory.
	tag  string
	done chan struct{}
	// live is closed once everything the journal already held has been read. What
	// it held is folded and not acted on.
	live chan struct{}

	sending sync.Mutex

	mu      sync.Mutex
	last    int64
	lines   int64
	exit    *keeper.Exit
	waiting map[int64]chan message
	// refusals hears of a prompt's or an answer's line that the keeper did not
	// take, by the keeper's word for why. Nobody waits for them as for a call's.
	refusals map[int64]chan string
}

// attach connects to the keeper in dir and asks for what is newer than seq. That
// holds only for the keeper run it was counted in: with another run everything is
// asked for (ADR 890 § 7).
func attach(dir, run string, seq uint64) (*keeper.Client, error) {
	if run != "" && seq > 0 {
		cl, err := keeper.Attach(dir, seq+1)
		if errors.Is(err, keeper.ErrNoProtocol) || (err == nil && cl.Hello.Run == run) {
			return cl, err
		}
		if err == nil {
			_ = cl.Close()
		}
	}
	return keeper.Attach(dir, 0)
}

// newLink speaks to a session's agent through cl until the connection ends.
// Every frame goes to fold, in its order and before anything else is done with
// it, so whoever gets an answer finds in the view all that came before it.
func newLink(cl *keeper.Client, fold func(*link, keeper.Frame, []byte)) *link {
	var tag [8]byte
	_, _ = rand.Read(tag[:]) // never fails (crypto/rand)
	l := &link{cl: cl, tag: hex.EncodeToString(tag[:]), done: make(chan struct{}), live: make(chan struct{}),
		// Request ids go on from the time, so that an agent that has been spoken to
		// before is not given an id twice.
		last: time.Now().UnixMilli(), waiting: map[int64]chan message{}, refusals: map[int64]chan string{}}
	go l.read(fold)
	return l
}

// catchUp returns once everything the journal held has been folded: nothing sent
// over the link is answered before that.
func (l *link) catchUp(ctx context.Context) error {
	select {
	case <-l.live:
		return nil
	case <-l.done:
		_ = l.cl.Close()
		return errAgentGone
	case <-ctx.Done():
		l.close()
		return ctx.Err()
	}
}

// above makes the next request id higher than one the journal holds, whatever
// the clock says.
func (l *link) above(id int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.last = max(l.last, id)
}

func (l *link) nextID() int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.last++
	return l.last
}

// write gives one line to the keeper, whose journal masks what it was told of
// when the agent was started.
func (l *link) write(m message) error {
	// A request's id ends its line's, so that a line the keeper refuses ends the call.
	var key string
	if m.Method != "" && m.ID != nil {
		key = string(m.ID)
	}
	return l.writeKeyed(m, key)
}

// writeKeyed is write, with key at the end of the line's id: what the keeper says
// of the line is told apart by it. "" for a line nobody asks about.
func (l *link) writeKeyed(m message, key string) error {
	m.JSONRPC = "2.0"
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	l.sending.Lock()
	defer l.sending.Unlock()
	l.mu.Lock()
	l.lines++
	id := l.tag + "-" + strconv.FormatInt(l.lines, 10)
	l.mu.Unlock()
	if key != "" {
		id += "-" + key
	}
	return l.cl.Send(id, raw, nil, nil)
}

// notify sends a notice, which has no answer.
func (l *link) notify(method string, params any) error {
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	return l.write(message{Method: method, Params: raw})
}

// reply answers a request of the agent's.
func (l *link) reply(id json.RawMessage, result any) error {
	raw, err := json.Marshal(result)
	if err != nil {
		return err
	}
	return l.write(message{ID: id, Result: raw})
}

// decide answers a request a person was asked of, and returns the channel that
// hears if the keeper does not take the line. forget drops it.
func (l *link) decide(ask json.RawMessage, result any) (refused <-chan string, forget func(), err error) {
	raw, err := json.Marshal(result)
	if err != nil {
		return nil, nil, err
	}
	key := l.nextID()
	refused, forget = l.hear(key)
	err = l.writeKeyed(message{ID: ask, Result: raw}, strconv.FormatInt(key, 10))
	return refused, forget, err
}

// hear is the channel that is told why the keeper did not take the line of key.
func (l *link) hear(key int64) (refused <-chan string, forget func()) {
	ch := make(chan string, 1)
	l.mu.Lock()
	l.refusals[key] = ch
	l.mu.Unlock()
	return ch, func() {
		l.mu.Lock()
		delete(l.refusals, key)
		l.mu.Unlock()
	}
}

// refuse answers a request of the agent's that this driver serves nothing of.
func (l *link) refuse(id json.RawMessage) error {
	return l.write(message{ID: id, Error: &rpcError{Code: -32601, Message: "not served"}})
}

// prompt writes a request whose answer the journal is read for, and returns the
// channel that hears if the keeper does not take the line. forget drops it.
func (l *link) prompt(id int64, params any) (refused <-chan string, forget func(), err error) {
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, nil, err
	}
	refused, forget = l.hear(id)
	err = l.write(message{ID: json.RawMessage(strconv.FormatInt(id, 10)), Method: "session/prompt", Params: raw})
	return refused, forget, err
}

// call sends one request and waits for its answer, ctx, or the link's end.
func (l *link) call(ctx context.Context, method string, params, into any) error {
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	answer := make(chan message, 1)
	id := l.nextID()
	l.mu.Lock()
	l.waiting[id] = answer
	l.mu.Unlock()
	defer func() {
		l.mu.Lock()
		delete(l.waiting, id)
		l.mu.Unlock()
	}()
	if err := l.write(message{ID: json.RawMessage(strconv.FormatInt(id, 10)), Method: method, Params: raw}); err != nil {
		return errAgentGone
	}
	got := func(m message) error {
		switch {
		case m.Error != nil:
			return m.Error
		case into == nil:
			return nil
		}
		return json.Unmarshal(m.Result, into)
	}
	select {
	case m := <-answer:
		return got(m)
	case <-l.done:
		// The answer and the end can come together, and the answer counts.
		select {
		case m := <-answer:
			return got(m)
		default:
			return errAgentGone
		}
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l *link) answer(id int64, m message) {
	l.mu.Lock()
	waiting := l.waiting[id]
	delete(l.waiting, id)
	l.mu.Unlock()
	if waiting != nil {
		waiting <- m
	}
}

// line takes one line the agent wrote. One that is not a message is left out.
func (l *link) line(raw []byte) {
	var m message
	if json.Unmarshal(raw, &m) != nil {
		return
	}
	switch {
	case m.Method != "" && m.ID != nil:
		// The agent asks for something. This driver offers it neither files nor a
		// terminal, and an unanswered request would hold it up.
		if m.Method != requestPermission {
			_ = l.refuse(m.ID)
		}
	case m.Method != "":
		// A notice: the view has it.
	default:
		var id int64
		if json.Unmarshal(m.ID, &id) == nil {
			l.answer(id, m)
		}
	}
}

func (l *link) read(fold func(*link, keeper.Frame, []byte)) {
	defer close(l.done)
	live := false
	for {
		f, body, err := l.cl.Next()
		if err != nil {
			return
		}
		if f.K == frameExit {
			l.mu.Lock()
			l.exit = &keeper.Exit{Code: f.Code, Signal: f.Signal}
			l.mu.Unlock()
		}
		fold(l, f, body)
		switch f.K {
		case frameLive:
			if !live {
				live = true
				close(l.live)
			}
		case frameOut:
			if live {
				l.line(body)
			}
		case frameResult:
			// The keeper refused a line of ours: whoever waits for it hears why.
			if parts := strings.SplitN(f.ID, "-", 3); f.Error != "" && len(parts) == 3 {
				if id, err := strconv.ParseInt(parts[2], 10, 64); err == nil {
					l.mu.Lock()
					refused := l.refusals[id]
					delete(l.refusals, id)
					l.mu.Unlock()
					if refused != nil {
						refused <- f.Error
					}
					l.answer(id, message{Error: &rpcError{Message: "the line was not passed on"}})
				}
			}
		}
	}
}

// ended is how the agent ended, nil while it runs.
func (l *link) ended() *keeper.Exit {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.exit
}

// over reports whether the connection has ended, so that nothing written to it
// would arrive.
func (l *link) over() bool {
	select {
	case <-l.done:
		return true
	default:
		return false
	}
}

func (l *link) close() {
	_ = l.cl.Close()
	<-l.done
}

func exitText(e *keeper.Exit) string {
	switch {
	case e == nil:
		return "not known how"
	case e.Signal != "":
		return "signal " + plain(e.Signal, 40)
	case e.Code != nil:
		return fmt.Sprintf("status %d", *e.Code)
	}
	return "not known how"
}

// plain shortens a value from outside to max bytes of plain characters.
func plain(s string, max int) string {
	out := make([]byte, 0, max)
	for i := 0; i < len(s) && len(out) < max; i++ {
		if c := s[i]; c >= ' ' && c < 0x7f {
			out = append(out, c)
		}
	}
	return string(out)
}
