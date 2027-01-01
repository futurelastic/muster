package kit

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// The environment this harness reads. Only MUSTER_E2E_LIVE gates a run; the
// rest configure it. Per-machine and per-runtime keys are derived from the
// machine and runtime ids the service reports, so they are documented as
// `<ID>` and `<RUNTIME>` here rather than enumerated.
const (
	EnvLive      = "MUSTER_E2E_LIVE"
	EnvURL       = "MUSTER_E2E_URL"
	EnvTokenFile = "MUSTER_E2E_TOKEN_FILE"
	EnvReportDir = "MUSTER_E2E_REPORT_DIR"
	EnvTier      = "MUSTER_E2E_TIER"
	EnvExpect    = "MUSTER_E2E_EXPECT"
	EnvSweepAge  = "MUSTER_E2E_SWEEP_AGE"
	// EnvDisruptive is the second half of the disruptive tier's opt-in; see
	// DisruptiveOnly and DisruptiveShared.
	EnvDisruptive  = "MUSTER_E2E_DISRUPTIVE"
	EnvRestartWait = "MUSTER_E2E_RESTART_WAIT"

	// EnvACPRuntimes lists the runtime ids that are `acp` runtimes with the
	// opencode profile. No route says which driver serves a runtime.
	EnvACPRuntimes = "MUSTER_E2E_ACP_RUNTIMES"

	envPrefix    = "MUSTER_E2E_"
	envModel_    = envPrefix + "MODEL_"
	envVersion_  = envPrefix + "VERSION_"
	defaultToken = ".config/muster/agents/muster-e2e.token"
	defaultTier  = "smoke"
	defaultSweep = 90 * time.Minute
	tierSmoke    = "smoke"
	tierFull     = "full"
	// tierDisruptive restarts an installed service; see restart.go.
	tierDisruptive = "disruptive"
	machineTOKEN   = "_TOKEN_FILE"
	machineCWD     = "_CWD"
	machineURL     = "_URL"
	machineSSH     = "_SSH"
	machineOS      = "_OS"
	machineADDR    = "_ADDR"
	machineRestart = "_RESTART"
	machineDenied  = "_DENIED_COMMAND"
	machineRevoke  = "_REVOKE"
	machineGuard   = "_TEST_GUARD"

	// DisruptiveOnly restarts a service only when every session it holds is one
	// this run created. DisruptiveShared restarts it anyway, and adds the D0
	// comparison of the other sessions.
	DisruptiveOnly   = "1"
	DisruptiveShared = "shared"

	// DefaultRestartWait is how long a restarted service has to answer again.
	// It is generous because a service adopts its sessions' runtimes before it
	// accepts changes, which takes minutes on a busy machine.
	DefaultRestartWait = 5 * time.Minute
)

// MachineConfig is the per-machine configuration a run may carry. Every field
// is optional; an absent one degrades a check to a reasoned skip rather than
// failing, except where a cell cannot run without it.
type MachineConfig struct {
	// Key is the normalised form of the machine id the fields were read under.
	Key       string
	CWD       string // an existing, writable scratch base on that machine
	URL       string // that machine's own service
	TokenFile string // the credential for that machine's own service
	SSH       string // an ssh destination for remote work
	OS        string // "linux" or "darwin", else empty (asked for where possible)
	// Addr is the routable host:port a listener on this machine binds, for S6's
	// cross-machine request. It is set from `MUSTER_E2E_<ID>_ADDR`; when absent
	// a caller falls back to the host of URL resolved to an IP, and otherwise
	// the row skips. It is a secret and never reaches the report.
	Addr string
	// Restart is the shell command that restarts this machine's service through
	// its service manager (`MUSTER_E2E_<ID>_RESTART`). Only the disruptive tier
	// reads it. It is a secret and never reaches the report.
	Restart string
	// DeniedCommand is a shell command the guard of that machine refuses, with
	// `{file}` where the path of a file it would leave goes
	// (`MUSTER_E2E_<ID>_DENIED_COMMAND`). It is a secret, since it shows what
	// the guard looks for.
	DeniedCommand string
	// Revoke is "1" when a person is there to end a seat's sign-in at the
	// provider while the run waits (`MUSTER_E2E_<ID>_REVOKE`).
	Revoke string
	// TestGuard says that machine's guarded runtimes use the suite's test guard
	// (e2e/live/testdata/guard.js for the opencode agent, or a copy of
	// e2e/live/testdata/codex-guard.sh named by `codex.guard.program`), and is
	// the name the runtime's configuration gives it there
	// (`MUSTER_E2E_<ID>_TEST_GUARD`).
	TestGuard string
}

