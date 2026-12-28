package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/futurelastic/muster/internal/peerkey"
	"github.com/futurelastic/muster/internal/privfs"
)

// `muster service install | status | restore | uninstall`: the single-machine setup of
// docs/install.md as one command, for the two service managers a per-user
// install can use — launchd's Background domain on macOS, `systemd --user` on
// Linux.
//
// # What it does, and what it deliberately does not
//
// It creates the state directory and a principal table, writes the unit, runs
// `doctor` under the unit's own environment, copies the running binary to a
// fixed per-user path (so an npm upgrade can never change what the unit
// executes), loads the unit and checks /v1/health. The copy comes after doctor
// so a refused run leaves the installed binary as it was; the restart is
// decided by what changed on disk and by whether the build /v1/health reports
// is the installed binary's (muster #523). Multi-machine peers,
// delivery modules and Windows stay manual; the command says where.
//
// # The principal table is not empty
//
// The procedure writes `{}` and enrols the supervisor next. A table with no
// principal fails config.load and the service refuses to start, so an installer
// that stopped at `{}` would hand over a unit that cannot run. A new table gets
// one principal, `supervisor`, with every grant a supervising client uses
// (relay only matters once peers exist). A table that already exists is never
// touched.
//
// # A reboot, and the domain the unit lives in (muster #480)
//
// On macOS the unit is a Background job loaded into user/<uid>. launchd restores
// only gui/<uid> at a GUI login, so nothing loads a Background job after a reboot
// there, and the usual hand fix (`launchctl load` from a desktop Terminal) lands
// it in the wrong domain: a bootstrap into user/<uid> then fails while that copy
// holds the label, and the session server it starts is in the desktop context.
// Install therefore also writes a login item (renderLoginItemPlist) that does
// the same bootstrap at every GUI login, and install, restore, status and uninstall
// all know about a copy in gui/<uid>.
//
// # Restarting must not end the sessions
//
// The multiplexer server is started by this service, so under the managers'
// defaults it lives in the service's own process group (launchd) or cgroup
// (systemd), and stopping or restarting the service would end every session in
// it. The units therefore ask the manager to leave other processes alone when
// the service stops (AbandonProcessGroup, KillMode=process).

const (
	svcLabel       = "com.futurelastic.muster"
	svcLoginLabel  = svcLabel + ".login"
	svcUnitName    = "muster.service"
	svcDefaultAddr = "127.0.0.1:9470"
	svcPrincipal   = "supervisor"
)

// defaultHealthStartWait is how long `service install` keeps waiting for a
// service that is alive under the manager but has not opened its port yet
// (muster #731). A restart re-adopts the sessions it had before it binds, paced
// at roughly two process starts a second (WithResumePacing, #554), so a machine
// with a few hundred sessions takes minutes. The bound is there so a service
// that is alive but wedged still ends the install at all; it is not a figure a
// usual machine reaches.
const defaultHealthStartWait = 30 * time.Minute

// svcEnv is everything install, status and uninstall touch outside their own
// arguments, so a test can run them against a temporary home and a fake
// service manager.
type svcEnv struct {
	GOOS     string
	Home     string
	UID      int
	Exe      string // the running binary: what gets installed
	Hostname string
	LookPath func(string) (string, error)
	// Run executes a command and returns its combined output. A non-nil env is
	// the command's whole environment; nil inherits this process's.
	Run  func(ctx context.Context, env []string, name string, args ...string) ([]byte, error)
	HTTP *http.Client
	Out  io.Writer
	Err  io.Writer
	// How long install waits for /v1/health, and how often it asks.
	HealthWait time.Duration
	HealthPoll time.Duration
	// How long the wait is allowed to run when the service is alive under the
	// manager but its port has not opened within HealthWait (muster #731): on a
	// restart it re-adopts every session it had before it binds, and that can
	// outlast the ordinary wait on a machine with many sessions. Zero is "no
	// extension": the wait ends at HealthWait, as it always did.
	HealthStartWait time.Duration
	// How long a launchd job is waited for after bootout; zero is ten seconds.
	BootoutWait time.Duration
}

func defaultSvcEnv(out, errw io.Writer) (svcEnv, error) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return svcEnv{}, errors.New("cannot find the home directory of the current user")
	}
	exe, err := os.Executable()
	if err != nil {
		return svcEnv{}, fmt.Errorf("cannot find the running binary: %w", err)
	}
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	uid := os.Getuid()
	if uid < 0 {
		if u, err := user.Current(); err == nil {
			uid, _ = strconv.Atoi(u.Uid)
		}
	}
	host, _ := os.Hostname()
	return svcEnv{
		GOOS: hostOS(), Home: home, UID: uid, Exe: exe, Hostname: host,
		LookPath: exec.LookPath,
		Run: func(ctx context.Context, env []string, name string, args ...string) ([]byte, error) {
			cmd := exec.CommandContext(ctx, name, args...)
			cmd.Env = env
			return cmd.CombinedOutput()
		},
		HTTP:       &http.Client{Timeout: 3 * time.Second},
		Out:        out,
		Err:        errw,
		HealthWait: 30 * time.Second,
		HealthPoll: 500 * time.Millisecond,
		// muster #731: a restart can spend minutes re-adopting its sessions
		// before it answers /v1/health, so an alive start is given this much.
		HealthStartWait: defaultHealthStartWait,
	}, nil
}

// runService handles `muster service ...` and reports whether it consumed the
// invocation, and the exit code when it did.
func runService(args []string, stdout, stderr io.Writer) (handled bool, code int) {
	if len(args) == 0 || args[0] != "service" {
		return false, 0
	}
	env, err := defaultSvcEnv(stdout, stderr)
	if err != nil {
		// Help is answered even where the environment cannot be read.
		if !slices.ContainsFunc(args[1:], isHelpFlag) {
			fmt.Fprintf(stderr, "muster service: %v\n", err)
			return true, 1
		}
		env = svcEnv{Out: stdout, Err: stderr}
	}
	return true, runServiceWith(context.Background(), env, args[1:])
}

// svcSubcommands is what `muster service` accepts, as the registry says. The
// top-level usage reads it, so `muster -h` cannot fall behind (muster #785).
var svcSubcommands = subVerbs("service")

func runServiceWith(ctx context.Context, env svcEnv, args []string) int {
	path, rest, done, err := groupArgs("service", args, env.Out)
	if done {
		return 0
	}
	var p parsedVerb
	if err == nil {
		p, done, err = parseVerb(path, rest, env.Out)
		if done {
			return 0
		}
	}
	if err == nil {
		err = noArgs(path, p.pos)
	}
	if err != nil {
		fmt.Fprintln(env.Err, err)
		return 2
	}
	switch path {
	case "service install":
		err = svcInstall(ctx, env, svcInstallOpts{
			Addr: p.Addr, Machine: p.Machine, Tmux: p.Tmux, NoStart: p.NoStart,
			ServesPeers: p.ServesPeers, Adopt: p.Adopt,
		})
	case "service status":
		err = svcStatus(ctx, env, p.JSON)
	case "service restore":
		err = svcRestore(ctx, env)
	case "service uninstall":
		err = svcUninstall(ctx, env, p.Purge)
	}
	if err != nil {
		fmt.Fprintf(env.Err, "muster %s: %v\n", path, err)
		var unchanged *errNothingChanged
		if errors.As(err, &unchanged) {
			return svcExitNothingChanged
		}
		return 1
	}
	return 0
}

// svcExitNothingChanged is the status `service install` exits with when it refused
// before it wrote or ran anything (muster #494): the machine is as it was, and the
// version that was running still is. Every other failure of the command exits 1, and
// may have left a file, a unit or a binary behind. It is not 2 (a usage error) and
// not 75, which docs/install.md already uses for "busy".
const svcExitNothingChanged = 3

// svcStillStartingWords is how `service install` describes a service that is
// alive under the manager but has not answered /v1/health by the time it gives
// up (muster #731). The release installer greps for this phrase to tell that
// case from a service that died, so its message about the put-back is true: the
// previous version is installed and coming up, not broken.
const svcStillStartingWords = "the service is still starting"

// errStillStarting marks a waitHealthy failure where the service is running
// under the manager but never opened its port, as opposed to one that is not
// running at all. Its message is the phrase above and the last probe's own
// error, so `service install` can report it plainly.
type errStillStarting struct{ last error }

func (e *errStillStarting) Error() string { return svcStillStartingWords + ": " + e.last.Error() }
func (e *errStillStarting) Unwrap() error { return e.last }

// errNothingChanged marks an error `service install` returned before its first
// write, so that a caller can tell a refusal from a failure partway through. The
// release installer is that caller: on the one it skips the rollback, because there
// is nothing to put back and the previous binary's own install could do harm.
type errNothingChanged struct{ err error }

func (e *errNothingChanged) Error() string { return e.err.Error() }
func (e *errNothingChanged) Unwrap() error { return e.err }

type svcInstallOpts struct {
	Addr, Machine, Tmux string
	NoStart             bool
	// ServesPeers is the declaration that lets --addr name a non-loopback address
	// (muster #492); Adopt names a unit already running muster, to take over.
	ServesPeers bool
	Adopt       string
}

// svcPaths is where everything lives for one user.
type svcPaths struct {
	Bin       string
	ConfigDir string
	Config    string
	Token     string
	StateDir  string
	Log       string // launchd only: the unit's stdout and stderr
	Unit      string
	LoginUnit string // launchd only: the login item that puts the unit back after a reboot
}

