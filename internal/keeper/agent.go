package keeper

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"sync"
)

// agentProc is one agent server, started held so that no agent ever runs that
// run.json does not name (ADR 890 § 1). The keeper owns its standard input and
// output; it never lets the agent inherit its own.
type agentProc struct {
	pid     int
	pgrp    int
	started string

	stdin  *os.File // keeper writes lines to the agent
	stdout *os.File // keeper reads lines from the agent
	stderr *os.File

	releaseW *os.File
	cmd      *exec.Cmd

	waitOnce sync.Once
	waitErr  error
}

// execSpec is what the keeper hands its held child over an inherited pipe: the
// argv and environment the child execs once released. It is not frozen; starter
// and keeper are the same build at that moment.
type execSpec struct {
	Argv []string `json:"argv"`
	Env  []string `json:"env"`
	Dir  string   `json:"dir"`
}

// startAgent starts the held child. The caller must record its pid and start
// time, then call release; until release the agent's program has not run.
func startAgent(spec execSpec) (*agentProc, error) {
	toR, toW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	fromR, fromW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	specR, specW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	relR, relW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = toR.Close()
		_ = fromW.Close()
		_ = errW.Close()
		_ = specR.Close()
		_ = relR.Close()
	}()

	exe, err := os.Executable()
	if err != nil {
		_ = toW.Close()
		_ = fromR.Close()
		_ = errR.Close()
		_ = specW.Close()
		_ = relW.Close()
		return nil, err
	}
	cmd := exec.Command(exe, KeeperExecArg)
	cmd.Stdin = toR
	cmd.Stdout = fromW
	cmd.Stderr = errW
	cmd.Env = []string{"MUSTER_KEEPER_EXEC=1"}
	cmd.ExtraFiles = []*os.File{specR, relR}
	prepareChild(cmd)
	if err := cmd.Start(); err != nil {
		_ = toW.Close()
		_ = fromR.Close()
		_ = errR.Close()
		_ = specW.Close()
		_ = relW.Close()
		return nil, err
	}
	// The child holds its own ends now; drop ours.
	_ = toR.Close()
	_ = fromW.Close()
	_ = errW.Close()
	_ = specR.Close()
	_ = relR.Close()

	// Hand over the exec spec, then close so the child's read ends at EOF.
	if err := json.NewEncoder(specW).Encode(spec); err != nil {
		_ = specW.Close()
		_ = toW.Close()
		_ = fromR.Close()
		_ = errR.Close()
		_ = relW.Close()
		return nil, err
	}
	_ = specW.Close()

	pid := cmd.Process.Pid
	started, _ := processStart(pid)
	return &agentProc{
		pid:      pid,
		pgrp:     pid, // prepareChild made it its own group leader
		started:  started,
		stdin:    toW,
		stdout:   fromR,
		stderr:   errR,
		releaseW: relW,
		cmd:      cmd,
	}, nil
}

// release lets the held child exec the agent program. It is called once, after
// the pid and start time are on disk and in the journal.
func (a *agentProc) release() {
	if a.releaseW == nil {
		return
	}
	_, _ = a.releaseW.Write([]byte{1})
	_ = a.releaseW.Close()
	a.releaseW = nil
}

// abandon drops the release pipe without writing, so the held child exits
// without ever execing. Used when start fails after the child exists.
func (a *agentProc) abandon() {
	if a.releaseW != nil {
		_ = a.releaseW.Close()
		a.releaseW = nil
	}
}

// wait reaps the child once. It is safe to call from more than one goroutine.
func (a *agentProc) wait() error {
	a.waitOnce.Do(func() { a.waitErr = a.cmd.Wait() })
	return a.waitErr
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

// readLine reads one line from r, up to its ending LF (which is not returned).
// A line longer than max is not held: its first 4 KiB are returned as data, the
// rest is counted, and over is true.
func readLine(r *bufio.Reader, max int64) (data []byte, over bool, size int64, err error) {
	const keep = 4096
	for {
		chunk, e := r.ReadSlice('\n')
		if len(chunk) > 0 {
			hasLF := chunk[len(chunk)-1] == '\n'
			body := chunk
			if hasLF {
				body = chunk[:len(chunk)-1]
			}
			if !over {
				data = append(data, body...)
				size = int64(len(data))
				if size > max {
					over = true
					if len(data) > keep {
						data = data[:keep]
					}
				}
			} else {
				size += int64(len(body))
			}
			if hasLF {
				return data, over, size, nil
			}
		}
		switch {
		case e == bufio.ErrBufferFull:
			continue
		case e == nil:
			continue
		case errors.Is(e, io.EOF):
			if len(data) == 0 && !over {
				return nil, false, 0, io.EOF
			}
			return data, over, size, nil
		default:
			return nil, false, 0, e
		}
	}
}
