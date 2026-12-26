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
	"path/filepath"
	"strings"
	"sync"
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

// Build is the build string the keeper reports in `hello`. It is set from the
// service's own version at start; "dev" otherwise.
var Build = "dev"

// Config are the tunables that come in the start spec. Changing a default is
// not a protocol change.
type Config struct {
	MaxLine    int64
	Segment    int64
	Bound      int64
	MaxWaiting int
	GraceMs    int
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
	Dir     string `json:"dir"`
	Socket  string `json:"socket"`
	Argv    []string
	Env     []string
	WorkDir string `json:"workDir"`
	Mask    []Mask `json:"mask"`
	MaxLine int64  `json:"maxLine"`
	Segment int64  `json:"segment"`
	Bound   int64  `json:"bound"`
	MaxWait int    `json:"maxWaiting"`
	GraceMs int    `json:"graceMs"`
}

func (s StartSpec) config() Config {
	return Config{MaxLine: s.MaxLine, Segment: s.Segment, Bound: s.Bound, MaxWaiting: s.MaxWait, GraceMs: s.GraceMs}
}

// refusal is the one line the keeper writes on standard output when it will not
// serve, with the code the plan lists.
type refusal struct {
	Error string `json:"error"`
}

type readyMsg struct {
	Ready bool `json:"ready"`
}

// KeeperMain is the body of `muster __keeper`. It returns the process exit
// code. The start spec is read from standard input; readiness or a refusal is
// written to standard output.
func KeeperMain(stdin io.Reader, stdout io.Writer) int {
	var spec StartSpec
	if err := json.NewDecoder(stdin).Decode(&spec); err != nil {
		writeJSONLine(stdout, refusal{Error: "start-failed"})
		return 1
	}
	k, code, errcode := newKeeper(spec)
	if errcode != "" {
		writeJSONLine(stdout, refusal{Error: errcode})
		return code
	}
	writeJSONLine(stdout, readyMsg{Ready: true})
	if err := k.serve(); err != nil {
		fmt.Fprintln(os.Stderr, "keeper:", err)
		return 1
	}
	return 0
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
		return 0 // released by a closing pipe: never run
	}
	_ = relR.Close()
	if err := execReplace(spec.Argv, spec.Env); err != nil {
		fmt.Fprintln(os.Stderr, "keeper-exec:", err)
		return 127
	}
	return 0
}

func writeJSONLine(w io.Writer, v any) {
	b, _ := json.Marshal(v)
	b = append(b, '\n')
	_, _ = w.Write(b)
}

// keeper is the running process. Its zero value is not usable; newKeeper makes
// one, having taken the lock and settled any earlier agent.
type keeper struct {
	dir    string
	socket string
	cfg    Config
	j      *Journal
	run    Run
	lock   *filelock.Guard
	ln     net.Listener

	mu      sync.Mutex
	agent   *agentProc
	masks   []Mask
	writing *uint64
	exited  *Exit
	blocked bool
	closed  bool
	sends   chan *pending
	streams map[*conn]struct{}

	stderr   []byte
	shutOnce sync.Once
}

// pending is one line on its way to the agent.
type pending struct {
	id   string
	line []byte
	rec  []byte
	mask []Mask
}

// newKeeper takes the lock, settles an earlier agent, opens the journal and
// writes run.json, listening on the socket only when the caller serves.
func newKeeper(spec StartSpec) (*keeper, int, string) {
	cfg := spec.config()
	if spec.Dir == "" || spec.Socket == "" {
		return nil, 1, "start-failed"
	}
	if max := socketPathMax(); max > 0 && len(spec.Socket) > max {
		return nil, 1, "socket-path-too-long"
	}
	if err := os.MkdirAll(spec.Dir, 0o700); err != nil {
		return nil, 1, "start-failed"
	}
	g, err := filelock.Acquire(filepath.Join(spec.Dir, LockName))
	if err != nil {
		return nil, 1, "held"
	}
	boot, _ := bootID()
	k := &keeper{
		dir:     spec.Dir,
		socket:  spec.Socket,
		cfg:     cfg,
		lock:    g,
		masks:   append([]Mask(nil), spec.Mask...),
		sends:   make(chan *pending, cfg.MaxWaiting),
		streams: map[*conn]struct{}{},
	}
	if code, errcode := k.settle(boot); errcode != "" {
		g.Release()
		return nil, code, errcode
	}
	j, err := openJournal(filepath.Join(spec.Dir, "journal"), cfg.Segment, cfg.Bound)
	if err != nil {
		g.Release()
		if errors.Is(err, ErrJournalNewer) {
			return nil, 1, "journal-newer"
		}
		return nil, 1, "journal"
	}
	k.j = j
	k.run = Run{
		V:      RunVersion,
		Boot:   boot,
		Run:    newRunID(),
		Socket: spec.Socket,
		Keeper: KeeperInfo{Pid: os.Getpid(), Started: nowStamp()},
	}
	if prior, err := readRun(spec.Dir); err == nil && prior.Exit != nil {
		k.exited = prior.Exit
	}
	if err := writeRun(spec.Dir, k.run); err != nil {
		g.Release()
		return nil, 1, "start-failed"
	}
	k.j.append(kStart, Frame{Run: k.run.Run, Build: Build}, nil)

	// Listen before the agent is started, so a service that reads `ready` can
	// always connect (ADR 890 § 1, the order inside the keeper).
	if err := k.listen(); err != nil {
		g.Release()
		return nil, 1, "start-failed"
	}

	agent, err := startAgent(execSpec{Argv: spec.Argv, Env: spec.Env, Dir: spec.WorkDir})
	if err != nil {
		_ = k.ln.Close()
		g.Release()
		return nil, 1, "start-failed"
	}
	k.agent = agent
	k.run.Agent = &AgentInfo{Pid: agent.pid, Started: agent.started, Pgrp: agent.pgrp}
	if err := writeRun(spec.Dir, k.run); err != nil {
		agent.abandon()
		_ = k.ln.Close()
		g.Release()
		return nil, 1, "start-failed"
	}
	k.j.append(kStart, Frame{Agent: k.run.Agent}, nil)
	agent.release()
	return k, 0, ""
}

