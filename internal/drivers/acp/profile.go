package acp

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"unicode"

	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/opencodeperm"
	"github.com/futurelastic/muster/internal/pluginloader"
	"github.com/futurelastic/muster/internal/sessionenv"
)

// A profile is what is known of one measured agent (ADR 805, *The shape*): how it
// is started, what keeps it inside its session folder, how the guard attaches and
// proves itself, and the versions that was measured on. An operator picks a
// profile and cannot assert one.

// ProfileOpencode is the subprocess runtime's own ACP mode, the 1.x line.
const ProfileOpencode = "opencode"

// ProfileDeepseek is DeepSeek Harness's ACP mode, probed through its own
// `dsh --profile acp` profile (muster #819).
const ProfileDeepseek = "deepseek"

// Profiles is the names this build has, in order.
func Profiles() []string { return []string{ProfileOpencode, ProfileDeepseek} }

type profile struct {
	// agentName is what the agent calls itself in `initialize`.
	agentName string
	// args start the agent in its protocol mode. No flag that drops plugins is
	// ever among them.
	args []string
	// min is the lowest version the profile was measured on and below the first
	// one it was not.
	min, below version
	// commandPrefix opens a prompt that the agent runs as a command of its own,
	// with the white space before it left out; "" where the agent has none.
	commandPrefix string
	// keyProviders names the provider of each variable the agent reads an API key
	// from.
	keyProviders map[string]string
	// maker says who made the model an id of the agent's names, "" where the id
	// does not say (muster #997). Nil for an agent whose ids never say.
	maker func(id string) string
	// noHandshakeVersion says the agent's `initialize` reply reports a fixed
	// version that is not the installed release's (muster #819: the measured
	// release answers 0.0.1). The version gate is the binary's own `--version`
	// output instead; the handshake still checks the agent's name.
	noHandshakeVersion bool
	// harness is true for an agent whose home is its own two variables
	// (DSH_HOME, DSH_AGENTS_HOME) rather than the opencode family's XDG folders.
	harness bool
}

// readsAsCommand reports whether the agent would run text instead of taking it as
// a message. The byte order mark counts as white space, as the agent counts it.
func (p profile) readsAsCommand(text string) bool {
	text = strings.TrimLeftFunc(text, func(r rune) bool { return unicode.IsSpace(r) || r == 0xfeff })
	return p.commandPrefix != "" && strings.HasPrefix(text, p.commandPrefix)
}

// The opencode profile. Measured on 1.19.6 (ADR 805 and this build): the range is
// that release's line. The listener its ACP mode opens is bound to loopback and
// given a password.
//
// Measured on the same: a prompt opening with "/", also after white space, is one
// of the agent's commands, and a name it does not know ends the turn with nothing
// done. A "!" is text.
var profiles = map[string]profile{
	ProfileOpencode: {
		agentName: "OpenCode",
		args:      []string{"acp", "--hostname", "127.0.0.1", "--port", "0"},
		min:       version{1, 19, 6},
		below:     version{1, 20, 0},

		commandPrefix: "/",
		keyProviders:  sessionenv.OpencodeKeyProviders,
		maker:         driver.ProviderModelMaker, // its ids are its provider catalogue's
	},
	// The DeepSeek Harness profile (muster #819). Measured on 0.3.0-rc.5: the
	// range is that release's line. `dsh --profile acp` boots the acp profile from
	// `$DSH_HOME/profiles/acp`, which this driver prepares before every start.
	// Its `initialize` names itself deepseek-harness-acp and reports a fixed 0.0.1,
	// so the release gate is `dsh --version` and the handshake checks only the name.
	ProfileDeepseek: {
		agentName: "deepseek-harness-acp",
		args:      []string{"--profile", "acp"},
		min:       version{0, 3, 0},
		below:     version{0, 3, 1},

		keyProviders:       sessionenv.DeepseekKeyProviders,
		noHandshakeVersion: true,
		harness:            true,
	},
}

// The folders of a session, inside its own.
const (
	homeName    = "home"  // the agent's HOME, TMPDIR and XDG folders; its to write
	guardName   = "guard" // the guard's copy and the loader; not the session's to write
	receiptName = "receipt"
	keeperName  = "keeper"
	workName    = "work" // the working folder of a probe's scratch session (models.go)
	// pluginName is the guard's copy inside guardName, loaderName the module the
	// agent is given in its place.
	pluginName = "plugin"
	loaderName = "loader.js"
)

var homeFolders = []string{"home", "tmp", "config", "data", "state", "cache"}

const (
	passwordEnv = "OPENCODE_SERVER_PASSWORD"
	// inlineEnv holds configuration the agent applies after a project's own.
	inlineEnv = "OPENCODE_CONFIG_CONTENT"
)

func systemPath() []string {
	path := []string{"/usr/local/bin", "/usr/bin", "/bin", "/usr/sbin", "/sbin"}
	if runtime.GOOS == "darwin" {
		path = append([]string{"/opt/homebrew/bin"}, path...)
	}
	return path
}

// dshHome is the DeepSeek Harness home inside a session folder's home folder.
// It is the agent's own: `$DSH_HOME` and its sessions live here, so a session
// resumed after a restart finds them.
func dshHome(home string) string { return filepath.Join(home, "home", "dsh") }

// dshAgentsHome is the shared instructions folder of DeepSeek Harness, kept
// inside the same home.
func dshAgentsHome(home string) string { return filepath.Join(dshHome(home), "agents") }

