package keeper

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"
)

// agentProc is one agent server, started held so that no agent ever runs that
// run.json does not name (ADR 890 § 1). The keeper owns its standard input and
// output; it never lets the agent inherit its own.
type agentProc struct {
	info AgentInfo

	stdin  *os.File // keeper writes lines to the agent
	stdout *agentPipe
	stderr *agentPipe

	releaseW *os.File
	cmd      *exec.Cmd
}

// execSpec is what the keeper hands its held child over an inherited pipe: the
// argv, environment and folder the agent gets once released. It is not frozen;
// both ends are the same build.
type execSpec struct {
	Argv []string `json:"argv"`
	Env  []string `json:"env"`
	Dir  string   `json:"dir"`
}

func (s execSpec) check() error {
	if len(s.Argv) == 0 || !filepath.IsAbs(s.Argv[0]) {
		return errors.New("the agent's program must be named by an absolute path")
	}
	if s.Dir != "" && !filepath.IsAbs(s.Dir) {
		return errors.New("the agent's folder must be an absolute path")
	}
	return nil
}

// startAgent starts the held child. The caller must record its pid and start
// time, then call release; until release the agent's program has not run.
func startAgent(spec execSpec) (_ *agentProc, err error) {
	if err := spec.check(); err != nil {
		return nil, err
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}

	// Five pipes. The child's ends are always closed here; ours only when the
	// start fails.
	var ours, theirs []*os.File
	defer func() {
		for _, f := range theirs {
			_ = f.Close()
		}
		if err != nil {
			for _, f := range ours {
				_ = f.Close()
			}
		}
	}()
	pipe := func(childReads bool) (mine, its *os.File) {
		if err != nil {
			return nil, nil
		}
		var r, w *os.File
		if r, w, err = os.Pipe(); err != nil {
			return nil, nil
		}
		mine, its = r, w
		if childReads {
			mine, its = w, r
		}
		ours, theirs = append(ours, mine), append(theirs, its)
		return mine, its
	}
	stdinW, stdinR := pipe(true)
	stdoutR, stdoutW := pipe(false)
	stderrR, stderrW := pipe(false)
	specW, specR := pipe(true)
	releaseW, releaseR := pipe(true)
	if err != nil {
		return nil, err
	}

	cmd := exec.Command(exe, KeeperExecArg)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdinR, stdoutW, stderrW
	cmd.Env = []string{}
	cmd.Dir = "/"
	cmd.ExtraFiles = []*os.File{specR, releaseR}
	ownGroup(cmd)
	if err = cmd.Start(); err != nil {
		return nil, err
	}
	// From here a failure closes the release pipe, and the child ends without
	// having run the agent.
	defer func() {
		if err != nil {
			_ = releaseW.Close()
			_ = specW.Close()
			_ = cmd.Wait()
		}
	}()
	pid := cmd.Process.Pid
	started, err := processStart(pid)
	if err != nil {
		return nil, fmt.Errorf("reading the agent's start time: %w", err)
	}
	if err = json.NewEncoder(specW).Encode(spec); err != nil {
		return nil, err
	}
	_ = specW.Close()
	return &agentProc{
		info:     AgentInfo{Pid: pid, Started: started, Pgrp: pid},
		stdin:    stdinW,
		stdout:   &agentPipe{f: stdoutR},
		stderr:   &agentPipe{f: stderrR},
		releaseW: releaseW,
		cmd:      cmd,
	}, nil
}

// release lets the held child exec the agent program. It is called once, after
// the pid and start time are on disk and in the journal.
func (a *agentProc) release() error {
	_, err := a.releaseW.Write([]byte{1})
	return errors.Join(err, a.releaseW.Close())
}

// abandon drops the release pipe without writing, so the held child ends without
// ever having run the agent, and collects it.
func (a *agentProc) abandon() {
	for _, f := range []*os.File{a.releaseW, a.stdin, a.stdout.f, a.stderr.f} {
		_ = f.Close()
	}
	_ = a.cmd.Wait()
}

