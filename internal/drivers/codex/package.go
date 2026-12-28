package codex

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"

	fleet "github.com/futurelastic/muster"
)

// PinnedVersion is the one release this driver runs. A new one is taken only after
// it has been checked (ADR 901 § 8).
const PinnedVersion = "0.180.0"

// PackageName is how the release names the download the operator unpacks.
const PackageName = "codex-app-server-package"

// serverProgram is the app-server inside the package. The programs beside it are
// what it starts for a tool call: without them it runs and every tool call fails,
// and the stand-alone server download does not carry them.
const serverProgram = "bin/codex-app-server"

var helperPrograms = []string{"bin/codex-code-mode-host", "bin/codex-exec-server"}

// manifestName is the package's own description of itself.
const manifestName = "codex-package.json"

// PackageFault is why a package cannot be used. Problem is the end of a sentence
// for a person and names no path.
type PackageFault struct {
	Cause   fleet.UnavailableCause
	Problem string
}

// CheckPackage judges the package in dir from its files alone, or returns nil. It
// runs nothing: what the server says of itself is checked at each start.
func CheckPackage(dir string) *PackageFault { return checkPackage(dir, PinnedVersion) }

// checkPackage is CheckPackage for a package that has to be of the version want.
func checkPackage(dir, want string) *PackageFault {
	raw, err := os.ReadFile(filepath.Join(dir, manifestName))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return &PackageFault{fleet.CauseNotInstalled, "its server package was not found: `codex.package` must name the folder the " +
			PackageName + " download of release " + want + " was unpacked in"}
	case err != nil:
		return &PackageFault{fleet.CauseStartFailed, "the description in its server package cannot be read"}
	}
	var manifest struct {
		Version string `json:"version"`
	}
	if json.Unmarshal(raw, &manifest) != nil || manifest.Version == "" {
		return &PackageFault{fleet.CauseStartFailed, "the description in its server package names no version"}
	}
	if manifest.Version != want {
		return &PackageFault{fleet.CauseUnsupportedVersion, "its server package is version " + clip(manifest.Version, 40) +
			" and this service runs " + want + " only"}
	}
	for _, name := range append([]string{serverProgram}, helperPrograms...) {
		base := filepath.Base(name)
		fi, err := os.Stat(filepath.Join(dir, filepath.FromSlash(name)))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return &PackageFault{fleet.CauseNotInstalled, "its server package has no " + base +
				"; unpack the whole " + PackageName + " download, not the server alone"}
		case err != nil:
			return &PackageFault{fleet.CauseStartFailed, "the program " + base + " in its server package cannot be read"}
		case !fi.Mode().IsRegular() || (runtime.GOOS != "windows" && fi.Mode().Perm()&0o111 == 0):
			return &PackageFault{fleet.CauseNotExecutable, "the program " + base + " in its server package cannot be run"}
		}
	}
	return nil
}

// clip shortens a value from outside to max bytes of plain characters.
func clip(s string, max int) string {
	out := make([]byte, 0, max)
	for i := 0; i < len(s) && len(out) < max; i++ {
		if c := s[i]; c > ' ' && c < 0x7f {
			out = append(out, c)
		}
	}
	return string(out)
}
