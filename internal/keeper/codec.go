package keeper

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
)

// The wire protocol and the journal share one encoding (ADR 890 § 3): a JSON
// head on one line ending in LF, and, when the head names a body, n raw bytes
// (n plus r for a send that also carries a recorded form) then one LF.
//
// No field other than n and r ever gives a length, so a message a build does
// not know can still be skipped: read the head, skip n+r bytes plus the LF. An
// agent's line is always raw body bytes, never JSON inside JSON, and never holds
// its ending LF.
//
// A Frame is the union of every version 1 head. Fields carry omitempty: an
// absent field reads as its zero value, or as "none" where the zero value would
// be a different thing (a pointer here). A later version may add a field and an
// older reader ignores it.

// The message kinds. A journal record (start, in, sent, fail, out, cut, exit) is
// the same bytes on the wire and on disk.
const (
	// handshake
	kHello    = "hello"
	kAttach   = "attach"
	kAttached = "attached"
	// service to keeper
	kSend = "send"
	kTrim = "trim"
	kStop = "stop"
	// keeper to service
	kResult  = "result"
	kTrimmed = "trimmed"
	kStatus  = "status"
	kStderr  = "stderr"
	kBye     = "bye"
	// journal records
	kStart = "start"
	kIn    = "in"
	kSent  = "sent"
	kFail  = "fail"
	kOut   = "out"
	kCut   = "cut"
	kExit  = "exit"
	// stands for records the bound discarded
	kDrop = "drop"
	// everything kept has been sent; what follows is new
	kLive = "live"
)

// Protocol is the version this build speaks. A keeper offers every version it
// knows; the service attaches at the highest they share.
const Protocol = 1

// maxFrameBody bounds one body, on the wire and in the journal, so whatever one
// side writes the other will read. It is the guard against a hostile or corrupt
// n. The limit on an agent's line is Config.MaxLine and is lower.
const maxFrameBody = 1 << 27 // 128 MiB

// maxHead bounds one head line on the wire. Only a send's masks make a head
// longer than a few hundred bytes.
const maxHead = 4 << 20 // 4 MiB

// Mask is a secret value the driver wants kept out of the journal. Name is the
// variable or header it came from; Value is the bytes to replace. A value
// shorter than minMaskLen (8) is protected only by the recorded form, because
// replacing it everywhere would break an ordinary line.
type Mask struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// minMaskLen is the shortest value the keeper replaces. Below this the value is
// too likely to appear by chance.
const minMaskLen = 8

// Exit is how an agent stopped: a code or the name of a signal.
type Exit struct {
	Code   *int   `json:"code,omitempty"`
	Signal string `json:"signal,omitempty"`
}

// AgentInfo names the agent process, across the one exec that starts it.
type AgentInfo struct {
	Pid     int    `json:"pid,omitempty"`
	Started string `json:"started,omitempty"`
	Pgrp    int    `json:"pgrp,omitempty"`
}

// Frame is the union of every version 1 message head. It is used both to write
// a message and to read one; the kind in K decides which fields matter.
type Frame struct {
	K string `json:"k"`

	// hello
	Protocols []int      `json:"protocols,omitempty"`
	Run       string     `json:"run,omitempty"`
	Pid       int        `json:"pid,omitempty"`
	Build     string     `json:"build,omitempty"`
	Agent     *AgentInfo `json:"agent,omitempty"`
	First     uint64     `json:"first,omitempty"`
	Last      uint64     `json:"last,omitempty"`
	Exited    *Exit      `json:"exited,omitempty"`

	// attach / attached
	Protocol int     `json:"protocol,omitempty"`
	From     uint64  `json:"from,omitempty"`
	Writing  *uint64 `json:"writing,omitempty"`

	// send
	ID   string `json:"id,omitempty"`
	Mask []Mask `json:"mask,omitempty"`

	// body framing. R is present, even as 0, when a send carries a recorded
	// form: absent means "record the line itself", which is not the same as
	// recording an empty line.
	N int64  `json:"n,omitempty"`
	R *int64 `json:"r,omitempty"`
	C uint32 `json:"c,omitempty"`

	// journal records
	S      uint64 `json:"s,omitempty"`
	T      string `json:"t,omitempty"`
	Of     uint64 `json:"of,omitempty"`
	Size   int64  `json:"size,omitempty"`
	Error  string `json:"error,omitempty"`
	Code   *int   `json:"code,omitempty"`
	Signal string `json:"signal,omitempty"`

	// drop / trimmed
	Through uint64 `json:"through,omitempty"`
	Trimmed uint64 `json:"trimmed,omitempty"`
	Lines   int64  `json:"lines,omitempty"`
	Bytes   int64  `json:"bytes,omitempty"`

	// status / bye / stop
	Blocked *bool  `json:"blocked,omitempty"`
	Reason  string `json:"reason,omitempty"`
	GraceMs int    `json:"graceMs,omitempty"`
}

