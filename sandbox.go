package fleet

import (
	"fmt"
	"path/filepath"
	"strings"
)

// The sandbox a create may ask for (muster #281).
//
// Environment isolation (SessionSpec.IsolateEnvironment) decides what a session
// is HANDED. It does not decide what the session can REACH: a process started
// with a clean environment still reads the service user's home directory — git
// and forge CLI configuration, SSH keys, other projects — connects to the
// user's multiplexer and agent sockets, and talks to the desktop's system
// services. A sandbox is the second half: an operating-system profile the
// driver wraps the session's process in, denying all of that by default.
//
// # Refuse, never degrade
//
// A driver that cannot enforce the profile it was asked for refuses the create
// as unsupported, naming what is missing (§2.1, §5.6). It never starts the
// session with a weaker profile under the same name, and a platform that cannot
// deny every class below reports the capability (DriverCapabilities.Sandbox) as
// absent rather than offering something smaller. "Reads denied outside granted
// paths" on its own is not a sandbox: the profile must deny file access, unix
// socket connects and system-service lookups together, because each of the
// three is a way out of the other two.
//
// # What a caller can and cannot say
//
// A caller names ADDITIONAL paths and a network posture. The allow-lists that
// keep the runtime working — the system directories, the runtime's own install,
// the handful of system services a process needs to resolve names and read the
// clock — are carried in the driver, never in caller input, so a create cannot
// widen the profile into the classes it exists to deny.

// SandboxNetwork is the network posture of a sandboxed session.
//
// Only two postures exist because the platform sandbox can offer no more: it
// cannot filter by hostname, and the model API a session talks to needs the
// network. A capability that implied host filtering would be a claim the
// enforcement cannot back.
type SandboxNetwork string

const (
	// SandboxNetworkOpen allows outbound network connections. The default,
	// because a session that cannot reach its model provider cannot work.
	SandboxNetworkOpen SandboxNetwork = "open"
	// SandboxNetworkClosed allows loopback only: the session's own server and
	// nothing beyond the machine.
	//
	// On macOS the machine's own network addresses count as loopback (muster
	// #952): a session reaches a service that listens on one of them, and the
	// profile language has no rule that refuses it.
	//
	// On Linux (mechanism "linux-landlock-seccomp", muster #439) it is STRICTER,
	// never weaker: the kernel's network rules cannot tell loopback from anywhere
	// else, so no outbound connection is allowed at all — loopback included — and
	// no UDP socket, so no name resolution. The only thing that works is being
	// connected to: a runtime's own server, on the one port the service named, is
	// reached by the service, which is not confined. A caller that needs a session
	// to reach a model over loopback reads the mechanism in the capability and
	// uses an open network there.
	SandboxNetworkClosed SandboxNetwork = "closed"
)

// PackageCacheMode says how a session reaches a package cache.
type PackageCacheMode string

const (
	// PackageCacheShared makes the named directory readable and WRITABLE to the
	// session as it is. Every session granted the same directory shares a
	// writable path — a side channel between concurrent sessions.
	PackageCacheShared PackageCacheMode = "shared"
	// PackageCachePrivate gives the session its own copy of the named directory,
	// made when the session starts (a copy-on-write clone where the filesystem
	// has one, a plain copy otherwise), and grants only the copy. No write path
	// is shared between sessions, and what the session installs never reaches
	// the original. The state report says which kind of copy was made. A seed on
	// another volume than the session's directory is refused unless the request
	// says AllowFullCopy (muster #448).
	PackageCachePrivate PackageCacheMode = "private"
)

// PackageManager names a package manager a package cache can serve (muster #432).
//
// A cache that serves a manager holds that manager's cache in a directory named
// after it — `<cache>/cargo`, `<cache>/go`, `<cache>/npm` — and the session is
// handed the variable that manager reads, pointing at that directory in the
// session's own copy (EnvVar). Without it a manager looks in the session's own
// home, finds nothing, and downloads everything again.
type PackageManager string

const (
	// PackageManagerCargo is served from `<cache>/cargo` through CARGO_HOME.
	PackageManagerCargo PackageManager = "cargo"
	// PackageManagerGo is served from `<cache>/go` through GOMODCACHE: the
	// directory is the module cache itself. The build cache is not served — see
	// the trade-off in docs/api.md.
	PackageManagerGo PackageManager = "go"
	// PackageManagerNpm is served from `<cache>/npm` through npm_config_cache.
	PackageManagerNpm PackageManager = "npm"
)

