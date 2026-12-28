package tmux

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/sessionenv"
)

// The environment a created session receives, and the record of it.
//
// # The problem, stated as it was measured
//
// This driver spawns `new-session -d -s <name> -c <cwd> -- <argv>`. The `--`
// means the agent binary is executed directly by the multiplexer: not a login
// shell, not a shell at all. So the agent inherited the SERVICE's environment —
// which is written by hand in a process-manager unit and holds that service's
// own configuration and nothing else. No agent credentials, because there was
// nowhere for them to come from.
//
// A launcher-created session takes the opposite route deliberately, through a
// shell that reads the user's startup files, specifically so the credentials
// those files export for the agent's tool servers are present.
//
// # Why the obvious fix is not `-lc`
//
// "Wrap it in a login shell" is the right instinct and the wrong flag, and the
// difference is the whole defect in miniature.
//
//	<shell> -lc  → login, NOT interactive
//	<shell> -lic → login AND interactive
//
// A non-interactive login shell reads the login startup files and NOT the
// interactive one. On a normal developer machine the interactive file is where
// credentials are exported — so `-lc` produces a session that is genuinely
// started through a genuinely-a-login-shell, and still has none of them.
//
// Measured on this runtime with a cleared environment, asking for a variable
// the interactive file exports:
//
//	<shell> -lc  '...'  → MISSING   (16 PATH entries)
//	<shell> -lic '...'  → present   (19 PATH entries)
//
// That is exactly the false pass the issue behind this work warned about: the
// session starts, the mechanism looks right, and the failure waits until the
// agent's first tool call. So the wrap is interactive, and SessionEnvironment
// carries `interactive` as a field rather than an assumption.
//
// # The residual cost, named rather than hidden
//
// The environment now depends on a file this service does not own, cannot
// validate and cannot version. That was accepted deliberately: parity is
// automatic, including for a credential somebody adds next month who never
// reads any of this. What the record below buys is that the dependency stops
// being invisible — the service cannot control the file, but it can say what
// came out of it.

// envCaptureWindow bounds the wait for a session to write its record. An
// interactive shell reading a real startup file is not instant, and a window
// too short would report "no environment" for a session that has a perfectly
// good one — which is the confident wrong answer §5.7 exists to prevent.
const envCaptureWindow = 20 * time.Second

// envCaptureInterval is the poll gap while waiting for the record.
const envCaptureInterval = 250 * time.Millisecond

// defaultLoginShell is used when the service's own environment does not say
// what the user's shell is. A process manager frequently does not export
// SHELL, so this is the ordinary case rather than the fallback.
const defaultLoginShell = "/bin/zsh"

// loginShell reports the interpreter the agent argv is wrapped in.
func (d *Driver) loginShell() string {
	if d.shell != "" {
		return d.shell
	}
	if s := os.Getenv("SHELL"); s != "" {
		return s
	}
	return defaultLoginShell
}

