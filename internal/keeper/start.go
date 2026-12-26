package keeper

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
)

// The service side of the keeper (ADR 890 § 8). Start launches the process;
// Attach talks to it; Stop ends it; Inspect and OpenJournal work with no
// keeper at all.

// StartOptions is what the service tells a new keeper. The spec travels over
// the keeper's standard input, never argv or disk.
type StartOptions struct {
	Dir     string
	Socket  string
	Argv    []string
	Env     []string
	WorkDir string
	Mask    []Mask
	Config  Config
	// Exe is the service binary. Empty means the running executable.
	Exe string
}

// Handle is a started keeper.
type Handle struct {
	Dir    string
	Socket string
	Run    Run
}

// Refusal codes, as errors.
var (
	ErrHeld          = errors.New("keeper: another keeper holds this directory")
	ErrAgentNotGone  = errors.New("keeper: the earlier agent is still running")
	ErrSocketTooLong = errors.New("keeper: socket path too long")
	ErrJournal       = errors.New("keeper: journal could not be opened")
	ErrStart         = errors.New("keeper: start failed")
	ErrUnsupported   = errors.New("keeper: unsupported on this platform")
)

func refusalErr(code string) error {
	switch code {
	case "held":
		return ErrHeld
	case "agent-not-gone":
		return ErrAgentNotGone
	case "socket-path-too-long":
		return ErrSocketTooLong
	case "journal":
		return ErrJournal
	case "journal-newer":
		return ErrJournalNewer
	case "start-failed":
		return ErrStart
	default:
		return fmt.Errorf("keeper: refused: %s", code)
	}
}

// Start launches a keeper for one agent directory and returns once it is ready.
func Start(opt StartOptions) (*Handle, error) {
	exe := opt.Exe
	if exe == "" {
		var err error
		exe, err = os.Executable()
		if err != nil {
			return nil, err
		}
	}
	spec := StartSpec{
		Dir:     opt.Dir,
		Socket:  opt.Socket,
		Argv:    opt.Argv,
		Env:     opt.Env,
		WorkDir: opt.WorkDir,
		Mask:    opt.Mask,
		MaxLine: opt.Config.MaxLine,
		Segment: opt.Config.Segment,
		Bound:   opt.Config.Bound,
		MaxWait: opt.Config.MaxWaiting,
		GraceMs: opt.Config.GraceMs,
	}
	specJSON, err := json.Marshal(spec)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(exe, KeeperArg)
	cmd.Stdin = bytes.NewReader(specJSON)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	cmd.Stderr = os.Stderr
	setsidDetach(cmd)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	// The keeper writes one line, then goes on serving; read it without waiting
	// for the process.
	line, err := bufio.NewReader(stdout).ReadBytes('\n')
	if err != nil && len(line) == 0 {
		_ = cmd.Process.Kill()
		return nil, fmt.Errorf("keeper: no answer: %w", err)
	}
	// Drain anything else the keeper may ever print, so it never blocks.
	go func() { _, _ = io.Copy(io.Discard, stdout) }()
	var r refusal
	if json.Unmarshal(bytes.TrimSpace(line), &r) == nil && r.Error != "" {
		_ = cmd.Process.Kill()
		return nil, refusalErr(r.Error)
	}
	run, err := readRun(opt.Dir)
	if err != nil {
		return nil, err
	}
	return &Handle{Dir: opt.Dir, Socket: run.Socket, Run: run}, nil
}