// PackageManagers lists every manager a cache can serve, in the order they are
// reported.
func PackageManagers() []PackageManager {
	return []PackageManager{PackageManagerCargo, PackageManagerGo, PackageManagerNpm}
}

// Known reports whether m is a manager a cache can serve.
func (m PackageManager) Known() bool {
	for _, k := range PackageManagers() {
		if m == k {
			return true
		}
	}
	return false
}

// EnvVar is the variable the manager reads to find its cache.
func (m PackageManager) EnvVar() string {
	switch m {
	case PackageManagerCargo:
		return "CARGO_HOME"
	case PackageManagerGo:
		return "GOMODCACHE"
	case PackageManagerNpm:
		return "npm_config_cache"
	}
	return ""
}

// checkPackageManagers is the shape rule for a list of managers: at least the
// ones it names are known, and none is named twice. field names the request
// field in the error.
func checkPackageManagers(field string, managers []PackageManager) error {
	seen := map[PackageManager]bool{}
	for _, m := range managers {
		if !m.Known() {
			return fmt.Errorf("%s: %q is not one of %q, %q, %q", field, string(m),
				PackageManagerCargo, PackageManagerGo, PackageManagerNpm)
		}
		if seen[m] {
			return fmt.Errorf("%s: %q is named twice", field, string(m))
		}
		seen[m] = true
	}
	return nil
}

// SandboxPackageCache names a package cache a sandboxed session may use, so a
// dependency install is practical without opening the home directory.
type SandboxPackageCache struct {
	// Path is the cache directory on the machine the session runs on.
	Path AbsolutePath `json:"path"`
	// Mode defaults to private.
	Mode PackageCacheMode `json:"mode,omitempty"`
	// Managers names the package managers the cache serves (muster #432): each
	// must have its directory in the cache (`cargo/`, `go/`, `npm/`), and the
	// session is handed the variable that manager reads, pointing at that
	// directory in the copy the session uses. Empty means the cache is only
	// announced through MUSTER_PACKAGE_CACHE and no manager is pointed at it.
	Managers []PackageManager `json:"managers,omitempty"`
	// AllowFullCopy accepts a full-size plain copy of a private cache (muster
	// #448). A seed that is on a different volume than the session's directory
	// cannot be cloned, so every session would take the seed's whole size on disk
	// and the create would wait for the whole copy; by default such a create is
	// refused, before anything is copied, with the two volumes named. True lets it
	// through and `state.sandbox.packageCache.copy` reads "copy". It changes
	// nothing for a seed that can be cloned, and nothing for `shared`, which
	// copies nothing.
	AllowFullCopy bool `json:"allowFullCopy,omitempty"`
}

// SandboxSpec is the optional `sandbox` field of a create (muster #281).
//
// Its absence means no sandbox. Its presence, even as an empty object, asks for
// the default profile: the session's working directory and private directory
// readable and writable, the runtime's own install and the system readable,
// everything else denied, network open.
//
// The profile is not just a restriction on the runtime's own process. Every
// tool the session starts inherits it, which is the point — and the reason for
// two warnings that belong with the field:
//
//   - The working directory is UNTRUSTED once a sandboxed session has run in
//     it. The session controls any repository configuration inside it
//     (filter drivers, external diff programs, file-system monitors, hooks), so
//     a git command run OUTSIDE the profile on that directory afterwards —
//     by the caller — executes code the session chose. This service never runs
//     git on a session's working directory. A caller extracting the result
//     must do it inside the same profile, or with every exec-capable setting
//     overridden.
//   - Setting the working directory up is the caller's job, and it comes
//     first. A test loop that diffs against the repository's trunk needs the
//     trunk reference to exist before the session starts; it cannot be fetched
//     from inside the profile once the credentials are out of reach.
type SandboxSpec struct {
	// ReadPaths are directories readable in addition to the defaults.
	ReadPaths []AbsolutePath `json:"readPaths,omitempty"`
	// WritePaths are directories readable and writable in addition to the
	// defaults. The shared temporary directories can never be named.
	WritePaths []AbsolutePath `json:"writePaths,omitempty"`
	// Network defaults to open.
	Network SandboxNetwork `json:"network,omitempty"`
	// PackageCache, when set, grants a package cache; see SandboxPackageCache.
	PackageCache *SandboxPackageCache `json:"packageCache,omitempty"`
	// NoPackageCache says the create wants no package cache even where the
	// machine's createPolicy would give it one by default (muster #499): the
	// explicit "none", which a missing PackageCache cannot be, because a missing
	// one is exactly what a default is given to. It grants nothing and confines
	// nothing; it excludes PackageCache in the same spec.
	NoPackageCache bool `json:"noPackageCache,omitempty"`
}

