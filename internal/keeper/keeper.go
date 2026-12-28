package keeper

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/futurelastic/muster/internal/filelock"
)

// SocketPath is the frozen rule for a keeper's socket: under stateDir, in k/,
// named by the first 16 hex characters of the SHA-256 of the keeper
// directory's cleaned absolute path (ADR 890 § 3). A reader takes it from
// run.json; nothing else may guess it.
func SocketPath(stateDir, keeperDir string) string {
	abs, err := filepath.Abs(keeperDir)
	if err != nil {
		abs = keeperDir
	}
	sum := sha256.Sum256([]byte(filepath.Clean(abs)))
	return filepath.Join(stateDir, "k", hex.EncodeToString(sum[:8])+".s")
}

// The keeper holds one agent server's pipes and journal (ADR 890). These are
// the two dispatch words `cmd/muster` recognises.
const (
	KeeperArg     = "__keeper"
	KeeperExecArg = "__keeper-exec"
	// LockName is the lock file inside a keeper directory.
	LockName = "keeper.lock"
)

// Build is the build the keeper reports in `hello`. The binary sets it.
var Build = "dev"

// protocols is every protocol version this build's keeper speaks.
var protocols = []int{Protocol}

// maxMaxLine is the highest line limit a keeper takes. A line and the form
// recorded in its place must fit in one frame together.
const maxMaxLine = maxFrameBody / 2

// Config are the tunables that come in the start spec; zero is the default.
// Changing a default is not a protocol change.
type Config struct {
	MaxLine    int64 `json:"maxLine,omitempty"`    // bytes in one line, 32 MiB; at most 64 MiB
	Segment    int64 `json:"segment,omitempty"`    // bytes in one journal segment, 8 MiB
	Bound      int64 `json:"bound,omitempty"`      // bytes in the journal, 128 MiB
	MaxWaiting int   `json:"maxWaiting,omitempty"` // lines waiting for the agent, 16
	GraceMs    int   `json:"graceMs,omitempty"`    // time an agent is given to stop, 5 s
}

func (c Config) withDefaults() Config {
	if c.MaxLine <= 0 {
		c.MaxLine = defaultMaxLine
	}
	if c.Segment <= 0 {
		c.Segment = defaultSegment
	}
	if c.Bound <= 0 {
		c.Bound = defaultBound
	}
	if c.MaxWaiting <= 0 {
		c.MaxWaiting = 16
	}
	if c.GraceMs <= 0 {
		c.GraceMs = 5000
	}
	return c
}

// StartSpec is what the service hands the keeper over its standard input. It is
// not frozen: starter and keeper are the same build at that moment.
type StartSpec struct {
	Dir    string   `json:"dir"`
	Socket string   `json:"socket"`
	Agent  execSpec `json:"agent"`
	Mask   []Mask   `json:"mask"`
	Config Config   `json:"config"`
	Reap   bool     `json:"reap,omitempty"`
	// Settles is a keeper End starts for the agent of an earlier one.
	Settles bool `json:"settles,omitempty"`
	// CallersDir: Dir is the caller's to make (StartOptions).
	CallersDir bool `json:"callersDir,omitempty"`
}

// answer is the one line the keeper writes on standard output: ready, or a
// refusal with one of the codes below and, for a person, why.
type answer struct {
	Ready  bool   `json:"ready,omitempty"`
	Error  string `json:"error,omitempty"`
	Detail string `json:"detail,omitempty"`
}

// The refusal codes (ADR 890 § 1).
const (
	codeHeld          = "held"
	codeAgentNotGone  = "agent-not-gone"
	codeSocketTooLong = "socket-path-too-long"
	codeJournal       = "journal"
	codeJournalNewer  = "journal-newer"
	codeStart         = "start-failed"
)

// refusal is why a keeper did not start.
type refusal struct {
	code string
	err  error
}

func (r *refusal) Error() string { return r.code + ": " + r.err.Error() }

func refuse(code string, err error) *refusal { return &refusal{code: code, err: err} }

// KeeperMain is the body of `muster __keeper`. It returns the process exit
// code. The start spec is read from standard input; readiness or a refusal is
// written to standard output.
func KeeperMain(stdin io.Reader, stdout io.Writer) int {
	// The service that starts a keeper may be gone before the answer is written,
	// and its terminal long before the keeper ends. The two signals are taken and
	// dropped, not ignored: an ignored signal would stay ignored in the agent.
	dropped := make(chan os.Signal, 1)
	signal.Notify(dropped, syscall.SIGHUP, syscall.SIGPIPE)
	go func() {
		for range dropped {
		}
	}()
	term := make(chan os.Signal, 1)
	signal.Notify(term, syscall.SIGTERM)

	var spec StartSpec
	if err := json.NewDecoder(stdin).Decode(&spec); err != nil {
		reply(stdout, answer{Error: codeStart, Detail: "the start spec does not parse"})
		return 1
	}
	k, ref := newKeeper(spec)
	if ref != nil {
		reply(stdout, answer{Error: ref.code, Detail: ref.err.Error()})
		return 1
	}
	reply(stdout, answer{Ready: true})
	k.serve(term)
	_ = k.lock.Release()
	return 0
}

