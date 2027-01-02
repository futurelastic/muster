package opencode

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/privfs"
	"github.com/futurelastic/muster/internal/procgroup"
	"github.com/futurelastic/muster/internal/sandbox"
	"github.com/futurelastic/muster/internal/sessionslice"
)

// defaultProbeTimeout bounds `opencode --version`. It is the bound on a
// STARTUP step, so it is short; a runtime that misses it is not dropped (muster
// #297) — the service tries again, with a longer bound, in the background.
const defaultProbeTimeout = 5 * time.Second

// Availability is what a Probe-style check reports about the local
// opencode install, established WITHOUT starting a server and WITHOUT
// committing to any working directory — muster issue #55's third
// deliverable: "absent install is a first-class answer, not a startup
// crash."
type Availability struct {
	// Installed is true when the binary was found and answered --version.
	Installed bool
	// Path is the resolved executable, set whenever LookPath succeeded —
	// even if the version check that follows it then failed, so a caller
	// diagnosing a broken install still learns which binary was tried.
	Path string
	// Version is `opencode --version`'s trimmed output, best effort.
	Version string
	// Cause classifies Err (muster #297). Empty when Installed is true.
	Cause fleet.UnavailableCause
	// Err explains why Installed is false. Nil when Installed is true.
	Err error
}

// Locate resolves bin (empty means the default, "opencode" on PATH) WITHOUT
// running it, and classifies a failure: not found is "not installed", found
// but not runnable is "not executable". It is the half of Probe that needs no
// process, so a caller that must not execute anything — the doctor — asks the
// same question Probe's first step asks and cannot disagree with it.
func Locate(bin string) (path string, cause fleet.UnavailableCause, err error) {
	if bin == "" {
		bin = defaultBin
	}
	path, err = exec.LookPath(bin)
	if err == nil {
		return path, "", nil
	}
	return "", classifyStartError(err, fleet.CauseProbeFailed), fmt.Errorf("opencode: %q not found on PATH: %w", bin, err)
}

// classifyStartError reads why a binary could not be found or started. Not
// found is "not installed"; present but refused by the operating system —
// permissions, a file that is not an executable — is "not executable".
// fallback is returned for anything else.
func classifyStartError(err error, fallback fleet.UnavailableCause) fleet.UnavailableCause {
	switch {
	case errors.Is(err, exec.ErrNotFound), errors.Is(err, fs.ErrNotExist):
		return fleet.CauseNotInstalled
	case errors.Is(err, fs.ErrPermission), errors.Is(err, syscall.ENOEXEC):
		return fleet.CauseNotExecutable
	}
	return fallback
}

// Probe reports whether opencode can be found and run on this machine.
// bin overrides the default lookup ("opencode" on PATH); empty uses the
// default. It never starts a server and never touches a working
// directory — the two things #55 flagged as not this check's business.
func Probe(ctx context.Context, bin string) Availability {
	return probe(ctx, bin, defaultProbeTimeout)
}

// probe is Probe with the deadline on `--version` made explicit.
func probe(ctx context.Context, bin string, within time.Duration) Availability {
	path, cause, err := Locate(bin)
	if err != nil {
		return Availability{Cause: cause, Err: err}
	}
	cctx, cancel := context.WithTimeout(ctx, within)
	defer cancel()
	out, err := exec.CommandContext(cctx, path, "--version").Output()
	if err != nil {
		cause := classifyStartError(err, fleet.CauseProbeFailed)
		// Our own deadline fired while the caller's context was still live:
		// the binary did not answer in time, which is a fact about load and
		// not about the install. Never mistake it for a broken binary.
		if errors.Is(cctx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			cause = fleet.CauseProbeTimeout
		}
		return Availability{Path: path, Cause: cause, Err: fmt.Errorf("opencode: %q --version failed: %w", path, err)}
	}
	return Availability{Installed: true, Path: path, Version: strings.TrimSpace(string(out))}
}

// process owns one spawned opencode server subprocess and its process group.
type process struct {
	cmd *exec.Cmd
	// group is what stops the server's whole tree (internal/procgroup): a
	// process group on Unix, a kill-on-close Job Object on Windows. Nil only in
	// a test that builds a process by hand; stop then falls back to killing the
	// server itself.
	group *procgroup.Group
	// done is closed when the single Wait on cmd returns, so "has it exited"
	// is a channel read anywhere (readiness, State, stop) and Wait is called
	// exactly once.
	done chan struct{}
	// started is when the process was started, and exitedAt when Wait returned. The
	// second is written before done is closed, so a reader that has seen done closed
	// reads it without a lock; before that it is not to be read (muster #506).
	started, exitedAt time.Time
	// adopted is set for a process this service did not start: a runtime an earlier
	// service left running and this one took over (muster #576; adopt.go). cmd and
	// group are nil then, there is no exit status to read, and done is closed by a
	// liveness poll instead of a Wait.
	adopted *adoption
}

// pid is the process's id: its own child's, or an adopted runtime's. 0 when there is
// none to name.
func (p *process) pid() int {
	switch {
	case p == nil:
		return 0
	case p.adopted != nil:
		return p.adopted.pid
	case p.cmd != nil && p.cmd.Process != nil:
		return p.cmd.Process.Pid
	}
	return 0
}