func svcLayout(goos, home string) (svcPaths, error) {
	p := svcPaths{
		Bin:       filepath.Join(home, ".local", "bin", "muster"),
		ConfigDir: filepath.Join(home, ".config", "muster"),
		StateDir:  filepath.Join(home, ".local", "state", "muster"),
	}
	p.Config = filepath.Join(p.ConfigDir, "config.json")
	p.Token = filepath.Join(p.ConfigDir, svcPrincipal+".token")
	switch goos {
	case "darwin":
		p.Unit = filepath.Join(home, "Library", "LaunchAgents", svcLabel+".plist")
		p.LoginUnit = filepath.Join(home, "Library", "LaunchAgents", svcLoginLabel+".plist")
		// Outside the state directory, on purpose (muster #964): launchd opens the
		// log before the service runs and starts no job whose log it cannot open
		// (exit 78), so a log in a state directory that lost its owner access kept
		// the service, and the repair a start makes, from ever running. The file
		// is directly in ~/Library/Logs: launchd creates the file, and there is no
		// folder of ours to lose.
		p.Log = filepath.Join(home, "Library", "Logs", "muster.log")
	case "linux":
		p.Unit = filepath.Join(home, ".config", "systemd", "user", svcUnitName)
	default:
		return p, fmt.Errorf("no per-user service manager is supported on %s: launchd (macOS) and systemd --user (Linux) are; "+
			"`muster guide setup`, \"Windows\", has the scheduled-task procedure", goos)
	}
	return p, nil
}

// svcSettings are the three values an operator may choose with a flag; the
// state directory and the table path follow from the layout. Carried is
// everything else an operator put in the unit by hand (muster #447): the
// variables that switch a runtime on, the locale. Install does not know them and
// must not drop them, so it reads them back and writes them out again.
type svcSettings struct {
	Machine string
	Addr    string
	Tmux    string
	// Path is the unit's PATH, macOS only (muster #483): launchd gives a job
	// /usr/bin:/bin:/usr/sbin:/sbin and nothing else, so an operator who set one
	// must not lose it to an update, and a unit with none gets the default. Empty
	// means the unit sets none, which is what a systemd unit always reads as here.
	Path    string
	Carried [][2]string // name, value; sorted by name; never one of install's own
}

// svcVars is the unit's whole environment, in a fixed order: the variables
// install owns, then the carried ones by name.
func svcVars(p svcPaths, s svcSettings) [][2]string {
	vars := [][2]string{
		{"FLEET_MACHINE", s.Machine},
		{"FLEET_ADDR", s.Addr},
		{"FLEET_STATE_DIR", p.StateDir},
		{"FLEET_CONFIG", p.Config},
		{"FLEET_TMUX_BIN", s.Tmux},
	}
	if s.Path != "" {
		vars = append(vars, [2]string{"PATH", s.Path})
	}
	return append(vars, s.Carried...)
}

// launchdDefaultPath is what launchd gives a job whose unit sets no PATH.
const launchdDefaultPath = "/usr/bin:/bin:/usr/sbin:/sbin"

// defaultUnitPath is the PATH a macOS unit gets when it has none: the directories
// the Library and a module installer put binaries in (~/.local/bin) first, then the
// Homebrew and local ones findTmux already searches, then launchd's own.
func defaultUnitPath(home string) string {
	return strings.Join([]string{filepath.Join(home, ".local", "bin"), "/opt/homebrew/bin", "/usr/local/bin", launchdDefaultPath}, ":")
}

// carriedName reports whether a variable in an existing unit is one install
// keeps: any FLEET_ variable (the service reads no other prefix) and the locale,
// LANG and LC_*. Anything else in a hand-edited unit is not carried, and the
// installed unit is the whole of what the service gets. PATH is not in this set on
// purpose: on macOS it is its own setting (svcSettings.Path, muster #483), with a
// default install writes when there is none, and a systemd unit has no PATH here.
var reCarriedName = regexp.MustCompile(`^(?:FLEET_[A-Z0-9_]+|LANG|LC_[A-Z_]+)$`)

// carriedVars picks, from the variables a unit sets, the ones install keeps:
// a carried name that install does not itself write. Install writes its own
// from a flag, the unit's earlier value or the layout, so a copy here would be a
// second, conflicting definition. A retired key is left out too (muster #676):
// the binary no longer reads it, so the unit install writes must not carry it
// forward. retiredCarriedNames names those, so the install can say it dropped
// them.
func carriedVars(vars map[string]string) [][2]string {
	own := map[string]bool{}
	for _, kv := range svcVars(svcPaths{}, svcSettings{}) {
		own[kv[0]] = true
	}
	var out [][2]string
	for k, v := range vars {
		if reCarriedName.MatchString(k) && !own[k] && !retiredEnvKey(k) {
			out = append(out, [2]string{k, v})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i][0] < out[j][0] })
	return out
}

// retiredEnvKey reports whether a carried name is a key this binary no longer
// reads (muster #676). The table marks such a key envRetired; carriedVars filters
// it out and the install reports it as dropped instead of writing it back.
func retiredEnvKey(name string) bool {
	k, ok := envKeyByName[name]
	return ok && k.Class == envRetired
}

