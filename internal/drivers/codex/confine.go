package codex

import (
	"os"
	"path/filepath"
	"unicode/utf8"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/sandbox"
)

// The sandbox of a session (ADR 901 § 8). A session's tools can read the sign-in of
// their own seat; what keeps them out of every other one, out of the register and out
// of the guard is this, so no session of this runtime starts without it.
//
// Codex's own sandbox is off: it does not run inside this one (measured).

// lookAtHost measures what this host can enforce for the runtime, or why it can do
// nothing, and keeps the answer. The network can only be open: the model is outside the
// machine.
func (d *Driver) lookAtHost() (*fleet.SandboxSupport, string) {
	sup, why := d.host()
	if sup != nil {
		if problem := d.problem(); problem != "" {
			sup, why = nil, problem
		}
	}
	if sup != nil {
		mine := *sup
		mine.Network = []fleet.SandboxNetwork{fleet.SandboxNetworkOpen}
		mine.PackageCache, mine.PackageManagers = []fleet.PackageCacheMode{}, []fleet.PackageManager{}
		sup, why = &mine, ""
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.sandbox, d.sandboxWhy, d.sandboxAt = sup, why, d.now()
	return sup, why
}

// checkSandboxRequest refuses a create that has no sandbox or asks for one this
// runtime does not have. It measures nothing about the host.
func (d *Driver) checkSandboxRequest(sb *fleet.SandboxSpec) error {
	if sb == nil {
		return d.refuse(fleet.ErrorUnsupported, "a session of the codex runtime runs only inside this service's sandbox, "+
			"and this create has none; send `sandbox` (an empty object is enough)")
	}
	if err := sb.Validate(); err != nil {
		return d.refuse(fleet.ErrorInvalid, "%s", err.Error())
	}
	if sb.EffectiveNetwork() != fleet.SandboxNetworkOpen {
		return d.refuse(fleet.ErrorUnsupported, "sandbox.network %q: the codex runtime declares `open` only, because its model is outside this machine", sb.Network)
	}
	if sb.PackageCache != nil {
		return d.refuse(fleet.ErrorUnsupported, "sandbox.packageCache is not offered by the codex runtime")
	}
	return nil
}

// checkSandbox refuses a create that has no sandbox, asks for one this runtime does
// not have, or is on a host that cannot enforce one. It says so before anything of
// the session exists.
func (d *Driver) checkSandbox(sb *fleet.SandboxSpec) (*fleet.SandboxSupport, error) {
	if err := d.checkSandboxRequest(sb); err != nil {
		return nil, err
	}
	return d.mustConfine()
}

// mustConfine is what this host can enforce, or a refusal.
func (d *Driver) mustConfine() (*fleet.SandboxSupport, error) {
	sup, why := d.lookAtHost()
	if sup == nil {
		return nil, d.refuse(fleet.ErrorUnsupported, "this machine cannot enforce the sandbox every session of the codex runtime needs: %s", why)
	}
	return sup, nil
}

// grants are the folders a create names, resolved and judged. The seat and the guard's
// copy are added when they exist.
type grants struct {
	cwd         string
	read, write []string
	// asked are the folders the create itself named, never nil: a start judges them again.
	askedRead, askedWrite []string
}

// folder is one path a session was given, resolved, and as it was named.
type folder struct{ field, named, path string }

// asked are the folders a session names: its working folder, and what it may read and
// write besides.
type asked struct {
	cwd         folder
	read, write []folder
}

// checkGrants resolves the working folder and the paths a create names, and judges them.
func (d *Driver) checkGrants(spec fleet.SessionSpec, sup *fleet.SandboxSupport) (grants, error) {
	var a asked
	resolve := func(field string, p fleet.AbsolutePath) (folder, error) {
		if !filepath.IsAbs(string(p)) {
			return folder{}, d.refuse(fleet.ErrorInvalid, "%s: %q is not an absolute path", field, string(p))
		}
		return folder{field, string(p), sandbox.ResolvePath(string(p))}, nil
	}
	var err error
	if a.cwd, err = resolve("cwd", spec.Cwd); err != nil {
		return grants{}, err
	}
	for _, p := range spec.Sandbox.WritePaths {
		f, err := resolve("sandbox.writePaths", p)
		if err != nil {
			return grants{}, err
		}
		a.write = append(a.write, f)
	}
	for _, p := range spec.Sandbox.ReadPaths {
		f, err := resolve("sandbox.readPaths", p)
		if err != nil {
			return grants{}, err
		}
		a.read = append(a.read, f)
	}
	return d.judgeGrants(a, sup)
}

// savedGrants judges the folders a session was created with once more, before its server
// is started again. Each must still be the folder it was then: the session could write
// in them, and by putting a link in the place of one, or of a folder above it, would
// choose its own grants, wherever the link leads.
func (d *Driver) savedGrants(start *startRecord, sup *fleet.SandboxSupport) (grants, error) {
	a := asked{cwd: folder{"cwd", start.Cwd, start.Cwd}}
	for _, p := range start.Write {
		a.write = append(a.write, folder{"sandbox.writePaths", p, p})
	}
	for _, p := range start.Read {
		a.read = append(a.read, folder{"sandbox.readPaths", p, p})
	}
	for _, f := range append(append([]folder{a.cwd}, a.write...), a.read...) {
		if sandbox.ResolvePath(f.path) != f.path {
			return grants{}, d.refuse(fleet.ErrorInvalid, "%s: %q leads somewhere else than when the session was created", f.field, f.path)
		}
	}
	return d.judgeGrants(a, sup)
}

// judgeGrants refuses a folder that would open what the sandbox is there to close: a
// home, a seat, the register, a journal, the guard, the server's package, and the
// service's own configuration and binary. The folders are resolved.
func (d *Driver) judgeGrants(a asked, sup *fleet.SandboxSupport) (grants, error) {
	g := grants{cwd: a.cwd.path, askedRead: []string{}, askedWrite: []string{}}
	home, _ := os.UserHomeDir()
	if home != "" {
		home = sandbox.ResolvePath(home)
	}
	named := []string{}
	for _, f := range append(append([]folder{a.cwd}, a.write...), a.read...) {
		if err := sandbox.RequireExist(f.field, []string{f.path}); err != nil {
			return g, d.refuse(fleet.ErrorInvalid, "%s", err.Error())
		}
		if home != "" && sandbox.CoversHome(f.path, home) {
			return g, d.refuse(fleet.ErrorInvalid, "%s: %q is, or contains, the service user's home directory; name the folder the session needs", f.field, f.named)
		}
		named = append(named, f.path)
	}
	if fi, err := os.Stat(g.cwd); err != nil || !fi.IsDir() {
		return g, d.refuse(fleet.ErrorInvalid, "cwd %q is not a directory", a.cwd.named)
	}
	if !utf8.ValidString(g.cwd) {
		// It could not be written into the settings, which name it as untrusted.
		return g, d.refuse(fleet.ErrorInvalid, "cwd %q is not UTF-8", g.cwd)
	}
	g.write = []string{g.cwd}
	for _, f := range a.write {
		g.write, g.askedWrite = append(g.write, f.path), append(g.askedWrite, f.path)
	}
	g.read = append(sandbox.SystemReadRootsFor(sup.Mechanism), sandbox.ResolvePath(d.pkg))
	for _, f := range a.read {
		g.read, g.askedRead = append(g.read, f.path), append(g.askedRead, f.path)
	}
	// What the session names, and not the system folders every session reads: the
	// binary may be installed in one.
	for _, file := range d.service {
		if sandbox.CoversAny(named, sandbox.PathsThrough(file)) {
			return g, d.refuse(fleet.ErrorInvalid, "the session could reach this service's own configuration or binary: name a folder that does not contain them")
		}
	}
	g.read = sandbox.PruneMissing(g.read)

	for _, p := range append(append([]string{}, g.write...), g.read...) {
		if overlaps(p, d.stateDir) {
			return g, d.refuse(fleet.ErrorInvalid, "%q contains, or lies in, this service's state directory, which holds the sign-ins of the codex runtime: "+
				"a session may reach none but its own", p)
		}
	}
	if sandbox.CoversAny(g.write, d.guard.Through()) {
		return g, d.refuse(fleet.ErrorInvalid, "the session could write its own guard: keep the guard's files outside the working folder and outside `sandbox.writePaths`")
	}
	if sandbox.CoversAny(g.write, sandbox.PathsThrough(d.pkg)) || sandbox.CoversAny([]string{sandbox.ResolvePath(d.pkg)}, g.write) {
		return g, d.refuse(fleet.ErrorInvalid, "the session could write the codex server package: keep it outside the working folder and outside `sandbox.writePaths`")
	}
	return g, nil
}

// overlaps reports whether one of the two contains the other.
func overlaps(a, b string) bool {
	return sandbox.CoversAny([]string{a}, []string{b}) || sandbox.CoversAny([]string{b}, []string{a})
}

// preferences is the application whose macOS preferences the server reads: an
// administrator's settings for Codex. It does not start a thread without them.
const preferences = "com.openai.codex"

// plan is the sandbox of a session on the seat at seatDir, with its guard's copy in
// guardDir. tokenFile is the session's own credential, "" for none: the one file of the
// state directory besides, and it can only be read. The session's own folder, which holds
// the journal, is not in it. label is the session's on macOS, and "" elsewhere.
func (g grants) plan(mechanism, seatDir, guardDir, tokenFile, label string) *sandbox.Plan {
	write := sandbox.Dedupe(append([]string{sandbox.ResolvePath(seatDir)}, g.write...))
	read := append([]string{sandbox.ResolvePath(guardDir)}, g.read...)
	if tokenFile != "" {
		read = append(read, sandbox.ResolvePath(tokenFile))
	}
	plan := &sandbox.Plan{Mechanism: mechanism, Network: fleet.SandboxNetworkOpen,
		Read: sandbox.Dedupe(append(read, write...)), Write: write}
	if label != "" {
		plan.Session = &sandbox.SessionRules{Label: label, PreferenceDomain: preferences}
	}
	return plan
}
