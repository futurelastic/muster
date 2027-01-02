package acp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/guardfiles"
	"github.com/futurelastic/muster/internal/logtext"
	"github.com/futurelastic/muster/internal/privfs"
	"github.com/futurelastic/muster/internal/procgroup"
	"github.com/futurelastic/muster/internal/sandbox"
)

// What can be judged of a runtime row without starting a session: its guard's
// files and its binary's version. `muster doctor` and RuntimeRefusal ask the
// same two questions.

// CheckGuard says why the guard of runtime cannot be used, or "". The text is the
// end of a sentence for a person and names a file by its last part only.
func CheckGuard(runtime fleet.RuntimeId, g guardfiles.Set) string {
	return CheckGuardFor(runtime, g, ProfileOpencode, "")
}

// CheckGuardFor says why the guard of runtime cannot be used for the named
// profile, or "". A DeepSeek Harness guard is a package: its files include a
// package.json naming the plugin, and guardService is the service it provides,
// which the server row's `inject` must name (muster #819).
func CheckGuardFor(runtime fleet.RuntimeId, g guardfiles.Set, profileName, guardService string) string {
	if g.Program == "" {
		return "no guard is configured: `acp." + string(runtime) + ".guard.plugin` must name the plugin that judges every tool call"
	}
	if why := g.Check(false); why != "" {
		return why
	}
	if profileName != ProfileDeepseek {
		return ""
	}
	if guardService == "" {
		return "no guard service is named: `acp." + string(runtime) + ".guard.service` must name the service the guard provides, so the acp row's inject requires it"
	}
	if !ValidGuardService(guardService) {
		return "the guard service name `acp." + string(runtime) + ".guard.service` must be a plain service name"
	}
	var pkg string
	for _, f := range g.Files {
		if filepath.Base(f) == "package.json" {
			pkg = f
		}
	}
	if pkg == "" {
		return "the guard has no package.json among its files, which names DeepSeek Harness's plugin package"
	}
	raw, err := os.ReadFile(pkg)
	if err != nil {
		return "its guard's file \"package.json\" cannot be read"
	}
	var meta struct {
		Name string `json:"name"`
	}
	if json.Unmarshal(raw, &meta) != nil || meta.Name == "" {
		return "its guard's file \"package.json\" names no package"
	}
	if !guardPackageName.MatchString(meta.Name) {
		return "its guard's file \"package.json\" names a package that is not a plain package name"
	}
	return ""
}

// Fault is why a binary cannot be used. Problem is the end of a sentence for a
// person and names no path.
type Fault struct {
	Cause   fleet.UnavailableCause
	Problem string
}

type version struct{ major, minor, patch int }

func (v version) String() string {
	return strconv.Itoa(v.major) + "." + strconv.Itoa(v.minor) + "." + strconv.Itoa(v.patch)
}

func (v version) less(o version) bool {
	switch {
	case v.major != o.major:
		return v.major < o.major
	case v.minor != o.minor:
		return v.minor < o.minor
	}
	return v.patch < o.patch
}

var versionText = regexp.MustCompile(`^\s*v?(\d{1,4})\.(\d{1,4})\.(\d{1,4})([-+][0-9A-Za-z.+-]*)?\s*$`)

// parseVersion reads a version as the agent writes one; ok is false for anything
// else. A suffix is not compared.
func parseVersion(s string) (v version, ok bool) {
	m := versionText.FindStringSubmatch(s)
	if m == nil {
		return version{}, false
	}
	v.major, _ = strconv.Atoi(m[1])
	v.minor, _ = strconv.Atoi(m[2])
	v.patch, _ = strconv.Atoi(m[3])
	return v, true
}

func (p profile) supports(s string) bool {
	v, ok := parseVersion(s)
	return ok && !v.less(p.min) && v.less(p.below)
}

// unsupported is the fault of an agent of another version.
func (p profile) unsupported(said string) *Fault {
	if v, ok := parseVersion(said); ok {
		said = v.String()
	} else {
		said = "one it does not say"
	}
	return &Fault{fleet.CauseUnsupportedVersion, "its agent is version " + said + " and this profile was measured on " +
		p.min.String() + " up to, not including, " + p.below.String()}
}

// CheckBinary asks the binary for its version and judges it against the profile,
// or returns nil. It runs the binary with a home of its own that it removes again,
// in scratch ("" for the system's temporary folder).
func CheckBinary(ctx context.Context, profileName, binary string, path []string, scratch string) *Fault {
	p, ok := profiles[profileName]
	if !ok {
		return &Fault{fleet.CauseStartFailed, "its profile is not one this build has"}
	}
	return checkBinary(ctx, p, binary, path, scratch, defaultLimits().version, nil)
}

// wrapReport puts the version report, run with its home at home, inside something:
// the sandbox a session would start in.
type wrapReport func(home string, argv []string) ([]string, error)