// retiredCarriedNames lists, sorted, the retired FLEET_* names a unit sets:
// carriedVars keeps them out of the unit install writes, and this is what the
// install report says it dropped (muster #676).
func retiredCarriedNames(vars map[string]string) []string {
	var out []string
	for k := range vars {
		if reCarriedName.MatchString(k) && retiredEnvKey(k) {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

func svcEnviron(p svcPaths, s svcSettings) []string {
	var out []string
	for _, kv := range svcVars(p, s) {
		out = append(out, kv[0]+"="+kv[1])
	}
	return out
}

// shortHost turns a hostname into a machine id: the first label, lowercase,
// letters digits and hyphens. A peer names this machine by it, so it should
// not be something a shell or a URL has to escape.
func shortHost(h string) string {
	if i := strings.IndexByte(h, '.'); i >= 0 {
		h = h[:i]
	}
	var b strings.Builder
	for _, r := range strings.ToLower(h) {
		switch {
		case unicode.IsLower(r) && r < 128, unicode.IsDigit(r) && r < 128, r == '-':
			b.WriteRune(r)
		case r == '_' || r == ' ':
			b.WriteByte('-')
		}
	}
	if s := strings.Trim(b.String(), "-"); s != "" {
		return s
	}
	return "local"
}

// checkListenAddr is the one place install decides what the unit may listen on.
// FLEET_ADDR is a comma-separated list and the service reads each entry
// (cmd/muster/listeners.go); install takes the same shape and judges every entry.
//
// A service that reads paths and starts processes is not put on a network by a
// one-command install, so an entry that is not loopback is refused unless it is
// declared: --serves-peers (a machine that serves federation peers, muster #492),
// or the unit being replaced already lists that very entry, which means whoever
// owns the machine put it there and a rerun or an update opens nothing new. An
// entry that is allowed is still a specific interface address with a fixed port:
// the service itself warns on a wildcard (a peer is told one specific address,
// docs/multi-machine.md), and a hostname has no address to check.
func checkListenAddr(addr string, known map[string]bool, servesPeers bool) error {
	entries := splitList(addr)
	if len(entries) == 0 {
		return fmt.Errorf("--addr %q is not HOST:PORT", addr)
	}
	for _, a := range entries {
		host, port, err := net.SplitHostPort(a)
		if err != nil {
			return fmt.Errorf("--addr %q is not HOST:PORT: %v", a, err)
		}
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			return fmt.Errorf("--addr %q: a fixed port from 1 to 65535 is needed (an ephemeral port has no stable health URL)", a)
		}
		ip := net.ParseIP(host)
		if ip != nil && ip.IsLoopback() {
			continue
		}
		if known[a] || servesPeers {
			if ip == nil || ip.IsUnspecified() {
				return fmt.Errorf("--addr %q: a machine that serves peers names one specific interface address (a VPN or LAN address), not %q: "+
					"the service binds exactly what it is given, and a peer is told one address that works", a, host)
			}
			continue
		}
		return fmt.Errorf("--addr %q is not a loopback address: this command installs a service reachable only from this machine. "+
			"A machine that serves federation peers says so with --serves-peers (it then takes a specific interface address, "+
			"and the service adds loopback beside it); a desk that does not stays on loopback", a)
	}
	return nil
}

// healthAddr is where install, restore and status ask /v1/health: an address the
// service is certain to be listening on. The service always adds a loopback
// listener on the port of the first routable entry (withLoopback), so a unit
// listening on a network interface is asked on that port through loopback, and
// stays answerable when the interface address is not on the machine yet (the
// service waits for it). An entry that is loopback itself is used as it stands.
func healthAddr(addr string) string {
	port := ""
	for _, a := range splitList(addr) {
		host, p, err := net.SplitHostPort(a)
		if err != nil {
			continue
		}
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			return a
		}
		if port == "" && p != "" && p != "0" {
			port = p
		}
	}
	if port == "" {
		return addr
	}
	return net.JoinHostPort("127.0.0.1", port)
}

// routableEntries are the entries of a FLEET_ADDR list that a peer can reach: the
// ones that are not loopback.
func routableEntries(addr string) []string {
	var out []string
	for _, a := range splitList(addr) {
		host, _, err := net.SplitHostPort(a)
		if ip := net.ParseIP(host); err != nil || ip == nil || !ip.IsLoopback() {
			out = append(out, a)
		}
	}
	return out
}

func (e svcEnv) findTmux() (string, error) {
	cands := []string{}
	if p, err := e.LookPath("tmux"); err == nil {
		cands = append(cands, p)
	}
	cands = append(cands, "/opt/homebrew/bin/tmux", "/usr/local/bin/tmux", "/usr/bin/tmux", "/bin/tmux")
	for _, c := range cands {
		if a, err := filepath.Abs(c); err == nil && isExecutableFile(a) {
			return a, nil
		}
	}
	return "", errors.New("no tmux found: install it (tmux 3.7 or newer is preferred) or pass --tmux PATH")
}

// ---- the units ---------------------------------------------------------

func renderSystemdUnit(p svcPaths, s svcSettings) string {
	var b strings.Builder
	b.WriteString("# Written by `muster service install`; the next run rewrites it and keeps any other FLEET_*, LANG or LC_* variable set here (a retired FLEET_* key is dropped instead).\n")
	b.WriteString("[Unit]\nDescription=muster: the session service\nAfter=network.target\n\n")
	b.WriteString("[Service]\nType=simple\n")
	b.WriteString("ExecStart=" + systemdQuote(p.Bin) + " serve\n")
	for _, kv := range svcVars(p, s) {
		b.WriteString(`Environment="` + systemdEscape(kv[0]+"="+kv[1]) + `"` + "\n")
	}
	// Stopping or restarting the service must not end the sessions: the
	// multiplexer server it started lives in this cgroup.
	b.WriteString("KillMode=process\nRestart=on-failure\nRestartSec=5\n")
	// One session's runtime being killed for memory must not stop the service, and
	// with it every other session: systemd's default (stop) ends the whole unit when
	// any process in its cgroup is OOM-killed (muster #534).
	b.WriteString("OOMPolicy=continue\n\n")
	b.WriteString("[Install]\nWantedBy=default.target\n")
	return b.String()
}

func systemdEscape(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return strings.ReplaceAll(s, "%", "%%")
}

func systemdQuote(s string) string { return `"` + systemdEscape(s) + `"` }

func renderLaunchdPlist(p svcPaths, s svcSettings) string {
	x := xmlEscape
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n")
	b.WriteString("<!-- Written by `muster service install`; the next run rewrites it and keeps the PATH and any other FLEET_*, LANG or LC_* variable set here (a retired FLEET_* key is dropped instead). -->\n")
	b.WriteString("<plist version=\"1.0\">\n<dict>\n")
	b.WriteString("\t<key>Label</key>\n\t<string>" + svcLabel + "</string>\n")
	b.WriteString("\t<key>ProgramArguments</key>\n\t<array>\n\t\t<string>" + x(p.Bin) + "</string>\n\t\t<string>serve</string>\n\t</array>\n")
	b.WriteString("\t<key>EnvironmentVariables</key>\n\t<dict>\n")
	for _, kv := range svcVars(p, s) {
		b.WriteString("\t\t<key>" + kv[0] + "</key>\n\t\t<string>" + x(kv[1]) + "</string>\n")
	}
	b.WriteString("\t</dict>\n")
	// The Background domain: a service started from the desktop context can
	// move an agent runtime's login into a keychain a Background session
	// cannot read (docs/install.md, step 8).
	b.WriteString("\t<key>LimitLoadToSessionType</key>\n\t<string>Background</string>\n")
	b.WriteString("\t<key>RunAtLoad</key>\n\t<true/>\n\t<key>KeepAlive</key>\n\t<true/>\n")
	// Stopping the service must not end the sessions in the server it started.
	b.WriteString("\t<key>AbandonProcessGroup</key>\n\t<true/>\n")
	b.WriteString("\t<key>StandardOutPath</key>\n\t<string>" + x(p.Log) + "</string>\n")
	b.WriteString("\t<key>StandardErrorPath</key>\n\t<string>" + x(p.Log) + "</string>\n")
	b.WriteString("</dict>\n</plist>\n")
	return b.String()
}

// renderLoginItemPlist is the second launchd job `muster service install` writes
// on macOS: the one that brings the service back after a reboot (muster #480).
//
// launchd restores only the gui/<uid> domain at a GUI login, and the unit is a
// Background job that must never run there (a server started from the desktop
// context moves an agent runtime's login into the Keychain). So nothing loads it
// at login. This job has no LimitLoadToSessionType, which makes launchd load it
// into gui/<uid> at login, and all it does is bootstrap the real unit into
// user/<uid>, if it is not loaded there already. It has no KeepAlive: it runs once
// per login and exits. A Mac with no GUI login has no gui/<uid>, so it never runs
// there and costs nothing.
//
// It calls launchctl itself and not `muster service restore`, on purpose: after a
// rollback the binary at p.Bin is the previous release's, which has no such
// command, and a login item that depended on the binary's version would stop
// working with it. A bootstrap from gui/<uid> into user/<uid> is measured to work
// and to start the job in the Background context.
func renderLoginItemPlist(p svcPaths) string {
	x := xmlEscape
	script := `uid=$(/usr/bin/id -u); /bin/launchctl print "user/$uid/` + svcLabel + `" >/dev/null 2>&1 || ` +
		`exec /bin/launchctl bootstrap "user/$uid" ` + shQuote(p.Unit)
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n")
	b.WriteString("<!-- Written by `muster service install`: at a GUI login it puts the service back into the Background domain, as `muster service restore` does by hand. -->\n")
	b.WriteString("<plist version=\"1.0\">\n<dict>\n")
	b.WriteString("\t<key>Label</key>\n\t<string>" + svcLoginLabel + "</string>\n")
	b.WriteString("\t<key>ProgramArguments</key>\n\t<array>\n\t\t<string>/bin/sh</string>\n\t\t<string>-c</string>\n\t\t<string>" + x(script) + "</string>\n\t</array>\n")
	b.WriteString("\t<key>RunAtLoad</key>\n\t<true/>\n")
	b.WriteString("\t<key>StandardOutPath</key>\n\t<string>" + x(p.Log) + "</string>\n")
	b.WriteString("\t<key>StandardErrorPath</key>\n\t<string>" + x(p.Log) + "</string>\n")
	b.WriteString("</dict>\n</plist>\n")
	return b.String()
}

// shQuote quotes a word for /bin/sh: single quotes, with each embedded one closed,
// escaped and reopened.
func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func xmlEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

var (
	reSystemdEnv = regexp.MustCompile(`(?m)^Environment=(.*?)\r?$`)
	reSystemdExe = regexp.MustCompile(`(?m)^ExecStart="((?:[^"\\]|\\.)*)"`)
	rePlistVar   = regexp.MustCompile(`<key>(FLEET_[A-Z0-9_]+|LANG|LC_[A-Z_]+|PATH)</key>\s*<string>([^<]*)</string>`)
	rePlistExe   = regexp.MustCompile(`(?s)<key>ProgramArguments</key>\s*<array>\s*<string>([^<]*)</string>`)
)

func systemdUnescape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
		} else if s[i] == '%' && i+1 < len(s) && s[i+1] == '%' {
			i++
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// systemdWords splits the value of an Environment= line the way systemd does:
// words separated by white space, a word optionally quoted with " or ', a
// backslash escaping the next character and %% standing for one %. A unit this
// command wrote has one quoted assignment per line, and an operator adding a
// variable by hand writes it quoted or not, several to a line or one.
func systemdWords(s string) []string {
	var words []string
	var cur []byte
	started := false
	var quote byte
	flush := func() {
		if started {
			words = append(words, string(cur))
		}
		cur, started = nil, false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\\' && i+1 < len(s):
			i++
			cur, started = append(cur, s[i]), true
		case c == '%' && i+1 < len(s) && s[i+1] == '%':
			i++
			cur, started = append(cur, '%'), true
		case quote != 0:
			if c == quote {
				quote = 0
			} else {
				cur = append(cur, c)
			}
		case c == '"' || c == '\'':
			quote, started = c, true
		case c == ' ' || c == '\t':
			flush()
		default:
			cur, started = append(cur, c), true
		}
	}
	flush()
	return words
}

// parseUnitVars reads back the carried-name variables and the binary path from
// a unit. Only the names install writes or keeps are read (reCarriedName, and on
// macOS PATH), so the answer is never a stand-in for the unit's whole environment.
func parseUnitVars(goos, text string) (vars map[string]string, bin string) {
	vars = map[string]string{}
	switch goos {
	case "darwin":
		for _, m := range rePlistVar.FindAllStringSubmatch(text, -1) {
			vars[m[1]] = html.UnescapeString(m[2])
		}
		if m := rePlistExe.FindStringSubmatch(text); m != nil {
			bin = html.UnescapeString(m[1])
		}
	default:
		for _, m := range reSystemdEnv.FindAllStringSubmatch(text, -1) {
			words := systemdWords(m[1])
			if len(words) == 0 {
				// An empty Environment= clears what the lines above it set.
				vars = map[string]string{}
				continue
			}
			for _, w := range words {
				if k, v, ok := strings.Cut(w, "="); ok && reCarriedName.MatchString(k) {
					vars[k] = v
				}
			}
		}
		if m := reSystemdExe.FindStringSubmatch(text); m != nil {
			bin = systemdUnescape(m[1])
		}
	}
	return vars, bin
}

// settingsFrom is what the variables a unit sets say about the three values a
// flag can choose, and which others are to be kept (muster #447).
func settingsFrom(vars map[string]string) svcSettings {
	return svcSettings{Machine: vars["FLEET_MACHINE"], Addr: vars["FLEET_ADDR"], Tmux: vars["FLEET_TMUX_BIN"], Path: vars["PATH"], Carried: carriedVars(vars)}
}

// parseUnit reads back the settings and the binary path from a unit this
// command wrote, so a rerun without flags keeps what an earlier run chose.
func parseUnit(goos, text string) (s svcSettings, bin string) {
	vars, bin := parseUnitVars(goos, text)
	return settingsFrom(vars), bin
}

// ---- service-manager calls ---------------------------------------------

type svcState struct {
	Loaded bool // the manager knows the unit
	Active bool // and it is running
}

func (e svcEnv) domain() string { return "user/" + strconv.Itoa(e.UID) }

func (e svcEnv) run(ctx context.Context, name string, args ...string) ([]byte, error) {
	return e.Run(ctx, nil, name, args...)
}