// baseEnv is what every process of the profile gets, with its home at home. It is
// built, never inherited, so no credential of the service and no setting of a
// person's own reaches a session.
func (p profile) baseEnv(home string, extraPath []string) map[string]string {
	at := func(name string) string { return filepath.Join(home, name) }
	env := map[string]string{
		"PATH":            strings.Join(append(slices.Clone(extraPath), systemPath()...), string(os.PathListSeparator)),
		"HOME":            at("home"),
		"TMPDIR":          at("tmp"),
		"TMPPREFIX":       filepath.Join(at("tmp"), "zsh"), // zsh's here-documents (muster #484)
		"XDG_CONFIG_HOME": at("config"),
		"XDG_DATA_HOME":   at("data"),
		"XDG_STATE_HOME":  at("state"),
		"XDG_CACHE_HOME":  at("cache"),
	}
	if p.harness {
		// Both homes are the session's own (muster #819). DSH_PERMISSION_MODE is
		// deliberately absent: it outranks the profile's launch settings and is
		// reserved so that neither a create nor the machine's sessionEnv sets it.
		env["DSH_HOME"] = dshHome(home)
		env["DSH_AGENTS_HOME"] = dshAgentsHome(home)
	} else {
		env["OPENCODE_DISABLE_AUTOUPDATE"] = "1"
		env["OPENCODE_DISABLE_CLAUDE_CODE"] = "1"
		env["OPENCODE_EXPERIMENTAL_DISABLE_FILEWATCHER"] = "1"
		// A tool that runs a script the model wrote would act without a tool call
		// the guard sees (ADR 805 § 6). Said outright, so nothing else says it.
		env["OPENCODE_EXPERIMENTAL"] = "0"
		env["OPENCODE_EXPERIMENTAL_CODE_MODE"] = "0"
		env["npm_config_audit"] = "false"
	}
	if lang := os.Getenv("LANG"); lang != "" {
		env["LANG"] = lang
	}
	return env
}

// reservedNames and reservedPrefixes are the variables a create may not set: the
// session's folders, the profile's own settings and its listener's password, and
// what a shell or the loader reads before it runs anything.
var (
	reservedNames    = []string{"HOME", "TMPDIR", "TMPPREFIX", "SHELL", "ENV", "BASH_ENV", "ZDOTDIR", "NODE_OPTIONS"}
	reservedPrefixes = []string{"XDG_", "OPENCODE_", "DSH_", "LD_", "DYLD_", "BUN_", "npm_config_", "NPM_CONFIG_"}
)

func reserved(name string) bool {
	return slices.Contains(reservedNames, name) ||
		slices.ContainsFunc(reservedPrefixes, func(p string) bool { return strings.HasPrefix(name, p) })
}

// reservedForMachine is reserved for a machine's sessionEnv entry. The inline
// configuration is left to the operator, who configures the guard too: it is how
// a model provider of their own is named, and the profile's settings are merged
// over it.
func reservedForMachine(name string) bool { return name != inlineEnv && reserved(name) }

// ReservedEnv implements driver.ReservedEnvReporter.
func (d *Driver) ReservedEnv() []string { return slices.Clone(reservedNames) }

// inlineConfig is the inline configuration of a session: what the machine gave,
// with the tool that runs several calls as one turned off over it.
func inlineConfig(given string) (string, error) {
	cfg := map[string]any{}
	if trimmed := bytes.TrimSpace([]byte(given)); len(trimmed) > 0 {
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		dec.UseNumber()
		if err := dec.Decode(&cfg); err != nil || cfg == nil || dec.More() {
			return "", errors.New("this machine's sessionEnv " + inlineEnv + " must be one JSON object")
		}
	}
	experimental, ok := cfg["experimental"].(map[string]any)
	if !ok {
		if cfg["experimental"] != nil {
			return "", errors.New("this machine's sessionEnv " + inlineEnv + `: "experimental" must be an object`)
		}
		experimental = map[string]any{}
	}
	experimental["batch_tool"] = false
	cfg["experimental"] = experimental
	raw, err := json.Marshal(cfg)
	return string(raw), err
}

// sessionConfig is the configuration file of a session. loader is the file URL of
// the guard's loader. A pre-approved session asks a person nothing; the guard
// judges every call in all three modes. tool is the name of the messaging tool,
// which is approved in every mode: it is the service's own and can only list
// sessions and write to them (ADR 639).
func sessionConfig(loader string, preApproved bool, tool string) ([]byte, error) {
	cfg := map[string]any{
		"$schema":    "https://opencode.ai/config.json",
		"autoupdate": false,
		"share":      "disabled",
		"plugin":     []string{loader},
	}
	permission := map[string]any{}
	if preApproved {
		permission = opencodeperm.PreApproved()
		permission["external_directory"] = map[string]string{"*": "allow"}
	}
	if tool != "" {
		permission[tool+"_*"] = "allow"
	}
	if len(permission) > 0 {
		cfg["permission"] = permission
	}
	raw, err := json.MarshalIndent(cfg, "", "  ")
	return append(raw, '\n'), err
}

// receiptState is what the guard's receipt says of this start.
type receiptState int

const (
	receiptGuards  receiptState = iota // this start's, and the plugin has the hook
	receiptWatches                     // this start's, and it has none
	receiptStale                       // there, and not this start's
	receiptMissing
)

func readReceipt(path, nonce string) receiptState {
	loaded, guard := pluginloader.Read(path, nonce)
	switch {
	case loaded && guard:
		return receiptGuards
	case loaded:
		return receiptWatches
	}
	if _, err := os.Stat(path); err == nil {
		return receiptStale
	}
	return receiptMissing
}
