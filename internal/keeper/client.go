package keeper

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/futurelastic/muster/internal/filelock"
)

// Client talks to a running keeper (ADR 890 § 8).

// ErrNoProtocol is returned when the keeper offers no version this build
// speaks. The caller stops the keeper with Stop, which then uses a signal, and
// resumes the session.
var ErrNoProtocol = errors.New("keeper: no protocol in common")

// ErrStillRunning is what Stop answers when the keeper did not end.
var ErrStillRunning = errors.New("keeper: still running")

// sendWait is how long one Send goes on writing to a keeper that does not read,
// where the Client names no other limit.
const sendWait = 5 * time.Second

// Client is one attached connection.
type Client struct {
	c        net.Conn
	r        *bufio.Reader
	Hello    Frame
	Attached Frame
	// SendWait bounds one Send, 0 for sendWait. It is set before the first.
	SendWait time.Duration
}

// speaks is every protocol version this build's client speaks.
var speaks = []int{Protocol}

// pickProtocol is the highest version both sides speak, 0 for none.
func pickProtocol(offered []int) int {
	best := 0
	for _, v := range offered {
		if v > best && slices.Contains(speaks, v) {
			best = v
		}
	}
	return best
}

// connect dials the keeper named in dir's run.json and reads its hello.
func connect(dir string) (*Client, error) {
	run, err := readRun(dir)
	if err != nil {
		return nil, err
	}
	if run.Socket == "" {
		return nil, fmt.Errorf("keeper: no socket in %s", runPath(dir))
	}
	c, err := net.DialTimeout("unix", run.Socket, 2*time.Second)
	if err != nil {
		return nil, err
	}
	cl := &Client{c: c, r: bufio.NewReader(c)}
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	if cl.Hello, err = readHello(cl.r); err != nil {
		_ = c.Close()
		return nil, err
	}
	return cl, nil
}

// readHello reads the keeper's first line. Of a version this build does not
// speak, only `k` and `protocols` are read: nothing else is promised to be what
// it is here.
func readHello(r *bufio.Reader) (Frame, error) {
	line, err := readHeadLine(r, maxHead)
	if err != nil {
		return Frame{}, err
	}
	var frozen struct {
		K         string `json:"k"`
		Protocols []int  `json:"protocols"`
	}
	if err := json.Unmarshal(line, &frozen); err != nil {
		return Frame{}, fmt.Errorf("%w: %v", errBadFrame, err)
	}
	if frozen.K != kHello {
		return Frame{}, fmt.Errorf("keeper: expected hello, got %q", frozen.K)
	}
	if pickProtocol(frozen.Protocols) == 0 {
		return Frame{K: frozen.K, Protocols: frozen.Protocols}, nil
	}
	return parseHead(line)
}

func (cl *Client) attach(from uint64) error {
	proto := pickProtocol(cl.Hello.Protocols)
	if proto == 0 {
		return ErrNoProtocol
	}
	if err := writeFrame(cl.c, Frame{K: kAttach, Protocol: proto, From: from}, nil, nil); err != nil {
		return err
	}
	f, _, _, err := readFrame(cl.r)
	if err != nil {
		return err
	}
	if f.K != kAttached {
		return fmt.Errorf("keeper: attach refused: %s", f.Reason)
	}
	cl.Attached = f
	return cl.c.SetDeadline(time.Time{})
}

// Attach connects to the keeper in dir and attaches from the given sequence.
// from 0 is sent as 0: it asks for everything, and the keeper answers with a
// `drop` standing for what is gone (ADR 890 § 3). Rewriting it to hello.First
// would hide that drop from the driver.
func Attach(dir string, from uint64) (*Client, error) {
	cl, err := connect(dir)
	if err != nil {
		return nil, err
	}
	if err := cl.attach(from); err != nil {
		_ = cl.c.Close()
		return nil, err
	}
	return cl, nil
}

// Next reads the next frame from the keeper: a journal record, `live`, `drop`,
// `result`, `status`, `stderr`, `trimmed`, or `bye`.
func (cl *Client) Next() (Frame, []byte, error) {
	f, body, _, err := readFrame(cl.r)
	return f, body, err
}

// Send hands one line to the keeper. rec, when not nil, is the form recorded in
// its place; mask is the line's secrets.
//
// A line longer than the socket's buffer is written only as fast as the keeper
// reads it, so the write has SendWait and no more (muster #942). A Send that
// fails ends the connection: part of the line may be on it, and nothing may
// follow that. The keeper never takes a line it has only part of. One Send at a
// time.
func (cl *Client) Send(id string, line, rec []byte, mask []Mask) error {
	wait := cl.SendWait
	if wait <= 0 {
		wait = sendWait
	}
	err := cl.c.SetWriteDeadline(time.Now().Add(wait))
	if err == nil {
		err = writeFrame(cl.c, Frame{K: kSend, ID: id, Mask: mask}, line, rec)
	}
	if err != nil {
		_ = cl.c.Close()
		return err
	}
	return cl.c.SetWriteDeadline(time.Time{}) // for what is written besides lines
}

