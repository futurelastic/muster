package main

import "fmt"

// envkeys.go is the one place this repository lists every environment variable
// the muster binary reads: its name, the class of variable it is, and a
// reference to the issue or release that makes it what it is (muster #675).
//
// It is the source of truth for two readers. `muster doctor`'s env.overrides row
// judges the environment against it, and issue #676 prints an escape hatch's
// issue and the version that fixed it from it. envkeys_test.go fails the build
// when the binary reads a FLEET_* name this table does not carry, so the table
// cannot drift from the code the way a hand-maintained list would.
//
// It is the *binary's* variables only. A variable a test reads to gate an
// integration run (FLEET_TMUX_INTEGRATION, FLEET_OPENCODE_INTEGRATION) is not a
// setting of a running service and is deliberately absent; the drift test scans
// non-test sources for exactly that reason.
//
// Classes:
//
//   - envLayout    where the service's files live. The install owns these
//     values: a unit that chdirs one is reset, and install.md says so.
//     The one class the pass row does not list.
//   - envOrdinary  an ordinary setting the operator may set.
//   - envEscape    a variable that works around an open problem and is meant to
//     go away once it is fixed. It names the issue that makes it
//     temporary, and (once the fix has landed) the version in which
//     it stopped being needed.
//   - envRetired   read by an older service and not read by this one. It names
//     the version that stopped reading it.
type envClass int

const (
	envLayout envClass = iota
	envOrdinary
	envEscape
	envRetired
)

// label is the class as a reader of `service install`'s carried-key report sees
// it (muster #676): the words the issue and docs/install.md use. A name no row
// carries is not one of these; the caller reports it as "unknown".
func (c envClass) label() string {
	switch c {
	case envLayout:
		return "layout"
	case envEscape:
		return "escape-hatch"
	case envRetired:
		return "retired"
	default:
		return "ordinary"
	}
}

// envKey is one variable in the table. Values are never carried here: a note is
// a paste-safe description, and the row that reads this prints a value only for
// an escape hatch (envEscape), which is the only class the issue says may hold
// nothing sensitive.
type envKey struct {
	Name  string
	Class envClass
	// Note is a one-line, paste-safe description (no value, no path).
	Note string
	// Issue is the muster issue this key is tied to, or 0 for none. For an
	// escape hatch it is the issue that makes the workaround temporary.
	Issue int
	// Since is the release that stopped reading a retired key; empty otherwise.
	Since string
	// Fixed is the release in which the problem an escape hatch works around
	// was fixed, so the key is no longer needed (issue #676 prints it). Empty
	// while the problem is still open.
	Fixed string
}

