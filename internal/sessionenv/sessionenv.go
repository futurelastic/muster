// Package sessionenv is the machine-declared environment every driver that
// starts a session process shares (muster issue #94): an operator names, once,
// the variables this machine's sessions always carry and where their values
// are read from, instead of every caller passing the same variable on every
// create forever.
//
// It lives in its own package, not in a driver, because more than one driver
// applies it — the terminal-multiplexer driver and the opencode driver both
// start a process per session — and "which variable wins, and when a create is
// refused" must be one answer, not two that drift.
//
// # Why provisioning runs where a session starts
//
// A create aimed at this machine can arrive two ways: served locally, or
// relayed here by a peer that merely forwards the request body — env
// included — verbatim. Provisioning in the HTTP handler would run on every
// request THIS SERVICE HANDLES, including one it is only relaying onward to a
// THIRD machine, which would read this machine's files and ship the value over
// the network to a session that will run somewhere else entirely.
// "Per-machine identity" has to mean the machine that runs the session, so
// Provision is called from a driver's Create, after the relay decision has
// already been made.
//
// # Why the declaration is loaded once and the value is not
//
// The list of entries — which variables, from which files, required or not,
// scoped to what — is machine configuration, read at daemon start. The VALUE
// behind each entry is not cached alongside it: it is read fresh from FromFile
// on every Provision. Caching it at startup would silently defeat credential
// rotation — rotate the file, and every session created afterward would keep
// receiving the old value until somebody restarted the service. Reading per
// create means a rotation takes effect on the very next session.
package sessionenv

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/sandbox"
	"github.com/futurelastic/muster/internal/sessioncred"
)

// Scope narrows which sessions one Entry applies to.
//
// The zero value matches every session on this machine, on every runtime this
// machine registers — including a runtime registered later. Agents and Markers
// are the escape hatch for the session that must deliberately act as something
// other than the configured identity, so that exception costs an operator a
// configuration edit rather than a code change and a deploy. Runtimes is the
// other kind of narrowing: it says which runtime's sessions may carry the
// variable at all, which an operator needs for a credential that belongs to one
// runtime and must not reach another.
//
// The axes combine as Runtimes AND (Agents OR Markers). An empty axis means
// "any". The agents-or-markers pair kept the meaning it had before Runtimes
// existed; Runtimes is a gate in front of it, never a third alternative.
// ExceptUnder is the one axis that takes sessions away, and it wins over all
// three (muster #885).
type Scope struct {
	// Runtimes matches the runtime the session is created on — the id of the
	// driver serving the create, not a hint the caller sent (a caller that
	// supplied none still gets a session on the default runtime).
	Runtimes []string
	// Agents matches SessionSpec.Agent, and the name of SessionSpec.AgentSpec
	// (muster #509): a portable definition names the persona the same way a
	// named agent does, so a scope written for one reaches the other.
	Agents []string
	// Markers matches SessionSpec.Marker.
	Markers []string
	// ExceptUnder takes out of the scope every session whose working folder is
	// one of these folders or below it (muster #885). The paths are absolute
	// (Validate) and compared as folders, after symbolic links are resolved.
	//
	// Only a sessionEnv entry reads it from the configuration. The create policy,
	// the credential rule and the operator's tool servers share this type and
	// refuse the key: their overlap checks do not weigh it.
	ExceptUnder []string
}

// Matches reports whether a session created by the driver for runtime, with
// spec, falls inside the scope. A scope naming no axis matches everything — the
// common case, an operator declaring an identity for the whole machine rather
// than carving out a runtime or an agent.
//
// runtime is passed by the driver rather than read from spec.Runtime: that
// field is the caller's own hint and is empty precisely when the caller took
// the default, which is the case a credential must be correctly withheld or
// delivered for. A scope naming Runtimes never matches an empty runtime —
// withheld rather than delivered when the runtime is not known.
func (s Scope) Matches(runtime fleet.RuntimeId, spec fleet.SessionSpec) bool {
	return s.ReachesRuntime(runtime) && s.selects(spec) && !s.excludes(spec.Cwd)
}