// listen creates the keeper's unix socket. It is called once, before the agent
// starts, and its listener is closed by shutdown so serve can return.
func (k *keeper) listen() error {
	_ = os.Remove(k.socket)
	if err := os.MkdirAll(filepathDir(k.socket), 0o700); err != nil {
		return err
	}
	ln, err := net.Listen("unix", k.socket)
	if err != nil {
		return err
	}
	if err := os.Chmod(k.socket, 0o600); err != nil {
		_ = ln.Close()
		return err
	}
	k.ln = ln
	return nil
}

// settle deals with an earlier agent a free lock left behind (ADR 890 § 5). It
// returns a refusal code only when the agent cannot be confirmed gone.
func (k *keeper) settle(boot string) (int, string) {
	prior, err := readRun(k.dir)
	if err != nil || prior.Agent == nil {
		return 0, ""
	}
	a := prior.Agent
	// Another boot, or no such process: gone.
	if prior.Boot != "" && boot != "" && prior.Boot != boot {
		return 0, ""
	}
	if !processAlive(a.Pid) {
		return 0, ""
	}
	start, _ := processStart(a.Pid)
	if start != "" && a.Started != "" && start != a.Started {
		return 0, "" // the id was reused: signal nothing
	}
	// The agent is still there. Stop its group and wait.
	_ = killGroupTerm(a.Pgrp)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if !groupAlive(a.Pgrp) {
			return 0, ""
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = killGroupKill(a.Pgrp)
	for i := 0; i < 40; i++ {
		if !groupAlive(a.Pgrp) {
			return 0, ""
		}
		time.Sleep(50 * time.Millisecond)
	}
	return 1, "agent-not-gone"
}

// recordFrame renders one journal record as a wire frame.
func recordFrame(r Record) Frame {
	f := r.Head
	f.K = r.Kind
	f.S = r.Seq
	f.T = r.T
	return f
}

// hello builds the opening snapshot.
func (k *keeper) hello() Frame {
	first := k.j.last() + 1
	if recs, _ := k.j.since(k.j.floorSnapshot().Through + 1); len(recs) > 0 {
		first = recs[0].Seq
	}
	k.mu.Lock()
	exited := k.exited
	agent := k.run.Agent
	k.mu.Unlock()
	return Frame{
		K:         kHello,
		Protocols: []int{Protocol},
		Run:       k.run.Run,
		Pid:       os.Getpid(),
		Build:     Build,
		Agent:     agent,
		First:     first,
		Last:      k.j.last(),
		Exited:    exited,
	}
}

func newRunID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// maskBytes replaces every registered secret in b. Longest values first, so a
// shorter value inside a longer one cannot split it.
func maskBytes(b []byte, masks []Mask) []byte {
	if len(masks) == 0 || len(b) == 0 {
		return b
	}
	ordered := append([]Mask(nil), masks...)
	for i := 1; i < len(ordered); i++ {
		for j := i; j > 0 && len(ordered[j].Value) > len(ordered[j-1].Value); j-- {
			ordered[j], ordered[j-1] = ordered[j-1], ordered[j]
		}
	}
	s := string(b)
	changed := false
	for _, m := range ordered {
		if len(m.Value) < minMaskLen || m.Value == "" {
			continue
		}
		if strings.Contains(s, m.Value) {
			s = strings.ReplaceAll(s, m.Value, "[secret:"+m.Name+"]")
			changed = true
		}
	}
	if !changed {
		return b
	}
	return []byte(s)
}

// recordMasked renders a body for the journal: the recorded form when the
// driver gave one, otherwise the line with the current masks applied.
func (k *keeper) recordMasked(rec, line []byte) []byte {
	if rec != nil {
		return rec
	}
	return maskBytes(line, k.snapshotMasks())
}

func (k *keeper) snapshotMasks() []Mask {
	k.mu.Lock()
	defer k.mu.Unlock()
	return append([]Mask(nil), k.masks...)
}

func (k *keeper) addMasks(masks []Mask) {
	k.mu.Lock()
	defer k.mu.Unlock()
	for _, m := range masks {
		if m.Value == "" || len(m.Value) < minMaskLen {
			continue
		}
		dup := false
		for _, e := range k.masks {
			if e.Name == m.Name && e.Value == m.Value {
				dup = true
				break
			}
		}
		if !dup {
			k.masks = append(k.masks, m)
		}
	}
}
