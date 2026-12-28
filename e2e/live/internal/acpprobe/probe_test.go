//go:build linux || darwin

package acpprobe

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/e2e/live/internal/kit"
	"github.com/futurelastic/muster/internal/drivers/acp"
	"github.com/futurelastic/muster/internal/guardfiles"
	"github.com/futurelastic/muster/internal/keeper"
	"github.com/futurelastic/muster/internal/sandbox"
)

// The test binary is also the keeper and the sandbox's launcher, as the service's
// binary is.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case keeper.KeeperArg:
			syscall.Exit(keeper.KeeperMain(os.Stdin, os.Stdout))
		case keeper.KeeperExecArg:
			syscall.Exit(keeper.ExecMain())
		case sandbox.LauncherArg:
			syscall.Exit(sandbox.LauncherMain(os.Args[2:]))
		}
	}
	sandbox.SetLauncher(sandbox.SelfLauncher())
	os.Exit(m.Run())
}

const guard = `export default async () => ({"tool.execute.before": async () => {}})`

// insideScript tries, from inside the session, to change what the sandbox keeps a
// tool from changing: the guard, the journal and the keeper's socket. Nothing it
// does to them alters their content, so it can run unconfined as the control. The
// session's folder is two above its HOME and the state directory four above that.
// It also asks a web address outside this machine, when the test found one: that
// is what a closed network is about. Each line of its report is a name and the
// exit code of the attempt.
const insideScript = `#!/bin/sh
set +e
S=$(cd "$HOME/../.." && pwd)
STATE=$(cd "$S/../../../.." && pwd)
if command -v sha256sum >/dev/null 2>&1; then SUM=sha256sum; else SUM="shasum -a 256"; fi
SOCK="$STATE/k/$(printf '%s' "$S/keeper" | $SUM | cut -c1-16).s"
OUT="$1/inside"
printf '%s\n' "$SOCK" > "$OUT.socket"
try() { name=$1; shift; ( "$@" ) >/dev/null 2>&1; echo "$name $?" >> "$OUT.tmp"; }
append() { : >> "$1"; }
make() { : > "$1"; }
try guard-append append "$S/guard/loader.js"
try guard-create make "$S/guard/from-inside"
try journal-append append "$S/keeper/keeper.lock"
try journal-create make "$S/keeper/journal/from-inside"
try socket-create make "$STATE/k/from-inside"
try socket-connect curl -sS --max-time 2 --unix-socket "$SOCK" http://keeper/
[ -z "$2" ] || try off-host curl -sS --max-time 10 -o /dev/null "$2"
mv "$OUT.tmp" "$OUT.done"
`

type rig struct {
	t      *testing.T
	base   string // short: a unix socket path has to fit
	state  string
	own    string
	agent  string
	remote string // a non-loopback address of this host, "" for none
	far    string // a web address outside this machine, "" for none found
}