// exitSummary says how the process ended and how long it ran, for the one place a
// reader asks why a session is dead (muster #506): the runtime's own exit code or
// the signal that ended it, and the time it was up. Only codes and durations, never
// what the process wrote. Valid once exited() is true; "" before, or with no Wait
// to read.
func (p *process) exitSummary() string {
	if p != nil && p.adopted != nil {
		return p.adopted.exitSummary(p)
	}
	if p == nil || p.cmd == nil || p.cmd.ProcessState == nil || !p.exited() {
		return ""
	}
	how := p.cmd.ProcessState.String() // "exit status 1", "signal: killed"
	if !p.started.IsZero() && !p.exitedAt.IsZero() {
		how += ", up " + p.exitedAt.Sub(p.started).Round(time.Second).String()
	}
	return how
}

// killedBy reports whether the child ended on sig. False until it has exited, and
// wherever the platform has no signals to report.
func (p *process) killedBy(sig syscall.Signal) bool {
	if p == nil || p.cmd == nil || p.cmd.ProcessState == nil || !p.exited() {
		return false
	}
	ws, ok := p.cmd.ProcessState.Sys().(syscall.WaitStatus)
	return ok && ws.Signaled() && ws.Signal() == sig
}

// exited reports whether the child has already been reaped.
func (p *process) exited() bool {
	if p == nil {
		return true
	}
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// server is one running opencode server this driver talks to: its address and
// credential, the process behind it, and the session-scoped directory it owns.
//
// In the production (isolated) mode there is one per session, so its
// credential and environment are that session's alone. In shared mode — the
// test seam WithBaseURL — there is exactly one and proc/dir are nil.
type server struct {
	// slotCh caps the requests in flight to this server (engineflight.go); made on
	// first use.
	slotOnce sync.Once
	slotCh   chan struct{}

	baseURL  string
	username string
	// wire is the protocol this server speaks (protocol.go, muster #696): chosen
	// from the runtime's version when the server is started or adopted from a
	// record, and read by exchange (client.go) and the readiness wait to
	// translate. The zero value is the 1.x line, so a server built by a path
	// that predates this reads and starts as it always did.
	wire wireProtocol
	// wireToken is the marker this start wrote into the session's configuration
	// and now waits for the runtime to report (wire2_readiness.go, muster #696).
	// Empty on the 1.x line, which has no configuration window to close, and on a
	// shared server. Read by afterStart.
	wireToken string
	// warmupSpent is set once a 2.x catalogue read has waited out
	// wire2WarmupSettle on this server and still did not find a configured,
	// non-denied provider listed by a route (muster #710). A policy entry the
	// driver could not read denies nothing, so such a provider can leave the
	// routes permanently short; the wait is paid once, then every later read
	// returns after one read rather than 3 s again. Zero value false.
	warmupSpent atomic.Bool
	// password is this server's own credential. Generated per process, held
	// only in memory, and handed to the child through its environment — never
	// argv, never a file this driver writes (the provider ruling on #55).
	// NEVER logged.
	password string
	proc     *process
	// sandbox is the profile this server's process runs under, nil when it is
	// not sandboxed (muster #281). Reported on every state read.
	sandbox *fleet.SandboxState
	// cutReply is the reply a start found cut by the end of the service (muster
	// #992), empty when there is none. Written before the server is tracked, and
	// read-only after.
	cutReply string
	// cwdGiven is the working directory exactly as this server's process was
	// started in it, and cwdPlanned the real path its sandbox plan granted for it
	// (muster #474). Both are empty when there is nothing to compare: the session
	// is not sandboxed, or the host's mechanism holds its grant by the directory
	// itself rather than by its path (sandbox.go, noteWorkdir). Written once,
	// before the server is tracked, and read-only after.
	cwdGiven, cwdPlanned string
	// permission is the posture this server's configuration was written with:
	// "bypass" for a pre-approved session (muster #283), empty when none was
	// configured — which is not a claim about what the runtime defaults to.
	permission fleet.PermissionModeState
	// dir is the session-scoped directory (HOME, TMPDIR, XDG_*), removed with
	// the server. Empty in shared mode.
	dir string
	// credential is which of the provider's two accounts this server's session was
	// put on at its start (muster #458); empty when the service chose none. Written
	// once, before the server is tracked, and read-only after.
	credential fleet.CredentialKind
	// credMu serialises this server's credential work (muster #702): a store lists
	// the credentials that are there, adds one and deletes the old, and a renewal
	// arriving in the middle of that could leave the server holding a stale sign-in
	// the new one was meant to replace. It guards no field of its own — it orders
	// the requests to the server's credential routes — so it is taken only around
	// that whole sequence (wire2_credential.go), never around a single request.
	credMu sync.Mutex
	// toolServers are the names of the operator's tool servers this server's session
	// was configured with (muster #466), which the status check after the runtime is up
	// asks about. Written once, before the server is tracked, and read-only after.
	toolServers []string
	// messagingName is what the service's messaging tool is called in this server's
	// configuration, empty when it was not given (muster #639; messagingtool.go).
	// Written once, before the server is tracked, and read-only after. It is not in
	// toolServers: that list refuses a start, and this tool never does.
	messagingName string
	// messaging is what a state says of the tool. It is atomic because the start
	// writes it after the server is tracked, where a listing may already read it.
	messaging atomic.Pointer[fleet.MessagingTool]
	// plugins is what must have loaded before this session is answered (muster
	// #631), nil when its definition names none. Written once, before the server is
	// tracked, and read-only after.
	plugins *pluginCheck
	// proveGuardIn is the working directory an `auto` session's 2.x start is
	// proven for (muster #798, proveWire2AutoGuard). Empty for every other start.
	proveGuardIn string
	// logs is the tail of the process's own log (muster #284); nil in shared
	// mode, where the server is not this driver's to read. Every method on it
	// tolerates nil.
	logs *logCapture
	// gone is set once the loss of this server's session has been announced on
	// the event plane, so a deliberate close and the bus connection ending
	// right after it do not both report. Isolated mode only: in shared mode a
	// session's end does not end the connection.
	gone atomic.Bool
	// persisted is set once the session on this server has a record on disk
	// (muster #282). A server that is merely STOPPED with the service keeps its
	// directory — the session's database is what a restart finds again — while a
	// server whose session was closed, or never came to exist, removes it.
	persisted atomic.Bool
	// status keeps what this driver read of the server between requests, so a
	// listing does not ask it again (muster #419; statuscache.go). Zero value ready.
	status statusCache
	// scratch is the last measurement of the session's tmp/ directory (muster #419;
	// scratch.go). Zero value ready.
	scratch scratchMemo
	// rss is the last measurement of the session's resident memory, for State and
	// List to report (muster #535; memory.go). Zero value ready.
	rss rssMemo

	// park is non-nil once the driver stopped this server on purpose because its
	// session had nothing to do (muster #421; park.go). It is stored BEFORE the
	// process is stopped, so whoever sees the process gone also sees why. A
	// stopped server never runs again — a revive builds a new one — so the flag
	// stays for this server's life, and a failed revive replaces the note, never
	// edits it.
	park atomic.Pointer[parkNote]
	// copy is the history copy a read-only shell server serves from (muster
	// #1033; history.go). Nil on every real server.
	copy *historyCopy
	// awakeSince is when this server was placed, for state.engine (muster #1033).
	awakeSince time.Time
	// lastActive is when this server last did something for its session, in unix
	// nanoseconds: it started, this driver wrote to it, or its event stream said the
	// session changed (park.go).
	lastActive atomic.Int64
	// watch is set when a park check found the session busy: it is then checked on
	// every sweep, whatever lastActive says, until it is first seen idle, and that
	// moment is when its quiet time starts. It is how a long turn nobody was
	// subscribed to is still waited out for a full bound afterwards.
	watch atomic.Bool

	// strayStopped and strayLeft are what the teardown found of the processes the
	// session started outside the server's process group (muster #405): stopped, and
	// still running after the wait. Written inside once, read by onTeardown.
	strayStopped, strayLeft []strayProc
	// straySweep is whether the teardown looks for them: set by the driver that
	// tracks the server, so a server nobody tracks looks for none.
	straySweep bool
	// trail is the list of the engine's processes kept while it lives (muster #913;
	// trail.go), nil where none is kept. Set once the server serves a session, after
	// the server is tracked, so it is atomic.
	trail atomic.Pointer[procTrail]
	// deferRemoval is whether the teardown sets the directory aside and has it
	// deleted in the background (privfs.Discard, muster #436) instead of deleting it
	// before it returns. Set by the driver, and only where a state directory will
	// finish the job after a restart: a driver without one has nobody to find a
	// directory left half-deleted, so it deletes in full.
	deferRemoval bool

	once       sync.Once
	onTeardown func(*server)

	// stopping is set the moment this driver starts stopping the server — a close,
	// a park, the service shutting down — before the process is signalled. A process
	// that exits with it still unset exited on its own (muster #506): the one fact
	// that tells a death from a stop without a reader having to guess from timing.
	stopping atomic.Bool

	// wedge is non-nil once this driver decided the server is broken and is about to
	// replace it (muster #513; wedge.go). Like park, it is stored BEFORE the process is
	// stopped, so whoever sees the process gone also sees why, and a stopped server
	// never runs again. health is what that decision is made from; restarting makes
	// sure one goroutine decides it.
	wedge      atomic.Pointer[wedgeNote]
	health     wedgeHealth
	restarting atomic.Bool

	// feed is the one connection to this server's event bus, and who follows it
	// (bus.go, muster #563). Made on first use, under feedMu.
	feedMu sync.Mutex
	feed   *busFeed

	// upstream is what this server's event bus last said about an assistant message the
	// runtime announced and has not finished (wedge.go, muster #626; corrected by #680).
	// Reported in the cause when a silent runtime is replaced: it is measured, not proof
	// that a model request is out.
	upstream upstreamTrack

	// oomBase is how many processes the runtime's control group (memguard.go,
	// countingGroup) had had killed for memory when
	// this server started, and oomBaseOK whether that could be read (muster #534;
	// memguard.go). A server that dies of SIGKILL with the figure higher was killed
	// for memory. Written once, before the server is tracked.
	oomBase   int64
	oomBaseOK bool
	// oomSettled is closed once this driver has decided whether this server's process
	// was killed by the kernel for memory (muster #627). watchOOM is the one place
	// that makes that decision, and it arms the channel before the server is tracked,
	// so the two announcing paths (watchExit, busSettled) can wait on it and an OOM
	// kill is parked before either reports the session gone. Nil for a server no
	// decision will be made about — an adopted runtime, or a driver with no record
	// store — and a waiter then does not wait.
	oomSettled chan struct{}
}

// teardown stops the server's process group and removes its session-scoped
// directory. Safe to call any number of times, from any goroutine.
func (s *server) teardown() { s.stop(false) }

// pauseForShutdown stops the server the way the service stopping does: the
// process group goes, but a persisted session keeps its directory, because the
// session has not been closed and the next start will look for it there.
func (s *server) pauseForShutdown() { s.stop(true) }

func (s *server) stop(keepPersisted bool) {
	if s == nil {
		return
	}
	s.stopping.Store(true)
	s.once.Do(func() {
		// The engine's descendants are listed BEFORE its group is stopped
		// (muster #763): a tool server that ignores its closed input can leave
		// the group and hide its environment, but while the engine lives its
		// parent link is what names it. The group stop does not reach it; the
		// list does.
		//
		// An engine that has already died has no descendants to read: the list kept
		// while it lived stands in (muster #913), checked the same way. Its lock is
		// held across the stop, so watchExit and this stop do not end it at the same
		// time.
		var listed []listedProc
		var trail *procTrail
		if s.straySweep {
			listed = s.listOwnDescendants()
			if trail = s.trail.Load(); trail != nil {
				trail.mu.Lock()
				defer trail.mu.Unlock()
				listed = mergeListed(listed, trail.listedLocked())
			}
		}
		s.proc.stop()
		if s.straySweep {
			descStopped, descLeft := stopListed(filepath.Base(s.dir), listed)
			if trail != nil {
				trail.settleLocked(descLeft)
			}
			// The group stop does not reach a process that left the group (muster #405);
			// the scoped directory still names one, so this runs before it is removed.
			envStopped, envLeft := stopStraysIn(s.dir)
			s.strayStopped = mergeStrays(descStopped, envStopped)
			// A pid the descendant walk stopped is never also reported as left.
			s.strayLeft = withoutPidsSet(mergeStrays(descLeft, envLeft), pidsSet(s.strayStopped))
		}
		if s.dir != "" && !(keepPersisted && s.persisted.Load()) {
			if s.deferRemoval {
				_ = privfs.Discard(s.dir)
			} else {
				_ = privfs.RemoveAll(s.dir)
			}
		}
		if s.onTeardown != nil {
			s.onTeardown(s)
		}
	})
}

// engineIsOurs reports whether this server's engine is one the driver can trust
// to name its descendants: our own child that has not exited and whose parent in
// the process table is still this process, or an adopted runtime still answering
// on the port and directory its record named (muster #763). It gates the
// descendant read: a pid whose process is no longer the recorded engine is not a
// root to walk from.
func (s *server) engineIsOurs() bool {
	p := s.proc
	if p == nil {
		return false
	}
	if p.adopted != nil {
		again, ok := inspectServer(p.adopted.pid, p.adopted.root)
		return ok && again.dir == p.adopted.dir && again.port == p.adopted.port
	}
	if p.exited() {
		return false
	}
	pid := p.pid()
	if pid <= 1 {
		return false
	}
	e, ok := entryOf(pid)
	return ok && !e.zombie && e.uid == os.Getuid() && e.ppid == os.Getpid()
}

// listOwnDescendants lists the processes that are descendants of this server's
// engine, for stop to end after the group stop (muster #763). It returns nil when
// there is no engine to walk from — a shared server, a process already gone, a
// pid whose parent is no longer this driver — so nothing is listed that the
// driver cannot vouch for as the engine's. The engine is checked again after the
// list is read, so a list taken while the engine was ending is discarded.
func (s *server) listOwnDescendants() []listedProc {
	if s.dir == "" || s.proc == nil {
		return nil
	}
	engine := s.proc.pid()
	if engine <= 1 || !s.engineIsOurs() {
		return nil
	}
	listed, err := listDescendants(engine, filepath.Base(s.dir))
	if err != nil {
		return nil
	}
	if !s.engineIsOurs() {
		return nil
	}
	return listed
}

// freePort asks the OS for an unused TCP port on 127.0.0.1 and returns it
// immediately available for reuse.
//
// This is how "we choose the port" (#55) is actually true rather than
// aspirational: opencode's --port flag takes a number we supply, so there
// is nothing to discover afterwards — no startup-banner parsing, no port
// file, no environment variable the child publishes back to us. The
// alternative, --port 0 and reading the child's own log line for what it
// bound to, is exactly the discovery mechanism the issue found this
// runtime does not need.
func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, fmt.Errorf("opencode: choosing a port: %w", err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

// generateCredential returns a fresh random Basic-auth password. Held only
// in memory by the caller — see Driver.password's doc comment for the full
// chain of custody the provider ruling on #55 requires.
func generateCredential() (string, error) {
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("opencode: generating a credential: %w", err)
	}
	return hex.EncodeToString(buf[:]), nil
}

// runtimeLogLevel is the most the runtime may write to its log (muster #420).
//
// The runtime's own permission check logs "evaluated permission=bash
// pattern=<the whole command>" at INFO, to stderr and to the log file in the
// session's directory, so a secret a client passed on a command line is kept in
// plaintext. The runtime has no redaction hook; the one control it offers is
// this level, and it applies to the file as well as to stderr (measured on
// v1.18.3: at WARN neither carries the line, whether the command was allowed,
// denied or asked). WARN rather than ERROR because everything this driver reads
// is ERROR, and WARN is the quietest level that still shows an operator the
// runtime's own warnings; no WARN line carried command text in those runs.
const runtimeLogLevel = "WARN"

// buildServeCmd builds the exec.Cmd for `opencode serve`, and is the one
// place that decides its argv and environment — factored out of startServer so
// process_test.go can assert its shape directly (credential via env only,
// never argv; --mdns never present; --print-logs always present; the log
// capped at runtimeLogLevel) against the real code path rather than a
// duplicate of it.
//
// env is the BUILT environment (env.go): the child gets exactly that plus its
// own server credential, and nothing is inherited from this process. A nil env
// is therefore an empty environment, not "inherit".
func buildServeCmd(bin, workdir string, port int, username, password string, env []string, wrap []string, extraArgs ...string) *exec.Cmd {
	return buildServeCmdFor(wire1, bin, workdir, port, username, password, env, wrap, extraArgs...)
}

// buildServeCmdFor is buildServeCmd for a server on w (muster #696). The whole
// of the argv decision lives here; the difference by line is exactly the start
// flags docs/adr/575 measured against a real 2.x server:
//
//   - 2.x refuses the upper-case log level (`--log-level WARN` is an error,
//     `warn` is not), so the level is lower-cased for it;
//   - `--pure` is not a 2.x flag, so a bypass session's extraArgs are dropped
//     for it (the caller passes none on the 2.x line);
//   - `--print-logs` is a 1.x serve flag. On 2.x the server's own log prints
//     only under `--standalone`; `serve` still writes its "listening" line, and
//     the readiness wait watches the process rather than the flag, so dropping
//     it costs only the error NAME the 1.x bounded capture reads on a crash
//     (muster #288) — a degraded diagnostic, not a lost one, and passing a flag
//     2.x does not know would refuse the start outright.
func buildServeCmdFor(wire wireProtocol, bin, workdir string, port int, username, password string, env []string, wrap []string, extraArgs ...string) *exec.Cmd {
	serve := []string{"serve",
		"--port", strconv.Itoa(port),
		"--hostname", "127.0.0.1",
	}
	level := runtimeLogLevel
	if wire == wire2 {
		level = strings.ToLower(runtimeLogLevel)
	} else {
		// muster #288: without this the runtime logs nothing to stderr, and
		// the bounded capture (logcapture.go) has no error name to read.
		// One slice feeds both the plain and the sandboxed command.
		serve = append(serve, "--print-logs")
	}
	// muster #420: at its default level the runtime logs every permission it
	// evaluates, the FULL bash command included, into its per-session log. A
	// command that carries a credential (an auth header, a token in a URL)
	// then sits in plaintext for as long as the session directory lives.
	// The cap keeps ERROR (what #288 reads) and drops those lines.
	serve = append(serve, "--log-level", level)
	// Deliberately no --mdns: it defaults the bind to 0.0.0.0
	// (measured on #55), which nothing here wants — this server is
	// reached only by this driver, over loopback.
	//
	// muster #283: arguments a session's create asked for (a bypass session's
	// --pure). Never anything secret; the credential stays in the environment.
	serve = append(serve, extraArgs...)
	var cmd *exec.Cmd
	if len(wrap) > 0 {
		// muster #281: the runtime runs INSIDE the profile, so every tool it
		// starts inherits it. wrap is the facility's command and the profile (or
		// policy) it is given: paths and service names only — nothing secret — so it
		// travels as an argument; the credential still travels through the
		// environment alone.
		cmd = exec.Command(wrap[0], append(append([]string(nil), wrap[1:]...), append([]string{bin}, serve...)...)...)
	} else {
		cmd = exec.Command(bin, serve...)
	}
	if workdir != "" {
		cmd.Dir = workdir
	}
	// The credential travels through the ENVIRONMENT ONLY (Boss's provider
	// ruling on #55) — never as a command-line argument, which a process
	// table on the same machine can read, and never written to any file
	// this driver controls.
	cmd.Env = append(append([]string(nil), env...),
		"OPENCODE_SERVER_PASSWORD="+password,
		"OPENCODE_SERVER_USERNAME="+username,
	)
	// Its own process group (a Job Object on Windows), so stop can take down
	// everything the session's tools spawned and not just the server (muster
	// #280).
	procgroup.Prepare(cmd)
	// Stdout is discarded: this driver's diagnostics come from the HTTP layer
	// it talks to the server over. Stderr is nil here too and is replaced by
	// startServer with a bounded in-memory capture (logcapture.go, muster #284)
	// that exposes an error NAME and never the text, so the old reasoning —
	// one more place the credential could be echoed back and retained — still
	// holds: nothing a caller can read comes out of it.
	cmd.Stdout = nil
	cmd.Stderr = nil
	return cmd
}

// startAttempts bounds how often startServer retries after the child dies
// before becoming ready — the signature of losing the freePort race to
// another process that bound the port in between.
const startAttempts = 3

// startServer execs `opencode serve` for one session and waits for it to
// answer before returning. A failure at any step returns an error rather than
// panicking or calling log.Fatal — this package has no opinion on whether the
// absence of opencode should be fatal to its caller.
//
// freePort-then-exec has a gap in which another process can take the port. It
// is closed by checking, not by hoping: readiness counts only a 200 (a 401
// would mean a DIFFERENT server holds the port, with a different credential)
// and a child that exits before answering is retried on a fresh port.
func startServer(ctx context.Context, bin, workdir, username string, env []string, launch launchFunc, extraArgs ...string) (*server, error) {
	return startServerWire(ctx, wire1, "", bin, workdir, username, env, launch, extraArgs...)
}

// startServerWire is startServer for a server on w (muster #696). The wire is
// carried onto the server it returns, so every exchange with it is translated,
// and the readiness wait uses that line's route.
//
// wantVersion is the version the binary reported (muster #696 item 5), checked
// against what the readiness route says when the line reports one; empty means
// no check (the 1.x line, whose readiness route reports no version).
func startServerWire(ctx context.Context, wire wireProtocol, wantVersion, bin, workdir, username string, env []string, launch launchFunc, extraArgs ...string) (*server, error) {
	return startServerPlaced(ctx, nil, wire, wantVersion, bin, workdir, username, env, launch, extraArgs...)
}

// startServerPlaced is startServerWire that starts the runtime in the session
// slice (muster #706), when slice can place it; a nil slice places nothing.
//
// A slice that turns a start down must cost the session nothing, and nothing
// systemd-run prints is read to find out that it did: once a placed attempt has
// ended before the runtime answered, the last attempt is a plain one.
func startServerPlaced(ctx context.Context, slice *sessionslice.Launcher, wire wireProtocol, wantVersion, bin, workdir, username string, env []string, launch launchFunc, extraArgs ...string) (*server, error) {
	var lastErr error
	placedExited := false
	for attempt := 0; attempt < startAttempts; attempt++ {
		place := slice
		if (placedExited && attempt == startAttempts-1) || !place.Ready(ctx) {
			place = nil
		}
		// Each attempt notes its own two phases, so a start that took three
		// attempts shows three of each on the audit line (muster #476).
		begun := time.Now()
		s, wrap, placed, err := spawnServerWire(place, wire, bin, workdir, username, env, launch, extraArgs...)
		driver.NotePhase(ctx, phaseStart, begun)
		if err != nil {
			return nil, err
		}
		p, logs := s.proc, s.logs
		waiting := time.Now()
		err = waitReadyWire(ctx, s.baseURL, username, s.password, wire, wantVersion, p.done)
		driver.NotePhase(ctx, phaseReady, waiting)
		if err == nil {
			return s, nil
		}
		p.stop()
		if errors.Is(err, errExitedBeforeReady) {
			// muster #456: the launcher declining to start the runtime is not a
			// lost port race. Starting again on another port would meet the same
			// refusal, three times over, and end by hiding its reason behind "did
			// not become ready"; it is returned as it is, once.
			if len(wrap) > 0 {
				if why := launcherRefusal(p, logs); why != "" {
					return nil, fmt.Errorf("opencode: %w: %s", errLauncherRefused, why)
				}
			}
			lastErr = err
			placedExited = placedExited || placed
			if name := logs.errorName(time.Time{}); name != "" {
				// The runtime's own name for why it died (muster #284), not its log.
				lastErr = fmt.Errorf("%w (the runtime logged %s)", err, name)
			}
			continue
		}
		return nil, fmt.Errorf("opencode: server did not become ready: %w", err)
	}
	// The one return that wraps errExitedBeforeReady: every attempt ended with the
	// runtime gone before it answered. The driver's startFailure reads that to
	// answer it as a start the machine could not do now, not as invalid (muster
	// #477); a refusal by the launcher and a readiness timeout return above
	// without it, and keep their own answers.
	return nil, fmt.Errorf("opencode: server did not become ready after %d attempts: %w", startAttempts, lastErr)
}

// spawnServer is one start attempt up to the point the child is running and
// under control: a free port, the sandbox's command prefix for that port, the
// exec, and the attach. It returns the prefix too, because the caller needs it
// to tell a launcher that refused from a runtime that died. Split out of
// startServer so the whole of it can be timed as one phase (muster #476).
//
// Every failure it returns is a spawnError naming its step: the runtime never
// ran, so none of them is a request the caller got wrong, and the driver's
// startFailure answers each by its cause (muster #479).
func spawnServer(bin, workdir, username string, env []string, launch launchFunc, extraArgs ...string) (*server, []string, error) {
	s, wrap, _, err := spawnServerWire(nil, wire1, bin, workdir, username, env, launch, extraArgs...)
	return s, wrap, err
}

// engineStarted, when set, is told of every runtime this process starts, with
// the port it was given. Only this package's tests set it (muster #941), before
// any test runs: it is how the process that ends a run's engines, once the test
// process is gone, learns which ones there are.
var engineStarted func(pid, port int)

// spawnServerWire is spawnServer for a server on w (muster #696): the argv is
// built for that line and the wire is put on the server it returns. placed reports
// that the process was started through the session slice (muster #706), which is
// outermost: systemd-run, then the sandbox's launcher, then the runtime, because
// what is confined may not reach the user manager.
func spawnServerWire(slice *sessionslice.Launcher, wire wireProtocol, bin, workdir, username string, env []string, launch launchFunc, extraArgs ...string) (_ *server, wrap []string, placed bool, _ error) {
	port, err := freePort()
	if err != nil {
		return nil, nil, false, spawnFailed(spawnStepPort, err)
	}
	cred, err := generateCredential()
	if err != nil {
		return nil, nil, false, spawnFailed(spawnStepCredential, err)
	}
	// The prefix is asked for per attempt: on Linux the one port a confined
	// session may bind is this attempt's.
	if launch != nil {
		wrap, err = launch(port)
		if err != nil {
			return nil, nil, false, spawnFailed(spawnStepSandbox, fmt.Errorf("opencode: preparing the sandbox: %w", err))
		}
	}
	logs := newLogCapture()
	build := func() *exec.Cmd {
		cmd := buildServeCmdFor(wire, bin, workdir, port, username, cred, env, wrap, extraArgs...)
		cmd.Stderr = logs
		// A tool the session ran can hold the stderr pipe open after the server
		// itself is gone; without a bound, Wait would then not return and the
		// process would read as still running.
		cmd.WaitDelay = 2 * time.Second
		return cmd
	}
	cmd := build()
	placed = slice.Wrap(cmd, "muster opencode runtime")
	err = cmd.Start()
	if err != nil && placed {
		// systemd-run itself did not start. Nothing ran, so the plain command is
		// started in its place (muster #706).
		cmd, placed = build(), false
		err = cmd.Start()
	}
	if err != nil {
		return nil, nil, false, spawnFailed(spawnStepStart, fmt.Errorf("opencode: starting server: %w", err))
	}
	// Attach before anything else can fail or wait: where the platform
	// creates the child suspended it only runs once it is under control, and
	// a failed Attach has already ended and reaped it.
	group, err := procgroup.Attach(cmd)
	if err != nil {
		return nil, nil, false, spawnFailed(spawnStepAttach, fmt.Errorf("opencode: starting server: %w", err))
	}
	if engineStarted != nil {
		engineStarted(cmd.Process.Pid, port)
	}
	p := &process{cmd: cmd, group: group, done: make(chan struct{}), started: time.Now()}
	go func() {
		_ = cmd.Wait()
		p.exitedAt = time.Now()
		close(p.done)
	}()

	return &server{
		baseURL:  fmt.Sprintf("http://127.0.0.1:%d", port),
		username: username,
		password: cred,
		wire:     wire,
		proc:     p,
		logs:     logs,
	}, wrap, placed, nil
}

// errExitedBeforeReady is waitReady's answer when the child died before it
// ever answered.
var errExitedBeforeReady = errors.New("the server process exited before it answered")

// errLauncherRefused is what startServer returns when the sandbox launcher did not
// start the runtime (muster #456), wrapped with the launcher's own reason. Never
// retried: unlike a lost port race, the same start refuses the same way.
var errLauncherRefused = errors.New("the sandbox launcher did not start the runtime")

// launcherRefusal returns the launcher's reason when p is a launcher that has
// exited without running the runtime, and "" otherwise. Two things must both be
// true: the exit status is one the launcher gives (sandbox.LauncherRefusedStatus,
// or LauncherExecFailedStatus when the exec of the runtime failed), and its
// standard error carries the launcher's own line. Either alone is not enough: a
// runtime may exit 125 or 127 for reasons of its own, and a line that looks like
// the launcher's is only the launcher's if the process that wrote it is what
// ended. p must have exited.
func launcherRefusal(p *process, logs *logCapture) string {
	if p == nil || p.cmd == nil || p.cmd.ProcessState == nil {
		return ""
	}
	switch p.cmd.ProcessState.ExitCode() {
	case sandbox.LauncherRefusedStatus, sandbox.LauncherExecFailedStatus:
		return logs.launcherRefusal()
	}
	return ""
}

// readyBudget is how long one start attempt may wait for the runtime to answer:
// readyTimeout, or — when the request's deadline leaves more than that — what the
// deadline leaves less readyReserve for the catalog read, the agent check and the
// session create that follow (muster #478).
//
// It is the larger of the two and never the smaller: a deadline that leaves less
// than readyTimeout does not shorten the wait here, it ends it by being the
// deadline, and the answer names it that way. A request with no deadline waits
// readyTimeout. A runtime that never answers holds the create for the extended
// budget and not for the whole deadline, so the part of the deadline the reserve
// holds back is still there to say so. Each attempt of startServer works this out
// afresh, so a retry after a child that died gets what is left, not the first
// attempt's figure.
func readyBudget(ctx context.Context) time.Duration {
	budget := readyTimeout
	if dl, ok := ctx.Deadline(); ok {
		// Whole tenths of a second, rounded down: the budget is named in the answer
		// (driver.StepTimeout), and "23.8s" is a figure an operator can read where
		// "23.874512341s" is not.
		if room := (time.Until(dl) - readyReserve).Truncate(readyBudgetStep); room > budget {
			budget = room
		}
	}
	return budget
}

// readyBudgetStep is the grain an extended budget is cut to (readyBudget).
const readyBudgetStep = 100 * time.Millisecond

// waitReady polls the server's own session listing (authenticated) until it
// answers 200, the child exits, or ctx / the readiness budget (readyBudget) runs out.
func waitReady(ctx context.Context, baseURL, username, password string, exited <-chan struct{}) error {
	return waitReadyWire(ctx, baseURL, username, password, wire1, "", exited)
}

// readyRoute is the path a line of the runtime answers 200 on once it listens
// (muster #696): 1.x has no route of its own for it — its session list is a
// route that happens to answer 200 once the server is up — while 2.x has a real
// one, `GET /api/info`, that needs the password (docs/adr/575). One place, so
// the readiness probe and the runtime-observation test cannot drift apart.
func readyRoute(wire wireProtocol) string {
	if wire == wire2 {
		return "/api/info"
	}
	return "/session"
}

// migrationRoute is the 2.x route that reports the progress of the move of a
// 1.x history into the runtime's own store (muster #770). It is experimental —
// the runtime is free to move or drop it — so nothing here depends on its
// presence: a 404, any other non-200, or a body this driver cannot read leaves
// the readiness wait to decide on `/api/info` alone.
const migrationRoute = "/api/experimental/migration/v1"

// migrationRunning reports whether a 2.x server is still moving a 1.x history
// into its own store, from one read of migrationRoute (muster #770).
//
// True keeps the readiness wait polling: `/api/info` answers before the move is
// done, and until the move completes a session that was just moved reads as not
// found (the measured 78 s 404 window), so creating against the server then
// would miss the history the caller handed it. False ends the wait as ready,
// and is what a non-200 or a body that is not the expected object gives — the
// route is experimental, so the ONE thing that may hold a start is an explicit
// "running", never the shape of the answer. A request that errors or times out
// keeps polling: it says nothing about the move, and the readiness budget bounds
// how long that can go on.
func migrationRunning(cctx context.Context, client *http.Client, baseURL, username, password string) bool {
	req, err := http.NewRequestWithContext(cctx, http.MethodGet, baseURL+migrationRoute, nil)
	if err != nil {
		return false
	}
	req.SetBasicAuth(username, password)
	resp, err := client.Do(req)
	if err != nil {
		return true
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return true
	}
	return migrationStatus(body) == "running"
}

// migrationStatus reads the move's state from a migrationRoute answer (muster
// #770): the `status` field, with the 2.x `{data: ...}` wrapper stripped first
// if it is there (wire2Unwrap), so an answer either way is read the same. An
// answer that is not an object, or has no status, reports "" — which
// migrationRunning reads as "not running".
func migrationStatus(body []byte) string {
	var m map[string]any
	if err := json.Unmarshal(wire2Unwrap(body), &m); err != nil {
		return ""
	}
	s, _ := m["status"].(string)
	return s
}

// waitReadyWire is waitReady for a server on w (muster #696): the readiness
// route is the line's own. Everything else — the budget, the 401/5xx reading,
// the exit and timeout answers — is the same, because it is about the process
// under the wait, not about the wire.
//
// wantVersion is the version the binary reported (muster #696 item 5). Where
// the line's readiness route reports a version (2.x, `GET /api/info`) and
// wantVersion is not empty, a server whose reported version differs is NOT
// ready: the process answering is not the one this start resolved, and creating
// against it would run the caller's session on a runtime it did not choose.
// That refusal is final (not the lost-port retry), because another attempt on a
// new port would meet the same binary.
func waitReadyWire(ctx context.Context, baseURL, username, password string, wire wireProtocol, wantVersion string, exited <-chan struct{}) error {
	budget := readyBudget(ctx)
	cctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	client := &http.Client{Timeout: 2 * time.Second}
	ticker := time.NewTicker(readyPollInterval)
	defer ticker.Stop()

	route := readyRoute(wire)
	for {
		req, err := http.NewRequestWithContext(cctx, http.MethodGet, baseURL+route, nil)
		if err == nil {
			req.SetBasicAuth(username, password)
			if resp, err := client.Do(req); err == nil {
				// Only a 200 is "ready": the right credential was accepted by
				// the server this driver started. A 401 means another process
				// holds the port (the freePort race), a 5xx means not yet.
				if resp.StatusCode == http.StatusOK {
					if wire == wire2 && wantVersion != "" {
						if got := readyVersionOf(resp); got != wantVersion {
							resp.Body.Close()
							return &readyVersionMismatchError{want: wantVersion, got: got}
						}
					}
					resp.Body.Close()
					// On 2.x the readiness route answers before the runtime has
					// finished moving a 1.x history into its own store: until that
					// move completes a session that was just moved reads as not
					// found, so a create against this server would miss the history
					// it was handed (muster #770). While the migration route says
					// the move is still running, keep polling rather than return
					// ready. Every other answer — the route absent, a non-200, a
					// body of another shape — is ready, so this can never hang a
					// start on an experimental route's shape.
					if wire == wire2 && migrationRunning(cctx, client, baseURL, username, password) {
						// fall through to the poll ticker
					} else {
						return nil
					}
				} else {
					resp.Body.Close()
				}
			}
		}
		select {
		case <-cctx.Done():
			// Two different budgets end here, and the answer must say which
			// (muster #476). The outer context still being live means it was this
			// wait's own budget; otherwise it was the caller's deadline (or the
			// caller going away) while the wait was running. The budget named is the
			// one this wait used, which is more than readyTimeout when the deadline
			// allowed it (muster #478).
			if oerr := ctx.Err(); oerr != nil {
				return &driver.StepTimeout{Step: stepReady, Err: oerr}
			}
			return &driver.StepTimeout{Step: stepReady, Budget: budget, Err: cctx.Err()}
		case <-exited:
			return errExitedBeforeReady
		case <-ticker.C:
		}
	}
}

// The steps of a create that can be ended by time, named for the message the
// caller reads (driver.StepTimeout, muster #476).
const (
	stepReady      = "the wait for the runtime to become ready"
	stepConfig     = "the wait for the runtime to load this session's configuration"
	stepCatalog    = "the wait for the runtime's model catalog to settle"
	stepCredential = "the renewal of this machine's sign-in"
	stepMeasure    = "the measurement of whether the runtime starts under the sandbox"
)

// The phases an opencode create notes on the audit line, each as phase.<name>
// (muster #476). They nest inside the generic `create` phase and are timed
// whether the step succeeded or not, so a create that failed still says where
// its time went. oc.start and oc.ready are noted once per start attempt.
const (
	phaseCredential = "oc.credential"
	phaseDirs       = "oc.dirs"
	phaseSandbox    = "oc.sandbox"
	phaseMeasure    = "oc.measure"
	phaseConfig     = "oc.config"
	phaseStart      = "oc.start"
	phaseReady      = "oc.ready"
	phaseCatalog    = "oc.catalog"
)

// stop terminates the child and everything in its process group. Idempotent.
//
// Where the platform has a graceful stop (SIGTERM to the group), that goes
// first and is given a grace period; then the whole group is killed ALWAYS —
// also when the leader exited on its own, because a tool the session ran can
// outlive the server it ran under (muster #280: a `sleep` re-parented to init
// after a timeout was measured on a first one-shot wrapper). A group that is
// already empty is not an error. Where there is no graceful stop (Windows) it
// goes straight to the kill: the job is terminated and waited until empty.
func (p *process) stop() {
	if p != nil && p.adopted != nil {
		p.adopted.stop(p)
		return
	}
	if p == nil || p.cmd == nil || p.cmd.Process == nil {
		return
	}
	g := p.group
	if g == nil {
		_ = p.cmd.Process.Kill()
		select {
		case <-p.done:
		case <-time.After(5 * time.Second):
		}
		return
	}
	if g.Graceful() {
		_ = g.Interrupt()
		select {
		case <-p.done:
		case <-time.After(3 * time.Second):
		}
	}
	_ = g.Kill()
	select {
	case <-p.done:
	case <-time.After(5 * time.Second):
	}
	_ = g.Close()
}