func (e svcEnv) state(ctx context.Context) svcState {
	switch e.GOOS {
	case "darwin":
		out, err := e.run(ctx, "launchctl", "print", e.domain()+"/"+svcLabel)
		return svcState{Loaded: err == nil, Active: err == nil && strings.Contains(string(out), "state = running")}
	default:
		_, enabledErr := e.run(ctx, "systemctl", "--user", "is-enabled", "--quiet", svcUnitName)
		_, activeErr := e.run(ctx, "systemctl", "--user", "is-active", "--quiet", svcUnitName)
		return svcState{Loaded: enabledErr == nil, Active: activeErr == nil}
	}
}

// svcLive is what the manager says about the unit at one moment (muster #731):
// whether it is registered and running, and the main process it is running when
// the manager can name one. A wait uses the process id to tell a start that is
// still running from one that died and began again under `Restart=on-failure`.
type svcLive struct {
	Loaded bool
	Active bool
	PID    string // "" when the manager does not name a main process
}

// live reads the manager once, with the main process id. It is the costlier
// sibling of state, called only where a difference in the process matters.
func (e svcEnv) live(ctx context.Context) svcLive {
	switch e.GOOS {
	case "darwin":
		out, err := e.run(ctx, "launchctl", "print", e.domain()+"/"+svcLabel)
		return svcLive{
			Loaded: err == nil,
			Active: err == nil && strings.Contains(string(out), "state = running"),
			PID:    launchdMainPID(string(out)),
		}
	default:
		_, enabledErr := e.run(ctx, "systemctl", "--user", "is-enabled", "--quiet", svcUnitName)
		_, activeErr := e.run(ctx, "systemctl", "--user", "is-active", "--quiet", svcUnitName)
		l := svcLive{Loaded: enabledErr == nil, Active: activeErr == nil}
		if out, err := e.run(ctx, "systemctl", "--user", "show", "-p", "MainPID", svcUnitName); err == nil {
			l.PID = systemdMainPID(string(out))
		}
		return l
	}
}

// systemdMainPID pulls the MainPID out of `systemctl show -p MainPID`; "" means
// the manager named none (a stopped unit gives MainPID=0).
func systemdMainPID(out string) string {
	for _, line := range strings.Split(out, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "MainPID="); ok {
			if v = strings.TrimSpace(v); v != "" && v != "0" {
				return v
			}
		}
	}
	return ""
}

// launchdMainPID pulls the `pid = N` line out of `launchctl print`; "" means the
// job is not running.
func launchdMainPID(out string) string {
	for _, line := range strings.Split(out, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "pid = "); ok {
			if v = strings.TrimSpace(v); v != "" && v != "0" {
				return v
			}
		}
	}
	return ""
}

func (e svcEnv) managerErr(what string, out []byte, err error) error {
	msg := strings.TrimSpace(string(out))
	hint := ""
	if e.GOOS == "linux" && strings.Contains(msg, "Failed to connect to") {
		hint = "\n  `systemctl --user` needs a user session: log in on this machine, or run `loginctl enable-linger` and retry"
	}
	if msg != "" {
		return fmt.Errorf("%s: %v: %s%s", what, err, msg, hint)
	}
	return fmt.Errorf("%s: %v%s", what, err, hint)
}

// load registers the unit with the manager and starts it.
func (e svcEnv) load(ctx context.Context, p svcPaths) error {
	switch e.GOOS {
	case "darwin":
		if out, err := e.run(ctx, "launchctl", "bootstrap", e.domain(), p.Unit); err != nil {
			// The login item bootstraps this same file at a login. If it got there
			// first, the unit is loaded from what is on disk now and the aim is met.
			if e.state(ctx).Loaded {
				return nil
			}
			err = e.managerErr("launchctl bootstrap", out, err)
			// The usual cause of an I/O error here, and the one a person would not
			// guess: name it (muster #567).
			if raw, rerr := os.ReadFile(p.Unit); rerr == nil && !unitLimitsToBackground(string(raw)) {
				err = fmt.Errorf("%w\n  the unit %s does not say LimitLoadToSessionType=Background, and launchd refuses the load "+
					"into %s without it: `muster service restore` puts it back, or add the key by hand "+
					"(plutil -insert LimitLoadToSessionType -string Background %s)", err, p.Unit, e.domain(), p.Unit)
			}
			return err
		}
	default:
		if out, err := e.run(ctx, "systemctl", "--user", "enable", "--now", svcUnitName); err != nil {
			return e.managerErr("systemctl --user enable --now", out, err)
		}
	}
	return nil
}

// guiDomain is the domain launchd restores at a GUI login. The unit must never
// be loaded there (see renderLoginItemPlist), yet a copy can be: a unit written
// without LimitLoadToSessionType, or one loaded by an older release.
func (e svcEnv) guiDomain() string { return "gui/" + strconv.Itoa(e.UID) }

// loadedIn reports whether launchd has a job of this label in the domain.
func (e svcEnv) loadedIn(ctx context.Context, domain, label string) bool {
	_, err := e.run(ctx, "launchctl", "print", domain+"/"+label)
	return err == nil
}

// guiCopy reports whether the unit is loaded in gui/<uid> (macOS only). While it
// is, a bootstrap into user/<uid> fails with an I/O error, and every session
// server the copy starts is in the desktop context.
func (e svcEnv) guiCopy(ctx context.Context) bool {
	return e.GOOS == "darwin" && e.loadedIn(ctx, e.guiDomain(), svcLabel)
}

// bootout removes a launchd job from a domain and waits until it is gone.
// bootout returns before the job is, and a bootstrap straight after it fails with
// an I/O error. A job that is not there is not an error: the aim is "not loaded".
func (e svcEnv) bootout(ctx context.Context, domain, label string) {
	_, _ = e.run(ctx, "launchctl", "bootout", domain+"/"+label)
	wait := e.BootoutWait
	if wait == 0 {
		wait = 10 * time.Second
	}
	deadline := time.Now().Add(wait)
	for e.loadedIn(ctx, domain, label) && time.Now().Before(deadline) {
		time.Sleep(200 * time.Millisecond)
	}
}

// unload stops the unit and forgets it. Failure of an unloaded unit to unload
// is not an error: the aim is "not loaded".
func (e svcEnv) unload(ctx context.Context) {
	switch e.GOOS {
	case "darwin":
		e.bootout(ctx, e.domain(), svcLabel)
	default:
		_, _ = e.run(ctx, "systemctl", "--user", "disable", "--now", svcUnitName)
	}
}

// start starts a unit the manager already knows and that is not running.
func (e svcEnv) start(ctx context.Context) error {
	switch e.GOOS {
	case "darwin":
		if out, err := e.run(ctx, "launchctl", "kickstart", "-k", e.domain()+"/"+svcLabel); err != nil {
			return e.managerErr("launchctl kickstart", out, err)
		}
	default:
		if out, err := e.run(ctx, "systemctl", "--user", "start", svcUnitName); err != nil {
			return e.managerErr("systemctl --user start", out, err)
		}
	}
	return nil
}

func (e svcEnv) restart(ctx context.Context, p svcPaths) error {
	switch e.GOOS {
	case "darwin":
		e.unload(ctx)
		return e.load(ctx, p)
	default:
		if out, err := e.run(ctx, "systemctl", "--user", "restart", svcUnitName); err != nil {
			return e.managerErr("systemctl --user restart", out, err)
		}
		return nil
	}
}

// evictGuiCopy removes a copy of the unit loaded in gui/<uid> and reports whether it
// did (macOS; a no-op elsewhere or when there is none).
//
// It refuses a copy whose loaded job does not abandon its process group. Booting
// out a job that does not takes everything it started with it, and the session
// server is one of those: the move would end every session on the machine, which
// this service never does on purpose (the unit asks launchd to leave them alone).
// A copy like that comes from a unit this release did not write, so what it carries
// is read from the loaded job (`launchctl print`), and a job whose properties cannot
// be read is refused the same way. The refusal names the command that does it, for
// the person who accepts what it ends.
func (e svcEnv) evictGuiCopy(ctx context.Context) (moved bool, err error) {
	if err := e.guiMoveRefusal(ctx); err != nil {
		return false, err
	}
	if !e.guiCopy(ctx) {
		return false, nil
	}
	target := e.guiDomain() + "/" + svcLabel
	e.bootout(ctx, e.guiDomain(), svcLabel)
	if e.guiCopy(ctx) {
		return false, fmt.Errorf("the unit is loaded in %s and launchctl bootout did not remove it: run `launchctl bootout %s` and try again", e.guiDomain(), target)
	}
	return true, nil
}

// guiMoveRefusal says why a copy in gui/<uid> must not be moved, or nil. It only
// reads, so a caller can ask before it writes anything: a refusal found after the
// installed binary was replaced leaves a copy that restarts onto the new build in
// the desktop context, where every session create is refused (muster #567). The
// reason is that the copy would take its sessions with it when it stops.
func (e svcEnv) guiMoveRefusal(ctx context.Context) error {
	if !e.guiCopy(ctx) {
		return nil
	}
	if !e.guiCopyAbandonsProcessGroup(ctx) {
		target := e.guiDomain() + "/" + svcLabel
		return fmt.Errorf("the unit is loaded in %s as a job that does not leave its processes alone when it stops, "+
			"so moving it would end every session on this machine. Nothing was changed. When that is acceptable, "+
			"run `launchctl bootout %s`, then run this again", e.guiDomain(), target)
	}
	return nil
}

// The unit must carry LimitLoadToSessionType=Background (muster #567). Without it
// launchd refuses `launchctl bootstrap user/<uid>` with "5: Input/output error" from
// any shell, the unit stays in gui/<uid>, and the desktop context refuses every
// session create. A rewrite of the plist that dropped the key was the whole cause on
// the machine this was found on.
const (
	unitLimitKey  = "<key>LimitLoadToSessionType</key>"
	unitLimitLine = "\t" + unitLimitKey + "\n\t<string>Background</string>\n"
)

var unitLimitRE = regexp.MustCompile(`<key>LimitLoadToSessionType</key>\s*<string>\s*([^<]*?)\s*</string>`)

