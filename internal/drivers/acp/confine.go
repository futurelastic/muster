package acp

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/privfs"
	"github.com/futurelastic/muster/internal/sandbox"
)

// The service's sandbox around a session (ADR 805 § 7, muster #896): around the
// keeper's child, so the agent and everything it starts. A create asks for it with
// `sandbox`; without one a session is not confined.
//
// The grants are what the profile's agent was measured to need, and nothing of the
// service's: it writes its working folder, the folders the create names, its own
// home and the folder of the guard's receipt. It reads the system, the agent's
// install, its copy of the guard and its own credential. The rest of the state
// directory, which holds every journal, guard, home and keeper socket, is in no
// grant, and a create that would put it in one is refused.

// noClosedOnLinux is why a session of this runtime cannot close the network on
// Linux. Measured (opencode 1.19.6): its ACP mode starts a server on loopback and
// calls it itself, and the Linux closed posture refuses every connection, loopback
// included, because the kernel's rules are by port and cannot name the address.
const noClosedOnLinux = "on Linux this runtime declares `open` only: its agent calls its own server over loopback, " +
	"which a closed network there refuses"

// notUnderSandbox starts the reason of a runtime whose agent did not start under
// the sandbox on a host that has one.
const notUnderSandbox = "the agent did not start under the sandbox on this host: "

// confinedMeasureBound bounds one look at whether the agent starts under the
// sandbox, on top of the bound of the version report itself.
const confinedMeasureBound = 5 * time.Second

// hostSandbox is what the host can enforce around this runtime, or why nothing.
// The network postures are the ones the agent works under; no package cache is
// offered.
func hostSandbox(host func() (*fleet.SandboxSupport, string), p profile) (*fleet.SandboxSupport, string) {
	sup, why := host()
	if sup == nil {
		return nil, why
	}
	mine := *sup
	if mine.Mechanism == sandbox.MechanismLinux && !p.harness {
		// DeepSeek Harness opens no listener of its own (muster #819), so a
		// closed network is offered there too.
		mine.Network = []fleet.SandboxNetwork{fleet.SandboxNetworkOpen}
	}
	mine.PackageCache, mine.PackageManagers = []fleet.PackageCacheMode{}, []fleet.PackageManager{}
	return &mine, ""
}

// sandboxSupport is the capability: the host's support, once the agent was seen to
// start under it (muster #456), or nil and why. The first look is taken in line,
// and an agent that started stands while its binary is unchanged. A refusal is
// looked at again after a while: in the background for a reader of capabilities,
// and in line for one that is about to act on it (strict).
func (d *Driver) sandboxSupport(ctx context.Context, strict bool) (*fleet.SandboxSupport, string) {
	if d.support == nil {
		return nil, d.supportWhy
	}
	fault, known, stale := d.confined.peek(d.binary, d.now())
	switch {
	case !known || (strict && stale):
		fault = d.measureConfined(ctx)
	case stale:
		d.measureSoon()
	}
	if fault != nil {
		return nil, notUnderSandbox + fault.Problem
	}
	return d.support, ""
}

// measureConfined asks the binary for its version inside the sandbox, under the
// narrowest network the runtime declares.
func (d *Driver) measureConfined(ctx context.Context) *Fault {
	ctx, cancel := context.WithTimeout(ctx, d.limits.version+confinedMeasureBound)
	defer cancel()
	return d.confined.check(ctx, d.profile, d.binary, d.path, d.stateDir, d.limits.version, d.now(), d.confineReport)
}

// measureSoon takes the look again without making its caller wait. One runs at a
// time, and none once the service is stopping.
func (d *Driver) measureSoon() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed || d.measuring {
		return
	}
	d.measuring = true
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		d.measureConfined(d.ctx)
		d.mu.Lock()
		d.measuring = false
		d.mu.Unlock()
	}()
}

// confineReport puts a version report, run with its home at home, in the sandbox.
func (d *Driver) confineReport(home string, argv []string) ([]string, error) {
	network := fleet.SandboxNetworkOpen
	if slices.Contains(d.support.Network, fleet.SandboxNetworkClosed) {
		network = fleet.SandboxNetworkClosed
	}
	write := []string{sandbox.ResolvePath(home)}
	read := append(d.runtimeReads(), write...)
	plan := &sandbox.Plan{Mechanism: d.support.Mechanism, Network: network,
		Read: sandbox.Dedupe(sandbox.PruneMissing(read)), Write: write}
	return plan.WrapInline(argv)
}

// runtimeReads is what every process of this runtime reads: the system, the
// agent's install and the folders this machine puts on its PATH.
func (d *Driver) runtimeReads() []string {
	home := userHome()
	read := sandbox.SystemReadRootsFor(d.support.Mechanism)
	read = append(read, sandbox.InstallRoots(d.binary, home)...)
	for _, p := range d.path {
		r := sandbox.ResolvePath(p)
		// A folder that would open a home or the state directory is not granted: a
		// program there is then not found, which is not a wider sandbox.
		if filepath.IsAbs(r) && (home == "" || !sandbox.CoversHome(r, home)) && !overlaps(r, d.stateDir) {
			read = append(read, r)
		}
	}
	return read
}