// selects is the agents-or-markers pair.
func (s Scope) selects(spec fleet.SessionSpec) bool {
	if len(s.Agents) == 0 && len(s.Markers) == 0 {
		return true
	}
	for _, a := range s.Agents {
		if string(spec.Agent) == a {
			return true
		}
		if spec.AgentSpec != nil && spec.AgentSpec.Name == a {
			return true
		}
	}
	for _, m := range s.Markers {
		if spec.Marker == m {
			return true
		}
	}
	return false
}

// excludes reports whether ExceptUnder takes a session with working folder cwd
// out of the scope.
//
// No folder is not an excluded one: the sign-in, status and proof runs provision
// for no session and name none, and every create is refused without one before
// it starts anything. A folder that is named but cannot be resolved (relative,
// missing, unreadable) is excluded, because the service cannot show that it lies
// outside.
//
// The path is asked twice when it holds "..": as the kernel resolves it, and as a
// shell's "cd" does, which drops ".." from the text before it follows a link.
// Either one inside an excluded folder is enough.
func (s Scope) excludes(cwd fleet.AbsolutePath) bool {
	if len(s.ExceptUnder) == 0 || cwd == "" {
		return false
	}
	if !filepath.IsAbs(string(cwd)) {
		return true
	}
	for _, spelling := range []string{string(cwd), filepath.Clean(string(cwd))} {
		folder, err := filepath.EvalSymlinks(spelling)
		if err != nil {
			return true
		}
		for _, except := range s.ExceptUnder {
			// The same directory, or an ancestor of it: asked of the directories,
			// so another letter case on a volume that ignores case is still caught.
			if sandbox.CoversHome(except, folder) {
				return true
			}
		}
	}
	return false
}

// ReachesRuntime reports whether the scope lets a session on runtime carry the
// entry at all, whatever the agent or marker: the Runtimes axis alone, which is
// the part of the scope a per-runtime listing can answer (muster #497). The same
// rule Matches applies first: a scope naming no runtime reaches every one, and a
// scope naming some never reaches an empty runtime id.
func (s Scope) ReachesRuntime(runtime fleet.RuntimeId) bool {
	if len(s.Runtimes) == 0 {
		return true
	}
	for _, r := range s.Runtimes {
		if runtime != "" && string(runtime) == r {
			return true
		}
	}
	return false
}

// The values an Entry's FromSession may take (muster issue #326).
const (
	// SessionRef exports the session's own ref in the form the /v1 paths and
	// peers use: "<machine>/<id>".
	SessionRef = "ref"
	// SessionID exports the bare session id.
	SessionID = "id"
)

// AgentPlaceholder is the one placeholder a fromFile may carry (muster #647):
// the literal "{agent}", replaced with the session's own agent name at create
// time so one entry reads a different file for each agent. It is the only
// placeholder allowed — any other brace in a fromFile is refused at startup —
// and it must leave an absolute path once it is filled.
const AgentPlaceholder = "{agent}"

// AgentName is the session's agent, the value the placeholder resolves to and
// the same value Scope.Matches reads: SessionSpec.Agent, or the name of
// SessionSpec.AgentSpec when no named agent was given. It returns "" for a
// session that names neither.
func AgentName(spec fleet.SessionSpec) string {
	if spec.Agent != "" {
		return string(spec.Agent)
	}
	if spec.AgentSpec != nil {
		return spec.AgentSpec.Name
	}
	return ""
}

// TemplatedFromFile reports whether fromFile carries the agent placeholder.
func TemplatedFromFile(fromFile string) bool {
	return strings.Contains(fromFile, AgentPlaceholder)
}

// ResolveFromFile fills fromFile's placeholder with agent, the path a create
// with that agent reads. It does not check the agent's shape; see SafeAgentName.
func ResolveFromFile(fromFile, agent string) string {
	return strings.ReplaceAll(fromFile, AgentPlaceholder, agent)
}