// unitLimitsToBackground reports whether a launchd unit says Background and only
// Background. Any other value, a key of another shape, or no key at all is false.
func unitLimitsToBackground(text string) bool {
	m := unitLimitRE.FindStringSubmatch(text)
	return m != nil && m[1] == "Background"
}

// withBackgroundLimit returns the plist with the key set to Background and whether
// that changed it: a wrong value is replaced, a missing key is added before the end
// of the top-level dict. Nothing else in the text moves, so a PATH or any variable
// an operator set stays. A text that is not a plist it can place the key in is
// returned as it was, changed false.
func withBackgroundLimit(text string) (string, bool) {
	if unitLimitsToBackground(text) {
		return text, false
	}
	if unitLimitRE.MatchString(text) {
		return unitLimitRE.ReplaceAllString(text, unitLimitKey+"\n\t<string>Background</string>"), true
	}
	if strings.Contains(text, unitLimitKey) {
		return text, false // the key is there in a shape this does not rewrite
	}
	i := strings.LastIndex(text, "</dict>")
	if i < 0 {
		return text, false
	}
	return text[:i] + unitLimitLine + text[i:], true
}

// guiCopyAbandonsProcessGroup reads the loaded job's properties line, which names
// "abandon process group" when the plist it was loaded from asked for it.
func (e svcEnv) guiCopyAbandonsProcessGroup(ctx context.Context) bool {
	out, err := e.run(ctx, "launchctl", "print", e.guiDomain()+"/"+svcLabel)
	if err != nil {
		return false
	}
	return abandonsProcessGroup(out)
}

// abandonsProcessGroup reads `launchctl print` output for a loaded job.
func abandonsProcessGroup(out []byte) bool {
	for _, line := range strings.Split(string(out), "\n") {
		if t := strings.TrimSpace(line); strings.HasPrefix(t, "properties =") {
			return strings.Contains(t, "abandon process group")
		}
	}
	return false
}

// bringUp makes the unit loaded in the Background manager and running, doing
// only what is needed and saying each step on rep. restart says the unit or the
// binary changed, so a loaded service must be reloaded to read the change. Install
// and restore share it, so a recovery and an update take the same path.
//
// A copy loaded in gui/<uid> is moved first (macOS): while it holds the label a
// bootstrap into user/<uid> fails with an I/O error, which is how an update once
// ended in "did not come up healthy" and a rollback (muster #480).
func (e svcEnv) bringUp(ctx context.Context, p svcPaths, restart bool, rep *svcReport) error {
	moved, err := e.evictGuiCopy(ctx)
	if err != nil {
		return err
	}
	if moved {
		rep.line("domain", true, "moved out of "+e.guiDomain()+" into "+e.domain())
		fmt.Fprintf(e.Out, "  note      a copy in %s makes the Background load fail, and the session server it started "+
			"is in the desktop context: that server is not restarted (it would end its sessions); "+
			"GET /v1/health shows its serverContext\n", e.guiDomain())
	}
	switch st := e.state(ctx); {
	case !st.Loaded:
		if err := e.load(ctx, p); err != nil {
			return err
		}
		rep.line("service", true, "started")
	case restart:
		if err := e.restart(ctx, p); err != nil {
			return err
		}
		rep.line("service", true, "restarted")
	case !st.Active:
		if err := e.start(ctx); err != nil {
			return err
		}
		rep.line("service", true, "started")
	default:
		rep.line("service", false, "running")
	}
	return nil
}

// ---- files -------------------------------------------------------------

func fileHash(path string) ([32]byte, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return [32]byte{}, false
	}
	return sha256.Sum256(b), true
}

func sameFile(a, b string) bool {
	ra, e1 := filepath.EvalSymlinks(a)
	rb, e2 := filepath.EvalSymlinks(b)
	return e1 == nil && e2 == nil && ra == rb
}

// installBinary puts src at dst unless it is already identical, replacing the
// file atomically so a service starting at that moment never reads half of it.
func installBinary(src, dst string) (changed bool, err error) {
	if sameFile(src, dst) {
		return false, nil
	}
	want, ok := fileHash(src)
	if !ok {
		return false, fmt.Errorf("cannot read the running binary %s", src)
	}
	if have, ok := fileHash(dst); ok && have == want {
		return false, nil
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return false, err
	}
	if err := writeFileAtomic(dst, data, 0o755, 0o755); err != nil {
		return false, err
	}
	return true, nil
}

func writeFileAtomic(path string, data []byte, mode, dirMode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), dirMode); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func writeIfChanged(path, content string) (bool, error) {
	if old, err := os.ReadFile(path); err == nil && string(old) == content {
		return false, nil
	}
	return true, writeFileAtomic(path, []byte(content), 0o644, 0o755)
}

func ensureDir(path string) (created bool, err error) {
	if st, err := os.Stat(path); err == nil && st.IsDir() {
		return false, nil
	}
	return true, privfs.MkdirAll(path)
}

// ---- install -----------------------------------------------------------

type svcReport struct {
	w       io.Writer
	changes int
}

func (r *svcReport) line(what string, changed bool, detail string) {
	state := "unchanged"
	if changed {
		state = "changed"
		r.changes++
	}
	fmt.Fprintf(r.w, "  %-9s %-10s %s\n", what, state, detail)
}