// Trim tells the keeper the service has its own copy up to through.
func (cl *Client) Trim(through uint64) error {
	return writeFrame(cl.c, Frame{K: kTrim, Through: through}, nil, nil)
}

// Stop asks the keeper to stop the agent and end. grace is how long the agent is
// given; 0 is the keeper's own limit.
func (cl *Client) Stop(grace time.Duration) error {
	return writeFrame(cl.c, Frame{K: kStop, GraceMs: int(grace / time.Millisecond)}, nil, nil)
}

// Close ends the connection. The keeper and its agent go on.
func (cl *Client) Close() error { return cl.c.Close() }

// State is what Inspect found.
type State int

const (
	// Alive: the keeper named in run.json is running.
	Alive State = iota
	// Ended: no keeper, but run.json names the agent's exit.
	Ended
	// Gone: no keeper and no recorded exit.
	Gone
)

func (s State) String() string {
	switch s {
	case Alive:
		return "alive"
	case Ended:
		return "ended"
	default:
		return "gone"
	}
}

// Inspect says whether a directory's keeper is alive, ended with its agent's
// exit, or gone. It reads run.json and looks at the process it names and at the lock.
// An error means it could not be told, and the state is then no answer.
func Inspect(dir string) (State, *Exit, error) {
	run, err := readRun(dir)
	if err != nil {
		return Gone, nil, err
	}
	if run.Keeper.Pid > 0 {
		alive, err := sameKeeper(run)
		if err != nil {
			return Gone, nil, err
		}
		if alive {
			// A keeper holds the lock from before it writes run.json until it is on
			// its way out, and is gone as a keeper once it has given it up. That is a
			// moment before the process ends, whether it left by itself or was killed
			// (muster #961). A held lock is only looked at: none is taken.
			free, err := lockFree(dir)
			if err != nil {
				return Gone, nil, err
			}
			alive = !free
		}
		if alive {
			return Alive, run.Exit, nil
		}
	}
	if run.Exit != nil {
		return Ended, run.Exit, nil
	}
	return Gone, nil, nil
}

// sameKeeper reports whether the keeper run names is running: the same boot, the
// same process id and the same start time.
func sameKeeper(run Run) (bool, error) {
	boot, err := bootID()
	if err != nil {
		return false, err
	}
	if boot != run.Boot {
		return false, nil
	}
	return sameProcess(run.Keeper.Pid, run.Keeper.Started)
}

const (
	stopGrace = 5 * time.Second
	// stopWait is how long Stop waits for the lock after asking: the grace, what
	// follows SIGKILL, what the agent left (treeGrace and killWait again, where the
	// keeper reaps), and the last records.
	stopWait = stopGrace + killWait + treeGrace + killWait + recordWait + partWait + 2*time.Second
)

// Stop ends the keeper in dir and its agent, and returns once the directory's
// lock is free. It asks over the socket when the two speak a common version;
// otherwise it signals the keeper, only if the process has both the id and the
// start time run.json names.
func Stop(dir string) error {
	free, err := lockFree(dir)
	if err != nil || free {
		return err
	}
	asked := askOverSocket(dir)
	if asked == nil {
		if free, err := waitLockFree(dir, stopWait); err != nil || free {
			return err
		}
	}
	// It may not have got as far as run.json yet, so one that does not match is
	// looked at again.
	var signalled error
	for deadline := time.Now().Add(stopWait); ; {
		if signalled = signalKeeper(dir); signalled == nil {
			break
		}
		if free, err := waitLockFree(dir, 200*time.Millisecond); err != nil || free {
			return err
		}
		// A run.json that may not be read does not become readable by waiting: the
		// caller is told at once, and can repair it.
		if errors.Is(signalled, fs.ErrPermission) || time.Now().After(deadline) {
			return fmt.Errorf("%w: %w", ErrStillRunning, errors.Join(asked, signalled))
		}
	}
	if free, err := waitLockFree(dir, stopWait); err != nil || free {
		return err
	}
	return ErrStillRunning
}

func askOverSocket(dir string) error {
	cl, err := connect(dir)
	if err != nil {
		return err
	}
	defer cl.Close()
	// From the newest record on: nothing old is wanted, only the goodbye.
	if err := cl.attach(cl.Hello.Last + 1); err != nil {
		return err
	}
	if err := cl.Stop(stopGrace); err != nil {
		return err
	}
	_ = cl.c.SetDeadline(time.Now().Add(stopWait))
	for {
		f, _, err := cl.Next()
		if err != nil || f.K == kBye {
			return nil // it was asked; the lock says whether it went
		}
	}
}