func reply(w io.Writer, a answer) {
	b, _ := json.Marshal(a)
	_, _ = w.Write(append(b, '\n'))
}

// keeper is the running process. newKeeper makes one, having taken the lock and
// settled any earlier agent.
//
// mu is the state lock (ADR 890 § 7): who is attached, which lines wait and which
// one is being written change under it, and so does every journal record that says
// what became of a line. That is what makes a valid attach a single cut-off.
// The journal's own lock is taken inside it, never the other way round.
type keeper struct {
	dir    string
	socket string
	cfg    Config
	j      *Journal
	lock   *filelock.Guard
	ln     net.Listener
	agent  *agentProc
	reap   *reaper // nil unless the start asked for it

	mu       sync.Mutex
	turn     *sync.Cond // a line waits, or no more will be written
	run      Run
	masks    []Mask
	cur      *conn // the attached connection, or the last one that was
	waiting  []*pending
	writing  *uint64
	ending   bool // no more lines are taken: the agent ended or is being stopped
	blocked  bool
	refusals uint64 // times the journal did not take a record
	watching bool   // a goroutine looks for the disk to come back
	closed   bool
	opened   map[*conn]struct{} // connected, not attached
	exitSeq  uint64             // the agent's exit record, 0 before
	stderr   []byte
	cutErr   bool // stderr is no longer the whole of it

	retrying atomic.Int32 // records waiting for the disk

	stopOnce  sync.Once
	stopping  chan struct{} // stop was asked
	stopped   chan struct{} // and has done what it can
	agentGone chan struct{} // the agent was collected
	treeDone  chan struct{} // and what it left was dealt with, where the keeper reaps
	told      chan struct{} // a service has been sent the exit
	tellOnce  sync.Once
	giveUp    chan struct{} // stop trying to record; the keeper ends
	done      chan struct{}
}

// pending is one line on its way to the agent.
type pending struct {
	from *conn
	id   string
	line []byte
	rec  []byte // nil: record the line
	mask []Mask
}

// acquire is filelock.Acquire; a test has the folder go while it runs.
var acquire = filelock.Acquire

// newKeeper takes the lock, settles an earlier agent, opens the journal, listens,
// and starts the agent.
func newKeeper(spec StartSpec) (_ *keeper, ref *refusal) {
	cfg := spec.Config.withDefaults()
	switch {
	case !filepath.IsAbs(spec.Dir) || !filepath.IsAbs(spec.Socket):
		return nil, refuse(codeStart, errors.New("the keeper's directory and socket must be absolute paths"))
	case cfg.MaxLine > maxMaxLine:
		return nil, refuse(codeStart, fmt.Errorf("a line limit of %d bytes is over %d", cfg.MaxLine, int64(maxMaxLine)))
	case len(spec.Socket) > socketPathMax:
		return nil, refuse(codeSocketTooLong, fmt.Errorf("%d bytes, %d allowed: %s", len(spec.Socket), socketPathMax, spec.Socket))
	}
	if err := os.Chdir("/"); err != nil {
		return nil, refuse(codeStart, err)
	}
	// A keeper can come to run long after it was started, when the service that started
	// it has gone and the next one has judged the folder and removed it. So where that is
	// done, the folder is the caller's to make, and one that is gone starts nothing.
	if !spec.Reap && !spec.Settles && !spec.CallersDir {
		if err := os.MkdirAll(spec.Dir, 0o700); err != nil {
			return nil, refuse(codeStart, err)
		}
	}
	lock, err := acquire(filepath.Join(spec.Dir, LockName))
	if errors.Is(err, filelock.ErrHeld) {
		return nil, refuse(codeHeld, err)
	}
	if err != nil {
		return nil, refuse(codeStart, err)
	}
	if there, err := lock.InPlace(); err != nil || !there {
		_ = lock.Release()
		return nil, refuse(codeStart, errors.Join(errors.New("the keeper's directory was removed"), err))
	}
	k := &keeper{
		dir: spec.Dir, socket: spec.Socket, cfg: cfg, lock: lock,
		opened:   map[*conn]struct{}{},
		stopping: make(chan struct{}), stopped: make(chan struct{}),
		agentGone: make(chan struct{}), treeDone: make(chan struct{}), told: make(chan struct{}),
		giveUp: make(chan struct{}), done: make(chan struct{}),
	}
	k.turn = sync.NewCond(&k.mu)
	k.addMasksLocked(spec.Mask)
	defer func() {
		if ref == nil {
			return
		}
		if k.agent != nil {
			k.agent.abandon()
		}
		if k.ln != nil {
			_ = k.ln.Close()
		}
		if k.j != nil {
			_ = k.j.close()
		}
		_ = lock.Release()
	}()

	boot, err := bootID()
	if err != nil {
		return nil, refuse(codeStart, fmt.Errorf("reading the boot id: %w", err))
	}
	if err := settle(spec.Dir, boot); err != nil {
		return nil, refuse(codeAgentNotGone, err)
	}
	k.j, err = openJournal(filepath.Join(spec.Dir, "journal"), cfg.Segment, cfg.Bound)
	if errors.Is(err, ErrJournalNewer) {
		return nil, refuse(codeJournalNewer, err)
	}
	if err != nil {
		return nil, refuse(codeJournal, err)
	}
	if err := removeTemporary(spec.Dir); err != nil {
		return nil, refuse(codeStart, err)
	}
	self, err := processStart(os.Getpid())
	if err != nil {
		return nil, refuse(codeStart, fmt.Errorf("reading the keeper's start time: %w", err))
	}
	k.run = Run{
		Boot: boot, Run: newRunID(), Socket: spec.Socket,
		Keeper: KeeperInfo{Pid: os.Getpid(), Started: self},
	}
	if spec.Reap {
		shown, err := Cleared(spec.Dir) // read before this run's file replaces it
		if err != nil {
			return nil, refuse(codeStart, err)
		}
		if k.run.Tree = treeLost; shown {
			k.run.Tree = treeClear // no agent of this run exists yet
		}
		if err := becomeReaper(); err != nil {
			return nil, refuse(codeStart, fmt.Errorf("becoming the reaper of the agent's processes: %w", err))
		}
	}
	if err := writeRun(spec.Dir, k.run); err != nil {
		return nil, refuse(codeStart, err)
	}
	// Listen before the agent is started, so a service that reads `ready` can
	// always connect (ADR 890 § 1, the order inside the keeper).
	if err := k.listen(); err != nil {
		return nil, refuse(codeStart, err)
	}
	k.agent, err = startAgent(spec.Agent)
	if err != nil {
		return nil, refuse(codeStart, err)
	}
	k.run.Agent = &k.agent.info
	if k.run.Tree == treeClear {
		k.run.Tree = "" // from here it has to be shown again
	}
	if err := writeRun(spec.Dir, k.run); err != nil {
		return nil, refuse(codeStart, err)
	}
	if _, err := k.j.append(kStart, Frame{Run: k.run.Run, Build: Build, Agent: k.run.Agent}, nil); err != nil {
		return nil, refuse(codeJournal, err)
	}
	if err := k.agent.release(); err != nil {
		return nil, refuse(codeStart, err)
	}
	if spec.Reap {
		k.reap = reapAgent(k.agent)
	}
	return k, nil
}