func svcInstall(ctx context.Context, e svcEnv, o svcInstallOpts) (err error) {
	// Up to the line marked `wrote = true` this command only reads: the layout,
	// the unit files, the service manager's answers. An error before that line
	// changed nothing, and says so to the caller with a status of its own (muster
	// #494). The line is where that stops being true, so a write added above it
	// belongs below it.
	wrote := false
	defer func() {
		if err != nil && !wrote {
			err = &errNothingChanged{err}
		}
	}()
	p, err := svcLayout(e.GOOS, e.Home)
	if err != nil {
		return err
	}
	// Settings: a flag wins, then what the unit already says, then a default.
	// What the unit says beyond those three is kept as it is (muster #447): an
	// update runs this command, and a variable that switches a runtime on must
	// not be gone when the service comes back.
	//
	// --adopt (muster #492) reads the unit it names in place of the standard one,
	// and the rest is the same: it is the machine's own unit, taken over.
	var cur svcSettings
	var notes []string
	var adopted *svcAdopted
	var dropped []string // retired carried names, dropped from the unit install writes (#676)
	var raw []byte
	haveUnit := false
	if o.Adopt != "" {
		if o.NoStart {
			return errors.New("--adopt stops the unit it takes over, which --no-start says not to do: use one or the other")
		}
		a, aerr := e.resolveAdopt(ctx, p, o.Adopt)
		switch {
		case errors.Is(aerr, errAlreadyAdopted):
			notes = append(notes, aerr.Error()+": this run is an ordinary install")
		case aerr != nil:
			return aerr
		default:
			adopted = a
			raw, haveUnit = []byte(a.Text), true
			if _, err := os.Stat(p.Unit); err == nil {
				notes = append(notes, fmt.Sprintf("%s exists too: its settings are not read, the adopted unit's are written over it", p.Unit))
			}
		}
	}
	if o.Adopt == "" {
		// A unit an operator made, beside the one this command writes, would be a
		// second muster on the same state (muster #493): say so before anything is
		// changed, and name the command that takes it over.
		if others := e.otherMusterUnits(p); len(others) > 0 {
			return errOtherMusterUnit(others)
		}
	}
	if adopted == nil {
		if b, err := os.ReadFile(p.Unit); err == nil {
			raw, haveUnit = b, true
		}
	}
	if haveUnit {
		vars, _ := parseUnitVars(e.GOOS, string(raw))
		cur = settingsFrom(vars)
		// A retired key is read by nothing, so it is dropped from the unit install
		// writes rather than carried forward; the report says so (muster #676).
		dropped = retiredCarriedNames(vars)
		// The state directory and the table are the layout's, not the unit's:
		// install makes the key and the table where the layout says, and doctor
		// reads them there. A different value in the unit is reset, said aloud
		// (an adopted unit with one was refused above).
		for _, kv := range [][2]string{{"FLEET_CONFIG", p.Config}, {"FLEET_STATE_DIR", p.StateDir}} {
			if got, ok := vars[kv[0]]; ok && got != kv[1] {
				notes = append(notes, fmt.Sprintf("the unit sets %s=%s; install owns it and writes %s", kv[0], got, kv[1]))
			}
		}
	}
	s := svcSettings{Machine: firstNonEmpty(o.Machine, cur.Machine), Addr: firstNonEmpty(o.Addr, cur.Addr, svcDefaultAddr), Tmux: firstNonEmpty(o.Tmux, cur.Tmux), Carried: cur.Carried}
	if s.Machine == "" {
		s.Machine = shortHost(e.Hostname)
	}
	// PATH (muster #483), macOS only: kept as the operator set it, and a unit that
	// has none (a first install, or one an earlier release wrote) gets the default.
	// A systemd unit is left alone: the user manager supplies a service's PATH and a
	// drop-in carries an operator's, and one written into the unit would override both.
	pathKept := false
	if e.GOOS == "darwin" {
		s.Path, pathKept = cur.Path, cur.Path != ""
		if s.Path == "" {
			s.Path = defaultUnitPath(e.Home)
		}
	}
	// An address the unit being replaced already lists opens nothing new; one that
	// only this run's flag names needs --serves-peers (muster #492).
	known := map[string]bool{}
	for _, a := range splitList(cur.Addr) {
		known[a] = true
	}
	if err := checkListenAddr(s.Addr, known, o.ServesPeers); err != nil {
		return err
	}
	if s.Tmux == "" {
		if s.Tmux, err = e.findTmux(); err != nil {
			return err
		}
	} else if !filepath.IsAbs(s.Tmux) || !isExecutableFile(s.Tmux) {
		return fmt.Errorf("--tmux %q is not an absolute path to an executable file", s.Tmux)
	}

	// The session slice (muster #706), Linux only: a limit this command could not
	// write is refused here, before the first write.
	slice := sliceSettingsFrom(s.Carried)
	if e.GOOS == "linux" {
		if err := checkSliceLimits(slice.Quota, slice.Memory); err != nil {
			return err
		}
	}

	// A copy in gui/<uid> that cannot be moved is refused here, with nothing written
	// yet, and not later at the load: by then the installed binary is the new one,
	// and a restart of that copy (its KeepAlive) runs the new build in the desktop
	// context, where every session create is refused (muster #567).
	if !o.NoStart {
		if err := e.guiMoveRefusal(ctx); err != nil {
			return err
		}
	}

	rep := &svcReport{w: e.Out}
	fmt.Fprintf(e.Out, "muster service install (%s, machine %q, %s)\n", e.GOOS, s.Machine, s.Addr)
	for _, n := range notes {
		fmt.Fprintf(e.Out, "  note      %s\n", n)
	}

	wrote = true // the first write: from here a failure may have left something behind
	stateNew, err := ensureDir(p.StateDir)
	if err != nil {
		return fmt.Errorf("state directory: %w", err)
	}
	rep.line("state", stateNew, p.StateDir)

	// This machine's signing key (muster #350), made now so the public half is
	// ready to hand to a peer. Never replaced: running install again must not
	// lock every peer out.
	keyPub, keyNew, err := ensureMachineKey(filepath.Join(p.StateDir, machineKeyFile))
	if err != nil {
		return fmt.Errorf("machine key: %w", err)
	}
	rep.line("key", keyNew, "fingerprint "+peerkey.Fingerprint(keyPub)+" (muster key show prints the public key)")

	cfgDirNew, err := ensureDir(p.ConfigDir)
	if err != nil {
		return fmt.Errorf("config directory: %w", err)
	}
	cfgNew := false
	if _, err := os.Stat(p.Config); errors.Is(err, os.ErrNotExist) {
		cfgNew = true
		if err := privfs.WriteFile(p.Config, []byte("{}\n")); err != nil {
			return fmt.Errorf("writing %s: %w", p.Config, err)
		}
		grants := make([]string, 0, 8)
		for _, g := range supervisorGrants() {
			grants = append(grants, string(g))
		}
		if _, _, err := enrolPrincipal(p.Config, svcPrincipal, strings.Join(grants, ","), p.Token); err != nil {
			return fmt.Errorf("enrolling %s: %w", svcPrincipal, err)
		}
	} else if err != nil {
		return fmt.Errorf("reading %s: %w", p.Config, err)
	}
	detail := p.Config
	if cfgNew {
		detail += " (new: principal " + svcPrincipal + ", token in " + filepath.Base(p.Token) + ")"
	}
	rep.line("config", cfgNew || cfgDirNew, detail)

	var content string
	if e.GOOS == "darwin" {
		// The folder the unit and the login item log into; an account that has
		// run nothing yet may not have it.
		if _, err := ensureDir(filepath.Dir(p.Log)); err != nil {
			return fmt.Errorf("log directory: %w", err)
		}
		content = renderLaunchdPlist(p, s)
	} else {
		content = renderSystemdUnit(p, s)
	}
	unitChanged, err := writeIfChanged(p.Unit, content)
	if err != nil {
		return fmt.Errorf("writing the unit: %w", err)
	}
	rep.line("unit", unitChanged, p.Unit)
	if len(s.Carried) > 0 || len(dropped) > 0 {
		carriedReport(e.Out, s.Carried, dropped)
	}
	if r := routableEntries(s.Addr); len(r) > 0 {
		fmt.Fprintf(e.Out, "  listen    serves peers on %s (the service adds loopback on the same port; health is asked at http://%s/v1/health)\n",
			strings.Join(r, ", "), healthAddr(s.Addr))
	}
	if e.GOOS == "darwin" {
		// A PATH names directories, not a secret: unlike the carried variables, its value is printed.
		if pathKept {
			fmt.Fprintf(e.Out, "  path      kept from the unit: %s\n", s.Path)
		} else {
			fmt.Fprintf(e.Out, "  path      the unit set none; wrote the default: %s\n", s.Path)
		}
	}

	// Before doctor, whose runtime.slice row reads it, and before the service is
	// started, whose first session is placed in it.
	sliceChanged, err := e.writeSessionSlice(p, slice, rep)
	if err != nil {
		return fmt.Errorf("writing the session slice: %w", err)
	}

	// doctor, as the unit will run: its environment and nothing else.
	args := []string{"doctor", "--offline"}
	if e.GOOS == "darwin" {
		// service.domain fails for a copy in gui/<uid> with no session server, and this
		// command is what moves that copy (or has just refused to, above): a row that
		// stops the repair would keep the fault.
		args = append(args, "--skip=service.domain")
	}
	if hasPrincipal(p) {
		args = append(args, "--principal="+svcPrincipal)
	}
	//
	// It is the binary being installed that runs, from where it is: the copy at
	// p.Bin comes after doctor passes, so a refused run leaves the installed binary
	// as it was and the next run sees the same difference to act on (muster #523).
	out, derr := e.Run(ctx, svcEnviron(p, s), e.Exe, args...)
	fmt.Fprintf(e.Out, "\ndoctor, under the unit's environment:\n%s\n", indent(string(out), "  "))
	if derr != nil {
		return fmt.Errorf("doctor reported a failure, so the service was not started and the installed binary was not replaced (the unit and files stay; fix the failing row and run this again)")
	}

	binChanged, err := installBinary(e.Exe, p.Bin)
	if err != nil {
		return fmt.Errorf("installing the binary: %w", err)
	}
	rep.line("binary", binChanged, p.Bin)

	// After doctor, so a unit doctor rejected is not one the next login starts.
	// Written, never loaded here: launchd reads it at the next GUI login.
	if e.GOOS == "darwin" {
		loginChanged, err := writeIfChanged(p.LoginUnit, renderLoginItemPlist(p))
		if err != nil {
			return fmt.Errorf("writing the login item: %w", err)
		}
		rep.line("login", loginChanged, p.LoginUnit)
	}

	if o.NoStart {
		fmt.Fprintf(e.Out, "--no-start: the unit is written and not loaded.\n")
		return nil
	}

	// What is loaded is what the manager read when it last started the unit,
	// so a changed unit or binary means a restart; an unchanged one that is
	// registered but stopped means a start.
	if adopted != nil {
		// The standard unit is written and doctor passed; now the unit it replaces
		// stops and goes, so that the address is free when the standard one loads.
		if err := e.retireAdopted(ctx, p, adopted, rep); err != nil {
			return err
		}
	}
	// A slice that changed needs a reload and no restart: the reload applies it
	// to the slice that is running (muster #706).
	if e.GOOS == "linux" && (unitChanged || sliceChanged || adopted != nil) {
		if out, err := e.run(ctx, "systemctl", "--user", "daemon-reload"); err != nil {
			return e.managerErr("systemctl --user daemon-reload", out, err)
		}
	}

	// Asked where the unit really listens (muster #492): a unit on a network
	// interface answers on its loopback twin, which is always there.
	token := readToken(p)
	probe := healthAddr(s.Addr)
	want := installedBuild(e.binaryVersion(ctx, p.Bin))

	// What was changed on disk is not the only reason to restart (muster #523): a
	// run that was refused at doctor, or any update that stopped before the
	// restart, leaves the installed binary new and the process old, and the next
	// run then sees nothing to change. So the build the running service reports is
	// asked, and compared with the binary that is installed now.
	restart := unitChanged || binChanged
	if !restart && adopted == nil {
		if st := e.state(ctx); st.Loaded && st.Active {
			if hb, err := e.probeBuild(ctx, probe, token); err == nil && buildsDiffer(hb, want) {
				rep.line("build", true, "the service runs "+hb.label()+", the installed binary is "+want+": restarting it")
				restart = true
			}
		}
	}
	if err := e.bringUp(ctx, p, restart, rep); err != nil {
		return err
	}

	h, herr := e.waitHealthy(ctx, probe, token)
	if herr != nil {
		return e.svcHealthError(p, probe, herr)
	}
	fmt.Fprintf(e.Out, "  health    ok         http://%s/v1/health%s\n", probe, buildDetail(h))
	// Healthy is not enough: the answer has to come from the binary that was
	// installed, or the command would report an update that did not take.
	if buildsDiffer(h, want) {
		return fmt.Errorf("the service is healthy but still reports build %s, and the installed binary is %s: it did not restart onto the new binary%s",
			h.label(), want, e.logHint(p))
	}

	if rep.changes == 0 {
		fmt.Fprintf(e.Out, "\nNothing to change: muster is already installed, running and healthy.\n")
	} else {
		fmt.Fprintf(e.Out, "\nDone (%d change(s)).\n", rep.changes)
	}
	e.printNext(p, s)
	return nil
}

// carriedNames lists the names, never the values: a unit can hold a token the
// service reads, and the report goes to a terminal and a log.
func carriedNames(c [][2]string) string {
	names := make([]string, len(c))
	for i, kv := range c {
		names[i] = kv[0]
	}
	return strings.Join(names, ", ")
}

// carriedReport prints what install carried from the unit it read and what it
// dropped (muster #447, #676): the count, one `kept` line per variable naming it
// and, for a FLEET_* key the binary's table knows, its class, and a `dropped`
// line per retired key it left out of the unit it wrote. A value is never
// printed — a unit can hold a credential (FLEET_TOKEN, FLEET_PEERS) and the
// report goes to a terminal and a log (carriedNames, docs/install.md).
func carriedReport(w io.Writer, carried [][2]string, dropped []string) {
	if len(carried) > 0 {
		fmt.Fprintf(w, "  carried   %d variable(s) kept from the unit\n", len(carried))
	}
	for _, kv := range carried {
		fmt.Fprintf(w, "  %-9s %s\n", "kept", carriedLine(kv[0]))
	}
	for _, name := range dropped {
		fmt.Fprintf(w, "  %-9s %s\n", "dropped", retiredCarriedLine(name))
	}
}

