package codex

import (
	"os"
	"path/filepath"
	"slices"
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

// checkSandbox refuses a create that has no sandbox, asks for one this runtime does
// not have, or is on a host that cannot enforce one. It says so before anything of
// the session exists.
func (d *Driver) checkSandbox(sb *fleet.SandboxSpec) (*fleet.SandboxSupport, error) {
	if sb == nil {
		return nil, d.refuse(fleet.ErrorUnsupported, "a session of the codex runtime runs only inside this service's sandbox, "+
			"and this create has none; send `sandbox` (an empty object is enough)")
	}
	if err := sb.Validate(); err != nil {
		return nil, d.refuse(fleet.ErrorInvalid, "%s", err.Error())
	}
	if sb.EffectiveNetwork() != fleet.SandboxNetworkOpen {
		return nil, d.refuse(fleet.ErrorUnsupported, "sandbox.network %q: the codex runtime declares `open` only, because its model is outside this machine", sb.Network)
	}
	if sb.PackageCache != nil {
		return nil, d.refuse(fleet.ErrorUnsupported, "sandbox.packageCache is not offered by the codex runtime")
	}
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

// checkGrants resolves the working folder and the paths a create names, and refuses
// one that would open what the sandbox is there to close: a home, a seat, the
// register, a journal, the guard, the server's package, and the service's own
// configuration and binary.
func (d *Driver) checkGrants(spec fleet.SessionSpec, sup *fleet.SandboxSupport) (grants, error) {
	g := grants{askedRead: []string{}, askedWrite: []string{}}
	home, _ := os.UserHomeDir()
	if home != "" {
		home = sandbox.ResolvePath(home)
	}
	resolve := func(field string, p fleet.AbsolutePath) (string, error) {
		if !filepath.IsAbs(string(p)) {
			return "", d.refuse(fleet.ErrorInvalid, "%s: %q is not an absolute path", field, string(p))
		}
		r := sandbox.ResolvePath(string(p))
		if err := sandbox.RequireExist(field, []string{r}); err != nil {
			return "", d.refuse(fleet.ErrorInvalid, "%s", err.Error())
		}
		if home != "" && sandbox.CoversHome(r, home) {
			return "", d.refuse(fleet.ErrorInvalid, "%s: %q is, or contains, the service user's home directory; name the folder the session needs", field, string(p))
		}
		return r, nil
	}
	var err error
	if g.cwd, err = resolve("cwd", spec.Cwd); err != nil {
		return g, err
	}
	if fi, err := os.Stat(g.cwd); err != nil || !fi.IsDir() {
		return g, d.refuse(fleet.ErrorInvalid, "cwd %q is not a directory", string(spec.Cwd))
	}
	if !utf8.ValidString(g.cwd) {
		// It could not be written into the settings, which name it as untrusted.
		return g, d.refuse(fleet.ErrorInvalid, "cwd %q is not UTF-8", g.cwd)
	}
	g.write = []string{g.cwd}
	for _, p := range spec.Sandbox.WritePaths {
		r, err := resolve("sandbox.writePaths", p)
		if err != nil {
			return g, err
		}
		g.write, g.askedWrite = append(g.write, r), append(g.askedWrite, r)
	}
	named := slices.Clone(g.write)
	g.read = append(sandbox.SystemReadRootsFor(sup.Mechanism), sandbox.ResolvePath(d.pkg))
	for _, p := range spec.Sandbox.ReadPaths {
		r, err := resolve("sandbox.readPaths", p)
		if err != nil {
			return g, err
		}
		g.read, g.askedRead, named = append(g.read, r), append(g.askedRead, r), append(named, r)
	}
	// What the create names, and not the system folders every session reads: the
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