// Config is everything the harness was told. It is read once and needs no
// service, so its parsing is tested in the ordinary gate.
type Config struct {
	Enabled   bool
	URL       string
	TokenFile string
	ReportDir string
	Tier      string
	Expect    []string // expected peer machine ids; empty means all
	SweepAge  time.Duration
	RunID     string
	// Disruptive is DisruptiveOnly or DisruptiveShared in the disruptive tier,
	// and empty in every other one.
	Disruptive  string
	RestartWait time.Duration
	// ACPRuntimes are the runtime ids of EnvACPRuntimes.
	ACPRuntimes []string

	machines map[string]MachineConfig // keyed by NormalizeID(machine id)
	models   map[string]string        // keyed by NormalizeID(runtime id)
	versions map[string]string        // keyed by NormalizeID(id)+"_"+NormalizeID(runtime)
}

// LoadConfig reads the harness configuration from a `KEY=VALUE` environment
// (os.Environ's shape). now stamps the run id. It errors when a mandatory
// value is absent or a duration does not parse; it does not touch the network
// or the filesystem beyond nothing, so it is safe and fast to unit-test.
func LoadConfig(environ []string, now time.Time) (*Config, error) {
	env := make(map[string]string, len(environ))
	for _, kv := range environ {
		if i := strings.IndexByte(kv, '='); i >= 0 {
			env[kv[:i]] = kv[i+1:]
		}
	}

	cfg := &Config{
		Enabled: env[EnvLive] == "1",
		Tier:    env[EnvTier],
		RunID:   RunID(now),
	}
	if cfg.Tier == "" {
		cfg.Tier = defaultTier
	}
	if cfg.Tier != tierSmoke && cfg.Tier != tierFull && cfg.Tier != tierDisruptive {
		return nil, fmt.Errorf("%s must be %q, %q or %q, got %q", EnvTier, tierSmoke, tierFull, tierDisruptive, cfg.Tier)
	}
	if cfg.Tier == tierDisruptive {
		cfg.Disruptive = env[EnvDisruptive]
		if cfg.Disruptive != DisruptiveOnly && cfg.Disruptive != DisruptiveShared {
			return nil, fmt.Errorf("tier %q restarts a live service and needs %s=%s or %s=%s, got %q",
				tierDisruptive, EnvDisruptive, DisruptiveOnly, EnvDisruptive, DisruptiveShared, cfg.Disruptive)
		}
		cfg.RestartWait = DefaultRestartWait
		if raw := env[EnvRestartWait]; raw != "" {
			d, err := time.ParseDuration(raw)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", EnvRestartWait, err)
			}
			if d <= 0 {
				return nil, fmt.Errorf("%s must be positive, got %q", EnvRestartWait, raw)
			}
			cfg.RestartWait = d
		}
	}
	cfg.URL = strings.TrimSpace(env[EnvURL])
	cfg.TokenFile = env[EnvTokenFile]
	if cfg.TokenFile == "" {
		cfg.TokenFile = "~/" + defaultToken
	}
	cfg.Expect = splitCSV(env[EnvExpect])
	cfg.ACPRuntimes = splitCSV(env[EnvACPRuntimes])

	age := env[EnvSweepAge]
	if age == "" {
		cfg.SweepAge = defaultSweep
	} else {
		d, err := time.ParseDuration(age)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", EnvSweepAge, err)
		}
		if d <= 0 {
			return nil, fmt.Errorf("%s must be positive, got %q", EnvSweepAge, age)
		}
		cfg.SweepAge = d
	}

	cfg.ReportDir = env[EnvReportDir]
	if cfg.ReportDir == "" {
		cache, err := os.UserCacheDir()
		if err != nil {
			return nil, fmt.Errorf("report dir: %w", err)
		}
		cfg.ReportDir = filepath.Join(cache, "muster-e2e", cfg.RunID)
	}

	cfg.machines = map[string]MachineConfig{}
	cfg.models = map[string]string{}
	cfg.versions = map[string]string{}
	for key, value := range env {
		if !strings.HasPrefix(key, envPrefix) {
			continue
		}
		switch {
		case strings.HasPrefix(key, envModel_):
			rt := strings.TrimPrefix(key, envModel_)
			if rt != "" {
				cfg.models[rt] = value
			}
			continue
		case strings.HasPrefix(key, envVersion_):
			rest := strings.TrimPrefix(key, envVersion_)
			if rest != "" {
				cfg.versions[rest] = value
			}
			continue
		}
		id, suffix, ok := splitMachineKey(key)
		if !ok {
			continue
		}
		mc := cfg.machines[id]
		mc.Key = id
		switch suffix {
		case machineCWD:
			mc.CWD = value
		case machineURL:
			mc.URL = value
		case machineTOKEN:
			mc.TokenFile = value
		case machineSSH:
			mc.SSH = value
		case machineOS:
			mc.OS = value
		case machineADDR:
			mc.Addr = value
		case machineRestart:
			mc.Restart = value
		case machineDenied:
			mc.DeniedCommand = value
		case machineRevoke:
			mc.Revoke = value
		case machineGuard:
			mc.TestGuard = value
		}
		cfg.machines[id] = mc
	}
	if cfg.Tier == tierDisruptive {
		// Every configured command is checked before anything is contacted, so a
		// command that would signal a process never reaches a machine.
		ids := make([]string, 0, len(cfg.machines))
		for id := range cfg.machines {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			if cmd := cfg.machines[id].Restart; cmd != "" {
				if err := CheckRestartCommand(cmd); err != nil {
					return nil, fmt.Errorf("%s%s%s: %w", envPrefix, id, machineRestart, err)
				}
			}
		}
	}
	return cfg, nil
}

