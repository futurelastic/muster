package tmux

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/sandbox"
)

// The sandbox a session may be started under on this runtime (muster #345).
//
// # The shape
//
// This driver starts sessions inside the user's own multiplexer, and the
// multiplexer's server is exactly what a profile must keep a session away from
// (#281). The server therefore stays OUTSIDE the profile, and what is wrapped is
// the agent program alone, inside the pane:
//
//	multiplexer server → pane → login shell (env, cd) → env TMPDIR=… → sandbox-exec -f profile → agent
//
// The login shell is not confined — it only reads the startup files, enters the
// working directory and execs. Everything the agent starts inherits the profile,
// and the profile denies a unix-socket connect outright, so the agent cannot
// reach back to the server and have a command run outside.
//
// # The capability is a measurement, not an assertion
//
// "A sandbox exists on this host" says nothing about whether THIS runtime's
// agent works inside one. Measured on the first host (2026-11): under the profile
// the opencode runtime already ships, the agent CLI started and then failed in
// two ways — it could not read its credential file (logged out), and it insisted
// on a temporary directory shared between users, which the profile refuses. With
// both addressed it authenticated, answered, and wrote its transcript. A host
// whose credentials live in the keychain fails the first test and cannot be
// helped by this driver: allowing the keychain's services would hand the session
// every item the user has.
//
// So the capability is declared only when the agent CLI, run through the same
// launch builder a create uses, reports a logged-in account under the profile
// (measureSandbox). A host that fails keeps refusing, and says why.
//
// # What the profile must allow for this agent, and why it is a short list
//
// Carried here, in the driver, never in caller input (the same rule as the
// system allow-lists):
//
//   - READ the agent's install, its credential file, and its configuration the
//     user wrote for it (settings, instructions, agent and skill definitions,
//     commands, rules, plugins) and the config file beside the config directory.
//     Read-only on purpose: a setting, a hook, a skill or a trusted-folder entry
//     is code or authority a LATER unconfined session would run, so a confined
//     one must not be able to write any of them.
//   - WRITE the session's own transcript directory, and nothing else of the
//     agent's: the service reads the transcript for usage, context and
//     conversation, so it has to be where the service looks.
//   - A session on an account folder (muster #790) is granted that folder's
//     entries in place of the default one's — its own sign-in, never the
//     default's — and no other account folder, whatever the caller names or
//     the driver's own defaults would take in. No session is granted an account
//     folder to write, its own included.
//   - The agent's other writes (its process registry, caches, update locks,
//     session environment files, browser integration manifests) are denied; the
//     agent degrades and the session works. They are listed in docs/gotchas.d.
//
// Everything the user did not name stays unreadable: a skill or agent definition
// that is a symlink out of the configuration directory needs the CALLER to name
// its target in posture.files.readPaths, as a linked worktree needs its git
// directory in writePaths.
//
// # The private directory, and the one file a session must not be able to write
//
// Each sandboxed session gets <root>/<id>/. The session is granted <id>/work
// (its TMPDIR) and nothing else of it; the profile and the report of what is in
// force sit beside it, unreachable from inside, so a confined session cannot
// change what it is confined by or what it is reported to be confined by.

// agentConfigReads are the entries of the agent's configuration directory a
// sandboxed session may read. Entries that do not exist are harmless.
var agentConfigReads = []string{
	".credentials.json",
	"settings.json", "settings.local.json",
	"CLAUDE.md",
	"agents", "skills", "commands", "rules", "plugins",
	"cache",
}

// agentProjectsDir is the name of the directory under the configuration
// directory where the agent writes one subdirectory of transcripts per working
// directory. The record root the service reads is this directory.
const agentProjectsDir = "projects"

// agentProbeArgs is the measurement: the agent's own account report, which
// needs no model call and no network.
var agentProbeArgs = []string{"auth", "status"}

const (
	// The lifetimes are the shared package's (muster #456), so this driver and the
	// one that measures its runtime's own start read one rule. A failed
	// measurement is trusted for sandboxFailTTL when somebody is waiting on it (a
	// create); in the background it doubles with each consecutive failure, up to
	// sandboxFailMaxTTL (muster #404): a host that cannot be confined (credentials
	// in a store the profile denies) used to be re-measured every thirty seconds
	// forever, each time starting a login shell twice and the agent CLI once.
	sandboxFoundTTL   = sandbox.MeasuredFoundTTL
	sandboxFailTTL    = sandbox.MeasuredFailTTL
	sandboxFailMaxTTL = sandbox.MeasuredFailMaxTTL

	sandboxProbeBegin = "MUSTER_SANDBOX_PROBE_BEGIN"
	agentPathMark     = "MUSTER_AGENT_PATH="

	// sandboxDirGrace is how long a directory no live session is started with
	// is kept before the sweep removes it: a session just created is not yet in
	// the multiplexer's listing. It covers every per-session directory, not the
	// sandbox's alone (sweepSessionDirs), and so does sandboxSweepEvery.
	sandboxDirGrace = 10 * time.Minute
	// sandboxSweepEvery bounds how often a listing walks the roots.
	sandboxSweepEvery = time.Minute
	// sandboxProbeDirGrace is how long a probe directory a crashed service left
	// behind is kept.
	sandboxProbeDirGrace = time.Hour
)