// envRecordScript runs inside the created session, immediately before the
// agent replaces it.
//
// Three properties, each of which took a measurement to get right:
//
//   - It never writes a VALUE. `sed 's/=.*//'` keeps only the part before the
//     first '=', so no byte of any credential can reach the file even
//     momentarily. A file that briefly holds secrets is a file that holds
//     secrets when the process crashes before deleting it.
//
//   - It is robust against values that contain newlines. `env -0` emits
//     NUL-separated records; deleting newlines FIRST, then splitting on NUL,
//     means an embedded newline cannot fabricate an extra line that looks like
//     another variable. The naive `env | sed` form invents names out of value
//     content — verified by exporting a value containing "FAKE=injected" and
//     watching FAKE appear in the output.
//
//   - RECORDING cannot break the session. A failed redirection, a missing
//     `env`, a read-only directory: all are swallowed, and the `exec` runs
//     regardless. Recording the environment is worth nothing if it can cost a
//     session.
//
// The record is written beside its path (envRecordPartSuffix) and renamed onto
// it, so a reader finds a finished record or none (muster #965): written in
// place, the PATH line alone was read as the whole record, with no names. The
// rename does not depend on how the pipeline ended: a shell whose PATH lost
// `sort` still leaves a record, which is how a sign-in knows its CLI was
// started. `mv` and `rm` are called as `rm` is below, and for the same reason.
//
// The agent argv is bound as POSITIONAL PARAMETERS, never spliced into this
// string — `$1` is the record path, and `shift; exec "$@"` runs the caller's
// command. Nothing the caller supplies is ever parsed as shell syntax, so the
// usual quoting hazard around a name or a working directory does not exist
// here at all.
// The caller's own variables are applied FIRST, from `$2`, before the record is
// written — so the record is evidence about the environment the agent actually
// got, rather than about the one it would have had. Three properties again:
//
//   - No value ever reaches an argv (§5.3). The multiplexer's own `-e
//     NAME=value` flag would put every value where any process can read it,
//     which is the rule this project already applies to prompts and context,
//     and a credential is likelier here than in either.
//
//   - Each line is applied WITHOUT re-parsing. `read -r` takes one whole line,
//     and `export "$line"` treats it as a single assignment operand — so a value
//     containing spaces, quotes, `$(...)` or a semicolon is exported verbatim
//     rather than executed. This is the same reasoning as binding the agent argv
//     to positional parameters: nothing the caller supplies is ever shell syntax.
//
//   - A session that was given variables does not run without them (muster
//     #836). The service withdraws a staged file the capture window after the
//     session is made, so a login shell slower than that finds nothing. Started
//     anyway, the agent runs with none of them — on the machine's own account
//     when an account folder was among them. The same holds for one variable the
//     shell will not set — a name it holds read-only itself (bash: UID, EUID,
//     PPID and others) or one a startup file made so: the agent would run on the
//     machine's own value. Either way the wrapper says why and exits with
//     envRefusedStatus. The wrapper's own variables begin
//     sessionenv.WrapperPrefix, which no caller may use.
//
// The file is unlinked BEFORE its lines are applied, from a descriptor already
// open. The order carries three things. Removing it is the one step that the
// wrapper and the service's withdrawal cannot both succeed at, so whichever
// removes it first decides, and the service can tell from its own removal that
// the session will not start. A staged PATH cannot take `rm` away before it is
// used. And no file is left behind whatever happens next.
//
// The startup files have run by now, in an interactive shell, and what they
// left is what each of these guards against:
//
//   - `\command -p \rm`, quoted: an alias, a global alias or a function named
//     `rm` is not used, and `</dev/null` keeps a prompting one off the staged
//     lines.
//   - Each name is tried in a subshell first. Setting a read-only name ends the
//     whole script in zsh, and drops dash and ash to a prompt that never ends.
//   - The whole read stands left of `||`, so `set -e` cannot end the shell
//     inside it with no message.
//   - A refusal REPLACES the shell. An interactive shell may decline `exit`
//     while it has jobs — zsh then ends with status 0, bash, dash and ash carry
//     on and start the agent — and an EXIT trap can turn the status into 0.
//     `exec` asks neither. `exit` behind it is for a machine without /bin/sh.
//
// The message starts on a new line because the multiplexer scrolls a dead pane
// up by one to draw its own line, which would take the first one out of view.
//
// The working directory arrives as `$3` and is entered with an explicit `cd`
// immediately before the `exec`, rather than trusted to the multiplexer's `-c`
// alone. Measured on a multiplexer server whose OWN working directory had been
// deleted: every new pane inherited that dead directory — `pwd` printed `.`, the
// agent exited at once reporting its directory gone — even though the session
// was created with `-c` naming a directory that existed. Two different existing
// directories, same result. `new-session` still returned success, so nothing on
// the create path could see it; the session was simply dead a second later. An
// absolute `cd` from inside the pane escapes the inherited directory, which a
// launcher that does exactly this was verified to survive on the same server.
//
// Placed last, after the interactive startup files have run, it also overrides
// any `cd` those files do — a second way the session could otherwise start
// somewhere other than where it was asked to.
//
// A `cd` that fails ends the pane instead of running the agent. The directory
// was named by the caller; an agent started anywhere else would be working on
// something nobody asked it to touch, which is worse than a session that is
// reported dead. This is deliberately the opposite trade from the record above:
// the record is a diagnostic, the directory is the request.
const envRecordScript = `# muster #637: this variable names a session's own credential file and is set
# below from the caller's staged environment. A value inherited from the
# service's own environment could name ANOTHER session's file, so it is dropped
# first, before the staged file is applied — an inherited value can never win.
unset MUSTER_SESSION_TOKEN_FILE
if [ -n "$2" ]; then
  fleet_env_ok=
  fleet_env_bad=
  {
    {
      \command -p \rm -- "$2" </dev/null && {
        fleet_env_ok=1
        while IFS= read -r fleet_env_line; do
          [ -n "$fleet_env_line" ] || continue
          ( export "$fleet_env_line" ) && export "$fleet_env_line" ||
            fleet_env_bad="$fleet_env_bad ${fleet_env_line%%=*}"
        done
      }
    } < "$2"
  } 2>/dev/null || :
  if [ -z "$fleet_env_ok" ] || [ -n "$fleet_env_bad" ]; then
    if [ -z "$fleet_env_ok" ]; then
      printf '\nmuster: not starting: the environment this session was created with is gone (a slow login shell, or the file was removed). Create it again.\n' >&2
    else
      printf '\nmuster: not starting: this login shell could not set%s, which this session was created with. The shell holds some names itself (UID, for one), and a startup file can make any name read-only.\n' "$fleet_env_bad" >&2
    fi
    exec /bin/sh -c 'exit 78'
    exit 78
  fi
fi
# muster #545: the multiplexer puts its socket path (TMUX) and this pane's id
# (TMUX_PANE) in every pane. They go AFTER the login shell's startup files
# have run (they saw what they always saw), and before the agent starts, so
# nothing the agent runs can follow them to the server that holds every
# session. The record below is then what the agent really gets.
unset TMUX TMUX_PANE
if [ -n "$1" ]; then
  { printf '%s\n' "$PATH"; env -0 | tr -d '\n' | tr '\0' '\n' | sed 's/=.*//' | sort; } > "$1.part" 2>/dev/null || :
  \command -p \mv -f -- "$1.part" "$1" </dev/null 2>/dev/null ||
    \command -p \rm -f -- "$1.part" </dev/null 2>/dev/null || :
fi
if [ -n "$3" ]; then
  cd -- "$3" || { printf 'muster: cannot enter the working directory %s\n' "$3" >&2; exec /bin/sh -c 'exit 1'; exit 1; }
fi
shift 3
exec "$@"`

