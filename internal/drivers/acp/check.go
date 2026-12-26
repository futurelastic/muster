package acp

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/guardfiles"
	"github.com/futurelastic/muster/internal/privfs"
	"github.com/futurelastic/muster/internal/procgroup"
)

// What can be judged of a runtime row without starting a session: its guard's
// files and its binary's version. `muster doctor` and RuntimeRefusal ask the
// same two questions.

// CheckGuard says why the guard of runtime cannot be used, or "". The text is the
// end of a sentence for a person and names a file by its last part only.
func CheckGuard(runtime fleet.RuntimeId, g guardfiles.Set) string {
	if g.Program == "" {
		return "no guard is configured: `acp." + string(runtime) + ".guard.plugin` must name the plugin that judges every tool call"
	}
	return g.Check(false)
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
	return checkBinary(ctx, p, binary, path, scratch, defaultLimits().version)
}

func checkBinary(ctx context.Context, p profile, binary string, path []string, scratch string, bound time.Duration) *Fault {
	fi, err := os.Stat(binary)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return &Fault{fleet.CauseNotInstalled, "its binary was not found on this machine"}
	case err != nil:
		return &Fault{fleet.CauseStartFailed, "its binary cannot be read"}
	case !fi.Mode().IsRegular() || (runtime.GOOS != "windows" && fi.Mode().Perm()&0o111 == 0):
		return &Fault{fleet.CauseNotExecutable, "its binary cannot be run"}
	}
	home, err := privfs.MkdirTemp(scratch, "muster-acp-version-")
	if err != nil {
		return &Fault{fleet.CauseStartFailed, "no folder could be made to ask its binary for its version"}
	}
	defer func() { _ = privfs.RemoveAll(home) }()
	for _, name := range homeFolders {
		if err := privfs.MkdirAll(filepath.Join(home, name)); err != nil {
			return &Fault{fleet.CauseStartFailed, "no folder could be made to ask its binary for its version"}
		}
	}

	ctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	out, err := output(ctx, binary, home, envList(p.baseEnv(home, path)))
	switch {
	case ctx.Err() != nil:
		return &Fault{fleet.CauseProbeTimeout, "its binary did not say its version in time"}
	case err != nil:
		return &Fault{fleet.CauseProbeFailed, "its binary could not say its version"}
	case !p.supports(out):
		return p.unsupported(out)
	}
	return nil
}

// output runs `binary --version` and returns the start of what it printed. The
// whole process group goes with ctx.
func output(ctx context.Context, binary, dir string, env []string) (string, error) {
	cmd := exec.Command(binary, "--version")
	cmd.Dir, cmd.Env = dir, env
	procgroup.Prepare(cmd)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	if err := cmd.Start(); err != nil {
		return "", err
	}
	group, err := procgroup.Attach(cmd)
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return "", err
	}
	defer func() { _ = group.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = group.Kill() })
	raw, readErr := io.ReadAll(io.LimitReader(stdout, 256))
	_, _ = io.Copy(io.Discard, stdout)
	err = cmd.Wait()
	if !stop() {
		return "", ctx.Err()
	}
	_ = group.Kill() // what it may have started and left
	return string(raw), errors.Join(readErr, err)
}

// versionGate remembers a verdict on the binary file it was made against. A pass
// stands while the file is unchanged: each session's start reads the version from
// the agent itself as well. A refusal is asked again after a while, because what
// a launcher script starts can change without the script changing.
type versionGate struct {
	mu    sync.Mutex
	size  int64
	mod   time.Time
	at    time.Time
	fault *Fault
}

const refusalKept = 30 * time.Second

func (g *versionGate) check(ctx context.Context, p profile, binary string, path []string, scratch string, bound time.Duration, now time.Time) *Fault {
	g.mu.Lock()
	defer g.mu.Unlock()
	var size int64
	var mod time.Time
	if fi, err := os.Stat(binary); err == nil {
		size, mod = fi.Size(), fi.ModTime()
	}
	if !g.at.IsZero() && size == g.size && mod.Equal(g.mod) && (g.fault == nil || now.Sub(g.at) < refusalKept) {
		return g.fault
	}
	fault := checkBinary(ctx, p, binary, path, scratch, bound)
	if ctx.Err() != nil {
		return fault // the caller gave up: nothing is known of the binary
	}
	g.size, g.mod, g.at, g.fault = size, mod, now, fault
	return fault
}