func signalKeeper(dir string) error {
	run, err := readRun(dir)
	if err != nil {
		return err
	}
	if run.Keeper.Pid <= 0 {
		return errors.New("keeper: run.json names no keeper")
	}
	same, err := sameKeeper(run)
	if err != nil {
		return err
	}
	if !same {
		return fmt.Errorf("keeper: process %d is not the keeper run.json names", run.Keeper.Pid)
	}
	return askToStop(run.Keeper.Pid)
}

// lockFree reports whether no keeper holds dir. It looks by taking the lock for a
// moment, so a Start at that very moment can be refused as held.
func lockFree(dir string) (bool, error) {
	path := filepath.Join(dir, LockName)
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return true, nil // no keeper ever ran here
	}
	g, err := filelock.Acquire(path)
	if errors.Is(err, filelock.ErrHeld) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, g.Release()
}

func waitLockFree(dir string, d time.Duration) (bool, error) {
	for deadline := time.Now().Add(d); ; {
		free, err := lockFree(dir)
		if err != nil || free || !time.Now().Before(deadline) {
			return free, err
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Kept is what a journal holds with no keeper running.
type Kept struct {
	// Through, Trimmed, Lines and Bytes are what a `drop` would say. Through is 0
	// when nothing is gone.
	Through, Trimmed uint64
	Lines, Bytes     int64
	Records          []Record
}

// OpenJournal reads a keeper directory's journal without a keeper, applying the
// floor the same way. It never writes. A torn end of the newest segment, which
// the next keeper would cut, is left out.
func OpenJournal(dir string) (Kept, error) {
	jdir := filepath.Join(dir, "journal")
	fl, err := readFloor(jdir)
	if err != nil {
		return Kept{}, err
	}
	kept := Kept{Through: fl.Through, Trimmed: fl.Trimmed, Lines: fl.Lines, Bytes: fl.Bytes}
	names, err := segmentNames(jdir)
	if err != nil {
		return Kept{}, err
	}
	for i, name := range names {
		newest := i == len(names)-1
		_, _, bad, err := scan(filepath.Join(jdir, name), -1, newest, true, func(f Frame, _, _ int64, raw []byte) error {
			if f.S <= fl.Through {
				return nil
			}
			kept.Records = append(kept.Records, recordOf(f, raw))
			return nil
		})
		if err != nil {
			return Kept{}, err
		}
		if bad != nil && !newest {
			return Kept{}, fmt.Errorf("%w: %s: %v", ErrJournalCorrupt, name, bad)
		}
	}
	return kept, nil
}

// ReadJournal gives each the records numbered from to to, both included, oldest first,
// and returns the number up to which records are gone. It holds one record at a time,
// writes nothing, and the keeper may go on writing meanwhile: a record it has not
// finished is left out. A segment the keeper drops during the read is left out too, so a
// caller that was given a record numbered up to through has one that is no longer kept,
// and one that misses a record above it has a broken journal.
//
// An error of each ends the read and is returned.
func ReadJournal(dir string, from, to uint64, each func(Record) error) (through uint64, err error) {
	jdir := filepath.Join(dir, "journal")
	names, err := segmentNames(jdir)
	if err != nil {
		return 0, err
	}
	// After the listing: a segment that is gone from it is covered by this floor.
	fl, err := readFloor(jdir)
	if err != nil {
		return 0, err
	}
	enough := errors.New("read enough")
	for i, name := range names {
		newest := i == len(names)-1
		first := firstOf(name)
		if first > to {
			break
		}
		if !newest && firstOf(names[i+1]) <= max(from, fl.Through+1) {
			continue
		}
		_, _, bad, err := scan(filepath.Join(jdir, name), -1, newest, true, func(f Frame, _, _ int64, raw []byte) error {
			switch {
			case f.S <= fl.Through || f.S < from:
				return nil
			case f.S > to:
				return enough
			}
			return each(recordOf(f, raw))
		})
		switch {
		case errors.Is(err, enough):
		case errors.Is(err, os.ErrNotExist):
			// The floor moves before a file goes.
			if fl, err = readFloor(jdir); err != nil {
				return 0, err
			}
			if first > fl.Through {
				return 0, fmt.Errorf("%w: %s is gone, and the floor is %d", ErrJournalCorrupt, name, fl.Through)
			}
		case err != nil:
			return 0, err
		case bad != nil && !newest:
			return 0, fmt.Errorf("%w: %s: %v", ErrJournalCorrupt, name, bad)
		}
	}
	if fl, err = readFloor(jdir); err != nil {
		return 0, err
	}
	return fl.Through, nil
}

// firstOf is the number of the record a segment was begun with.
func firstOf(name string) uint64 {
	n, _ := strconv.ParseUint(strings.TrimSuffix(name, ".j"), 10, 64) // segmentNames has read it
	return n
}

func recordOf(f Frame, raw []byte) Record {
	r := Record{Kind: f.K, Seq: f.S, T: f.T, Head: f}
	if f.N > 0 {
		r.Body = raw[int64(len(raw))-1-f.N : len(raw)-1]
	}
	return r
}