// envKeys is every FLEET_* the binary reads, plus the retired keys it still
// recognises to warn about. Keep it sorted by name: the drift test and a reader
// both walk it in order.
var envKeys = []envKey{
	{Name: "FLEET_ADDR", Class: envOrdinary, Note: "listen address, or a comma-separated list of them", Issue: 492},
	// FLEET_ALLOW_MUTATIONS and FLEET_ALLOW_RELAY are reported by the
	// local.mutations row (which is the row that knows whether a principal table
	// decides), so env.overrides lists them as ordinary and never warns twice.
	{Name: "FLEET_ALLOW_MUTATIONS", Class: envOrdinary, Note: "single-token mode only; reported by local.mutations"},
	{Name: "FLEET_ALLOW_RELAY", Class: envOrdinary, Note: "single-token mode only; reported by local.mutations"},
	{Name: "FLEET_AUTO_CLOSE", Class: envOrdinary, Note: "close a done or idle-leased session; off turns it off", Issue: 694},
	{Name: "FLEET_CAPTURE_IDLE_AFTER", Class: envOrdinary, Note: "a pane quiet this long is not read again until it moves"},
	{Name: "FLEET_CAPTURE_IDLE_MAX", Class: envOrdinary, Note: "upper bound on the quiet-pane read reuse window"},
	{Name: "FLEET_CAPTURE_LINES", Class: envOrdinary, Note: "scrollback lines a capture takes"},
	{Name: "FLEET_CONFIG", Class: envLayout, Note: "principal table the service loads; the install owns its value"},
	{Name: "FLEET_CREDENTIAL_PATH", Class: envOrdinary, Note: "a credential file to read the token from"},
	{Name: "FLEET_DELIVERY_MODULES", Class: envOrdinary, Note: "external delivery modules to load, by name", Issue: 185},
	{Name: "FLEET_DELIVERY_MODULE_ENV", Class: envOrdinary, Note: "extra names a delivery module's child inherits", Issue: 185},
	{Name: "FLEET_DONE_IDLE", Class: envOrdinary, Note: "how long a done session may be quiet before it is closed", Issue: 694},
	{Name: "FLEET_INBOX_INDEX", Class: envRetired, Note: "the inbox input route's index; the route is gone", Since: "v0.28.1", Issue: 600},
	{Name: "FLEET_LOG_FILE", Class: envOrdinary, Note: "log file the Windows scheduled task appends to"},
	{Name: "FLEET_MACHINE", Class: envOrdinary, Note: "this machine's id, the name its peers use"},
	{Name: "FLEET_MODULES_DIR", Class: envOrdinary, Note: "where delivery-module executables are looked up", Issue: 185},
	{Name: "FLEET_OPENCODE_ADOPT", Class: envOrdinary, Note: "what a restart does to an opencode runtime still running", Issue: 576},
	{Name: "FLEET_OPENCODE_BIN", Class: envOrdinary, Note: "absolute path to the opencode binary"},
	{Name: "FLEET_OPENCODE_IDLE_STOP", Class: envOrdinary, Note: "stop an idle opencode runtime after this long"},
	{Name: "FLEET_OPENCODE_LIST_BUDGET", Class: envOrdinary, Note: "bound on the work of one opencode list read"},
	{Name: "FLEET_OPENCODE_MEMORY_BUDGET", Class: envOrdinary, Note: "memory bound across all opencode sessions", Issue: 554},
	{Name: "FLEET_OPENCODE_MEMORY_LIMIT", Class: envOrdinary, Note: "memory bound on one opencode session", Issue: 534},
	{Name: "FLEET_OPENCODE_PATH", Class: envOrdinary, Note: "extra directories an opencode runtime may read"},
	{Name: "FLEET_OPENCODE_PROVIDERS", Class: envOrdinary, Note: "the providers, and models, a session may use", Issue: 401},
	{Name: "FLEET_OPENCODE_RESUME_GAP", Class: envOrdinary, Note: "gap before an opencode session is resumed"},
	{Name: "FLEET_OPENCODE_RESUME_PARALLEL", Class: envOrdinary, Note: "how many opencode sessions resume at once"},
	{Name: "FLEET_OPENCODE_SANDBOX_READ", Class: envOrdinary, Note: "extra read paths inside an opencode sandbox"},
	{Name: "FLEET_PEERS", Class: envOrdinary, Note: "the federation peers, as name and address (may hold credentials)"},
	{Name: "FLEET_PROCESS_SESSIONS_ROOT", Class: envOrdinary, Note: "where a terminal session's process records live"},
	{Name: "FLEET_RECORD_ROOT", Class: envOrdinary, Note: "where a terminal session's conversation records live"},
	{Name: "FLEET_RUNTIME", Class: envOrdinary, Note: "the primary local runtime; none, tmux or stub"},
	{Name: "FLEET_RUNTIME_OPENCODE", Class: envOrdinary, Note: "1 switches the opencode runtime on"},
	{Name: "FLEET_SESSION_CPU_QUOTA", Class: envOrdinary, Note: "CPU limit of the session runtimes' slice; read by service install", Issue: 706},
	{Name: "FLEET_SESSION_MEMORY_HIGH", Class: envOrdinary, Note: "memory limit of the session runtimes' slice; read by service install", Issue: 706},
	{Name: "FLEET_SESSION_SLICE", Class: envOrdinary, Note: "systemd slice session runtimes start in; empty turns it off", Issue: 706},
	{Name: "FLEET_STALL_AFTER", Class: envOrdinary, Note: "quiet time after which a session is called stalled"},
	{Name: "FLEET_STATE_DIR", Class: envLayout, Note: "the state directory; the install owns its value"},
	{Name: "FLEET_TASK_NAME", Class: envOrdinary, Note: "the Windows scheduled task doctor looks for"},
	{Name: "FLEET_TMUX_ALLOW_DESKTOP_SERVER", Class: envOrdinary, Note: "1 allows a server started outside a Background session"},
	{Name: "FLEET_TMUX_BIN", Class: envOrdinary, Note: "absolute path to the multiplexer binary", Issue: 483},
	{Name: "FLEET_TMUX_COMMAND_CHANNEL", Class: envEscape, Note: "off puts every multiplexer read back on its own process", Issue: 543, Fixed: "v0.23.2"},
	{Name: "FLEET_TMUX_FIXED_IDS", Class: envOrdinary, Note: "on gives new terminal sessions a fixed id apart from their name", Issue: 873},
	{Name: "FLEET_TMUX_SANDBOX", Class: envOrdinary, Note: "off stops the terminal runtime offering a sandbox", Issue: 438},
	{Name: "FLEET_TMUX_SERVER", Class: envOrdinary, Note: "overrides the multiplexer server name"},
	{Name: "FLEET_TOKEN", Class: envOrdinary, Note: "the shared secret in single-token mode (may hold a credential)"},
	{Name: "FLEET_TRUST_ROOTS", Class: envOrdinary, Note: "folders whose working copies are vouched for", Issue: 469},
	{Name: "FLEET_TRUST_SEED_INTERVAL", Class: envOrdinary, Note: "how often the trust-seed pass runs"},
	{Name: "FLEET_TRUST_STATE_PATH", Class: envOrdinary, Note: "the task key file the trust seeder keeps"},
}