// sandboxProbeTimeout bounds one measurement. A variable so a test can shorten it.
var sandboxProbeTimeout = 20 * time.Second

// agentPathScript prints the path the login shell would run for $1, under the
// same acceptance rule as agentProbeScript: a regular, executable file.
const agentPathScript = `p=$(command -v "$1" 2>/dev/null)
if [ -n "$p" ] && [ -f "$p" ] && [ -x "$p" ]; then
  printf '` + agentPathMark + `%s\n' "$p"
else
  echo ` + agentMissingMark + `
fi`

// sandboxEnterScript enters the working directory, marks where the program's own
// output begins (a login shell's startup files may print anything before it) and
// replaces itself with the program. Everything is positional: nothing the caller
// supplies is parsed as shell syntax.
const sandboxEnterScript = `cd -- "$1" || exit 1
shift
printf '%s\n' ` + sandboxProbeBegin + `
exec "$@"`

// SandboxOptions configure the sandbox this driver offers. The zero value is
// usable once the driver has a state store and a record root.
type SandboxOptions struct {
	// Root is where each sandboxed session's private directory is made. Default:
	// <state directory>/sandbox.
	Root string
	// ConfigDir is the agent CLI's configuration directory. Default: the parent
	// of the record root (WithRecordRoot), when that is named "projects".
	ConfigDir string
	// Home is the service user's home directory, used to refuse a grant that
	// would put it back. Default: the process's.
	Home string
}

// WithSandbox lets this driver confine the sessions it starts (muster #345).
//
// Off by default, like the record root: a driver constructed by a test or by
// another program must not go and run a real agent CLI against a real host
// because a constructor was called. The composition root enables it; whether it
// is then OFFERED is decided on the host, by measurement.
func WithSandbox(o SandboxOptions) Option {
	return func(d *Driver) {
		c := o
		d.sandboxCfg = &c
	}
}

// sandboxMeasurement is the last answer to "can the agent be confined here".
type sandboxMeasurement struct {
	// mu guards the fields below and is never held across a probe: Capabilities
	// is read on the path of nearly every request (for its deadline), so a
	// reader must never wait behind a measurement that is running.
	mu         sync.Mutex
	valid      bool
	at         time.Time
	sup        *fleet.SandboxSupport
	why        string
	prog       string
	refreshing bool
	// failures is how many measurements in a row declared nothing.
	failures int
	// probeMu serialises the measurements themselves.
	probeMu sync.Mutex
}

// ttl is how long the answer is trusted: a positive one for long, a negative
// one briefly (the user may have just logged in). strict is for a caller that is
// about to act on the answer and waits for it (a create): it gets the short
// negative lifetime however many failures came before, so a user who has just
// logged in is not made to wait out a backoff that exists for the background.
func (m *sandboxMeasurement) ttl(strict bool) time.Duration {
	return sandbox.MeasuredTTL(m.sup != nil, strict, m.failures)
}

func copySandboxSupport(s *fleet.SandboxSupport) *fleet.SandboxSupport {
	if s == nil {
		return nil
	}
	c := *s
	c.Denies = append([]fleet.SandboxDeny(nil), s.Denies...)
	c.Network = append([]fleet.SandboxNetwork(nil), s.Network...)
	c.PackageCache = append([]fleet.PackageCacheMode{}, s.PackageCache...)
	c.PackageManagers = append([]fleet.PackageManager{}, s.PackageManagers...)
	return &c
}

// peek returns the cached answer and whether it is still inside its lifetime.
func (m *sandboxMeasurement) peek(now time.Time, strict bool) (sup *fleet.SandboxSupport, why, prog string, known, fresh bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.valid {
		return nil, "", "", false, false
	}
	age := now.Sub(m.at)
	return copySandboxSupport(m.sup), m.why, m.prog, true, age >= 0 && age < m.ttl(strict)
}

// sandboxSupportNow is Capabilities' view: the support declared on this host, or
// nil and the reason.
//
// It does not wait. Once an answer exists it is returned at once, and a stale
// one is refreshed in the background (the next read sees the new answer); only
// the very first read — the service registering the driver, before it serves
// anything — measures in line.
func (d *Driver) sandboxSupportNow() (*fleet.SandboxSupport, string) {
	if d.sandboxCfg == nil {
		return nil, ""
	}
	m := &d.sandboxMeasured
	sup, why, _, known, fresh := m.peek(d.now(), false)
	if known {
		if !fresh {
			d.refreshSandboxAsync()
		}
		return sup, why
	}
	ctx, cancel := context.WithTimeout(context.Background(), sandboxProbeTimeout+5*time.Second)
	defer cancel()
	sup, why, _ = d.sandboxCurrent(ctx, false)
	return sup, why
}

