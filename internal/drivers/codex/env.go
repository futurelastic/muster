package codex

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/keeper"
	"github.com/futurelastic/muster/internal/sessioncred"
	"github.com/futurelastic/muster/internal/sessionenv"
)

// The environment of a server (ADR 901 § 8) is built, never inherited, so no
// credential of the service and no setting of a person's own Codex reaches it.

func systemPath() string {
	path := "/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
	if runtime.GOOS == "darwin" {
		path = "/opt/homebrew/bin:" + path
	}
	return path
}

// seatEnv is what every server on the seat at dir gets. A session's server gets
// another HOME (sessionEnviron); one that signs in runs no hook and no tool.
func seatEnv(dir string) map[string]string {
	env := map[string]string{
		"PATH":       systemPath(),
		"HOME":       filepath.Join(dir, homeName),
		"CODEX_HOME": filepath.Join(dir, codexName),
		"TMPDIR":     filepath.Join(dir, tmpName),
	}
	if lang := os.Getenv("LANG"); lang != "" {
		env["LANG"] = lang
	}
	return env
}

// sessionEnviron is seatEnv for a session whose guard's copy is in guardDir. The
// server's HOME is that folder, which the session can read and not write: the shell the
// server starts the guard's hook with looks for its start-up files there, whichever
// shell it is, before the hook's own command runs. A file of that name in the seat
// could turn the guard off (measured for zsh, bash and sh).
//
// The tools get the seat's home back through the thread's settings (threadConfig).
func sessionEnviron(dir, guardDir string) map[string]string {
	env := seatEnv(dir)
	env["HOME"] = guardDir
	if certificates != "" {
		env["CODEX_CA_CERTIFICATE"] = certificates
	}
	return env
}

func envList(env map[string]string) []string {
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	slices.Sort(out)
	return out
}

// reservedNames are the variables a session may not be given. HOME, CODEX_HOME and
// TMPDIR are the seat's. The rest a shell or the loader reads before it runs anything,
// the guard's hook included.
var reservedNames = []string{"HOME", "CODEX_HOME", "TMPDIR", "SHELL", "ENV", "BASH_ENV", "ZDOTDIR", "XDG_CONFIG_HOME"}

// reservedPrefixes: Codex's own settings, the provider's keys and addresses (this
// runtime runs on a ChatGPT plan), and the loader's.
var reservedPrefixes = []string{"CODEX_", "OPENAI_", "LD_", "DYLD_"}

func reserved(name string) bool {
	return slices.Contains(reservedNames, name) ||
		slices.ContainsFunc(reservedPrefixes, func(p string) bool { return strings.HasPrefix(name, p) })
}

// ReservedEnv implements driver.ReservedEnvReporter.
func (d *Driver) ReservedEnv() []string { return slices.Clone(reservedNames) }

var _ driver.ReservedEnvReporter = (*Driver)(nil)

// callerEnv is what the create and this machine add to a session's environment, or
// why the create is refused. A machine entry for a reserved name is left out: it was
// declared for other runtimes.
func (d *Driver) callerEnv(spec fleet.SessionSpec) (map[string]string, error) {
	if err := sessionenv.CheckEnv(spec.Env); err != nil {
		return nil, d.refuse(fleet.ErrorInvalid, "%s", err.Error())
	}
	if err := sessioncred.CheckCallerEnv(spec.Env); err != nil {
		return nil, d.refuse(fleet.ErrorInvalid, "env: %s", err.Error())
	}
	for name := range spec.Env {
		if reserved(name) {
			return nil, d.refuse(fleet.ErrorInvalid, "env: %s is reserved on the codex runtime, which sets it itself or keeps it from its sessions", name)
		}
	}
	env, notices, err := sessionenv.ProvisionReport(d.sessionEnv, spec, d.machine, DefaultRuntime, "", reserved)
	if err != nil {
		if _, ok := err.(*fleet.Error); ok {
			return nil, err
		}
		return nil, d.refuse(fleet.ErrorInvalid, "%s", strings.TrimPrefix(err.Error(), "create: "))
	}
	for _, n := range notices {
		d.logf("codex: %s", n.String())
	}
	return env, nil
}

// What a journal shows in place of the account's address, the person's id and the
// provider's id of the account. None
// can be the name of a variable, so no caller's value is ever shown as one.
const (
	accountMask  = "account-address"
	userMask     = "account-user"
	providerMask = "account-provider-id"
)

// masked is how a journal shows a value of that name.
func masked(name string) string { return fmt.Sprintf("[secret:%s]", name) }

// providerMasks hide the provider's id of an account, "" for one that is not known.
func providerMasks(id string) []keeper.Mask { return appendMask(nil, providerMask, id) }

// appendMask adds a value, and also how JSON spells it when that is another way.
func appendMask(out []keeper.Mask, name, value string) []keeper.Mask {
	if value == "" {
		return out
	}
	out = append(out, keeper.Mask{Name: name, Value: value})
	if raw, err := json.Marshal(value); err == nil && string(raw[1:len(raw)-1]) != value {
		out = append(out, keeper.Mask{Name: name, Value: string(raw[1 : len(raw)-1])})
	}
	return out
}

// masks are the values a session's journal may not hold: what was put into its
// environment, and who its account is (ADR 901 § 7). seat is the one it runs on: each
// has a sign-in of its own.
func masks(env map[string]string, a accountRecord, seat seatRecord) []keeper.Mask {
	out := providerMasks(seat.ProviderID)
	add := func(name, value string) { out = appendMask(out, name, value) }
	add(accountMask, a.Address)
	add(userMask, a.UserID)
	names := make([]string, 0, len(env))
	for name := range env {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		add(name, env[name])
	}
	return out
}

// isAccount reports whether the address a session's server gave is a's. It is read
// from the journal, where the registered address itself is masked.
func isAccount(doc *registerDoc, id, address string) bool {
	return address == masked(accountMask) || (address != "" && doc.digest(address) == id)
}