// LoadConfigFromOS is LoadConfig against the process environment.
func LoadConfigFromOS(now time.Time) (*Config, error) {
	return LoadConfig(os.Environ(), now)
}

// NormalizeID is the one rule that turns a machine or runtime id into the
// upper-case, underscore-separated form its environment keys use.
func NormalizeID(id string) string {
	var b strings.Builder
	b.Grow(len(id))
	for _, r := range strings.ToUpper(id) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

// splitMachineKey recovers the normalised id and the field suffix from a
// per-machine environment key. The longest suffixes are tried first so
// `_TOKEN_FILE` is not read as `_FILE`.
func splitMachineKey(key string) (id, suffix string, ok bool) {
	rest := strings.TrimPrefix(key, envPrefix)
	for _, s := range []string{machineTOKEN, machineCWD, machineURL, machineSSH, machineOS, machineADDR, machineRestart, machineDenied, machineRevoke, machineGuard} {
		if strings.HasSuffix(rest, s) {
			id = strings.TrimSuffix(rest, s)
			if id != "" {
				return id, s, true
			}
		}
	}
	return "", "", false
}

// Machine returns the configuration for a machine id, whether or not any key
// was set for it.
func (c *Config) Machine(id string) MachineConfig {
	if c == nil {
		return MachineConfig{}
	}
	mc, ok := c.machines[NormalizeID(id)]
	if !ok {
		mc.Key = NormalizeID(id)
	}
	return mc
}

// SensitiveStrings is every configured string the sanitised Markdown must
// never carry: the entry URL and token file, and per machine its own URL,
// listener address, ssh destination, scratch base and token file. Empty
// values are dropped and the result is sorted, so a caller can hand it to
// Report.Secrets without worrying about order or blanks. It is deliberately
// seeded from configuration only; addresses resolved at run time (a listener
// whose host was looked up) are added by the caller with Report.AddSecret.
func (c *Config) SensitiveStrings() []string {
	if c == nil {
		return nil
	}
	seen := map[string]bool{}
	add := func(s string) {
		if s == "" || seen[s] {
			return
		}
		seen[s] = true
	}
	add(c.URL)
	add(c.TokenFile)
	for _, mc := range c.machines {
		add(mc.URL)
		add(mc.Addr)
		add(mc.SSH)
		add(mc.CWD)
		add(mc.TokenFile)
		add(mc.Restart)
		add(mc.DeniedCommand)
	}
	out := make([]string, 0, len(seen))
	for s := range seen {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

// Model returns the model named for a runtime, if any.
func (c *Config) Model(runtime string) (string, bool) {
	if c == nil {
		return "", false
	}
	v, ok := c.models[NormalizeID(runtime)]
	return v, ok
}

// Version returns the fixture version named for `<ID>_<RUNTIME>`, if any.
func (c *Config) Version(machine, runtime string) (string, bool) {
	if c == nil {
		return "", false
	}
	v, ok := c.versions[NormalizeID(machine)+"_"+NormalizeID(runtime)]
	return v, ok
}

// ResolveMachines maps the machine ids the service reported to their
// configuration. Two ids that normalise to the same key is a configuration
// error: their fields cannot be told apart, so half a run would silently use
// the wrong machine's settings.
func (c *Config) ResolveMachines(ids []string) (map[MachineID]MachineConfig, error) {
	seen := map[string]string{}
	out := make(map[MachineID]MachineConfig, len(ids))
	for _, id := range ids {
		key := NormalizeID(id)
		if other, dup := seen[key]; dup && other != id {
			return nil, fmt.Errorf("machine ids %q and %q share the environment key %q", other, id, key)
		}
		seen[key] = id
		out[MachineID(id)] = c.Machine(id)
	}
	return out, nil
}

func splitCSV(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// ExpandHome resolves a leading `~/` against home. An empty home leaves the
// path unchanged, which surfaces as a plain not-found later, not a crash.
func ExpandHome(path, home string) string {
	if home == "" {
		return path
	}
	if path == "~" {
		return home
	}
	if strings.HasPrefix(path, "~/") {
		return filepath.Join(home, path[2:])
	}
	return path
}
