package keeper

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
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
// A Frame is the union of every version 1 head. Fields carry omitempty, and an
// absent field reads as its zero value; a later version may add a field and an
// older reader ignores it.

// The message kinds. Journal kinds (start, in, sent, fail, out, cut, exit,
// drop, live) are the same bytes on the wire and on disk.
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

// maxFrameBody bounds a single frame's declared body on the wire. A line over
// the session's own limit is refused before it is framed; this is the guard
// against a hostile or corrupt n.
const maxFrameBody = 1 << 27 // 128 MiB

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

	// body framing (present on any message with a body)
	N int64  `json:"n,omitempty"`
	R int64  `json:"r,omitempty"`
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

// FrameError is a body count this build will not frame, or a head it cannot
// parse: a bad-message that ends one connection and nothing else.
var errBadFrame = errors.New("keeper: bad frame")

// writeFrame writes one framed message. body is the message's raw bytes; rec
// (send only) is the recorded form. The body count on the head is set here, so
// callers never have to keep n and the slice in step.
func writeFrame(w io.Writer, f Frame, body, rec []byte) error {
	f.N, f.R = int64(len(body)), int64(len(rec))
	// len 0 is written as an absent field, which reads as 0.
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

// readHead reads and decodes one head line. The returned raw line is the head
// without its LF, kept so a caller can re-check a field's presence.
func readHead(r *bufio.Reader) (Frame, []byte, error) {
	line, err := r.ReadBytes('\n')
	if err != nil {
		return Frame{}, nil, err
	}
	raw := line[:len(line)-1]
	var f Frame
	if err := json.Unmarshal(raw, &f); err != nil {
		return Frame{}, raw, fmt.Errorf("%w: %v", errBadFrame, err)
	}
	if f.K == "" {
		return f, raw, fmt.Errorf("%w: no kind", errBadFrame)
	}
	return f, raw, nil
}

// readBody reads n+rec raw bytes and the closing LF, as the head declared.
func readBody(r *bufio.Reader, n, rec int64) ([]byte, []byte, error) {
	if n < 0 || rec < 0 || n+rec > maxFrameBody {
		return nil, nil, fmt.Errorf("%w: body of %d bytes", errBadFrame, n+rec)
	}
	total := n + rec
	if total == 0 {
		return nil, nil, nil
	}
	buf := make([]byte, total)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, nil, fmt.Errorf("%w: reading body: %v", errBadFrame, err)
	}
	lf, err := r.ReadByte()
	if err != nil || lf != '\n' {
		return nil, nil, fmt.Errorf("%w: body did not end in LF", errBadFrame)
	}
	return buf[:n], buf[n:], nil
}

// readFrame reads a whole framed message: head, then body, then the recorded
// form (send only).
func readFrame(r *bufio.Reader) (Frame, []byte, []byte, error) {
	f, _, err := readHead(r)
	if err != nil {
		return f, nil, nil, err
	}
	body, rec, err := readBody(r, f.N, f.R)
	return f, body, rec, err
}

// bodyCRC is the checksum a journal record carries for its body.
func bodyCRC(body []byte) uint32 { return crc32.ChecksumIEEE(body) }