// refreshSandboxAsync retakes the measurement without making a caller wait for
// it. At most one runs at a time.
func (d *Driver) refreshSandboxAsync() {
	m := &d.sandboxMeasured
	m.mu.Lock()
	if m.refreshing {
		m.mu.Unlock()
		return
	}
	m.refreshing = true
	m.mu.Unlock()
	run := func() {
		defer func() {
			m.mu.Lock()
			m.refreshing = false
			m.mu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(context.Background(), sandboxProbeTimeout+5*time.Second)
		defer cancel()
		d.sandboxCurrent(ctx, false)
	}
	if d.sandboxGo != nil {
		d.sandboxGo(run)
		return
	}
	go run()
}

// sandboxCurrent returns a measurement inside its lifetime, taking a fresh one
// when the cached one is stale. It waits: it is for a create, which is rare and
// must not act on a stale answer. Concurrent callers share one probe. strict is
// true for a caller acting on the answer (see sandboxMeasurement.ttl).
func (d *Driver) sandboxCurrent(ctx context.Context, strict bool) (*fleet.SandboxSupport, string, string) {
	m := &d.sandboxMeasured
	if sup, why, prog, known, fresh := m.peek(d.now(), strict); known && fresh {
		return sup, why, prog
	}
	m.probeMu.Lock()
	defer m.probeMu.Unlock()
	// Another caller may have measured while this one waited.
	if sup, why, prog, known, fresh := m.peek(d.now(), strict); known && fresh {
		return sup, why, prog
	}
	sup, why, prog := d.measureSandbox(ctx)
	if ctx.Err() != nil && sup == nil {
		// Our caller gave up; that says nothing about the host and must not be
		// remembered as an answer about it.
		return nil, "the sandbox measurement was interrupted before it finished", ""
	}
	m.mu.Lock()
	m.sup, m.why, m.prog, m.at, m.valid = copySandboxSupport(sup), why, prog, d.now(), true
	if sup == nil {
		m.failures++
	} else {
		m.failures = 0
	}
	m.mu.Unlock()
	return sup, why, prog
}

// sandboxHome is the home directory the grants are checked against.
func (d *Driver) sandboxHome() string {
	h := ""
	if d.sandboxCfg != nil {
		h = d.sandboxCfg.Home
	}
	if h == "" {
		h, _ = os.UserHomeDir()
	}
	if h != "" {
		h = sandbox.ResolvePath(h)
	}
	return h
}

// sandboxRoot reports where private directories are made, or why there is none.
func (d *Driver) sandboxRoot() (string, string) {
	if d.sandboxCfg != nil && d.sandboxCfg.Root != "" {
		return d.sandboxCfg.Root, ""
	}
	if d.store == nil || d.store.Dir() == "" {
		return "", "this driver has no state directory to hold a sandboxed session's private directory"
	}
	return filepath.Join(d.store.Dir(), "sandbox"), ""
}

// sandboxConfigDir reports the agent's configuration directory, or why it is
// not known. It is derived from the record root the service already reads, so
// the transcript directory the profile grants is the one the service looks in.
func (d *Driver) sandboxConfigDir() (string, string) {
	if d.sandboxCfg != nil && d.sandboxCfg.ConfigDir != "" {
		return d.sandboxCfg.ConfigDir, ""
	}
	if d.conversations == nil {
		return "", "this driver has no record root, so the directory a sandboxed session writes its transcript to is not known"
	}
	root := filepath.Clean(d.conversations.root)
	if filepath.Base(root) != agentProjectsDir {
		return "", fmt.Sprintf("the record root %q is not a %q directory, so the agent's configuration directory is not known", root, agentProjectsDir)
	}
	return filepath.Dir(root), ""
}

// sandboxLayout is where one session's private files live.
type sandboxLayout struct {
	dir     string // <root>/<id>, never granted
	work    string // <dir>/work, granted writable: the session's own space
	tmp     string // <work>/tmp: TMPDIR for the agent
	profile string // <dir>/profile.sb, read by the launcher before it applies it
	report  string // <dir>/sandbox.json, what the service reports
}

// policyFile is where this session's policy is written: the profile file on
// macOS, the policy document on Linux (muster #439). On macOS it is layout.profile.
func (l sandboxLayout) policyFile(plan *sandbox.Plan) string {
	return filepath.Join(l.dir, plan.ProfileFileName())
}

// sandboxLayoutAt is the layout of the directory called id (muster #755).
func sandboxLayoutAt(root, id string) sandboxLayout {
	dir := filepath.Join(root, id)
	return sandboxLayout{
		dir:     dir,
		work:    filepath.Join(dir, "work"),
		tmp:     filepath.Join(dir, "work", "tmp"),
		profile: filepath.Join(dir, "profile.sb"),
		report:  filepath.Join(dir, "sandbox.json"),
	}
}

// sandboxRecord is the report written beside a session's profile.
type sandboxRecord struct {
	Session string              `json:"session"`
	Created time.Time           `json:"created"`
	State   *fleet.SandboxState `json:"state"`
	// OwnDirectory says the create that wrote this made the directory it is in,
	// under an id no other create had (claimDirID, muster #755). An older build,
	// which named directories by session name, writes reports without it, over
	// one of these included.
	OwnDirectory bool `json:"ownDirectory,omitempty"`
}

// refuseSandbox is the one place a create that cannot be confined is turned
// away, so every reason reads the same way.
func (d *Driver) refuseSandbox(why string) error {
	return &fleet.Error{
		Kind:    fleet.ErrorUnsupported,
		Message: "create: this driver cannot enforce a sandbox here (" + why + "); refusing rather than start the session unconfined",
		Machine: d.machine,
	}
}

// sandboxGate decides, before any side effect, whether a create asking for a
// sandbox can be honoured, and returns the agent program it will run (resolved
// to a path) and the mechanism that was measured to work. It is Create's first
// act on a sandboxed spec.
func (d *Driver) sandboxGate(ctx context.Context, spec fleet.SessionSpec) (prog, mechanism string, err error) {
	if d.sandboxCfg == nil {
		return "", "", d.refuseSandbox("its sessions run in the user's own multiplexer, outside any profile this service could apply, " +
			"and this service was not configured to wrap the agent in one")
	}
	if err := spec.Sandbox.Validate(); err != nil {
		return "", "", &fleet.Error{Kind: fleet.ErrorInvalid, Message: "create: " + err.Error(), Machine: d.machine}
	}
	if spec.Sandbox.PackageCache != nil {
		return "", "", &fleet.Error{
			Kind:    fleet.ErrorUnsupported,
			Message: "create: this driver offers no package-cache mode (sandbox.packageCache); refusing rather than start the session without one",
			Machine: d.machine,
		}
	}
	sup, why, prog := d.sandboxCurrent(ctx, true)
	if sup == nil {
		return "", "", d.refuseSandbox(why)
	}
	return prog, planMechanism(sup.Mechanism), nil
}

// deliveryLaneBlockedBySandbox says why a session under this sandbox cannot
// hold a delivery module's lane, or "" when one may still come up. The Linux
// mechanism denies creating a unix socket in the session, where a module's lane
// is one; offering it would leave a lane that never leaves prepared and hold the
// create prompt for the whole attach window (muster #1043). macOS denies
// connecting to a socket, not creating it, so a lane can still come up there and
// keeps the wait.
func deliveryLaneBlockedBySandbox(spec fleet.SessionSpec, mechanism string) string {
	if spec.Sandbox == nil || mechanism != sandbox.MechanismLinux {
		return ""
	}
	return "this session's Linux sandbox denies creating a unix socket, so a delivery lane cannot come up"
}

// planMechanism is the Plan.Mechanism a measured mechanism names: the Linux one
// by name, and empty for macOS's, whose plans have never said (muster #439).
func planMechanism(measured string) string {
	if measured == sandbox.MechanismLinux {
		return sandbox.MechanismLinux
	}
	return ""
}

// planSandbox resolves a request against this driver's defaults and the agent's
// own needs. layout.work must already exist.
//
// mechanism is the facility the plan is for (planMechanism). On Linux a grant is
// made by opening a path, so what the plan names must exist: the directories the
// agent writes its transcripts to are made when create is true (a create), and
// left out when it is false (a measurement, which must not make a directory in
// the user's transcript tree for every probe), and a driver-carried read that is
// absent is dropped so the report names only what is granted. A path a caller
// named that is absent is refused.
func (d *Driver) planSandbox(spec fleet.SessionSpec, prog, configDir string, layout sandboxLayout, mechanism string, create bool) (*sandbox.Plan, error) {
	sb := spec.Sandbox
	invalid := func(msg string, args ...any) error {
		return &fleet.Error{Kind: fleet.ErrorInvalid, Message: "create: " + fmt.Sprintf(msg, args...), Machine: d.machine}
	}
	if err := sb.Validate(); err != nil {
		return nil, invalid("%s", err.Error())
	}
	linux := mechanism == sandbox.MechanismLinux
	home := d.sandboxHome()
	// The session's own account folder; "" for any other configuration folder.
	// The default folder is nobody's "own": a state directory inside it would
	// otherwise make every account folder part of the default session's.
	own, _, err := d.accounts.Folder(configDir)
	if err != nil {
		return nil, invalid("%s", err.Error())
	}
	// A grant that would include the service user's home puts back exactly what
	// the profile exists to remove.
	check := func(field string, p fleet.AbsolutePath, writable bool) (string, error) {
		r := sandbox.ResolvePath(string(p))
		why := d.accounts.Forbidden(r, own)
		if writable {
			why = d.accounts.ForbiddenWrite(r)
		}
		if why != "" {
			return "", invalid("%s: %q cannot be granted, %s", field, string(p), why)
		}
		if home != "" && sandbox.CoversHome(r, home) {
			return "", invalid("%s: %q is, or contains, the service user's home directory; grant the specific directory a session needs", field, string(p))
		}
		if linux {
			if err := sandbox.RequireExist(field, []string{r}); err != nil {
				return "", invalid("%s", err.Error())
			}
		}
		return r, nil
	}

	cwd := sandbox.ResolvePath(string(spec.Cwd))
	if info, err := os.Stat(cwd); err != nil || !info.IsDir() {
		return nil, invalid("cwd %q is not a directory that exists, which a sandboxed session needs to be started in", string(spec.Cwd))
	}
	if home != "" && sandbox.CoversHome(cwd, home) {
		return nil, invalid("cwd %q is, or contains, the service user's home directory, which a sandboxed session would then write to", string(spec.Cwd))
	}
	if why := d.accounts.ForbiddenWrite(cwd); why != "" {
		return nil, invalid("cwd %q cannot be written by a sandboxed session, %s", string(spec.Cwd), why)
	}

	plan := &sandbox.Plan{Mechanism: mechanism, Network: sb.Network}
	if plan.Network == "" {
		plan.Network = fleet.SandboxNetworkOpen
	}

	read := sandbox.SystemReadRootsFor(mechanism)
	read = append(read, sandbox.InstallRoots(prog, home)...)
	cfg := sandbox.ResolvePath(configDir)
	for _, n := range agentConfigReads {
		if !d.accounts.MayRead(own, n) {
			continue
		}
		read = append(read, sandbox.ResolvePath(filepath.Join(cfg, n)))
	}
	// An account folder reaches the shared entries through links (muster #790).
	// The macOS profile is told the links themselves too, so following one is
	// never what is refused; a Linux grant is made on what a path opens to.
	links := d.accounts.Links(cfg)
	// The agent's own state file. An account folder's is inside it, and is not
	// followed out of it.
	if own == "" || d.accounts.MayRead(own, filepath.Base(stateFileFor(cfg))) {
		read = append(read, sandbox.ResolvePath(stateFileFor(cfg)))
	}

	write := []string{cwd, sandbox.ResolvePath(layout.work)}
	// The session's own transcripts, under both spellings of its directory (the
	// agent records the real path; the service may know it by a link).
	// The directory is resolved first: in an account folder it is a link, and a
	// grant has to name what it leads to before the session's own directory
	// exists. For an account folder that is the record root itself, not
	// whatever the folder's entry says now.
	projects := sandbox.ResolvePath(filepath.Join(cfg, agentProjectsDir))
	if own != "" {
		projects = sandbox.ResolvePath(d.conversations.root)
	}
	var transcripts []string
	for _, wd := range []string{cwd, string(spec.Cwd)} {
		transcripts = append(transcripts, filepath.Join(projects, recordDirFor(wd)))
	}
	// The directories the runtime writes its transcripts to must exist before
	// the profile that names them is applied — on every mechanism, not only
	// Linux. A macOS profile grants only the session's own directory under
	// `projects`, and in a home where that folder is missing the runtime writes
	// no transcript at all; the message that waited for the turn then reads as
	// if it never arrived and is offered twice (muster #878).
	if create {
		if err := sandbox.EnsureDirs(transcripts); err != nil {
			return nil, &fleet.Error{Kind: fleet.ErrorUnreachable, Message: "create: making the session's transcript directory: " + err.Error(), Machine: d.machine}
		}
	} else if linux {
		// A measurement must not make a directory in the user's transcript tree,
		// and a Linux rule can only be attached to a path that already exists.
		transcripts = sandbox.PruneMissing(transcripts)
	}
	if linux {
		// A session's own directory can itself be a link, and the launcher opens a
		// path without following one.
		for i, p := range transcripts {
			transcripts[i] = sandbox.ResolvePath(p)
		}
	}
	write = append(write, transcripts...)

	// What the driver grants of its own accord can take the state directory in,
	// an installation directory above it for one, and with it the account
	// folders. Such a grant is narrowed to leave the state directory out, so the
	// session still starts.
	var narrowed []string
	split := false
	for _, p := range read {
		kept, through, err := d.accounts.Narrow(p, own)
		if err != nil {
			return nil, invalid("a sandboxed session cannot be kept out of the account folders: %s", err.Error())
		}
		narrowed = append(narrowed, kept...)
		links = append(links, through...)
		split = split || len(kept) != 1 || kept[0] != p
	}
	read = narrowed
	// Narrowing lists directories only, so a program that lay beside the way
	// down is named.
	if split {
		read = append(read, sandbox.ResolvePath(prog))
	}
	// Only the link itself is added, and one that reaches an account is left
	// out: it is never widened into what it leads to.
	if !linux {
		for _, l := range links {
			if d.accounts.Forbidden(l, own) == "" {
				read = append(read, l)
			}
		}
	}

	for _, p := range sb.ReadPaths {
		r, err := check("sandbox.readPaths", p, false)
		if err != nil {
			return nil, err
		}
		read = append(read, r)
	}
	for _, p := range sb.WritePaths {
		r, err := check("sandbox.writePaths", p, true)
		if err != nil {
			return nil, err
		}
		write = append(write, r)
	}

	if linux {
		// What the agent's configuration directory does not hold (an agent with no
		// skills, no plugins) is not a grant the policy can make, so it is not
		// reported as one.
		read = sandbox.PruneMissing(read)
	}
	plan.Write = sandbox.Dedupe(write)
	plan.Read = sandbox.Dedupe(append(read, write...))
	// The finished plan is what is enforced, so it is what is checked last,
	// whoever added a path to it.
	for _, p := range plan.Write {
		if why := d.accounts.ForbiddenWrite(p); why != "" {
			return nil, invalid("%q cannot be granted to write, %s", p, why)
		}
	}
	for _, p := range plan.Read {
		if why := d.accounts.Forbidden(p, own); why != "" {
			return nil, invalid("%q cannot be granted, %s", p, why)
		}
	}
	return plan, nil
}

// sandboxLaunchArgv turns the agent's argv into the one that runs it under the
// profile. prog replaces argv[0]: the profile is built for the file the login
// shell resolved, and a second PATH lookup after it is applied is a resolution
// the session's environment could influence.
//
// The temporary directory is set HERE, after the login shell's startup files
// have run, so nothing they export can point the agent back at a directory
// shared between users.
//
// The facility's own command comes from the plan: `sandbox-exec -f <profile>` on
// macOS, the service's binary as the launcher on Linux (muster #439). Where the
// plan cannot be wrapped (no launcher is named) there is no argv, and the create
// is refused rather than started unconfined.
func sandboxLaunchArgv(layout sandboxLayout, plan *sandbox.Plan, prog string, agentArgv []string) ([]string, error) {
	tail := []string{prog}
	if len(agentArgv) > 1 {
		tail = append(tail, agentArgv[1:]...)
	}
	wrapped, err := plan.Wrap(layout.policyFile(plan), tail)
	if err != nil {
		return nil, err
	}
	return append([]string{"/usr/bin/env", "TMPDIR=" + layout.tmp, "CLAUDE_CODE_TMPDIR=" + layout.tmp}, wrapped...), nil
}

// writeSandboxFiles writes the profile (or, on Linux, the policy document) and
// the report into the create's own private directory, and returns the report.
func writeSandboxFiles(layout sandboxLayout, plan *sandbox.Plan, session string, now time.Time) (*sandboxRecord, error) {
	policy, err := plan.Policy()
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(layout.policyFile(plan), policy, 0o600); err != nil {
		return nil, err
	}
	rec := &sandboxRecord{Session: session, Created: now, State: plan.State(), OwnDirectory: true}
	b, err := json.Marshal(rec)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(layout.report, b, 0o600); err != nil {
		return nil, err
	}
	return rec, nil
}

// prepareSandbox builds the private directory called id and the profile for a
// session, and returns the agent argv wrapped to run under it, plus a function
// that undoes it for a create that fails after this point.
func (d *Driver) prepareSandbox(spec fleet.SessionSpec, name, id, prog, mechanism string, argv []string) ([]string, func(), error) {
	root, why := d.sandboxRoot()
	if why != "" {
		return nil, nil, d.refuseSandbox(why)
	}
	configDir, why := d.sandboxConfigDir()
	if why != "" {
		return nil, nil, d.refuseSandbox(why)
	}
	// muster #790: a session on an account folder is confined to that one.
	account, err := d.accountFolder(spec.Env)
	if err != nil {
		return nil, nil, err
	}
	if account != "" {
		configDir = account
	}
	if _, err := makeSessionDir(root, id); err != nil {
		return nil, nil, fmt.Errorf("create: making the session's private directory: %w", err)
	}
	layout := sandboxLayoutAt(root, id)
	drop := func() {
		d.sandboxMu.Lock()
		delete(d.sandboxReports, id)
		d.sandboxMu.Unlock()
		_ = os.RemoveAll(layout.dir)
	}
	// work must exist before the plan resolves it: the profile matches real paths.
	if err := os.MkdirAll(layout.tmp, 0o700); err != nil {
		drop()
		return nil, nil, fmt.Errorf("create: making the session's private directory: %w", err)
	}
	plan, err := d.planSandbox(spec, prog, configDir, layout, mechanism, true)
	if err != nil {
		drop()
		return nil, nil, err
	}
	rec, err := writeSandboxFiles(layout, plan, name, d.now())
	if err != nil {
		drop()
		return nil, nil, fmt.Errorf("create: writing the sandbox profile: %w", err)
	}
	d.sandboxMu.Lock()
	if d.sandboxReports == nil {
		d.sandboxReports = map[string]*sandboxRecord{}
	}
	d.sandboxReports[id] = rec
	d.sandboxMu.Unlock()
	wrapped, err := sandboxLaunchArgv(layout, plan, prog, argv)
	if err != nil {
		drop()
		return nil, nil, d.refuseSandbox(err.Error())
	}
	return wrapped, drop, nil
}

// sandboxReportOf is the report kept in the directory called id, or nil when
// there is none. It says nothing about which session runs under it: a read of a
// session asks sandboxStatesFor. The map is filled by Create; after a restart it
// is filled from the report file, and an id with none is remembered as having
// none. A report is never changed once it is in the map.
func (d *Driver) sandboxReportOf(id string) *sandboxRecord {
	if d.sandboxCfg == nil {
		return nil
	}
	d.sandboxMu.Lock()
	defer d.sandboxMu.Unlock()
	if rec, ok := d.sandboxReports[id]; ok {
		return rec
	}
	if d.sandboxReports == nil {
		d.sandboxReports = map[string]*sandboxRecord{}
	}
	rec := d.readSandboxReport(id)
	d.sandboxReports[id] = rec
	return rec
}

// canBeOf is whether the report can be about a session started at started, which
// the multiplexer gives in whole seconds. A create writes its report before it
// starts its session, so a later one is another create's: under a build that
// named directories by session name, a create wrote over the report of a renamed
// session whose old name it took (muster #755).
//
// Only such a shared directory needs the times compared. A report marked
// OwnDirectory is its own session's whatever the clock did in between: one set
// back during a create dates the report after the start, and comparing would
// hide a true report for good (muster #856).
func (r *sandboxRecord) canBeOf(started time.Time) bool {
	return r.OwnDirectory || started.IsZero() || r.Created.Before(started.Add(time.Second))
}

// sandboxStatesFor is the sandbox each row of want is listed with, by pane id.
//
// A session is confined when a start command of one of its panes names the
// policy file in a private directory that holds a report (muster #838, #755).
// The call that makes the session sets that command, it stays through a rename
// and a restart of this service, and a session somebody made by hand does not
// have it. The name is not asked: a rename changes it, and another session can
// take it.
//
// It reads the start commands of a run not seen before (sessionDirsFor), so
// d.mu must not be held.
func (d *Driver) sandboxStatesFor(ctx context.Context, rows []paneRow, want paneSelect) map[string]*fleet.SandboxState {
	dirs := d.sessionDirsFor(ctx, rows, want)
	if d.sandboxCfg == nil {
		return nil
	}
	states := map[string]*fleet.SandboxState{}
	for _, r := range rows {
		for _, id := range dirs[r.paneID].confined {
			if rec := d.sandboxReportOf(id); rec != nil && rec.canBeOf(r.created) {
				states[r.paneID] = copySandboxState(rec.State)
				break
			}
		}
	}
	return states
}

// readSandboxReport is the report kept on disk in the directory called id, or
// nil when there is none that can be read.
func (d *Driver) readSandboxReport(id string) *sandboxRecord {
	root, why := d.sandboxRoot()
	if why != "" {
		return nil
	}
	b, err := os.ReadFile(sandboxLayoutAt(root, id).report)
	if err != nil {
		return nil
	}
	var rec sandboxRecord
	if json.Unmarshal(b, &rec) != nil {
		return nil
	}
	return &rec
}

func copySandboxState(st *fleet.SandboxState) *fleet.SandboxState {
	if st == nil {
		return nil
	}
	c := *st
	c.Denies = append([]fleet.SandboxDeny(nil), st.Denies...)
	c.ReadPaths = append([]fleet.AbsolutePath(nil), st.ReadPaths...)
	c.WritePaths = append([]fleet.AbsolutePath(nil), st.WritePaths...)
	if st.PackageCache != nil {
		pc := *st.PackageCache
		c.PackageCache = &pc
	}
	return &c
}

// measureSandbox is the measurement: it declares the capability only when the
// agent CLI, started the way a create starts it and confined by the profile a
// create would write, reports a logged-in account.
func (d *Driver) measureSandbox(ctx context.Context) (*fleet.SandboxSupport, string, string) {
	host := d.sandboxHost
	if host == nil {
		host = sandbox.HostSupport
	}
	sup, why := host()
	if sup == nil {
		return nil, why, ""
	}
	if d.agentProgram == "" {
		return nil, "this driver's agent command was replaced, and the measurement is defined only for the default agent CLI", ""
	}
	if filepath.Base(d.agentProgram) != defaultAgentProgram {
		return nil, fmt.Sprintf("the measurement is defined only for the %q CLI, not %q", defaultAgentProgram, d.agentProgram), ""
	}
	configDir, why := d.sandboxConfigDir()
	if why != "" {
		return nil, why, ""
	}
	root, why := d.sandboxRoot()
	if why != "" {
		return nil, why, ""
	}
	prog, why := d.resolveAgentPath(ctx)
	if why != "" {
		return nil, why, ""
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, "making the sandbox directory: " + err.Error(), ""
	}
	probeDir, err := os.MkdirTemp(root, "probe-")
	if err != nil {
		return nil, "making a probe directory: " + err.Error(), ""
	}
	defer os.RemoveAll(probeDir)
	cwd := filepath.Join(probeDir, "cwd")
	layout := sandboxLayout{
		dir:     probeDir,
		work:    filepath.Join(probeDir, "work"),
		tmp:     filepath.Join(probeDir, "work", "tmp"),
		profile: filepath.Join(probeDir, "profile.sb"),
		report:  filepath.Join(probeDir, "sandbox.json"),
	}
	if err := os.MkdirAll(cwd, 0o700); err != nil {
		return nil, "making a probe directory: " + err.Error(), ""
	}
	if err := os.MkdirAll(layout.tmp, 0o700); err != nil {
		return nil, "making a probe directory: " + err.Error(), ""
	}
	plan, err := d.planSandbox(fleet.SessionSpec{Cwd: fleet.AbsolutePath(cwd), Sandbox: &fleet.SandboxSpec{}}, prog, configDir, layout, planMechanism(sup.Mechanism), false)
	if err != nil {
		return nil, "planning the probe: " + err.Error(), ""
	}
	policy, err := plan.Policy()
	if err != nil {
		return nil, "rendering the probe profile: " + err.Error(), ""
	}
	if err := os.WriteFile(layout.policyFile(plan), policy, 0o600); err != nil {
		return nil, "writing the probe profile: " + err.Error(), ""
	}

	argv, err := sandboxLaunchArgv(layout, plan, prog, append([]string{prog}, agentProbeArgs...))
	if err != nil {
		return nil, "building the probe's command: " + err.Error(), ""
	}
	pctx, cancel := context.WithTimeout(ctx, sandboxProbeTimeout)
	defer cancel()
	var out []byte
	if d.bareExec {
		out, err = d.run(pctx, "/bin/sh", append([]string{"-c", sandboxEnterScript, "muster", cwd}, argv...)...)
	} else {
		out, err = d.run(pctx, d.loginShell(), append([]string{"-lic", sandboxEnterScript, "muster", cwd}, argv...)...)
	}
	loggedIn, ok := parseAuthStatus(out)
	switch {
	case ok && loggedIn:
		sup.PackageCache = []fleet.PackageCacheMode{}
		sup.PackageManagers = []fleet.PackageManager{}
		return sup, "", prog
	case ok:
		return nil, "the agent CLI is not logged in when it runs under the profile on this host; its credentials are most likely in a store " +
			"the profile denies (the keychain), and allowing that store would open every item in it to the session", ""
	case err != nil:
		return nil, "the agent CLI could not be run under the profile to read its login status: " + err.Error(), ""
	default:
		return nil, "the agent CLI printed no login status when it ran under the profile", ""
	}
}

// parseAuthStatus reads the agent's account report out of what the probe printed.
// ok is false when no report could be found, which is "not known", never
// "logged out".
func parseAuthStatus(out []byte) (loggedIn, ok bool) {
	s := string(out)
	i := strings.Index(s, sandboxProbeBegin)
	if i < 0 {
		return false, false
	}
	s = s[i+len(sandboxProbeBegin):]
	a, b := strings.Index(s, "{"), strings.LastIndex(s, "}")
	if a < 0 || b < a {
		return false, false
	}
	var v struct {
		LoggedIn bool `json:"loggedIn"`
	}
	if err := json.Unmarshal([]byte(s[a:b+1]), &v); err != nil {
		return false, false
	}
	return v.LoggedIn, true
}

// resolveAgentPath finds the file a session's login shell would run for the
// agent program, as an absolute path, or says why it cannot.
func (d *Driver) resolveAgentPath(ctx context.Context) (string, string) {
	prog := d.agentProgram
	if strings.ContainsRune(prog, filepath.Separator) {
		if abs, err := filepath.Abs(prog); err == nil {
			return abs, ""
		}
		return "", fmt.Sprintf("the agent program %q has no usable path", prog)
	}
	if d.bareExec {
		p, err := exec.LookPath(prog)
		if err != nil {
			return "", fmt.Sprintf("the agent program %q is not on this service's PATH", prog)
		}
		return p, ""
	}
	pctx, cancel := context.WithTimeout(ctx, agentProbeTimeout)
	defer cancel()
	out, _ := d.run(pctx, d.loginShell(), "-lic", agentPathScript, "muster", prog)
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, agentPathMark) {
			if p := strings.TrimPrefix(line, agentPathMark); filepath.IsAbs(p) {
				return p, ""
			}
		}
		if line == agentMissingMark {
			return "", fmt.Sprintf("the agent program %q is not found by the login shell", prog)
		}
	}
	return "", fmt.Sprintf("the login shell did not say where the agent program %q is", prog)
}