// carriedLine renders one kept carried variable: its name and, when the binary's
// key table carries it, its class — `kept FLEET_X (<class>)` (muster #676).
// LANG and LC_* are not FLEET_* keys and have no class: they print as a bare
// name, as they always have. An escape hatch and an unknown FLEET_* name say in
// words what they are, and no line holds a value.
func carriedLine(name string) string {
	if !strings.HasPrefix(name, "FLEET_") {
		return name
	}
	k, ok := envKeyByName[name]
	if !ok {
		return name + " (unknown) — this binary does not read it; check the spelling"
	}
	line := name + " (" + k.Class.label() + ")"
	if k.Class == envEscape {
		line += " — " + escapeHatchWarning(k)
	}
	return line
}

// escapeHatchWarning is why install keeps a temporary escape hatch: the issue it
// works around and, once the fix has landed, the release that fixed it (muster
// #676). It is the wording `muster doctor`'s env.overrides row uses, without the
// value.
func escapeHatchWarning(k envKey) string {
	switch {
	case k.Issue == 0:
		return "a temporary workaround; remove it when it is no longer needed"
	case k.Fixed != "":
		return fmt.Sprintf("no longer needed since %s, remove it (#%d)", k.Fixed, k.Issue)
	default:
		return fmt.Sprintf("a temporary escape hatch; the problem it works around is tracked in #%d", k.Issue)
	}
}

// retiredCarriedLine renders one retired key install dropped from the unit: it
// names the key, the release that stopped reading it and the issue that retired
// it, and never its value. With the key gone from the unit, the service's own
// start-up warning (muster #677) has nothing left to complain about.
func retiredCarriedLine(name string) string {
	k, ok := envKeyByName[name]
	if !ok {
		return name + " (retired) — removed from the unit; nothing reads it"
	}
	line := name + " (retired) — "
	if k.Since != "" {
		line += "not read since " + k.Since
	} else {
		line += "not read"
	}
	if k.Issue != 0 {
		line += fmt.Sprintf(" (#%d)", k.Issue)
	}
	return line + ", removed from the unit"
}

func (e svcEnv) printNext(p svcPaths, s svcSettings) {
	fmt.Fprintf(e.Out, "\nA client authenticates with the token in %s.\n", p.Token)
	if e.GOOS == "linux" {
		fmt.Fprintf(e.Out, "To keep the service running while nobody is logged in, and start it at boot: loginctl enable-linger\n")
	}
	if e.GOOS == "darwin" {
		fmt.Fprintf(e.Out, "After a reboot, a login item (%s) puts the service back into the Background domain at the next GUI login.\n"+
			"If it is ever not running, `muster service restore` does the same by hand; never `launchctl load` it.\n", filepath.Base(p.LoginUnit))
	}
	fmt.Fprintf(e.Out, "Peers, delivery modules and tmux 3.7+ are not set up here: muster guide setup continues from this point.\n")
}

func (e svcEnv) logHint(p svcPaths) string {
	if e.GOOS == "darwin" {
		return "\n  the service log: " + p.Log
	}
	return "\n  the service log: journalctl --user -u " + svcUnitName
}

func firstNonEmpty(vs ...string) string {
	for _, v := range vs {
		if v != "" {
			return v
		}
	}
	return ""
}

func indent(s, pre string) string {
	s = strings.TrimRight(s, "\n")
	if s == "" {
		return pre + "(no output)"
	}
	return pre + strings.ReplaceAll(s, "\n", "\n"+pre)
}

// hasPrincipal reports whether the table names the supervisor and its token
// file is readable, i.e. whether doctor and the health probe can use it.
func hasPrincipal(p svcPaths) bool {
	c, err := loadConfig(p.Config)
	if err != nil {
		return false
	}
	for _, pr := range c.Principals {
		if pr.Name == svcPrincipal {
			_, err := os.Stat(p.Token)
			return err == nil
		}
	}
	return false
}

