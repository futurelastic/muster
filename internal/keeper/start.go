package keeper

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/futurelastic/muster/internal/sessionslice"
)

// The service side of the keeper (ADR 890 § 8). Start launches the process;
// Attach talks to it; Stop ends it; Inspect and OpenJournal work with no
// keeper at all.

// StartOptions is what the service tells a new keeper. The spec travels over
// the keeper's standard input, never argv or disk.
type StartOptions struct {
	Dir     string   // the keeper directory; one per agent home
	Socket  string   // SocketPath(state directory, Dir)
	Argv    []string // the agent, sandbox prefix included; argv[0] is an absolute path
	Env     []string // the whole of the agent's environment
	WorkDir string   // the agent's folder; empty is "/"
	Mask    []Mask   // the secrets in Env
	Config  Config
	// Slice places the keeper, and so its agent, outside the service's own
	// control group. nil, or one that cannot place it, starts it plainly.
	Slice *sessionslice.Launcher
	// Reap makes the keeper the reaper of everything its agent starts (ADR 890 § 5):
	// it ends all of it with the agent, and Cleared then says whether it could. Linux
	// only; elsewhere Start answers ErrUnsupported. Dir is then the
	// caller's, as with CallersDir.
	Reap bool
	// CallersDir says that Dir is the caller's to make. The keeper does not make it, so
	// one that starts late finds that it was removed (Held), and starts nothing.
	CallersDir bool
	// Exe is the service binary. Empty means the running executable.
	Exe string

	settles bool // End's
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
	ErrAgentNotGone  = errors.New("keeper: the earlier agent is not confirmed gone")
	ErrSocketTooLong = errors.New("keeper: socket path too long")
	ErrJournal       = errors.New("keeper: journal could not be opened")
	ErrStart         = errors.New("keeper: start failed")
	ErrUnsupported   = errors.New("keeper: unsupported on this platform")
)

func refusalErr(a answer) error {
	known := map[string]error{
		codeHeld:          ErrHeld,
		codeAgentNotGone:  ErrAgentNotGone,
		codeSocketTooLong: ErrSocketTooLong,
		codeJournal:       ErrJournal,
		codeJournalNewer:  ErrJournalNewer,
		codeStart:         ErrStart,
	}
	err, ok := known[a.Error]
	if !ok {
		return fmt.Errorf("keeper: refused: %s: %s", a.Error, a.Detail)
	}
	return fmt.Errorf("%w: %s", err, a.Detail)
}

// startWait is how long a keeper is given to answer. It covers ending an earlier
// agent and reading a full journal.
const startWait = 60 * time.Second

// errNoAnswer is a keeper that ended, or was ended, without its one line.
var errNoAnswer = errors.New("keeper: it did not answer")

// Start launches a keeper for one agent directory and returns once it is ready.
func Start(opt StartOptions) (*Handle, error) {
	if !supported || (opt.Reap && !canReap) {
		return nil, ErrUnsupported
	}
	exe := opt.Exe
	if exe == "" {
		var err error
		if exe, err = os.Executable(); err != nil {
			return nil, err
		}
	}
	// The keeper runs in "/", so a relative path would mean something else there.
	dir, errDir := filepath.Abs(opt.Dir)
	socket, errSocket := filepath.Abs(opt.Socket)
	if err := errors.Join(errDir, errSocket); err != nil {
		return nil, err
	}
	spec, err := json.Marshal(StartSpec{
		Dir: dir, Socket: socket,
		Agent: execSpec{Argv: opt.Argv, Env: opt.Env, Dir: opt.WorkDir},
		Mask:  opt.Mask, Config: opt.Config, Reap: opt.Reap, Settles: opt.settles,
		CallersDir: opt.CallersDir,
	})
	if err != nil {
		return nil, err
	}

	cmd := keeperCommand(exe)
	placed := opt.Slice.Wrap(cmd, "muster keeper")
	err = launch(cmd, spec)
	if placed && errors.Is(err, errNoAnswer) {
		// systemd-run did not start it, or not to the point of an answer. It is
		// started once more without the slice, as the subprocess driver does. The
		// lock and settling the earlier agent make a second start safe.
		err = launch(keeperCommand(exe), spec)
	}
	if err != nil {
		return nil, err
	}
	run, err := readRun(dir)
	if err != nil {
		return nil, err
	}
	return &Handle{Dir: dir, Socket: run.Socket, Run: run}, nil
}

// keeperCommand is the keeper's own process: a session of its own, the root
// folder, and an environment with nothing of the service's in it. What the agent
// gets is in the spec.
func keeperCommand(exe string) *exec.Cmd {
	cmd := exec.Command(exe, KeeperArg)
	cmd.Env = []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin"}
	cmd.Dir = "/"
	ownSession(cmd)
	return cmd
}

// launch starts cmd, hands it the spec and reads its one line. The process is
// collected when it ends, whenever that is: an ended keeper that nobody collected
// would still be in the process table.
func launch(cmd *exec.Cmd, spec []byte) error {
	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	defer r.Close()
	cmd.Stdin = bytes.NewReader(spec)
	cmd.Stdout = w
	err = cmd.Start()
	_ = w.Close()
	if err != nil {
		return fmt.Errorf("%w: %w", errNoAnswer, err)
	}
	ended := make(chan struct{})
	go func() { _ = cmd.Wait(); close(ended) }()

	_ = r.SetReadDeadline(time.Now().Add(startWait))
	line, err := bufio.NewReader(r).ReadBytes('\n')
	if err != nil {
		_ = cmd.Process.Kill()
		<-ended
		return fmt.Errorf("%w: %w", errNoAnswer, err)
	}
	var a answer
	if err := json.Unmarshal(line, &a); err != nil {
		_ = cmd.Process.Kill()
		<-ended
		return fmt.Errorf("keeper: its answer does not parse: %w", err)
	}
	if a.Ready {
		return nil
	}
	<-ended // it gives the lock up on its way out
	return refusalErr(a)
}