// envRecordPartSuffix is what envRecordScript adds to the record's path for the
// file it is still writing (muster #965).
const envRecordPartSuffix = ".part"

// removeEnvRecord drops a session's environment record, and the unfinished one a
// wrapper that never got to its rename left beside it. Removing that one while
// the wrapper still writes it makes the rename fail, so no record appears after
// its reader has gone.
func removeEnvRecord(recordPath string) {
	_ = os.Remove(recordPath + envRecordPartSuffix)
	_ = os.Remove(recordPath)
}

// envRefusedStatus is the exit status envRecordScript ends with when the staged
// environment it was named is not there, or one of its variables cannot be set
// (muster #836): sysexits' EX_CONFIG, so a closed record tells it from an
// ordinary failure.
const envRefusedStatus = 78

// loginWrap wraps the agent argv in a login+interactive shell, and returns the
// argv the multiplexer should run.
//
// recordPath and envPath may each be empty, independently: the wrap is the fix,
// the record is the evidence, and the caller's variables are a third thing. Any
// one working without the others is a legitimate state. cwd is bound the same
// way — a positional parameter, never spliced into the script — and empty means
// "no explicit cd", which only a direct test of the script uses; Create always
// passes one, because Create refuses a spec without a cwd.
func loginWrap(shell, recordPath, envPath, cwd string, argv []string) []string {
	wrapped := []string{shell, "-lic", envRecordScript, "muster", recordPath, envPath, cwd}
	return append(wrapped, argv...)
}