func userHome() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return sandbox.ResolvePath(home)
}

// overlaps reports whether one of the two contains the other.
func overlaps(a, b string) bool {
	return sandbox.CoversAny([]string{a}, []string{b}) || sandbox.CoversAny([]string{b}, []string{a})
}

// confinement is the sandbox a session asked for, with its folders resolved and
// judged.
type confinement struct {
	support     *fleet.SandboxSupport
	network     fleet.SandboxNetwork
	cwd         string
	read, write []string // the create's own, never nil
}

// sandboxAsked is the sandbox a session was created with, as its record keeps it
// for starting its agent again.
type sandboxAsked struct {
	Network fleet.SandboxNetwork `json:"network"`
	Read    []string             `json:"read"`
	Write   []string             `json:"write"`
}

func (c *confinement) asked() *sandboxAsked {
	if c == nil {
		return nil
	}
	return &sandboxAsked{Network: c.network, Read: c.read, Write: c.write}
}

// checkSandboxShape refuses, before anything is looked at, a request this runtime
// can never serve.
func (d *Driver) checkSandboxShape(spec fleet.SessionSpec) error {
	sb := spec.Sandbox
	if sb == nil {
		return nil
	}
	if err := sb.Validate(); err != nil {
		return d.refuse(fleet.ErrorInvalid, "%s", err.Error())
	}
	if sb.PackageCache != nil {
		return d.refuse(fleet.ErrorUnsupported, "sandbox.packageCache is not offered by the %s runtime", d.runtime)
	}
	if d.goos == "darwin" {
		// The driver sets them for the toolchain behind `git` (muster #484, #505).
		for _, name := range []string{sandbox.DeveloperDirEnv, sandbox.XcrunDBEnv} {
			if _, set := spec.Env[name]; set {
				return d.refuse(fleet.ErrorInvalid, "env: %s is set by the service for a sandboxed session of the %s runtime", name, d.runtime)
			}
		}
	}
	return nil
}

// checkSandbox is the sandbox of a create whose working folder is cwd, resolved,
// or why it is refused. Nothing of the session exists yet.
func (d *Driver) checkSandbox(ctx context.Context, spec fleet.SessionSpec, cwd string) (*confinement, error) {
	if spec.Sandbox == nil {
		return nil, nil
	}
	sup, why := d.sandboxSupport(ctx, true)
	if sup == nil {
		return nil, d.refuse(fleet.ErrorUnsupported, "sandbox: this machine cannot put one around a session of the %s runtime: %s", d.runtime, why)
	}
	c := &confinement{support: sup, network: spec.Sandbox.EffectiveNetwork(), cwd: cwd, read: []string{}, write: []string{}}
	for _, f := range []struct {
		field string
		in    []fleet.AbsolutePath
		out   *[]string
	}{{"sandbox.writePaths", spec.Sandbox.WritePaths, &c.write}, {"sandbox.readPaths", spec.Sandbox.ReadPaths, &c.read}} {
		for _, p := range f.in {
			if !filepath.IsAbs(string(p)) {
				return nil, d.refuse(fleet.ErrorInvalid, "%s: %q is not an absolute path", f.field, string(p))
			}
			*f.out = append(*f.out, sandbox.ResolvePath(string(p)))
		}
	}
	return c, d.judge(c)
}

// savedSandbox is the sandbox a session was created with, judged once more before
// its agent is started again. Each folder must still be the one it was then: the
// session could write in them, and by putting a link in the place of one, or of a
// folder above it, would choose its own grants.
func (d *Driver) savedSandbox(ctx context.Context, start *startRecord) (*confinement, error) {
	if start.Sandbox == nil {
		return nil, nil
	}
	sup, why := d.sandboxSupport(ctx, true)
	if sup == nil {
		return nil, d.refuse(fleet.ErrorUnsupported, "the session runs only inside the sandbox, which this machine cannot put around it: %s", why)
	}
	c := &confinement{support: sup, network: start.Sandbox.Network, cwd: start.Cwd,
		read: append([]string{}, start.Sandbox.Read...), write: append([]string{}, start.Sandbox.Write...)}
	for _, p := range c.folders() {
		if sandbox.ResolvePath(p.path) != p.path {
			return nil, d.refuse(fleet.ErrorInvalid, "%s: %q leads somewhere else than when the session was created", p.field, p.path)
		}
	}
	return c, d.judge(c)
}

type folder struct{ field, path string }

// folders are the folders a session names itself.
func (c *confinement) folders() []folder {
	out := []folder{{"cwd", c.cwd}}
	for _, p := range c.write {
		out = append(out, folder{"sandbox.writePaths", p})
	}
	for _, p := range c.read {
		out = append(out, folder{"sandbox.readPaths", p})
	}
	return out
}