// listen creates the keeper's socket, owner-only in an owner-only folder.
func (k *keeper) listen() error {
	folder := filepath.Dir(k.socket)
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return err
	}
	st, err := os.Stat(folder)
	if err != nil {
		return err
	}
	if st.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("the socket's folder is open to others (%v): %s", st.Mode().Perm(), folder)
	}
	// The lock is held, so whatever is there belongs to no running keeper.
	if err := os.Remove(k.socket); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	ln, err := net.Listen("unix", k.socket)
	if err != nil {
		return err
	}
	k.ln = ln
	return os.Chmod(k.socket, 0o600)
}

// settleGrace is how long an agent an earlier keeper left is given to stop.
const settleGrace = 5 * time.Second

// settle deals with an earlier agent (ADR 890 § 5). A free lock says that no
// keeper runs, not that its agent is gone. It answers nil only when nothing of
// that agent's group runs any more; anything it cannot tell is an error.
func settle(dir, boot string) error {
	prior, err := readRun(dir)
	if err != nil {
		return err
	}
	a := prior.Agent
	if a == nil || (prior.Boot != "" && boot != "" && prior.Boot != boot) {
		return nil
	}
	_, err = processStart(a.Pid)
	if errors.Is(err, errNoProcess) {
		// The agent's own process is gone; what it started may not be.
		empty, err := leftBehind(*a)
		if err != nil || empty {
			return err
		}
	} else {
		same, err := sameProcess(a.Pid, a.Started)
		if err != nil {
			return err
		}
		if !same {
			return nil // the id was given to another process: signal nothing
		}
	}
	if !endGroup(a.Pgrp, settleGrace) {
		return fmt.Errorf("the group of the earlier agent (process %d) is still running", a.Pid)
	}
	return nil
}

func newRunID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// addMasksLocked registers secrets for the rest of the run.
func (k *keeper) addMasksLocked(masks []Mask) {
	for _, m := range masks {
		if len(m.Value) < minMaskLen {
			continue
		}
		dup := false
		for _, e := range k.masks {
			dup = dup || e == m
		}
		if !dup {
			// A new array each time: a reader may hold the old one.
			k.masks = append(k.masks[:len(k.masks):len(k.masks)], m)
		}
	}
}

// secrets is every value registered so far. It is not changed afterwards.
func (k *keeper) secrets() []Mask {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.masks
}