// stageEnv writes the caller's variables where the wrapper will read them.
//
// Mode 0600, and in the service's own state directory when there is one: the
// file may hold a credential for the seconds between create and the session
// reading it. It is unlinked by the wrapper; the caller schedules a sweep in
// case the session never starts, because a file holding secrets that survives a
// failed create is worse than the create failing.
func (d *Driver) stageEnv(env map[string]string) (string, error) {
	if len(env) == 0 {
		return "", nil
	}
	names := make([]string, 0, len(env))
	for name := range env {
		names = append(names, name)
	}
	sort.Strings(names)

	var b strings.Builder
	for _, name := range names {
		b.WriteString(name)
		b.WriteString("=")
		b.WriteString(env[name])
		b.WriteString("\n")
	}

	dir := os.TempDir()
	if d.store != nil {
		if sub := filepath.Join(d.store.Dir(), "env"); os.MkdirAll(sub, 0o700) == nil {
			dir = sub
		}
	}
	path := filepath.Join(dir, stagedEnvPrefix+d.nonce())
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		return "", err
	}
	return path, nil
}

// sweepStagedEnv removes a staged env file the session never read. A create
// whose outcome was never learned does not call it until the key is settled
// (muster #757).
//
// The wrapper unlinks it as its first act, so in the ordinary case this finds
// nothing — which is the point. What it covers is the create that produced a
// session that died before its shell ran: the file would otherwise sit there
// holding whatever the caller put in it, indefinitely, with nothing that ever
// looks at it again.
//
// It reports whether the file was still there, which means the session had not
// read it and now never will: the wrapper does not start the agent without it.
func (d *Driver) sweepStagedEnv(path string) bool {
	time.Sleep(d.envWindow)
	return os.Remove(path) == nil
}

// beginEnvironment starts a run of the session named id, whose variables are
// staged at envPath (empty when it was given none) and whose record a capture
// will read at recordPath (empty when none will be started). Nothing remembered
// of an earlier session of the name describes this one (muster #771).
//
// Both files are how the run is known from here on: a rename moves them, so what
// is learned late is said of the session under the name it has then.
func (d *Driver) beginEnvironment(id, envPath, recordPath string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.environments, id)
	for path, name := range d.envRuns {
		if name == id {
			delete(d.envRuns, path)
		}
	}
	for _, path := range []string{envPath, recordPath} {
		if path == "" {
			continue
		}
		if d.envRuns == nil {
			d.envRuns = map[string]string{}
		}
		d.envRuns[path] = id
	}
}

// moveEnvironmentLocked takes what is known of a session's environment to its
// new name, a withdrawal or a record still to come included. Caller holds d.mu.
func (d *Driver) moveEnvironmentLocked(from, to string) {
	if from == to {
		return
	}
	delete(d.environments, to)
	if env, ok := d.environments[from]; ok {
		delete(d.environments, from)
		d.environments[to] = env
	}
	for path, name := range d.envRuns {
		switch name {
		case to:
			delete(d.envRuns, path)
		case from:
			d.envRuns[path] = to
		}
	}
}

// withdrawStagedEnv is sweepStagedEnv for a created session: when the file was
// still there, the session will not start, and Environment says so (muster
// #836). The create has already answered by then, so this and the exit status
// are how a caller learns which of the two happened. The session is the one
// beginEnvironment named for the file, under whatever name it has now; a later
// run of that name has dropped the file's entry.
func (d *Driver) withdrawStagedEnv(envPath string) {
	withheld := d.sweepStagedEnv(envPath)
	env := fleet.SessionEnvironment{
		Reason: fmt.Sprintf("the session had not read the environment it was created with within %s, "+
			"so that environment was withdrawn; the agent is not started without it, and the session "+
			"ends with exit status %d. Create it again", d.envWindow, envRefusedStatus),
		Shell:       d.loginShell(),
		Login:       true,
		Interactive: true,
	}
	env.ServicePath, env.ServiceNames = serviceEnvironment()
	d.mu.Lock()
	defer d.mu.Unlock()
	id, current := d.envRuns[envPath]
	delete(d.envRuns, envPath)
	if !withheld || !current {
		return
	}
	log.Printf("tmux: session %q: %s", id, env.Reason)
	if d.environments == nil {
		d.environments = map[string]fleet.SessionEnvironment{}
	}
	d.environments[id] = env
}

