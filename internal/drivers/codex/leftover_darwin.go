package codex

import (
	"os"

	"github.com/futurelastic/muster/internal/keeper"
	"github.com/futurelastic/muster/internal/sandbox"
)

// What a session started carries its label, and sandbox.EndLabelled finds all of it by
// that and says whether any still runs (ADR 901 § 2a). There is nothing more to look for.

// certificates is the file the server reads its certificates from. Without it the server
// asks the keychain's service, which the sandbox refuses, and reaches no provider
// (measured).
const certificates = "/etc/ssl/cert.pem"

// SystemProblem says what of this system keeps a session from starting, apart from its
// sandbox: "" when nothing does.
func SystemProblem() string { return systemProblem(sandbox.CheckLabel, certificates) }

func systemProblem(checkLabel func() error, certificates string) string {
	if err := checkLabel(); err != nil {
		return err.Error()
	}
	f, err := os.Open(certificates)
	if err != nil {
		return "the system's certificate file " + certificates + " cannot be read, so a session could not reach its provider: " + bareCause(err)
	}
	_ = f.Close()
	return ""
}

// killServer ends a session's server, if the process still carries the session's label.
func killServer(server keeper.AgentInfo, label string) { sandbox.KillLabelled(server.Pid, label) }

func stopLeftovers(string) (int, error) { return 0, nil }
