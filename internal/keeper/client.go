package keeper

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Client talks to a running keeper (ADR 890 § 8).

// ErrNoProtocol is returned when the keeper offers no version this build
// speaks. The caller stops the keeper by signal and resumes the session.
var ErrNoProtocol = errors.New("keeper: no protocol in common")

// Client is one attached connection.
type Client struct {
	c        net.Conn
	r        *bufio.Reader
	Hello    Frame
	Attached Frame
}

// pickProtocol is the highest version both sides speak. This build speaks one,
// so it is that or none.
func pickProtocol(offered []int) int {
	for _, v := range offered {
		if v == Protocol {
			return v
		}
	}
	return 0
}

func dial(dir string) (net.Conn, Run, error) {
	run, err := readRun(dir)
	if err != nil {
		return nil, run, err
	}
	if run.Socket == "" {
		return nil, run, fmt.Errorf("keeper: no socket in %s", runPath(dir))
	}
	c, err := net.DialTimeout("unix", run.Socket, 2*time.Second)
	if err != nil {
		return nil, run, err
	}
	return c, run, nil
}

// Attach connects to the keeper in dir and attaches from the given sequence.
// from 0 is sent as 0: it asks for everything, and the keeper answers with a
// `drop` standing for what is gone (ADR 890 § 3). Rewriting it to hello.First
// would hide that drop from the driver.
func Attach(dir string, from uint64) (*Client, error) {
	c, _, err := dial(dir)
	if err != nil {
		return nil, err
	}
	cl := &Client{c: c, r: bufio.NewReader(c)}
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	hello, _, _, err := readFrame(cl.r)
	if err != nil {
		_ = c.Close()
		return nil, err
	}
	if hello.K != kHello {
		_ = c.Close()
		return nil, fmt.Errorf("keeper: expected hello, got %q", hello.K)
	}
	cl.Hello = hello
	proto := pickProtocol(hello.Protocols)
	if proto == 0 {
		_ = c.Close()
		return nil, ErrNoProtocol
	}
	if err := writeFrame(c, Frame{K: kAttach, Protocol: proto, From: from}, nil, nil); err != nil {
		_ = c.Close()
		return nil, err
	}
	f, _, _, err := readFrame(cl.r)
	if err != nil {
		_ = c.Close()
		return nil, err
	}
	if f.K != kAttached {
		_ = c.Close()
		return nil, fmt.Errorf("keeper: attach refused: %s", f.Reason)
	}
	cl.Attached = f
	_ = c.SetDeadline(time.Time{})
	return cl, nil
}

// Next reads the next frame from the keeper: a journal record, `live`, `drop`,
// `status`, `stderr`, `trimmed`, or `bye`.
func (cl *Client) Next() (Frame, []byte, error) {
	f, body, _, err := readFrame(cl.r)
	return f, body, err
}

// Send hands one line to the keeper. rec, when not nil, is the recorded form;
// mask is the send's secrets.
func (cl *Client) Send(id string, line, rec []byte, mask []Mask) error {
	return writeFrame(cl.c, Frame{K: kSend, ID: id, Mask: mask}, line, rec)
}

// Trim tells the keeper the service has its own copy up to through.
func (cl *Client) Trim(through uint64) error {
	return writeFrame(cl.c, Frame{K: kTrim, Through: through}, nil, nil)
}

// Stop asks the keeper to stop the agent and end.
func (cl *Client) Stop() error {
	return writeFrame(cl.c, Frame{K: kStop, GraceMs: 5000}, nil, nil)
}

// Close ends the connection.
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

// Inspect says whether a directory's keeper is alive, ended with its exit, or
// gone. It reads run.json only.
func Inspect(dir string) (State, *Exit, error) {
	run, err := readRun(dir)
	if err != nil {
		return Gone, nil, err
	}
	if run.Keeper.Pid > 0 && processAlive(run.Keeper.Pid) {
		start, _ := processStart(run.Keeper.Pid)
		if start == "" || run.Keeper.Started == "" || start == run.Keeper.Started {
			return Alive, run.Exit, nil
		}
	}
	if run.Exit != nil {
		return Ended, run.Exit, nil
	}
	return Gone, nil, nil
}

// Stop ends the keeper in dir. It uses `stop` when it can attach, else signals
// the keeper, but only if the pid and start time match run.json. It returns
// once the lock is free.
func Stop(dir string) error {
	if c, _, err := dial(dir); err == nil {
		cl := &Client{c: c, r: bufio.NewReader(c)}
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		if _, _, _, herr := readFrame(cl.r); herr == nil {
			_ = writeFrame(c, Frame{K: kAttach, Protocol: Protocol, From: 0}, nil, nil)
			// Ignore the attached/bye answer; the stop still works.
			_, _, _ = cl.Next()
		}
		_ = writeFrame(c, Frame{K: kStop, GraceMs: 5000}, nil, nil)
		_, _, _ = cl.Next()
		_ = c.Close()
		return nil
	}
	run, err := readRun(dir)
	if err != nil {
		return err
	}
	if run.Keeper.Pid > 0 && processAlive(run.Keeper.Pid) {
		start, _ := processStart(run.Keeper.Pid)
		if start == "" || run.Keeper.Started == "" || start == run.Keeper.Started {
			return killPid(run.Keeper.Pid)
		}
	}
	return nil
}

// OpenJournal reads a keeper directory's journal with no keeper running,
// applying the floor the same way. It never writes.
func OpenJournal(dir string) ([]Record, error) {
	jdir := filepath.Join(dir, "journal")
	var fl floor
	if b, err := os.ReadFile(filepath.Join(jdir, "floor")); err == nil {
		if err := json.Unmarshal(b, &fl); err != nil {
			return nil, err
		}
		if fl.Journal > segmentVersion {
			return nil, fmt.Errorf("%w: floor v%d", ErrJournalNewer, fl.Journal)
		}
	}
	names, err := readSegmentNames(jdir)
	if err != nil {
		return nil, err
	}
	var recs []Record
	for i, name := range names {
		rs, _, err := readSegment(filepath.Join(jdir, name), i == len(names)-1)
		if err != nil {
			return nil, err
		}
		recs = append(recs, rs...)
	}
	floorSeq := fl.Through
	if fl.Trimmed > floorSeq {
		floorSeq = fl.Trimmed
	}
	kept := recs[:0]
	for _, r := range recs {
		if r.Seq > floorSeq {
			kept = append(kept, r)
		}
	}
	return kept, nil
}

func readSegmentNames(dir string) ([]string, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var names []string
	for _, e := range ents {
		if e.Type().IsRegular() && strings.HasSuffix(e.Name(), ".j") {
			if _, err := strconv.ParseUint(strings.TrimSuffix(e.Name(), ".j"), 10, 64); err == nil {
				names = append(names, e.Name())
			}
		}
	}
	sortStrings(names)
	return names, nil
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}