// validateEnv rejects what the staging format cannot carry faithfully.
//
// The line-oriented file is the reason for the bound, and the bound is stated
// rather than worked around: a value containing a newline would arrive as two
// variables, inventing a name out of value content. That exact fabrication was
// measured once already in this file's own recording path — a value containing
// "FAKE=injected" produced a variable called FAKE — and the answer there was to
// change the format. Here the format is the caller's to respect, so the honest
// move is to refuse the create and say which variable is the problem.
func validateEnv(env map[string]string) error {
	for name, value := range env {
		if !validEnvName(name) {
			return fmt.Errorf("env: %q is not a usable variable name "+
				"(letters, digits and underscore, not starting with a digit)", name)
		}
		if strings.HasPrefix(name, sessionenv.WrapperPrefix) {
			return fmt.Errorf("env: %s is reserved: names beginning %s are the create wrapper's own",
				name, sessionenv.WrapperPrefix)
		}
		if strings.ContainsAny(value, "\n\x00") {
			return fmt.Errorf("env: the value of %s contains a newline or NUL, which the "+
				"staging format cannot carry without inventing a second variable", name)
		}
	}
	return nil
}

func validEnvName(name string) bool { return sessionenv.ValidName(name) }

// withCredentialGrant adds a session's token file to a copy of the sandbox's
// read paths (muster #637), so a confined agent can read the one file that is
// its own credential — and nothing else about the profile changes. An empty
// path (no credential) returns the spec unchanged.
func withCredentialGrant(sb *fleet.SandboxSpec, path string) *fleet.SandboxSpec {
	if sb == nil || path == "" {
		return sb
	}
	out := *sb
	out.ReadPaths = append([]fleet.AbsolutePath(nil), sb.ReadPaths...)
	abs := fleet.AbsolutePath(path)
	for _, p := range out.ReadPaths {
		if p == abs {
			return &out
		}
	}
	out.ReadPaths = append(out.ReadPaths, abs)
	return &out
}

// envRecordPath picks somewhere to stage one session's record.
func (d *Driver) envRecordPath() string {
	dir := os.TempDir()
	if d.store != nil {
		if sub := filepath.Join(d.store.Dir(), "env"); os.MkdirAll(sub, 0o700) == nil {
			dir = sub
		}
	}
	return filepath.Join(dir, "env-"+d.nonce())
}

// envNamesUnlistedReason explains a record that holds the PATH line and no names
// (muster #974).
const envNamesUnlistedReason = "the session's variable names could not be listed, so what it " +
	"received is unknown: its login shell has to find env, tr, sed and sort on its PATH"

// captureEnvironment waits for a created session to write its record, parses
// it, and remembers it against the name the session has by then. The run is the
// one beginEnvironment named for recordPath (muster #849).
//
// Runs in its own goroutine with its own deadline: the caller's Create has
// already returned by the time an interactive shell finishes reading a startup
// file, and blocking a create on a diagnostic would be the wrong trade in the
// other direction.
func (d *Driver) captureEnvironment(recordPath string) {
	ctx, cancel := context.WithTimeout(context.Background(), d.envWindow)
	defer cancel()
	defer removeEnvRecord(recordPath)

	env := fleet.SessionEnvironment{
		Shell:       d.loginShell(),
		Login:       true,
		Interactive: true,
	}
	for {
		raw, err := os.ReadFile(recordPath)
		if err == nil && len(raw) > 0 {
			env.Path, env.Names = parseEnvRecord(string(raw))
			// muster #974: a shell that exports no name at all does not
			// exist (PWD at the least), so a record with none is one whose
			// listing failed. The PATH it did hold stays: it is the cause.
			if len(env.Names) == 0 {
				env.Reason = envNamesUnlistedReason
			} else {
				at := d.now()
				env.Known = true
				env.CapturedAt = &at
			}
			env.ServicePath, env.ServiceNames = serviceEnvironment()
			d.rememberEnvironment(recordPath, env)
			return
		}
		select {
		case <-ctx.Done():
			// Honest failure, not an empty record: a caller must be able to
			// tell "the session had nothing" from "we never found out".
			env.Reason = "the session did not write an environment record within the capture window"
			env.ServicePath, env.ServiceNames = serviceEnvironment()
			d.rememberUnknownEnvironment(recordPath, env)
			return
		case <-time.After(envCaptureInterval):
		}
	}
}

