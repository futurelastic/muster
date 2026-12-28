package opencode

import "github.com/futurelastic/muster/internal/sandbox"

// The toolchain a confined session's `git` needs on macOS (muster #484, #505). The
// rule is the shared package's (internal/sandbox/developer.go), so that two drivers
// cannot drift; these are its names as this driver's code and tests use them.
const (
	developerDirEnv = sandbox.DeveloperDirEnv
	xcrunDBEnv      = sandbox.XcrunDBEnv
)

var (
	// developerToolchain is a variable so a test can state a host it is not running on.
	developerToolchain = sandbox.HostDeveloperToolchain
	developerAccess    = sandbox.DeveloperAccess
	xcrunCacheEnv      = sandbox.XcrunCacheEnv
)