// judge refuses a posture this runtime does not have, and a folder that would open
// what the sandbox is there to close: a home, the state directory, the guard, the
// agent's install, and the service's own configuration and binary.
func (d *Driver) judge(c *confinement) error {
	if !slices.Contains(c.support.Network, c.network) {
		if d.profile.harness {
			return d.refuse(fleet.ErrorUnsupported, "sandbox.network %q is not offered around this runtime on this host", c.network)
		}
		return d.refuse(fleet.ErrorUnsupported, "sandbox.network %q: %s", c.network, noClosedOnLinux)
	}
	home := userHome()
	var named []string
	for _, f := range c.folders() {
		if err := sandbox.RequireExist(f.field, []string{f.path}); err != nil {
			return d.refuse(fleet.ErrorInvalid, "%s", err.Error())
		}
		if home != "" && sandbox.CoversHome(f.path, home) {
			return d.refuse(fleet.ErrorInvalid, "%s: %q is, or contains, the service user's home directory; name the folder the session needs", f.field, f.path)
		}
		if overlaps(f.path, d.stateDir) {
			return d.refuse(fleet.ErrorInvalid, "%s: %q contains, or lies in, this service's state directory, which holds every session's guard, journal and home", f.field, f.path)
		}
		named = append(named, f.path)
	}
	for _, file := range d.serviceFiles {
		if sandbox.CoversAny(named, sandbox.PathsThrough(file)) {
			return d.refuse(fleet.ErrorInvalid, "the session could reach this service's own configuration or binary: name a folder that does not contain them")
		}
	}
	write := append([]string{c.cwd}, c.write...)
	if sandbox.CoversAny(write, d.guard.Through()) {
		return d.refuse(fleet.ErrorInvalid, "the session could write its own guard: keep the guard's files outside the working folder and outside `sandbox.writePaths`")
	}
	// Every session of this runtime runs the same agent.
	shared := append(sandbox.InstallRoots(d.binary, home), d.path...)
	if sandbox.CoversAny(write, sandbox.PathsThrough(d.binary)) || sandbox.CoversAny(shared, write) {
		return d.refuse(fleet.ErrorInvalid, "the session could write the agent's install, which other sessions run: keep it outside the working folder and outside `sandbox.writePaths`")
	}
	return nil
}

// plan is the sandbox of a session whose folder is dir. tokenFile is the session's
// own credential, "" for none. env is what the environment gets besides.
func (d *Driver) plan(c *confinement, dir, tokenFile string) (p *sandbox.Plan, env map[string]string) {
	home := filepath.Join(dir, homeName)
	write := []string{c.cwd, sandbox.ResolvePath(home), sandbox.ResolvePath(filepath.Join(dir, receiptName))}
	write = append(write, c.write...)
	read := append(d.runtimeReads(), sandbox.ResolvePath(filepath.Join(dir, guardName)))
	read = append(read, c.read...)
	if tokenFile != "" {
		read = append(read, sandbox.ResolvePath(tokenFile))
	}
	env = map[string]string{}
	if d.goos == "darwin" {
		selected, clt := d.toolchain()
		developer, grant := sandbox.DeveloperAccess(selected, clt, append(slices.Clone(read), write...))
		if developer != "" {
			env[sandbox.DeveloperDirEnv] = developer
		}
		if grant != "" {
			read = append(read, grant)
		}
		for k, v := range sandbox.XcrunCacheEnv(d.goos, home) {
			env[k] = v
		}
	}
	read = sandbox.PruneMissing(append(read, write...))
	return &sandbox.Plan{Mechanism: c.support.Mechanism, Network: c.network,
		Read: sandbox.Dedupe(outside(read, write)), Write: sandbox.Dedupe(outside(write, write))}, env
}

// outside is paths without those that lie inside a folder of write, which grants
// them already. Such a folder is one the session can replace with a link, and the
// Linux mechanism attaches a grant to whatever its path leads to when the agent is
// started: left out, no grant is at a path the session can move.
func outside(paths, write []string) []string {
	var out []string
	for _, p := range paths {
		if !slices.ContainsFunc(write, func(w string) bool { return w != p && sandbox.CoversOrIs(w, p) }) {
			out = append(out, p)
		}
	}
	return out
}

// makeScratch is a throwaway home for a version report, in scratch ("" for the
// system's temporary folder).
func makeScratch(scratch string, p profile) (string, error) {
	home, err := privfs.MkdirTemp(scratch, "muster-acp-version-")
	if err != nil {
		return "", err
	}
	for _, name := range homeFolders {
		if err := privfs.MkdirAll(filepath.Join(home, name)); err != nil {
			_ = privfs.RemoveAll(home)
			return "", err
		}
	}
	if p.harness {
		for _, dir := range []string{dshHome(home), dshAgentsHome(home), filepath.Join(dshHome(home), "profiles")} {
			if err := privfs.MkdirAll(dir); err != nil {
				_ = privfs.RemoveAll(home)
				return "", err
			}
		}
	}
	return home, nil
}