// ReasonSandboxRequired is the machine-readable reason on a refusal that comes
// from the operator's sandbox policy (muster #438), on both of its kinds:
// `unsupported` when the machine requires a sandbox the runtime cannot enforce,
// and `invalid` when a create's own sandbox is wider than the one the machine
// requires. A client branches on it instead of parsing the message.
const ReasonSandboxRequired = "sandbox-required"

// EffectiveNetwork is the network posture the spec means: open when it names none.
func (s SandboxSpec) EffectiveNetwork() SandboxNetwork {
	if s.Network == "" {
		return SandboxNetworkOpen
	}
	return s.Network
}

// Within says why s grants more than limit does, or returns nil when it grants
// nothing limit does not (muster #438). It is how a machine that REQUIRES a
// sandbox lets a create narrow the profile and never widen it: a create's own
// profile is accepted when its network is no more open, and every path it grants
// lies inside a path the limit grants at the same level or a higher one.
//
//   - A writable path must lie inside a writable path of the limit.
//   - A readable path may lie inside a readable or a writable one: writable
//     implies readable, so a read-only grant under a writable directory is a
//     narrowing.
//   - A package cache is a path grant like any other: a `shared` one is writable
//     and a `private` one reads its seed.
//
// Containment is on the path as written (both sides are absolute and clean, see
// Validate): a symbolic link inside a granted directory is not followed, so it is
// the operator's to keep a granted directory free of links that leave it.
//
// What the profile always grants — the working directory and the session's own
// directory — is in no spec, so it is in neither side of this comparison.
func (s SandboxSpec) Within(limit SandboxSpec) error {
	if limit.EffectiveNetwork() == SandboxNetworkClosed && s.EffectiveNetwork() != SandboxNetworkClosed {
		return fmt.Errorf("sandbox.network %q is wider than the %q this machine requires", string(s.EffectiveNetwork()), string(SandboxNetworkClosed))
	}
	writable := limit.WritePaths
	readable := append(append([]AbsolutePath(nil), limit.ReadPaths...), limit.WritePaths...)
	for _, p := range s.WritePaths {
		if !pathWithinAny(p, writable) {
			return fmt.Errorf("sandbox.writePaths: %q is outside the writable paths this machine's sandbox policy grants%s",
				string(p), grantedList(writable))
		}
	}
	for _, p := range s.ReadPaths {
		if !pathWithinAny(p, readable) {
			return fmt.Errorf("sandbox.readPaths: %q is outside the paths this machine's sandbox policy grants%s",
				string(p), grantedList(readable))
		}
	}
	if pc := s.PackageCache; pc != nil {
		if pc.Mode == PackageCacheShared {
			if !pathWithinAny(pc.Path, writable) {
				return fmt.Errorf("sandbox.packageCache.path: %q is a shared (writable) cache outside the writable paths this machine's sandbox policy grants%s",
					string(pc.Path), grantedList(writable))
			}
		} else if !pathWithinAny(pc.Path, readable) {
			return fmt.Errorf("sandbox.packageCache.path: %q is outside the paths this machine's sandbox policy grants%s",
				string(pc.Path), grantedList(readable))
		}
	}
	return nil
}

// pathWithinAny reports whether p is one of roots or lies under one.
func pathWithinAny(p AbsolutePath, roots []AbsolutePath) bool {
	for _, r := range roots {
		if p == r || strings.HasPrefix(string(p), string(r)+"/") {
			return true
		}
	}
	return false
}

// grantedList is " (none)" or " (a, b)": the paths a refusal says would have been
// accepted, so a caller can narrow to one of them instead of guessing.
func grantedList(paths []AbsolutePath) string {
	if len(paths) == 0 {
		return " (none)"
	}
	parts := make([]string, len(paths))
	for i, p := range paths {
		parts[i] = string(p)
	}
	return " (" + strings.Join(parts, ", ") + ")"
}