func checkBinary(ctx context.Context, p profile, binary string, path []string, scratch string, bound time.Duration, wrap wrapReport) *Fault {
	fi, err := os.Stat(binary)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return &Fault{fleet.CauseNotInstalled, "its binary was not found on this machine"}
	case err != nil:
		return &Fault{fleet.CauseStartFailed, "its binary cannot be read"}
	case !fi.Mode().IsRegular() || (runtime.GOOS != "windows" && fi.Mode().Perm()&0o111 == 0):
		return &Fault{fleet.CauseNotExecutable, "its binary cannot be run"}
	}
	home, err := makeScratch(scratch, p)
	if err != nil {
		return &Fault{fleet.CauseStartFailed, "no folder could be made to ask its binary for its version"}
	}
	defer func() { _ = privfs.RemoveAll(home) }()

	argv := []string{binary, "--version"}
	if wrap != nil {
		if argv, err = wrap(home, argv); err != nil {
			return &Fault{fleet.CauseStartFailed, "its sandbox could not be prepared"}
		}
	}
	ctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	out, said, err := output(ctx, argv, home, envList(p.baseEnv(home, path)))
	switch {
	case ctx.Err() != nil:
		return &Fault{fleet.CauseProbeTimeout, "its binary did not say its version in time"}
	case err != nil && declined(said) != "":
		return &Fault{fleet.CauseProbeFailed, "the launcher declined to start it: " + declined(said)}
	case err != nil:
		return &Fault{fleet.CauseProbeFailed, "its binary could not say its version"}
	case !p.supports(out):
		return p.unsupported(out)
	}
	return nil
}

// declined is the line the sandbox launcher wrote of why it started nothing, in
// words this service owns, or "".
func declined(stderr string) string {
	for _, line := range strings.Split(stderr, "\n") {
		if why, ok := strings.CutPrefix(strings.TrimSpace(line), sandbox.LauncherMessagePrefix); ok {
			return logtext.Text(why, logMax)
		}
	}
	return ""
}

// head keeps the start of what is written to it.
type head struct{ kept []byte }

func (h *head) Write(p []byte) (int, error) {
	if room := 1024 - len(h.kept); room > 0 {
		h.kept = append(h.kept, p[:min(room, len(p))]...)
	}
	return len(p), nil
}

// output runs a version report and returns the start of what it printed, and of
// what it said on standard error. The whole process group goes with ctx.
func output(ctx context.Context, argv []string, dir string, env []string) (string, string, error) {
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir, cmd.Env = dir, env
	var stderr head
	cmd.Stderr = &stderr
	cmd.WaitDelay = 2 * time.Second
	procgroup.Prepare(cmd)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", "", err
	}
	if err := cmd.Start(); err != nil {
		return "", "", err
	}
	group, err := procgroup.Attach(cmd)
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return "", "", err
	}
	defer func() { _ = group.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = group.Kill() })
	raw, readErr := io.ReadAll(io.LimitReader(stdout, 256))
	_, _ = io.Copy(io.Discard, stdout)
	err = cmd.Wait()
	if !stop() {
		return "", "", ctx.Err()
	}
	_ = group.Kill() // what it may have started and left
	return string(raw), string(stderr.kept), errors.Join(readErr, err)
}

// versionGate remembers a verdict on the binary file it was made against. A pass
// stands while the file is unchanged: each session's start reads the version from
// the agent itself as well. A refusal is asked again after a while, because what
// a launcher script starts can change without the script changing.
type versionGate struct {
	// run lets one look at a time happen; mu guards the verdict, and is never held
	// across a look.
	run   sync.Mutex
	mu    sync.Mutex
	size  int64
	mod   time.Time
	at    time.Time
	fault *Fault
}

const refusalKept = 30 * time.Second

// peek is the kept verdict on binary. known is whether there is one of the file as
// it is now, and stale whether it is a refusal old enough to be asked again.
func (g *versionGate) peek(binary string, now time.Time) (fault *Fault, known, stale bool) {
	size, mod := fileMark(binary)
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.at.IsZero() || size != g.size || !mod.Equal(g.mod) {
		return nil, false, false
	}
	return g.fault, true, g.fault != nil && now.Sub(g.at) >= refusalKept
}

func fileMark(path string) (int64, time.Time) {
	if fi, err := os.Stat(path); err == nil {
		return fi.Size(), fi.ModTime()
	}
	return 0, time.Time{}
}

func (g *versionGate) check(ctx context.Context, p profile, binary string, path []string, scratch string, bound time.Duration, now time.Time, wrap wrapReport) *Fault {
	g.run.Lock()
	defer g.run.Unlock()
	if fault, known, stale := g.peek(binary, now); known && !stale {
		return fault
	}
	size, mod := fileMark(binary)
	fault := checkBinary(ctx, p, binary, path, scratch, bound, wrap)
	if ctx.Err() != nil {
		return fault // the caller gave up: nothing is known of the binary
	}
	g.mu.Lock()
	g.size, g.mod, g.at, g.fault = size, mod, now, fault
	g.mu.Unlock()
	return fault
}