// errBadFrame is a head this build cannot parse or a body count it will not
// read. The stream cannot be followed past it, so it ends one connection and
// nothing else.
var errBadFrame = errors.New("keeper: bad frame")

// recLen is the length of the recorded form, 0 when there is none.
func (f Frame) recLen() int64 {
	if f.R == nil {
		return 0
	}
	return *f.R
}

// writeFrame writes one framed message. body is the message's raw bytes; rec
// (send only) is the recorded form, nil for none. The counts on the head are set
// here, so callers never have to keep them and the slices in step.
func writeFrame(w io.Writer, f Frame, body, rec []byte) error {
	f.N, f.R = int64(len(body)), nil
	if rec != nil {
		r := int64(len(rec))
		f.R = &r
	}
	head, err := json.Marshal(f)
	if err != nil {
		return err
	}
	buf := make([]byte, 0, len(head)+1+len(body)+len(rec)+1)
	buf = append(buf, head...)
	buf = append(buf, '\n')
	if len(body)+len(rec) > 0 {
		buf = append(buf, body...)
		buf = append(buf, rec...)
		buf = append(buf, '\n')
	}
	_, err = w.Write(buf)
	return err
}

// readHeadLine reads one line of at most limit bytes, without its LF.
func readHeadLine(r *bufio.Reader, limit int) ([]byte, error) {
	var line []byte
	for {
		chunk, err := r.ReadSlice('\n')
		line = append(line, chunk...)
		if len(line) > limit {
			return nil, fmt.Errorf("%w: head over %d bytes", errBadFrame, limit)
		}
		switch {
		case err == nil:
			return line[:len(line)-1], nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF) && len(line) > 0:
			return nil, io.ErrUnexpectedEOF
		default:
			return nil, err
		}
	}
}

// parseHead decodes one head line and checks the counts it declares.
func parseHead(line []byte) (Frame, error) {
	var f Frame
	if err := json.Unmarshal(line, &f); err != nil {
		return Frame{}, fmt.Errorf("%w: %v", errBadFrame, err)
	}
	if f.K == "" {
		return f, fmt.Errorf("%w: no kind", errBadFrame)
	}
	if f.N < 0 || f.recLen() < 0 || f.N > math.MaxInt64/4 || f.recLen() > math.MaxInt64/4 {
		return f, fmt.Errorf("%w: body of %d+%d bytes", errBadFrame, f.N, f.recLen())
	}
	return f, nil
}

func readHead(r *bufio.Reader) (Frame, error) {
	line, err := readHeadLine(r, maxHead)
	if err != nil {
		return Frame{}, err
	}
	return parseHead(line)
}

// readBody reads the body and the recorded form the head declared, and the
// closing LF. rec is nil when the head has no r.
func readBody(r *bufio.Reader, f Frame) (body, rec []byte, err error) {
	n, rn := f.N, f.recLen()
	if n+rn > maxFrameBody {
		return nil, nil, fmt.Errorf("%w: body of %d bytes", errBadFrame, n+rn)
	}
	if n+rn > 0 {
		buf := make([]byte, n+rn+1)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, nil, fmt.Errorf("%w: reading body: %v", errBadFrame, err)
		}
		if buf[n+rn] != '\n' {
			return nil, nil, fmt.Errorf("%w: body did not end in LF", errBadFrame)
		}
		if n > 0 {
			body = buf[:n:n]
		}
		rec = buf[n : n+rn]
	}
	if f.R == nil {
		return body, nil, nil
	}
	if rec == nil {
		rec = []byte{}
	}
	return body, rec, nil
}

// skipBody passes over a body that will not be held, however long it is.
func skipBody(r *bufio.Reader, f Frame) error {
	n := f.N + f.recLen()
	if n == 0 {
		return nil
	}
	if _, err := io.CopyN(io.Discard, r, n); err != nil {
		return fmt.Errorf("%w: skipping body: %v", errBadFrame, err)
	}
	if lf, err := r.ReadByte(); err != nil || lf != '\n' {
		return fmt.Errorf("%w: body did not end in LF", errBadFrame)
	}
	return nil
}

// readFrame reads a whole framed message: head, then body, then the recorded
// form (send only).
func readFrame(r *bufio.Reader) (Frame, []byte, []byte, error) {
	f, err := readHead(r)
	if err != nil {
		return f, nil, nil, err
	}
	body, rec, err := readBody(r, f)
	return f, body, rec, err
}

// bodyCRC is the checksum a journal record carries for its body.
func bodyCRC(body []byte) uint32 { return crc32.ChecksumIEEE(body) }