// SandboxDeny names a class of access the profile denies by default.
type SandboxDeny string

const (
	// SandboxDenyFiles: reading and writing files outside the granted paths.
	SandboxDenyFiles SandboxDeny = "files"
	// SandboxDenyUnixSockets: connecting to a unix-domain socket, other than
	// the system's name resolver. A path-based file deny does not cover a
	// connect, and the multiplexer's and the SSH agent's sockets are both
	// reachable that way — a command started through the first runs outside
	// the profile entirely.
	//
	// On Linux a session cannot create a unix socket at all (a pre-connected
	// stream pair, as a child-process library makes, still works), which covers
	// pathname and abstract sockets alike.
	SandboxDenyUnixSockets SandboxDeny = "unixSockets"
	// SandboxDenySystemServices: looking up system services (the clipboard,
	// application launching, scripting of other applications).
	//
	// On Linux every such service — the session bus, the desktop's portals and
	// keyring, a display server — is reached over a unix socket, so denying those
	// closes them; the same class also covers what is shared between the processes
	// of one user without a path (shared memory, semaphores and message queues,
	// the kernel keyrings), and signals to processes outside the session.
	SandboxDenySystemServices SandboxDeny = "systemServices"
)

// SandboxSupport is what a driver declares about enforcing a sandbox
// (DriverCapabilities.Sandbox). A driver offering it enforces every class in
// Denies; one that cannot deny all of them does not declare it.
type SandboxSupport struct {
	// Mechanism names the host's own facility the driver uses.
	Mechanism string `json:"mechanism"`
	// Denies lists the access classes the profile denies by default. Always all
	// of SandboxDeny's values: it is reported so a reader confirms rather than
	// assumes, and so a future mechanism that denies fewer cannot be mistaken
	// for this one.
	Denies []SandboxDeny `json:"denies"`
	// Network lists the postures the mechanism can enforce.
	Network []SandboxNetwork `json:"network"`
	// PackageCache lists the package-cache modes the driver supports.
	PackageCache []PackageCacheMode `json:"packageCache"`
	// PackageManagers lists the package managers the driver can point at a
	// package cache (SandboxPackageCache.Managers, muster #432). Empty where it
	// offers no package cache, or only the announced one.
	PackageManagers []PackageManager `json:"packageManagers"`
}

// SandboxState is what a running session reports about its own sandbox
// (SessionState.Sandbox): that it runs sandboxed, and under which profile — the
// paths and posture actually in force, defaults included, so a reader can
// confirm the profile rather than assume it from the request.
type SandboxState struct {
	// Mechanism is the host facility enforcing the profile.
	Mechanism string `json:"mechanism"`
	// Denies are the access classes denied by default.
	Denies []SandboxDeny `json:"denies"`
	// Network is the posture in force.
	Network SandboxNetwork `json:"network"`
	// ReadPaths and WritePaths are the directories granted, defaults and the
	// caller's together. Writable paths are also readable.
	ReadPaths  []AbsolutePath `json:"readPaths"`
	WritePaths []AbsolutePath `json:"writePaths"`
	// PackageCache is present when a cache was granted.
	PackageCache *SandboxPackageCacheState `json:"packageCache,omitempty"`
}

// SandboxPackageCacheState says how a package cache was provided.
type SandboxPackageCacheState struct {
	Mode PackageCacheMode `json:"mode"`
	// Path is the directory the session uses: the caller's own for shared, the
	// session's private copy for private.
	Path AbsolutePath `json:"path"`
	// Copy is how a private cache was made: "clone" (copy-on-write) or "copy".
	// Empty for shared.
	Copy string `json:"copy,omitempty"`
	// Managers are the package managers pointed at the cache, each at
	// `<Path>/<manager>` (muster #432). Empty when none was asked for.
	Managers []PackageManager `json:"managers,omitempty"`
}

