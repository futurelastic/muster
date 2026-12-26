package codex

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/futurelastic/muster/internal/keeper"
)

// The kinds of a keeper's frames this driver acts on. They are part of the keeper's
// frozen protocol (ADR 890 § 3).
const (
	frameOut    = "out"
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

	mu   sync.Mutex
	seq  uint64
	exit *keeper.Exit
}

// openLink attaches to the keeper in dir from the given sequence, and reads until the
// connection ends. What the journal already held is not acted on, but for the exit.
func openLink(dir string, from uint64, notice func(message)) (*link, error) {
	cl, err := keeper.Attach(dir, from)
	if err != nil {
		return nil, err
	}
	var tag [8]byte
	_, _ = rand.Read(tag[:]) // never fails (crypto/rand)
	l := &link{cl: cl, tag: hex.EncodeToString(tag[:])}
	l.conn = newConn(l.send, notice)
	go l.read()
	return l, nil
}

// reopenLink attaches again to a session's keeper. The saved cursor holds only for
// the keeper run it was taken in: with another run its numbers may name other
// records, and everything is asked for (ADR 890 § 7).
func reopenLink(dir, run string, cursor uint64, notice func(message)) (*link, error) {
	if run != "" && cursor > 0 {
		l, err := openLink(dir, cursor+1, notice)
		if errors.Is(err, keeper.ErrNoProtocol) {
			return nil, err
		}
		if err == nil && l.cl.Hello.Run == run {
			return l, nil
		}
		if err == nil {
			l.close()
		}
	}
	return openLink(dir, 0, notice)
}

func (l *link) send(id int64, line []byte) error {
	l.sending.Lock()
	defer l.sending.Unlock()
	// A request's id is in its line's, so that a line the keeper refuses ends the call.
	return l.cl.Send(l.tag+"-"+randomPart(id)+"-"+strconv.FormatInt(id, 10), line, nil, nil)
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

func (l *link) read() {
	defer close(l.done)
	live := false
	for {
		f, body, err := l.cl.Next()
		if err != nil {
			return
		}
		if f.S > 0 {
			l.mu.Lock()
			l.seq = f.S
			l.mu.Unlock()
		}
		switch f.K {
		case frameLive:
			live = true
		case frameOut:
			if live {
				l.line(body)
			}
		case frameExit:
			l.mu.Lock()
			l.exit = &keeper.Exit{Code: f.Code, Signal: f.Signal}
			l.mu.Unlock()
		case frameResult:
			if i := strings.LastIndexByte(f.ID, '-'); f.Error != "" && i >= 0 {
				if id, err := strconv.ParseInt(f.ID[i+1:], 10, 64); err == nil {
					l.answer(id, message{Error: &rpcError{Message: "the line was not passed on"}})
				}
			}
		}
	}
}

// ended is how the server ended, nil while it runs.
func (l *link) ended() *keeper.Exit {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.exit
}

// at is the newest journal record read.
func (l *link) at() uint64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.seq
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