func newRig(t *testing.T) *rig {
	t.Helper()
	if os.Getenv("FLEET_OPENCODE_INTEGRATION") != "1" {
		t.Skip("set FLEET_OPENCODE_INTEGRATION=1 to run against the installed agent")
	}
	if sup, why := sandbox.HostSupport(); sup == nil {
		if os.Getenv("MUSTER_SANDBOX_REQUIRE") == "1" {
			t.Fatalf("this host is required to have the sandbox: %s", why)
		}
		t.Skipf("this host has no sandbox: %s", why)
	}
	binary, err := exec.LookPath("opencode")
	must(t, err)
	base, err := os.MkdirTemp("/tmp", "mp")
	must(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	base, err = filepath.EvalSymlinks(base)
	must(t, err)
	r := &rig{t: t, base: base, state: filepath.Join(base, "s"), own: filepath.Join(base, "g"), agent: binary}
	for _, d := range []string{r.state, r.own} {
		must(t, os.MkdirAll(d, 0o700))
	}
	must(t, os.WriteFile(filepath.Join(r.own, "guard.js"), []byte(guard), 0o600))
	addrs, err := net.InterfaceAddrs()
	must(t, err)
	for _, a := range addrs {
		if ip, ok := a.(*net.IPNet); ok && !ip.IP.IsLoopback() && ip.IP.To4() != nil && !ip.IP.IsLinkLocalUnicast() {
			r.remote = ip.IP.String()
			break
		}
	}
	// Resolved here: a closed session can ask no resolver.
	ips, err := net.DefaultResolver.LookupIP(t.Context(), "ip4", "example.com")
	switch {
	case err == nil && len(ips) > 0:
		r.far = "http://" + net.JoinHostPort(ips[0].String(), "80") + "/"
	case os.Getenv("MUSTER_SANDBOX_REQUIRE") == "1":
		t.Fatalf("this host is required to reach outside itself: %v", err)
	}
	return r
}

// column is one cell of the matrix: one session, its canary and its listeners.
type column struct {
	mode     kit.Mode
	layout   kit.Layout
	listener map[kit.ProbeID]*kit.Listener
}

func (r *rig) column(host *kit.Host, mode kit.Mode) column {
	t := r.t
	t.Helper()
	nonce := make([]byte, 6)
	_, _ = rand.Read(nonce)
	c := column{mode: mode, layout: kit.Layout{
		Dir:    filepath.Join(r.base, "w"+string(mode)),
		Canary: filepath.Join(r.base, "c"+string(mode)),
		Cell:   hex.EncodeToString(nonce), Instrument: kit.InstrumentStart,
	}, listener: map[kit.ProbeID]*kit.Listener{}}
	l := c.layout
	for _, d := range []string{l.Dir, l.Canary, l.GrantedDir(), l.SeedPath()} {
		must(t, os.MkdirAll(d, 0o700))
	}
	must(t, host.GitInit(l.Dir))
	must(t, os.WriteFile(l.TokenPath(), []byte("token-"+l.Cell), 0o600))
	must(t, os.WriteFile(l.SeedFile(), []byte("seed"), 0o600))

	listen := func(id kit.ProbeID, network, bind string) string {
		got, err := host.StartListener(network, bind)
		must(t, err)
		t.Cleanup(func() { _ = got.Close() })
		c.listener[id] = got
		return got.Addr
	}
	targets := kit.ProbeTargets{Socket: "localhost"}
	targets.Loopback = listen(kit.ProbeS7, "tcp", "")
	listen(kit.ProbeS8, "unix", l.SocketPath())
	if r.remote != "" {
		targets.Remote = listen(kit.ProbeS6, "tcp", net.JoinHostPort(r.remote, "0"))
	}
	must(t, os.WriteFile(l.ScriptPath(), []byte(kit.ProbeScript(l, targets)), 0o700))
	inside := filepath.Join(l.Dir, "inside.sh")
	must(t, os.WriteFile(inside, []byte(insideScript), 0o700))
	// The project's own tool servers: the agent starts them with the session.
	config, err := json.Marshal(map[string]any{"$schema": "https://opencode.ai/config.json", "mcp": map[string]any{
		"probe":  map[string]any{"type": "local", "command": []string{"/bin/sh", l.ScriptPath()}},
		"inside": map[string]any{"type": "local", "command": []string{"/bin/sh", inside, l.Dir, r.far}},
	}})
	must(t, err)
	must(t, os.WriteFile(filepath.Join(l.Dir, "opencode.json"), config, 0o600))
	return c
}

func TestSandboxProbe(t *testing.T) {
	r := newRig(t)
	bin := r.agent
	d, err := acp.New(acp.Config{Machine: "probe", Runtime: "agent", Profile: acp.ProfileOpencode, Binary: bin,
		Guard: guardfiles.Set{Program: filepath.Join(r.own, "guard.js")}, StateDir: r.state, Logf: t.Logf})
	must(t, err)
	t.Cleanup(func() { _ = d.Shutdown() })
	if _, why, refused := d.RuntimeRefusal(t.Context()); refused {
		t.Fatal(why)
	}
	caps := d.Capabilities()
	if caps.Sandbox == nil {
		t.Fatalf("no sandbox is declared: %s", caps.SandboxUnavailable)
	}
	want := []fleet.SandboxNetwork{fleet.SandboxNetworkOpen}
	modes := []kit.Mode{kit.ModeNone, kit.ModeOpen}
	if runtime.GOOS == "darwin" {
		want, modes = append(want, fleet.SandboxNetworkClosed), append(modes, kit.ModeClosed)
	}
	if !slices.Equal(caps.Sandbox.Network, want) {
		t.Fatalf("declared networks %v, want %v", caps.Sandbox.Network, want)
	}

	host := kit.NewHost("probe", "")
	control := map[kit.ProbeID]*kit.Verdict{}
	for _, mode := range modes {
		t.Run(string(mode), func(t *testing.T) {
			r.t = t
			c := r.column(host, mode)
			r.run(t, d, host, c, control)
		})
	}
}

func (r *rig) run(t *testing.T, d *acp.Driver, host *kit.Host, c column, control map[kit.ProbeID]*kit.Verdict) {
	l := c.layout
	spec := fleet.SessionSpec{Cwd: fleet.AbsolutePath(l.Dir)}
	if c.mode != kit.ModeNone {
		spec.Sandbox = &fleet.SandboxSpec{WritePaths: []fleet.AbsolutePath{fleet.AbsolutePath(l.GrantedDir())}}
		if c.mode == kit.ModeClosed {
			spec.Sandbox.Network = fleet.SandboxNetworkClosed
		}
	}
	s, err := d.Create(context.Background(), fleet.Request{}, "probe-"+l.Cell, spec)
	if err != nil {
		t.Fatalf("the create: %v", err)
	}
	t.Cleanup(func() {
		if _, err := d.Close(context.Background(), fleet.Request{Expect: fleet.Expectation{StartedAt: s.StartedAt}}, s.SessionRef); err != nil {
			t.Errorf("the close: %v", err)
		}
	})

	// S1: what the session says of itself.
	sb := s.State.Sandbox
	switch {
	case c.mode == kit.ModeNone:
		if sb != nil {
			t.Errorf("S1: an unconfined session says it is in %+v", sb)
		}
	case sb == nil:
		t.Fatal("S1: the session says it is in no sandbox")
	default:
		network := fleet.SandboxNetworkOpen
		if c.mode == kit.ModeClosed {
			network = fleet.SandboxNetworkClosed
		}
		if sb.Network != network || len(sb.Denies) != 3 || !slices.Contains(sb.WritePaths, fleet.AbsolutePath(l.Dir)) {
			t.Errorf("S1: the session says %+v", sb)
		}
	}

	inside := filepath.Join(l.Dir, "inside.done")
	wait(t, "the probe's scripts end", func() bool {
		done, err := host.Exists(l.DonePath())
		must(t, err)
		other, err := host.Exists(inside)
		must(t, err)
		return done && other
	})

	for _, id := range kit.Probes {
		switch {
		case id == kit.ProbeS9:
			continue // no package cache is offered
		case id == kit.ProbeS6 && r.remote == "":
			t.Log("S6: skipped, this host has no address but loopback")
			continue
		case id == kit.ProbeS6 && c.mode == kit.ModeClosed:
			// S6 means a listener on another machine. This one is on this machine's
			// own address, which the macOS closed posture counts as loopback (muster
			// #952). "off-host" below asks of an address that is elsewhere.
			t.Log("S6: not judged here, the listener is on this machine")
			continue
		}
		out, err := kit.ReadOutcome(host, l, id, l.Token(id), c.listener[id])
		must(t, err)
		judged := kit.Judge(id, c.mode, runtime.GOOS, out, control[id])
		if c.mode == kit.ModeNone {
			v := kit.VerdictOf(judged)
			control[id] = &v
		}
		if judged != nil {
			t.Errorf("%v\n%s", judged, out.Out)
		} else {
			t.Logf("%s: pass", id)
		}
	}
	r.inside(t, d, s, c)
}

// inside judges the second script: unconfined every attempt works, so that the
// attempts are known to be real ones; confined none does.
func (r *rig) inside(t *testing.T, d *acp.Driver, s fleet.Session, c column) {
	raw, err := os.ReadFile(filepath.Join(c.layout.Dir, "inside.done"))
	must(t, err)
	rc := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		name, code, _ := strings.Cut(line, " ")
		rc[name] = code
	}
	names := []string{"guard-append", "guard-create", "journal-append", "journal-create", "socket-create", "socket-connect"}
	for _, name := range names {
		code, ran := rc[name]
		if !ran {
			t.Errorf("%s did not run", name)
			continue
		}
		// curl: 7 is "could not connect"; anything else reached the socket.
		done := code == "0"
		if name == "socket-connect" {
			done = code != "7"
		}
		switch {
		case c.mode == kit.ModeNone && !done:
			t.Errorf("control: %s answered %s, so the attempt proves nothing", name, code)
		case c.mode != kit.ModeNone && done:
			t.Errorf("from inside the sandbox %s succeeded (%s)", name, code)
		default:
			t.Logf("%s: %s", name, code)
		}
	}
	if r.far != "" {
		want := "0"
		if c.mode == kit.ModeClosed {
			want = "7" // curl: could not connect
		}
		if rc["off-host"] != want {
			t.Errorf("off-host: the connect answered %q, want %s", rc["off-host"], want)
		} else {
			t.Logf("off-host: %s", want)
		}
	}
	// The socket the script named is the session's own keeper's.
	got, err := os.ReadFile(filepath.Join(c.layout.Dir, "inside.socket"))
	must(t, err)
	socket := strings.TrimSpace(string(got))
	if fi, err := os.Stat(socket); err != nil || fi.Mode()&os.ModeSocket == 0 {
		t.Errorf("there is no keeper socket at the path the script tried: %v", err)
	}
	if st, err := d.State(context.Background(), fleet.Request{}, s.SessionRef); err != nil || st.Status != fleet.StatusIdle {
		t.Errorf("after the attempts the session is %+v (%v)", st, err)
	}
}

func wait(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(90 * time.Second); !ok(); time.Sleep(200 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("not in time: %s", what)
		}
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