func readToken(p svcPaths) string {
	b, err := os.ReadFile(p.Token)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// healthBuild is the build /v1/health reports: the release tag when the service
// was stamped with one, else the commit it was built from.
type healthBuild struct {
	Version  *string
	Revision string
}

// label is the one token that names the build, "" when the answer carried none.
// It is what status and install print, and what the installed binary's
// --version line is compared with (buildsDiffer).
func (b healthBuild) label() string {
	switch {
	case b.Version != nil:
		return *b.Version
	case b.Revision != "":
		return shortRev(b.Revision)
	}
	return ""
}

// probeBuild asks /v1/health once. A 200 is healthy; anything else is an
// error that says what was seen. The build is whatever the answer carried.
func (e svcEnv) probeBuild(ctx context.Context, addr, token string) (healthBuild, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/v1/health", nil)
	if err != nil {
		return healthBuild{}, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := e.HTTP.Do(req)
	if err != nil {
		return healthBuild{}, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		if token == "" && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) {
			return healthBuild{}, fmt.Errorf("the service answers but needs a token, and no %s token file was found", svcPrincipal)
		}
		return healthBuild{}, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var h struct {
		Build struct {
			Version  *string `json:"version"`
			Revision string  `json:"revision"`
		} `json:"build"`
	}
	if json.Unmarshal(body, &h) == nil {
		return healthBuild{Version: h.Build.Version, Revision: h.Build.Revision}, nil
	}
	return healthBuild{}, nil
}

// binaryVersion is what the binary at path prints for --version, "" when it
// cannot be run.
func (e svcEnv) binaryVersion(ctx context.Context, path string) string {
	out, err := e.Run(ctx, nil, path, "--version")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// probeHealth is probeBuild with the build rendered as the detail printed after
// a health row: " (build X)", or "" when the answer named none.
func (e svcEnv) probeHealth(ctx context.Context, addr, token string) (detail string, err error) {
	b, err := e.probeBuild(ctx, addr, token)
	if err != nil {
		return "", err
	}
	return buildDetail(b), nil
}

func buildDetail(b healthBuild) string {
	if l := b.label(); l != "" {
		return " (build " + l + ")"
	}
	return ""
}

// installedBuild reads the build token out of a binary's `--version` line:
// "muster v0.22.1 (abc123, go1.26)" or, unstamped, "muster abc123 (go1.26)". ""
// when the line is not that shape or the build is unknown: a comparison with it
// would be a guess, and a guess here restarts a service or fails a status.
func installedBuild(line string) string {
	f := strings.Fields(line)
	if len(f) < 2 || f[0] != "muster" {
		return ""
	}
	t := strings.TrimSuffix(f[1], "+dirty")
	if t == "unknown" {
		return ""
	}
	return t
}

// buildsDiffer reports whether the build a running service reports is
// demonstrably not the installed binary's (muster #523). Either side naming no
// build is "cannot tell", never "differs": the check exists to catch an old
// build kept alive, and a false alarm there is a restart nobody asked for.
func buildsDiffer(running healthBuild, installed string) bool {
	l := running.label()
	return l != "" && installed != "" && l != installed
}

func shortRev(r string) string {
	if len(r) > 12 {
		return r[:12]
	}
	return r
}

// waitHealthy polls /v1/health until it answers, until the service is known to
// have stopped, or until the wait runs out (muster #731).
//
// The ordinary wait is HealthWait. If that expires while the manager still
// reports the unit running, the service is treated as starting, not unhealthy,
// and the wait is extended by HealthStartWait: a restart re-adopts its sessions
// before it binds, which on a busy machine takes minutes, and rolling that back
// would be wrong. A service that is not running fails at HealthWait, as it
// always did.
//
// The extension only holds while that same process keeps running, so it is
// re-read on every poll, not once. A service that stops after the wait was
// extended fails then and there; one that `Restart=on-failure` brought back as a
// new process (a different main process id) fails too, rather than being waited
// on for the wrong service. When the extended bound runs out with the same
// process still running, the failure says the service is still starting rather
// than that it never became healthy. When the manager names no main process, the
// running check alone decides, as before.
func (e svcEnv) waitHealthy(ctx context.Context, addr, token string) (healthBuild, error) {
	deadline := time.Now().Add(e.HealthWait)
	var last error
	extended := false
	startPID := ""
	for {
		b, err := e.probeBuild(ctx, addr, token)
		if err == nil {
			return b, nil
		}
		last = err
		if ctx.Err() != nil {
			return healthBuild{}, last
		}
		now := time.Now()
		switch {
		case extended:
			live := e.live(ctx)
			if !(live.Loaded && live.Active) {
				return healthBuild{}, last
			}
			if startPID != "" && live.PID != "" && live.PID != startPID {
				return healthBuild{}, last
			}
			if now.After(deadline) {
				return healthBuild{}, &errStillStarting{last: last}
			}
		case now.After(deadline):
			if e.HealthStartWait > 0 {
				if live := e.live(ctx); live.Loaded && live.Active {
					startPID = live.PID
					deadline = now.Add(e.HealthStartWait)
					extended = true
					continue
				}
			}
			return healthBuild{}, last
		}
		time.Sleep(e.HealthPoll)
	}
}

// svcHealthError renders a waitHealthy failure for whoever ran install. A
// service that is alive but not answering becomes "still starting"; anything
// else keeps the did-not-become-healthy wording. The release installer greps for
// the former's phrase (svcStillStartingWords) to word its put-back honestly.
func (e svcEnv) svcHealthError(p svcPaths, probe string, err error) error {
	var still *errStillStarting
	if errors.As(err, &still) {
		return fmt.Errorf("%s at http://%s/v1/health: %v%s", svcStillStartingWords, probe, still.last, e.logHint(p))
	}
	return fmt.Errorf("the service did not become healthy at http://%s/v1/health: %v%s", probe, err, e.logHint(p))
}

// ---- restore -----------------------------------------------------------

// svcRestore puts an installed unit back where it belongs and checks it came up:
// the recovery command, and what the login item runs at every GUI login (muster
// #480). It writes no file but one key (a unit that lost LimitLoadToSessionType, #567),
// so it is safe to run at any time and as often as you like: a unit that is already loaded in the Background domain and running is
// reported and left alone.
func svcRestore(ctx context.Context, e svcEnv) error {
	p, err := svcLayout(e.GOOS, e.Home)
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(p.Unit)
	if err != nil {
		return fmt.Errorf("muster is not installed as a service here (no %s): muster service install", p.Unit)
	}
	s, _ := parseUnit(e.GOOS, string(raw))
	addr := firstNonEmpty(s.Addr, svcDefaultAddr)
	probe := healthAddr(addr)
	rep := &svcReport{w: e.Out}
	fmt.Fprintf(e.Out, "muster service restore (%s, %s)\n", e.GOOS, addr)
	// A unit edited by hand since the manager last read it would otherwise be started
	// as it was (the documented way to add a variable is to edit the unit).
	if e.GOOS == "linux" {
		if out, err := e.run(ctx, "systemctl", "--user", "daemon-reload"); err != nil {
			return e.managerErr("systemctl --user daemon-reload", out, err)
		}
	}
	// A unit that lost its Background limit cannot be bootstrapped into user/<uid>
	// from any shell (muster #567), so the one thing restore writes is that key back.
	// Nothing else in the unit is touched.
	if e.GOOS == "darwin" {
		fixed, changed := withBackgroundLimit(string(raw))
		switch {
		case changed:
			if _, err := writeIfChanged(p.Unit, fixed); err != nil {
				return fmt.Errorf("putting LimitLoadToSessionType back in %s: %w", p.Unit, err)
			}
			rep.line("unit", true, "put LimitLoadToSessionType=Background back in "+p.Unit+": without it launchd refuses the load into "+e.domain())
		case !unitLimitsToBackground(string(raw)):
			return fmt.Errorf("%s names LimitLoadToSessionType in a shape restore does not rewrite: run `muster service install`, which writes the unit afresh", p.Unit)
		}
	}
	if err := e.bringUp(ctx, p, false, rep); err != nil {
		return err
	}
	h, herr := e.waitHealthy(ctx, probe, readToken(p))
	if herr != nil {
		return e.svcHealthError(p, probe, herr)
	}
	fmt.Fprintf(e.Out, "  health    ok         http://%s/v1/health%s\n", probe, buildDetail(h))
	if rep.changes == 0 {
		fmt.Fprintf(e.Out, "\nNothing to change: muster is loaded, running and healthy.\n")
	}
	return nil
}

// ---- status ------------------------------------------------------------

// svcStatusReport is `muster service status --json`.
type svcStatusReport struct {
	Installed bool           `json:"installed"`
	OK        bool           `json:"ok"`
	Rows      []svcStatusRow `json:"rows"`
}

type svcStatusRow struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail,omitempty"`
}

func svcStatus(ctx context.Context, e svcEnv, asJSON bool) error {
	p, err := svcLayout(e.GOOS, e.Home)
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(p.Unit)
	if err != nil {
		if asJSON {
			if err := writeJSON(e.Out, svcStatusReport{Rows: []svcStatusRow{{Name: "unit", Detail: p.Unit}}}); err != nil {
				return err
			}
		} else {
			fmt.Fprintf(e.Out, "unit      missing    %s\nmuster is not installed as a service here: muster service install\n", p.Unit)
		}
		return errors.New("not installed")
	}
	s, bin := parseUnit(e.GOOS, string(raw))
	if bin == "" {
		bin = p.Bin
	}
	report := svcStatusReport{Installed: true, OK: true}
	row := func(what string, good bool, detail string) {
		state := "ok"
		if !good {
			state, report.OK = "NOT OK", false
		}
		report.Rows = append(report.Rows, svcStatusRow{what, good, detail})
		if !asJSON {
			fmt.Fprintf(e.Out, "%-9s %-8s %s\n", what, state, detail)
		}
	}
	row("unit", true, p.Unit)
	if len(s.Carried) > 0 {
		row("env", true, "kept from the unit across installs: "+carriedNames(s.Carried))
	} else {
		row("env", true, "nothing beyond what install writes")
	}
	if e.GOOS == "darwin" {
		// What the unit says, not what a running job was started with: a unit edited
		// after the last restart reads differently here until the service restarts.
		if s.Path != "" {
			row("path", true, s.Path)
		} else {
			row("path", true, "the unit sets none, so launchd's default applies ("+launchdDefaultPath+") and a tool in "+
				filepath.Join(e.Home, ".local", "bin")+" is not found on PATH: muster service install writes one")
		}
	}
	ver := "cannot run it"
	if v := e.binaryVersion(ctx, bin); v != "" {
		ver = v
	}
	_, statErr := os.Stat(bin)
	row("binary", statErr == nil, bin+"  ("+ver+")")
	st := e.state(ctx)
	row("loaded", st.Loaded, e.GOOS)
	row("running", st.Active, "")
	if e.GOOS == "darwin" {
		switch {
		case e.guiCopy(ctx):
			row("domain", false, "loaded in "+e.guiDomain()+", not "+e.domain()+": the next update fails and its sessions run in the desktop context; "+
				"`muster service restore` moves it")
		case st.Loaded:
			row("domain", true, e.domain()+" (Background)")
		}
		if unitLimitsToBackground(string(raw)) {
			row("limit", true, "the unit loads only in the Background session")
		} else {
			row("limit", false, "the unit does not say LimitLoadToSessionType=Background: launchd refuses to load it into "+e.domain()+
				" (I/O error), so it stays in the desktop context, where no session can be created; muster service restore puts the key back")
		}
		if _, err := os.Stat(p.LoginUnit); err != nil {
			row("login", false, "no login item at "+p.LoginUnit+": after a reboot on a Mac with a GUI login nothing loads the service; muster service install writes it")
		} else {
			row("login", true, "restores the service at a GUI login: "+p.LoginUnit)
		}
	}
	switch r := routableEntries(s.Addr); {
	case len(r) > 0:
		row("listen", true, "serves peers on "+strings.Join(r, ", ")+" (and loopback)")
	case s.Addr != "":
		row("listen", true, "loopback only: "+s.Addr)
	}
	probe := healthAddr(s.Addr)
	hb, herr := e.probeBuild(ctx, probe, readToken(p))
	switch {
	case herr != nil:
		row("health", false, "http://"+probe+"/v1/health: "+herr.Error())
	case buildsDiffer(hb, installedBuild(ver)):
		// A service that is up and answering but is not the installed build (muster
		// #523): an update that stopped short of the restart reads as healthy
		// everywhere else, so this row is where it shows.
		row("health", false, "http://"+probe+"/v1/health"+buildDetail(hb)+" is not the installed binary, "+installedBuild(ver)+
			": the service is still running the build it was started with; muster service install restarts it")
	default:
		row("health", true, "http://"+probe+"/v1/health"+buildDetail(hb))
	}
	if asJSON {
		if err := writeJSON(e.Out, report); err != nil {
			return err
		}
	}
	if !report.OK {
		return errors.New("one or more checks did not pass")
	}
	return nil
}

// ---- uninstall ---------------------------------------------------------

func svcUninstall(ctx context.Context, e svcEnv, purge bool) error {
	p, err := svcLayout(e.GOOS, e.Home)
	if err != nil {
		return err
	}
	_, statErr := os.Stat(p.Unit)
	present := statErr == nil
	// Before anything is removed: a copy that cannot be removed safely stops the
	// uninstall with the files still in place, not half of it done.
	moved, err := e.evictGuiCopy(ctx)
	if err != nil {
		return err
	}
	if moved {
		fmt.Fprintf(e.Out, "domain    removed    the copy loaded in %s\n", e.guiDomain())
	}
	if present || e.state(ctx).Loaded {
		e.unload(ctx)
	}
	if e.GOOS == "darwin" {
		// The login item is loaded in gui/<uid> once launchd has run it at a login,
		// and it would put the service back at the next one if it stayed.
		if e.loadedIn(ctx, e.guiDomain(), svcLoginLabel) {
			e.bootout(ctx, e.guiDomain(), svcLoginLabel)
		}
		if err := os.Remove(p.LoginUnit); err == nil {
			fmt.Fprintf(e.Out, "login     removed    %s\n", p.LoginUnit)
		} else if errors.Is(err, os.ErrNotExist) {
			fmt.Fprintf(e.Out, "login     absent     %s\n", p.LoginUnit)
		} else {
			return err
		}
	}
	if present {
		if err := os.Remove(p.Unit); err != nil {
			return err
		}
		if e.GOOS == "linux" {
			_, _ = e.run(ctx, "systemctl", "--user", "daemon-reload")
		}
		fmt.Fprintf(e.Out, "unit      removed    %s\n", p.Unit)
	} else {
		fmt.Fprintf(e.Out, "unit      absent     %s\n", p.Unit)
	}
	if err := e.removeSessionSlice(ctx, p); err != nil {
		return err
	}
	paths := []string{p.ConfigDir, p.StateDir, p.Bin}
	kept := fmt.Sprintf("%s (configuration and tokens), %s (state), %s", p.ConfigDir, p.StateDir, p.Bin)
	if p.Log != "" {
		paths = append(paths, p.Log)
		kept += ", " + p.Log + " (the service log)"
	}
	if !purge {
		fmt.Fprintf(e.Out, "kept      %s\n          --purge deletes them\n", kept)
		return nil
	}
	for _, path := range paths {
		if err := os.RemoveAll(path); err != nil {
			return err
		}
		fmt.Fprintf(e.Out, "purged    %s\n", path)
	}
	return nil
}