// SafeAgentName reports whether name is one safe path segment: a letter or digit
// first, then letters, digits, dot, dash or underscore, with no "..". A name
// that is not is withheld rather than substituted, so an agent name can never
// walk out of the folder the entry reads from, whatever a caller sent.
func SafeAgentName(name string) bool {
	if name == "" || strings.Contains(name, "..") {
		return false
	}
	for i, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '.' || r == '_' || r == '-':
			if i == 0 {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// fromFileForForm returns fromFile with the agent placeholder replaced by a
// stand-in, for the absolute-path check Validate makes before any agent exists,
// and reports whether the entry is templated. A brace that is not an exact
// {agent} is refused: the placeholder is the only one a fromFile may carry.
func fromFileForForm(fromFile string) (filled string, templated bool, err error) {
	if !strings.ContainsAny(fromFile, "{}") {
		return fromFile, false, nil
	}
	parts := strings.Split(fromFile, AgentPlaceholder)
	for _, p := range parts {
		if strings.ContainsAny(p, "{}") {
			return "", false, errors.New(
				"contains a brace that is not the {agent} placeholder, which is the only one a fromFile may carry")
		}
	}
	return strings.Join(parts, "x"), true, nil
}

// Entry is one operator-declared variable this machine's sessions should
// carry: read from FromFile at create time rather than at daemon start, or
// taken from the session's own identity (FromSession). Exactly one source.
type Entry struct {
	// Name is the variable name a session process will see. Validated at
	// startup by Validate, not on every create, so a typo is a message an
	// operator reads once, not a refusal every later caller meets.
	Name string
	// FromFile is an absolute path, by the host's own rule (filepath.IsAbs: a
	// leading "/" on Unix, a drive or UNC root on Windows), read fresh on every
	// Provision. It may carry the {agent} placeholder (muster #647), which
	// resolves to the session's own agent so one entry reads a different file
	// per agent; the placeholder is the only one allowed and the path must still
	// be absolute once it is filled. Never staged, logged, or placed in an argv.
	FromFile string
	// FromSession is the other source (muster issue #326): the created
	// session's own identity, SessionRef or SessionID. A tool running inside a
	// session often has to name that session to a third party that will later
	// answer back through this API, and the id is known only to the service
	// that mints it — the create's env cannot carry it, because the caller
	// learns the id only from the create's answer.
	//
	// The value is delivered like every other: staged, never on a command line,
	// and the scope and precedence rules apply unchanged. It is always
	// available where the driver knows the id before the process starts, so
	// Required here only decides whether a caller-supplied value is refused.
	FromSession string
	// Required makes a missing, unreadable or empty FromFile refuse the
	// create rather than omit the variable. An entry that is not required is
	// omitted without a word only when its file does not exist; a file that is
	// there and unusable is reported (see ProvisionReport). Per entry rather than a
	// machine-wide switch, because both answers are legitimate for different
	// variables on the same machine.
	Required bool
	// AppliesTo scopes this entry. See Scope.
	AppliesTo Scope
}

// Validate checks every entry's shape once, at startup, so a misconfiguration
// is a message an operator reads at daemon start rather than a create-time
// refusal every later caller meets.
//
// knownRuntimes is the set of runtime ids this build can register. It is a
// parameter, not something Validate looks up, because the drivers do not exist
// yet when the configuration is first checked — and it is the ids the build
// KNOWS, not the ones that happen to be running, so one configuration file
// shared across machines does not become a startup failure on a machine that
// has an optional runtime switched off. An entry naming an id outside the set
// is a typo. A nil set skips that check, for a caller that only wants the
// shape.
//
// A name may be declared more than once only across entries whose runtime
// scopes are disjoint (muster issue #365; see runtimesDisjoint). That is what
// lets Provision stay a plain loop: after Validate, at most one entry of a
// given name is in scope for any session, so no precedence between entries of
// one name exists to be decided.
func Validate(entries []Entry, knownRuntimes []fleet.RuntimeId) error {
	// seen holds, per name, the runtime scope of every entry already accepted
	// under it — what a later entry with the same name is compared against.
	seen := make(map[string][][]string, len(entries))
	for _, e := range entries {
		if !ValidName(e.Name) {
			return fmt.Errorf("sessionEnv: %q is not a usable variable name "+
				"(letters, digits and underscore, not starting with a digit)", e.Name)
		}
		// muster #637: MUSTER_SESSION_TOKEN_FILE carries the PATH of a session's
		// own credential file and is set by the driver that starts it. An
		// operator entry for it would either overwrite that with a value no
		// session holds the token for, or hand every session the same file.
		// Refused at load, case-insensitively, whether or not the setting is on.
		if strings.EqualFold(e.Name, sessioncred.EnvName) {
			return fmt.Errorf("sessionEnv: %q is reserved by muster for the session's own credential", e.Name)
		}
		if strings.HasPrefix(e.Name, WrapperPrefix) {
			return fmt.Errorf("sessionEnv: %q is reserved by muster: names beginning %q are the create wrapper's own", e.Name, WrapperPrefix)
		}
		switch {
		case e.FromFile != "" && e.FromSession != "":
			return fmt.Errorf("sessionEnv: %q declares both fromFile and fromSession; "+
				"an entry has exactly one source", e.Name)
		case e.FromFile == "" && e.FromSession == "":
			return fmt.Errorf("sessionEnv: %q has no source; declare fromFile or fromSession", e.Name)
		case e.FromSession != "":
			if e.FromSession != SessionRef && e.FromSession != SessionID {
				return fmt.Errorf("sessionEnv: %q's fromSession %q must be %q or %q",
					e.Name, e.FromSession, SessionRef, SessionID)
			}
		default:
			// The host's rule, not a leading "/": a Windows path has no such
			// prefix, so the Unix-only test refused every fromFile there
			// (muster issue #386). A relative path is refused on every host.
			// The form is judged with the {agent} placeholder filled, so a
			// path whose absoluteness depends only on the agent is judged the
			// same as any other (#647).
			filled, _, err := fromFileForForm(e.FromFile)
			if err != nil {
				return fmt.Errorf("sessionEnv: %q's fromFile %q %v", e.Name, e.FromFile, err)
			}
			if !filepath.IsAbs(filled) {
				return fmt.Errorf("sessionEnv: %q's fromFile %q must be an absolute path", e.Name, e.FromFile)
			}
		}
		// Two entries for the same name would leave "which one wins"
		// unanswered — refused here rather than resolved by iteration order,
		// which would make the answer depend on how the config file happened
		// to list them. The one exception is a pair that provably cannot both
		// reach a session; see runtimesDisjoint.
		for _, prev := range seen[e.Name] {
			if !runtimesDisjoint(prev, e.AppliesTo.Runtimes) {
				return fmt.Errorf("sessionEnv: %q is declared more than once", e.Name)
			}
		}
		seen[e.Name] = append(seen[e.Name], e.AppliesTo.Runtimes)
		for _, p := range e.AppliesTo.ExceptUnder {
			// A relative path would be read against whatever folder the service
			// happens to run in, and an exclusion that names the wrong folder is
			// a variable delivered where it was to be withheld.
			if !filepath.IsAbs(p) {
				return fmt.Errorf("sessionEnv: %q's appliesTo.exceptUnder %q must be an absolute path", e.Name, p)
			}
		}
		for _, r := range e.AppliesTo.Runtimes {
			// An empty id would never match anything, so the entry would be
			// silently inert — the same fault a typo is, caught the same way.
			if r == "" {
				return fmt.Errorf("sessionEnv: %q's appliesTo.runtimes has an empty runtime id", e.Name)
			}
			if knownRuntimes != nil && !containsRuntime(knownRuntimes, r) {
				return fmt.Errorf("sessionEnv: %q's appliesTo.runtimes names %q, which is not a "+
					"runtime this service has (want one of: %s)", e.Name, r, joinRuntimes(knownRuntimes))
			}
		}
	}
	return nil
}

// runtimesDisjoint reports whether two entries carrying the same variable name
// can be allowed side by side (muster issue #365): both must name
// appliesTo.runtimes, and the two lists must share no runtime id.
//
// That is the only case where it is decidable from the configuration alone that
// no session can match both. Scope.Matches gates every entry on the runtime
// serving the create, and a session is created on exactly one runtime, so two
// entries whose runtime lists share no id are never both in scope — "which one
// wins" has no second candidate, and no order of the file can matter.
//
// Anything weaker is refused. An entry with no runtime list reaches every
// runtime, so it overlaps every other. Separating the entries by agents or
// markers alone proves nothing: an agent or a marker can be carried by a
// session on either runtime, so one session could match both.
func runtimesDisjoint(a, b []string) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	for _, x := range a {
		for _, y := range b {
			if x == y {
				return false
			}
		}
	}
	return true
}

func containsRuntime(known []fleet.RuntimeId, id string) bool {
	for _, k := range known {
		if string(k) == id {
			return true
		}
	}
	return false
}

func joinRuntimes(known []fleet.RuntimeId) string {
	names := make([]string, len(known))
	for i, k := range known {
		names[i] = string(k)
	}
	return strings.Join(names, ", ")
}

// WrapperPrefix begins the names of the create wrapper's own shell variables
// (muster #836). A caller's or an operator's variable of one of those names
// would be read by the wrapper as its own state, and could be printed by it, so
// none is accepted.
const WrapperPrefix = "fleet_env_"

// ValidName reports whether name is usable as an environment variable name:
// letters, digits and underscore, not starting with a digit.
func ValidName(name string) bool {
	if name == "" {
		return false
	}
	for i, r := range name {
		switch {
		case r == '_':
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z':
		case r >= '0' && r <= '9':
			if i == 0 {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// Provision merges this machine's declared identity into spec.Env, and is
// where muster issue #94's precedence table is implemented:
//
//   - required entry, caller silent           → configuration provides it
//   - required entry, caller supplies ANY value → refuse, uncompared
//   - non-required entry, caller supplies a value → the caller wins
//   - non-required entry, caller silent          → configuration provides it
//
// A session outside an entry's AppliesTo scope never meets that entry at all:
// not provisioned, not required, not compared against.
//
// runtime is the id of the driver doing the provisioning — the runtime this
// session is being created on. It is what AppliesTo.Runtimes is matched
// against; see Scope.Matches for why it is not read from spec.
//
// sessionID is the id the session being created will have, for the entries that
// export it (FromSession). A driver that cannot know it before the process
// starts passes "" and must refuse such entries at construction
// (CheckSessionSource); a "" that reaches here anyway makes a required entry an
// unsupported-on-this-machine refusal and leaves an optional one unset, never a
// value that names no session.
//
// skip, when non-nil, is asked about each in-scope entry name and drops the
// entry entirely (neither read nor required) when it returns true — a driver
// whose delivery module owns a variable's namespace says so here.
//
// # A required entry never compares a caller's value against the configured one — this was an equality oracle
//
// A caller holding only the create grant could otherwise supply a CANDIDATE
// value for a variable it has no read access to and learn, from whether the
// create succeeded or was refused, whether the candidate matched the configured
// secret. So a required entry refuses ANY caller-supplied value for that name,
// without reading the configured file and without comparing — the read and the
// comparison are what made the outcome depend on the secret, so both are
// skipped entirely rather than performed and then discarded, which would
// reopen the same oracle as a timing difference. The refusal message says only
// that the name is required on this machine and must be omitted.
//
// # Which refusal is which kind
//
//   - The CALLER supplied a value for a name a required entry owns.
//     Correctable by the caller — omit the field — so this returns a bare
//     error, which the HTTP layer maps to "invalid" / 400.
//   - This MACHINE cannot back a required entry: the file is missing,
//     unreadable, or empty. No correction to the request fixes it, so it is a
//     typed *fleet.Error with Kind ErrorUnsupported (501), and the message
//     addresses the operator, not the caller.
//
// # An optional entry whose file is present but unusable is reported, not hidden
//
// An optional entry is allowed to be absent. A file that does not exist is the
// ordinary reason, and stays quiet. A file that is there and unusable — an empty
// one, one with an interior newline or a NUL, one the service cannot read — is an
// operator mistake that otherwise surfaces only as a downstream symptom, because
// the create goes ahead without the variable (muster #487). ProvisionReport
// returns one Notice for each, and every driver that provisions must say so;
// Provision drops the list and is for a caller that has nowhere to say it.
func Provision(entries []Entry, spec fleet.SessionSpec, machine fleet.MachineId, runtime fleet.RuntimeId, sessionID string, skip func(name string) bool) (map[string]string, error) {
	env, _, err := ProvisionReport(entries, spec, machine, runtime, sessionID, skip)
	return env, err
}

// Notice is one optional fromFile entry that Provision left out although its
// file is there (muster #487), or a templated entry it withheld because the
// session's agent name was not one safe path segment (muster #647). It carries
// the variable's name and a reason that names neither the file's path nor its
// value: both are safe to log and to show in the doctor.
type Notice struct {
	// Name is the variable the session started without.
	Name string
	// Reason says what is wrong with the file, in a form that holds no path and
	// none of the value. Set only when AgentUnsafe is false.
	Reason string
	// AgentUnsafe marks a templated entry withheld because the session's agent
	// name is not one safe path segment, rather than because a file is unusable.
	// The entry is left out whatever the session's scope, and Reason stays empty.
	AgentUnsafe bool
}

// String is the one log line a create writes for the notice.
func (n Notice) String() string {
	if n.AgentUnsafe {
		return fmt.Sprintf("sessionEnv %s is templated on the agent's name, and this session's "+
			"agent is not one safe path segment (a letter or digit first, then letters, digits, "+
			"dot, dash or underscore, with no \"..\"): the entry is left out, and the session "+
			"starts without it", n.Name)
	}
	return fmt.Sprintf("sessionEnv %s is optional and its fromFile is unusable (%s): the session starts without it; "+
		"a fromFile value must be one line, or one valid JSON document", n.Name, n.Reason)
}

// ProvisionReport is Provision plus the notices an operator needs to hear: the
// optional fromFile entries skipped because their file is present but unusable.
// A file that does not exist is not one; see Provision.
func ProvisionReport(entries []Entry, spec fleet.SessionSpec, machine fleet.MachineId, runtime fleet.RuntimeId, sessionID string, skip func(name string) bool) (map[string]string, []Notice, error) {
	if len(entries) == 0 {
		return spec.Env, nil, nil
	}

	var notices []Notice
	var merged map[string]string
	for _, entry := range entries {
		if !entry.AppliesTo.Matches(runtime, spec) {
			continue
		}
		if skip != nil && skip(entry.Name) {
			continue
		}

		// A templated entry resolves to the session's own agent (muster #647).
		// A session naming no agent has no file to read, so the entry is skipped
		// even when required — an omission, never a refusal, and decided before
		// the required-entry caller check below so a caller-supplied value is
		// not refused for a name that could not be provisioned. A name that is
		// not one safe path segment is withheld for the same reason: it can
		// never be substituted into a path, and the create goes on without it.
		path := entry.FromFile
		if TemplatedFromFile(entry.FromFile) {
			agent := AgentName(spec)
			if agent == "" {
				continue
			}
			if !SafeAgentName(agent) {
				notices = append(notices, Notice{Name: entry.Name, AgentUnsafe: true})
				continue
			}
			path = ResolveFromFile(entry.FromFile, agent)
		}

		_, callerSet := spec.Env[entry.Name]

		// A required entry refuses ANY caller-supplied value for this name,
		// before the configured file is read and without ever comparing.
		if entry.Required && callerSet {
			return nil, nil, fmt.Errorf(
				"create: env %s is required on this machine and must be omitted from the "+
					"request; this machine provides its own value for it",
				entry.Name)
		}

		var value string
		var err error
		source := path
		if entry.FromSession != "" {
			source = "the session's own " + entry.FromSession
			value, err = sessionValue(entry.FromSession, machine, sessionID)
		} else {
			value, err = readFile(path)
		}
		if err != nil {
			if !entry.Required {
				// Not required, so the create goes on without the variable (§94). A
				// file that does not exist is the legitimate way to be absent and
				// stays quiet; a file that is there and unusable is reported
				// (muster #487). Nothing is said when the caller supplied its own
				// value: the session has the variable, and "the session starts
				// without it" would not be true.
				if entry.FromFile != "" && !callerSet {
					if absent, reason := fileProblem(err); !absent {
						notices = append(notices, Notice{Name: entry.Name, Reason: reason})
					}
				}
				continue
			}
			return nil, nil, &fleet.Error{
				Kind: fleet.ErrorUnsupported,
				Message: fmt.Sprintf(
					"create: sessionEnv %q is required on this machine but could not be "+
						"provisioned from %s: %v — an operator must repair that; "+
						"retrying this create will not help until they do",
					entry.Name, source, err),
				Machine: machine,
			}
		}

		if callerSet {
			// Only reachable when the entry is NOT required. "The caller
			// wins": the caller's own value is already in spec.Env/merged.
			continue
		}

		if merged == nil {
			merged = make(map[string]string, len(spec.Env)+len(entries))
			for k, v := range spec.Env {
				merged[k] = v
			}
		}
		merged[entry.Name] = value
	}

	if merged == nil {
		return spec.Env, notices, nil
	}
	return merged, notices, nil
}

// sessionValue is a FromSession entry's value. Validated shape-wise at startup,
// so the only runtime failure is an id the driver did not have.
func sessionValue(kind string, machine fleet.MachineId, sessionID string) (string, error) {
	if sessionID == "" {
		return "", errors.New("this driver does not know the session's id before it starts")
	}
	if kind == SessionID {
		return sessionID, nil
	}
	return string(machine) + "/" + sessionID, nil
}

// CheckSessionSource refuses, for a driver that only learns a session's id
// after its process has started, any entry that exports the session's own
// identity and could reach that driver's sessions — the variable could not be
// set, and a silently missing identity is the failure this configuration exists
// to prevent. runtime is the driver's own runtime id; an entry scoped to other
// runtimes does not reach it and is accepted.
func CheckSessionSource(entries []Entry, runtime fleet.RuntimeId) error {
	for _, e := range entries {
		if e.FromSession == "" {
			continue
		}
		reaches := len(e.AppliesTo.Runtimes) == 0
		for _, r := range e.AppliesTo.Runtimes {
			if r == string(runtime) {
				reaches = true
			}
		}
		if reaches {
			return fmt.Errorf("sessionEnv %q exports the session's own %s, which the %s runtime "+
				"cannot do (it learns the id only after the process starts); scope the entry with "+
				"appliesTo.runtimes to the runtimes that can", e.Name, e.FromSession, runtime)
		}
	}
	return nil
}

// CheckEnv rejects what a line-oriented staging format cannot carry
// faithfully: a name that is not a usable variable name, or a value containing
// a newline or NUL (which would arrive as a second, fabricated variable).
func CheckEnv(env map[string]string) error {
	for name, value := range env {
		if !ValidName(name) {
			return fmt.Errorf("env: %q is not a usable variable name "+
				"(letters, digits and underscore, not starting with a digit)", name)
		}
		if strings.ContainsAny(value, "\n\x00") {
			return fmt.Errorf("env: the value of %s contains a newline or NUL, which a "+
				"session's environment cannot carry without inventing a second variable", name)
		}
	}
	return nil
}

// readFile reads and bounds-checks one configured value. The bound is the same
// one CheckEnv enforces on a caller's own values, checked HERE so a bound
// violation in a configured value is reported as this machine's problem (501),
// not folded into a caller's 400.
func readFile(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	value := strings.TrimRight(string(raw), "\r\n")
	if value == "" {
		return "", errors.New("file is empty")
	}
	if strings.ContainsAny(value, "\n\x00") {
		// A pretty-printed JSON file is the usual way to get here (muster #534), and
		// whitespace between JSON tokens carries no meaning — a string cannot hold a
		// raw newline — so compacting it is the same value on one line. Anything else
		// with a newline stays refused: a line-oriented format cannot carry it.
		if c, ok := compactJSON(value); ok {
			return c, nil
		}
		return "", errors.New("value contains a newline or NUL, which the staging format cannot carry")
	}
	return value, nil
}

// compactJSON returns v with the whitespace between its JSON tokens removed, and
// false when v is not one valid JSON document or compacting still leaves a newline
// or NUL (it cannot: a JSON string escapes both; the check is the contract).
func compactJSON(v string) (string, bool) {
	if !json.Valid([]byte(v)) {
		return "", false
	}
	var b bytes.Buffer
	if err := json.Compact(&b, []byte(v)); err != nil {
		return "", false
	}
	out := b.String()
	if strings.ContainsAny(out, "\n\x00") {
		return "", false
	}
	return out, true
}

// fileProblem classifies what readFile returned. absent is a file that does not
// exist — the legitimate way for an optional entry to have no value. Anything
// else is a file that is there and unusable, and reason says why without the
// path (an *fs.PathError spells it) or the value, so it is safe in a log line
// and in the doctor. Provision and CheckFile both ask this one function, so what
// a create reports and what the doctor reports cannot drift apart.
func fileProblem(err error) (absent bool, reason string) {
	if errors.Is(err, fs.ErrNotExist) {
		return true, ""
	}
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return false, pe.Err.Error()
	}
	return false, err.Error()
}

// FileState is what CheckFile found at one entry's fromFile.
type FileState int

const (
	// FileUsable: the file holds a value Provision would use.
	FileUsable FileState = iota
	// FileAbsent: no such file. Legitimate for an optional entry.
	FileAbsent
	// FileUnusable: the file is there and Provision would refuse its value.
	FileUnusable
)

// CheckFile reads path the way Provision does and says what it found, for the
// doctor (muster #487). reason is set for FileUnusable only and holds neither
// the path nor the value. It reads the file but never returns its content.
func CheckFile(path string) (FileState, string) {
	_, err := readFile(path)
	if err == nil {
		return FileUsable, ""
	}
	if absent, reason := fileProblem(err); !absent {
		return FileUnusable, reason
	}
	return FileAbsent, ""
}

// AgentFileFinding is one file a templated fromFile matched when its folder was
// listed, for the doctor (muster #647). Agent is the name the placeholder took;
// State and Reason are what CheckFile found and hold no path.
type AgentFileFinding struct {
	Agent  string
	State  FileState
	Reason string
}

// AgentFiles enumerates the per-agent files one templated fromFile reads, for
// the doctor (muster #647). It returns nil when fromFile is not templated, when
// the placeholder sits in a directory component (every agent would have its own
// folder, so there is no single folder to list), or when the folder cannot be
// read for a reason other than its not existing yet. A folder that does not
// exist is an empty list — no agent file is present — and so is one with no
// matching file. Otherwise it returns one finding per file the template
// matches, judged by CheckFile, in agent order.
func AgentFiles(fromFile string) []AgentFileFinding {
	if !TemplatedFromFile(fromFile) {
		return nil
	}
	dir := filepath.Dir(fromFile)
	if strings.Contains(dir, AgentPlaceholder) {
		return nil
	}
	prefix, suffix, ok := strings.Cut(filepath.Base(fromFile), AgentPlaceholder)
	if !ok {
		return nil
	}
	infos, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return []AgentFileFinding{}
		}
		return nil
	}
	out := []AgentFileFinding{}
	for _, info := range infos {
		name := info.Name()
		if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, suffix) {
			continue
		}
		agent := strings.TrimSuffix(strings.TrimPrefix(name, prefix), suffix)
		if agent == "" {
			continue
		}
		state, reason := CheckFile(filepath.Join(dir, name))
		out = append(out, AgentFileFinding{Agent: agent, State: state, Reason: reason})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Agent < out[j].Agent })
	return out
}