// Validate checks the shape of a sandbox request. It does not decide whether any
// driver can enforce it — that is the capability's question — only whether the
// request is well-formed and cannot widen the profile into what it denies.
func (s SandboxSpec) Validate() error {
	switch s.Network {
	case "", SandboxNetworkOpen, SandboxNetworkClosed:
	default:
		return fmt.Errorf("sandbox.network %q is not one of %q, %q", string(s.Network), SandboxNetworkOpen, SandboxNetworkClosed)
	}
	for _, p := range s.ReadPaths {
		if err := checkSandboxPath("sandbox.readPaths", p); err != nil {
			return err
		}
	}
	for _, p := range s.WritePaths {
		if err := checkSandboxPath("sandbox.writePaths", p); err != nil {
			return err
		}
		if sharedTemp(p) {
			return fmt.Errorf("sandbox.writePaths: %q is, or contains, a directory shared between sessions "+
				"(the system's temporary directories); each session has its own private temporary directory", string(p))
		}
	}
	if s.NoPackageCache && s.PackageCache != nil {
		return fmt.Errorf("sandbox.noPackageCache excludes sandbox.packageCache: name a cache or say none, not both")
	}
	if pc := s.PackageCache; pc != nil {
		if err := checkSandboxPath("sandbox.packageCache.path", pc.Path); err != nil {
			return err
		}
		switch pc.Mode {
		case "", PackageCacheShared, PackageCachePrivate:
		default:
			return fmt.Errorf("sandbox.packageCache.mode %q is not one of %q, %q",
				string(pc.Mode), PackageCacheShared, PackageCachePrivate)
		}
		if err := checkPackageManagers("sandbox.packageCache.managers", pc.Managers); err != nil {
			return err
		}
	}
	return nil
}

// CheckDefaultPackageCache is the shape rule for the package cache a machine's
// createPolicy gives by default (muster #499): an absolute seed path under the same
// rules as a granted path, and at least one known manager, because the managers are
// what decide which variables the session is handed. field names the config key in
// an error. It is private by construction: the default has no mode to spell.
func CheckDefaultPackageCache(field string, seed AbsolutePath, managers []PackageManager) error {
	if err := checkSandboxPath(field+".seed", seed); err != nil {
		return err
	}
	if len(managers) == 0 {
		return fmt.Errorf("%s.managers: name at least one of %q, %q, %q — the managers are what decide which variables the session is given",
			field, PackageManagerCargo, PackageManagerGo, PackageManagerNpm)
	}
	return checkPackageManagers(field+".managers", managers)
}

// checkSandboxPath enforces what every granted path must satisfy on every
// platform: absolute, already clean, free of anything that would need escaping
// inside a profile, and not the filesystem root.
func checkSandboxPath(field string, p AbsolutePath) error {
	s := string(p)
	switch {
	case s == "":
		return fmt.Errorf("%s: an empty path", field)
	case !filepath.IsAbs(s):
		return fmt.Errorf("%s: %q must be an absolute path", field, s)
	case filepath.Clean(s) != s:
		return fmt.Errorf("%s: %q must be a clean path (no .., ., doubled or trailing separators)", field, s)
	case s == "/":
		return fmt.Errorf("%s: the filesystem root cannot be granted", field)
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f || r == '"' || r == '\\' {
			return fmt.Errorf("%s: %q contains a control character, quote or backslash", field, s)
		}
	}
	if strings.Contains(s, "(") || strings.Contains(s, ")") || strings.Contains(s, ";") {
		return fmt.Errorf("%s: %q contains a parenthesis or semicolon", field, s)
	}
	return nil
}

// sharedTempRoots are the temporary directories every session on a machine
// shares. Writing there is a cross-session side channel, so no sandbox may be
// granted write access to one or to anything that contains one.
//
// The list is one for every platform because a request is validated wherever the
// create lands, which is not always the platform that will enforce it. The last
// four are Linux's: shared memory, the per-user runtime directories (the session
// bus and the desktop's sockets live there) and the lock directory. Naming a
// directory UNDER one on purpose is still allowed, as it is under /tmp.
var sharedTempRoots = []string{
	"/tmp", "/private/tmp", "/var/tmp", "/private/var/tmp", "/var", "/private/var",
	"/var/folders", "/private/var/folders", "/private",
	"/dev/shm", "/run/shm", "/run/user", "/run/lock",
}

// sharedTemp reports whether p is, or contains, a shared temporary directory.
func sharedTemp(p AbsolutePath) bool {
	s := string(p)
	for _, t := range sharedTempRoots {
		if s == t || strings.HasPrefix(t, s+"/") {
			return true
		}
	}
	return false
}