// parseEnvRecord splits the record into PATH entries and variable names. The
// first line is PATH; every line after it is one name.
func parseEnvRecord(raw string) (path, names []string) {
	lines := strings.Split(strings.TrimRight(raw, "\n"), "\n")
	if len(lines) == 0 {
		return nil, nil
	}
	if lines[0] != "" {
		path = strings.Split(lines[0], ":")
	}
	for _, n := range lines[1:] {
		if n = strings.TrimSpace(n); n != "" {
			names = append(names, n)
		}
	}
	return path, names
}

// serviceEnvironment enumerates this process's own environment, by the same
// rule and with the same discipline: names only, plus PATH.
func serviceEnvironment() (path, names []string) {
	for _, kv := range os.Environ() {
		name, value, ok := strings.Cut(kv, "=")
		if !ok || name == "" {
			continue
		}
		names = append(names, name)
		if name == "PATH" && value != "" {
			path = strings.Split(value, ":")
		}
	}
	sort.Strings(names)
	return path, names
}

// rememberEnvironment keeps what a run's record said.
func (d *Driver) rememberEnvironment(recordPath string, env fleet.SessionEnvironment) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.rememberRunLocked(recordPath, env)
}

// rememberUnknownEnvironment keeps "we never found out", unless more is already
// known about this run: that its environment was withdrawn (muster #836).
func (d *Driver) rememberUnknownEnvironment(recordPath string, env fleet.SessionEnvironment) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if id, current := d.envRuns[recordPath]; current {
		if _, known := d.environments[id]; known {
			delete(d.envRuns, recordPath)
			return
		}
	}
	d.rememberRunLocked(recordPath, env)
}

// rememberRunLocked stores env under the name the run of recordPath has now, and
// drops it when that run has none: a later session took the name, so what the
// record says is not true of the one now called so (muster #849). Caller holds
// d.mu.
func (d *Driver) rememberRunLocked(recordPath string, env fleet.SessionEnvironment) {
	id, current := d.envRuns[recordPath]
	delete(d.envRuns, recordPath)
	if !current {
		return
	}
	if d.environments == nil {
		d.environments = map[string]fleet.SessionEnvironment{}
	}
	d.environments[id] = env
}

// Environment reports what a session's process received (see
// fleet.SessionEnvironment).
//
// In memory only, and deliberately so: it describes one process's environment
// at one instant, and a service restart does not make the old answer stale — it
// makes it unowned. A record restored from disk would claim to describe a
// session this instance never started and never watched.
//
// A session this driver did not create answers Known=false with a reason. That
// is the honest answer rather than a gap: the record is written by the wrapper
// this driver installs, and no supported means exists on this substrate to read
// an arbitrary process's environment after the fact — `ps` does not expose it,
// which was checked rather than assumed.
func (d *Driver) Environment(ctx context.Context, req fleet.Request, ref fleet.SessionRef) (fleet.SessionEnvironment, error) {
	d.mu.Lock()
	env, ok := d.environments[ref.ID]
	d.mu.Unlock()
	if ok {
		return env, nil
	}
	path, names := serviceEnvironment()
	return fleet.SessionEnvironment{
		Reason: "no environment record: this session was not created by this service instance, " +
			"or the instance has restarted since it was",
		ServicePath:  path,
		ServiceNames: names,
	}, nil
}
