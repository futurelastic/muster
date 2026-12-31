package codex

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/futurelastic/muster/internal/keeper"
)

// The kinds of a keeper's frames this driver acts on. They are part of the keeper's
// frozen protocol (ADR 890 § 3).
const (
	frameStart  = "start"
	frameIn     = "in"
	frameOut    = "out"
	frameDrop   = "drop"
	frameExit   = "exit"
	frameLive   = "live"
	frameResult = "result"
)

// link is a session's server, whose pipes its keeper holds (ADR 901 § 7). done is
// closed when the connection to the keeper ends; the keeper and the server may go on,
// and ended says whether the server did not.
type link struct {
	*conn
	cl *keeper.Client
	// tag makes the ids of this link's lines unlike any other link's: an id is never
	// used twice in one keeper directory.
	tag string

	sending sync.Mutex
	// live is closed once all the journal held has been read. An answer that comes before
	// it is taken for an old one, so nothing is asked until then.
	live chan struct{}

	mu   sync.Mutex
	exit *keeper.Exit
}

// attach connects to the keeper in dir and asks for what is newer than seq. That holds
// only for the keeper run it was counted in: with another run its numbers name other
// records, and everything is asked for (ADR 890 § 7).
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

// newLink speaks to a session's server through cl until the connection ends. Every
// frame goes to fold, in its order and before anything else is done with it, so whoever
// gets an answer finds in the view all that came before it. What the journal already
// held is only that: an answer in it is nobody's, and a request in it is looked at by
// whoever follows the view (session.go).
func newLink(cl *keeper.Client, fold func(*link, keeper.Frame, []byte), notice func(message)) *link {
	var tag [8]byte
	_, _ = rand.Read(tag[:]) // never fails (crypto/rand)
	l := &link{cl: cl, tag: hex.EncodeToString(tag[:]), live: make(chan struct{})}
	l.conn = newConn(l.send, notice)
	l.person = func(m message) bool {
		// A tool approval is authenticated against the running item by the view (fold
		// runs before this); it must reach the view, which refuses one with no match.
		if m.Method == askTool {
			return true
		}
		return newAsk(taken{ID: m.ID, Method: m.Method, Params: m.Params}, time.Time{}, nil).Shown
	}
	go l.read(fold)
	return l
}

func (l *link) send(id int64, m line) error {
	l.sending.Lock()
	defer l.sending.Unlock()
	// A request's id is in its line's, so that a line the keeper refuses ends the call.
	return l.cl.Send(l.tag+"-"+randomPart(id)+"-"+strconv.FormatInt(id, 10), m.raw, m.recorded, m.mask)
}

// randomPart tells apart the lines that are no request and so share the id 0.
func randomPart(id int64) string {
	if id != 0 {
		return "r"
	}
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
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
				close(l.live)
			}
			live = true
		case frameOut:
			if live {
				l.take(body)
			}
		case frameResult:
			if id := notPassedOn(f); id != 0 {
				l.answer(id, message{Error: &rpcError{Message: "the line was not passed on", unsent: true}})
			}
		}
	}
}

// notPassedOn is the number of the line that the keeper refused, 0 when f says no such thing.
func notPassedOn(f keeper.Frame) int64 {
	i := strings.LastIndexByte(f.ID, '-')
	if f.K != frameResult || f.Error == "" || i < 0 {
		return 0
	}
	id, _ := strconv.ParseInt(f.ID[i+1:], 10, 64)
	return id
}

// ended is how the server ended, nil while it runs.
func (l *link) ended() *keeper.Exit {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.exit
}

// over reports whether the connection has ended.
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
		return "signal " + clip(e.Signal, 40)
	case e.Code != nil:
		return fmt.Sprintf("status %d", *e.Code)
	}
	return "not known how"
}