// envKeyByName looks a variable up in envKeys. Built once from the slice so the
// two cannot disagree.
var envKeyByName = func() map[string]envKey {
	m := make(map[string]envKey, len(envKeys))
	for _, k := range envKeys {
		m[k.Name] = k
	}
	return m
}()

// envRefs collects the distinct issue numbers a set of keys is tied to, in the
// order the keys are given, for a row's Refs.
func envRefs(keys []envKey) []int {
	var refs []int
	seen := map[int]bool{}
	for _, k := range keys {
		if k.Issue != 0 && !seen[k.Issue] {
			seen[k.Issue] = true
			refs = append(refs, k.Issue)
		}
	}
	return refs
}

// retiredKeyWarnings returns the start-up warning for every retired key the
// environment still sets, in the table's order (muster #677). It walks envKeys,
// so a key moved to envRetired warns from here without a second edit: every
// future retirement gets the warning for free. A key set to the empty string is
// not "set" and is silent, the same rule the doctor row uses.
func retiredKeyWarnings(getenv func(string) string) []string {
	var out []string
	for _, k := range envKeys {
		if k.Class != envRetired || getenv(k.Name) == "" {
			continue
		}
		out = append(out, retiredKeyWarning(k))
	}
	return out
}

// retiredKeyWarning renders one set retired key's start-up line. It names the
// key, the release that stopped reading it and the issue that retired it — never
// its value, which may be a path or a credential.
func retiredKeyWarning(k envKey) string {
	line := fmt.Sprintf("muster: %s is set but ignored since %s", k.Name, k.Since)
	if k.Issue != 0 {
		line += fmt.Sprintf(" (#%d)", k.Issue)
	}
	return line + " — remove it from the unit"
}