// ExecMain is the body of `muster __keeper-exec`: read the exec spec from fd 3,
// wait for one byte on fd 4, then become the agent program. If the release pipe
// closes first, the program never runs.
func ExecMain() int {
	specR := os.NewFile(3, "spec")
	relR := os.NewFile(4, "release")
	if specR == nil || relR == nil {
		return 2
	}
	var spec execSpec
	if err := json.NewDecoder(specR).Decode(&spec); err != nil {
		return 2
	}
	_ = specR.Close()
	var one [1]byte
	if _, err := io.ReadFull(relR, one[:]); err != nil {
		return 0 // the keeper went away or gave up: never run
	}
	_ = relR.Close()
	if err := becomeAgent(spec); err != nil {
		fmt.Fprintln(os.Stderr, "keeper-exec:", err)
		return 127
	}
	return 0
}

func becomeAgent(spec execSpec) error {
	if err := spec.check(); err != nil {
		return err
	}
	if spec.Dir != "" {
		if err := os.Chdir(spec.Dir); err != nil {
			return err
		}
	}
	return execReplace(spec.Argv, spec.Env)
}

// exitOf turns a finished child's error into a journal exit value.
func exitOf(err error) Exit {
	if err == nil {
		c := 0
		return Exit{Code: &c}
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if name := signalName(ee); name != "" {
			return Exit{Signal: name}
		}
		c := ee.ExitCode()
		return Exit{Code: &c}
	}
	return Exit{Signal: "unknown"}
}

// agentPipe reads one of the agent's output pipes. A process the agent leaves
// behind can hold the pipe open for as long as it likes, so the end of the pipe
// does not follow the end of the agent. Once the agent is gone, what was already
// in the pipe is read and no more.
type agentPipe struct {
	f *os.File

	mu   sync.Mutex
	gone bool
	left int // bytes still read after the agent has gone
}

const (
	pipeMax  = 1 << 20 // the most a pipe holds
	pipeIdle = 100 * time.Millisecond
)

// agentGone is called once, after the agent was collected.
func (p *agentPipe) agentGone() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.gone, p.left = true, pipeMax
	_ = p.f.SetReadDeadline(time.Now()) // wakes a read that is waiting
}

func (p *agentPipe) Read(b []byte) (int, error) {
	for {
		p.mu.Lock()
		gone, left := p.gone, p.left
		if gone {
			_ = p.f.SetReadDeadline(time.Now().Add(pipeIdle))
		}
		p.mu.Unlock()
		if gone {
			if left == 0 {
				return 0, io.EOF
			}
			b = b[:min(len(b), left)]
		}
		n, err := p.f.Read(b)
		if gone {
			p.mu.Lock()
			p.left -= n
			p.mu.Unlock()
		}
		if errors.Is(err, os.ErrDeadlineExceeded) {
			if !gone {
				continue
			}
			err = io.EOF
		}
		return n, err
	}
}

// readLine reads one line from r, up to its ending LF (which is not returned).
// A line longer than max is not held: size says how long it was, and data is its
// first bytes, at least keep() of them if it has that many. keep is asked when
// the line passes max. An agent that ends in the middle of a line has written
// what it has written: that is the last line.
func readLine(r *bufio.Reader, max int64, keep func() int) (data []byte, size int64, err error) {
	limit := -1 // no limit until the line passes max
	for {
		chunk, e := r.ReadSlice('\n')
		ended := e == nil
		if ended {
			chunk = chunk[:len(chunk)-1]
		}
		size += int64(len(chunk))
		data = append(data, chunk...)
		if limit < 0 && size > max {
			limit = keep()
		}
		if limit >= 0 && len(data) > limit {
			data = append([]byte(nil), data[:limit]...) // let the rest go
		}
		switch {
		case ended:
			return data, size, nil
		case errors.Is(e, bufio.ErrBufferFull):
			continue
		case size > 0:
			return data, size, nil
		default:
			return nil, 0, e
		}
	}
}
