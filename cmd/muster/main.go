// Command muster runs the machine-local muster service.
//
// # Configuration
//
// Everything is environment-driven, because the operational facts — which
// address, which port, which peers — are machine-specific and do not belong
// in a public repository.
//
//	FLEET_MACHINE          this machine's id in the fleet. Required in
//	                       practice; defaults to "local", which is only
//	                       useful for a single-machine trial.
//	FLEET_TOKEN            shared bearer token. Required. No default, no
//	                       unauthenticated mode (api-http.md §5).
//	FLEET_ADDR             listen address, or a comma-separated list of
//	                       them. Defaults to loopback on an ephemeral port
//	                       (§6.1: exposure beyond loopback is explicit
//	                       configuration, never a side effect). Bind a
//	                       specific interface, never 0.0.0.0. Loopback is
//	                       added automatically on the same port whenever it
//	                       is not already covered — a service is not
//	                       diagnosable if it can be cut off from its own
//	                       machine by the failure being diagnosed. Each entry
//	                       is wanted, not required (#335): one whose address
//	                       is not on this machine yet is retried and bound
//	                       when it appears, and a bound one whose address
//	                       goes away is closed and waits again. Only that
//	                       case waits — a malformed entry, a port in use,
//	                       and loopback still stop startup.
//	FLEET_RUNTIME          "tmux" (default), "stub", or "none": no primary
//	                       local driver, so the only local runtime is
//	                       whatever FLEET_RUNTIME_OPENCODE enables (or none,
//	                       and the service fronts its peers). "none" is the
//	                       DEFAULT on Windows, where "tmux" is refused at
//	                       startup (ADR 303, runtime.go).
//	FLEET_TMUX_BIN         path to the multiplexer binary. Defaults to
//	                       "tmux" on PATH — which a non-interactive ssh
//	                       session may not have.
//	FLEET_TMUX_SERVER      the name of the multiplexer server the sessions run
//	                       on (muster #545). Unset, it is derived from
//	                       FLEET_STATE_DIR ("muster-" and eight hex digits of
//	                       its absolute path), so two services on one machine
//	                       never share a server. "default" keeps the
//	                       multiplexer's default server, where a bare
//	                       `kill-server` run inside a session ends every
//	                       session; sessions started on the default server
//	                       before the name was set are still read and sent to.
//	FLEET_TMUX_ALLOW_DESKTOP_SERVER
//	                       set to 1 to let a create start the multiplexer
//	                       server from a macOS context that is not
//	                       Background (muster #336). Off by default: the
//	                       server hands its security session to every
//	                       session it runs, and a desktop one loses the
//	                       login Keychain-held logins of agent runtimes.
//	FLEET_TMUX_FIXED_IDS   set to "on" to give every new "tmux" session an id
//	                       the service makes, fixed for its life and apart
//	                       from its name, so a rename moves the name only
//	                       (muster #873). Off by default.
//	FLEET_TMUX_SANDBOX     set to "off" to stop the "tmux" runtime offering a
//	                       sandbox (muster #345). Left on, the runtime declares
//	                       one only on a host where its agent CLI was measured
//	                       to start and authenticate under the profile, and a
//	                       create or posture that needs confinement is refused,
//	                       with the reason, anywhere else.
//	FLEET_RUNTIME_OPENCODE set to 1 to ALSO register a second local driver
//	                       (muster issue #55) over opencode
//	                       (github.com/sst/opencode), a third-party agent
//	                       this process spawns as a subprocess and talks
//	                       to over HTTP. Additive, not a replacement for
//	                       FLEET_RUNTIME — a machine may run both at once,
//	                       which is the whole proof #55 exists to make.
//	                       A binary that is absent, or that does not answer
//	                       its version check in time, never stops the
//	                       service: this is an optional runtime, unlike
//	                       FLEET_RUNTIME's tmux. The runtime is listed on
//	                       GET /v1/runtimes as unavailable, with the reason
//	                       (muster #297), and a version check that merely
//	                       timed out is retried in the background until it
//	                       answers.
//	FLEET_LOG_FILE         path of a file the service log is ALSO written to,
//	                       on every OS (logfile.go). Created owner-only and
//	                       appended to. Off by default. A service a scheduler
//	                       starts has no stderr anyone reads, so on Windows
//	                       this is how a failed start is read at all.
//	FLEET_OPENCODE_BIN     path to the opencode binary. Defaults to
//	                       "opencode" on PATH.
//	FLEET_OPENCODE_PATH    comma-separated absolute directories added to the
//	                       PATH an opencode session gets, ahead of the system
//	                       ones (muster issue #280). A session's environment is
//	                       BUILT, not inherited, so a runtime it needs (an
//	                       interpreter, a build tool) must be on a system
//	                       directory or listed here; a directory under the
//	                       service user's home is refused.
//	FLEET_OPENCODE_SANDBOX_READ  comma-separated absolute directories every
//	                       SANDBOXED opencode session may read, in addition to
//	                       the default profile (muster issue #281): an
//	                       interpreter or package cache that lives under the
//	                       service user's home and so is closed by default.
//	                       Operator configuration only; a create cannot add to
//	                       the allow-lists the profile is built on.
//	FLEET_OPENCODE_PROVIDERS  comma-separated entries naming what an opencode
//	                       session may use, and nothing else (muster issues
//	                       #293, #401). An entry is a provider id (every model
//	                       on it), provider/<model> (only that model),
//	                       provider/<glob> ("*" is the only wildcard), or
//	                       !provider/<glob>, a deny that beats any allow. Name
//	                       exact models to allow, e.g.
//	                       "deepseek,opencode/deepseek-v4-pro": a name pattern
//	                       is not a free-tier filter. The providers are written
//	                       into each session's own configuration as
//	                       enabled_providers; the model rules are checked at
//	                       create (a pinned model, and for a create that pins
//	                       none, the model the runtime would pick) and on each
//	                       turn's record, where a model outside them is reported
//	                       as failed. A malformed entry stops the start, naming
//	                       it. Unset is NOT "anything goes": the runtime's
//	                       built-in hosted provider ("opencode") is disabled,
//	                       because with no credential configured it is the one
//	                       that would otherwise answer, silently. List
//	                       "opencode" here to allow it on purpose.
//	FLEET_OPENCODE_IDLE_STOP  how long an opencode session's server may have
//	                       nothing to do before it is stopped to free its
//	                       memory (muster #421): a Go duration of at least
//	                       5m, e.g. "30m". The session keeps its record and
//	                       its directory, reads idle with `parked` evidence,
//	                       and the next Send, Interrupt or Respond starts the
//	                       server again, so that one input pays a process
//	                       start. Off when unset, `0` or `off`; needs
//	                       FLEET_STATE_DIR. A malformed value is reported and
//	                       ignored.
//	FLEET_PEERS            comma-separated name=url list, e.g.
//	                       "other=https://other.example:PORT". Peers are
//	                       statically configured; there is no discovery
//	                       (§7.2), and the address is one the OPERATOR has
//	                       confirmed reachable from THIS machine — never the
//	                       peer's own idea of its name. A machine named more
//	                       than once is one peer with several addresses,
//	                       tried in order, the last that answered first
//	                       (#335): "other=http://a:1,other=http://b:1".
//	FLEET_STATE_DIR        directory for durable state: idempotency keys
//	                       (§10) and the event sequence (§7.3). Absent means
//	                       in-memory only, which is honest for a throwaway
//	                       instance and is the defect D5 described for a real
//	                       one. Created if missing, mode 0700. The opencode
//	                       runtime keeps its session records and each session's
//	                       database here too, so its sessions are found again
//	                       after a restart (muster #282).
//	                       A ChatGPT sign-in made with `muster grant login` is
//	                       kept in its `grants` subdirectory, owner-only (#451).
//	FLEET_CONFIG           path to a JSON file carrying the principal table,
//	                       per-peer credentials (§6), this machine's
//	                       defaultRuntime (§60: the bare-id tiebreak once a
//	                       second local driver is registered — absent means
//	                       bare-id addressing among more than one stays
//	                       refused, the older behaviour), and this machine's
//	                       sessionEnv (muster issue #94: an identity
//	                       declared for every session this machine starts,
//	                       rather than every caller having to pass it on
//	                       every create forever), and opencode.agents (muster
//	                       issue #396: the path of a JSON file of agents every
//	                       isolated opencode session receives, read again on
//	                       every create), and opencode.instructions (muster
//	                       issue #504: the absolute paths of instruction files
//	                       every isolated opencode session receives, read again
//	                       on every create), and opencode.mcp (muster issue
//	                       #466: the tool servers the operator defines, each
//	                       given to the isolated opencode sessions its
//	                       appliesTo selector matches; bypass sessions only
//	                       where it names bypass; a credential only as
//	                       {env:NAME} from sessionEnv), and opencode.plugins
//	                       (muster issue #631: plugin files by name, loaded only
//	                       by a session whose agent definition names one), and
//	                       codex.package (muster issue #911: turns the codex
//	                       runtime on and names the folder its server package
//	                       was unpacked in; Linux only, needs FLEET_STATE_DIR),
//	                       and codex.guard (muster issue #902: the program that
//	                       judges every tool call of its sessions, with the
//	                       files it needs; without one no session starts), and
//	                       codex.instructions (muster issue #1037: the absolute
//	                       paths of instruction files every codex session
//	                       receives as developer instructions, in front of its
//	                       definition and contextRef; read again on every
//	                       create), and
//	                       acp (muster issue #892: the runtimes that speak the
//	                       Agent Client Protocol, each with its profile, binary
//	                       and guard; Linux and macOS, needs FLEET_STATE_DIR).
//	                       When present the
//	                       principal table is authoritative and FLEET_TOKEN /
//	                       FLEET_ALLOW_* are ignored. Absent means
//	                       single-token mode.
//
//	                       The principals and peers in the file are re-read
//	                       while the service runs (muster #347): an edit applies
//	                       within seconds, or at once on SIGHUP, with no restart
//	                       and no dropped connections. Every other setting in the
//	                       file needs a restart, and an edit that changes one is
//	                       refused whole, naming it.
//
//	                       muster #98: a table-only deployment (no
//	                       FLEET_TOKEN) has nothing to present for its OWN
//	                       long-lived peer reads unless the table names a
//	                       principal for this machine's system identity —
//	                       "system:"+FLEET_MACHINE — and gives it a token.
//	                       Without that entry, peer subscriptions are
//	                       refused (fail closed); local requests are
//	                       unaffected either way.
//
//	                       This is a TWO-SIDED requirement, and only the local
//	                       half is described above. The token from that entry
//	                       is presented to the PEER as a bearer credential, and
//	                       the peer resolves it by comparing the TOKEN VALUE
//	                       against its own principal table (constant-time,
//	                       §6) — the peer never looks at the name "system:"+
//	                       FLEET_MACHINE at all, so a name mismatch on the far
//	                       side is harmless and a token mismatch is fatal. So
//	                       the SAME token value has to appear in both tables:
//	                       locally under "system:"+FLEET_MACHINE (so this
//	                       daemon can find it and offer it), and on the peer
//	                       under some principal holding at least the read
//	                       grant (GrantRead — GET /v1/events is gated by
//	                       reading(), muster #80) — grants beyond that
//	                       are unneeded for a subscription and are the
//	                       peer-side operator's call, same as any other
//	                       principal. Configuring only the local half leaves
//	                       every peer subscription refused exactly as before
//	                       #98's fix, with a doc that reads as if it should
//	                       already work.
//	FLEET_ALLOW_MUTATIONS  set to 1 to permit create/input/interrupt/close
//	                       against sessions ON THIS MACHINE. Defaults OFF.
//	FLEET_ALLOW_RELAY      set to 1 to permit forwarding a mutation to a
//	                       PEER. Defaults OFF. Separate from the above on
//	                       purpose: a hardened host can still be a
//	                       full-featured client (§6, defect D6).
//	FLEET_TRUST_ROOTS      comma-separated list of absolute directories.
//	                       #47: every repository and worktree root under
//	                       one of these, within the periodic sweep's depth
//	                       bound, has the runtime's own folder-trust
//	                       question pre-answered, so no session there —
//	                       whoever started it — meets that screen. A plain
//	                       folder, or a repository deeper than the bound,
//	                       is answered only once this service has created
//	                       a session in it. A root can never be the home
//	                       directory or /: the start refuses one (#469).
//	                       #211: the same roots pre-answer its second boot
//	                       question, "allow external imports", which a
//	                       directory raises when its instruction files
//	                       import a file from outside it. One list, one
//	                       statement: there is no separate setting.
//	                       Absent means the feature does nothing; FLEET_
//	                       CONFIG's own trustRoots is read when this is
//	                       unset, same precedence as FLEET_PEERS below.
//	FLEET_TRUST_STATE_PATH overrides where the above is written — the
//	                       runtime's own state file. Defaults to
//	                       ~/.claude.json, the same file FLEET_CREDENTIAL_
//	                       PATH already points at by default.
//	FLEET_TRUST_SEED_INTERVAL
//	                       how often the above re-scans for a worktree
//	                       created since the last pass. Defaults to 2m;
//	                       Go duration syntax.
//	FLEET_DELIVERY_MODULES ordered, comma-separated names of OPTIONAL external
//	                       delivery modules to enable (muster #185), in order
//	                       of preference. Empty or unset means none, and this
//	                       daemon behaves exactly as it did before they existed.
//	                       Set the same value in every machine's service
//	                       environment for a fleet-wide choice; override it in one
//	                       machine's own for a per-machine one. A name whose
//	                       executable is absent is logged once and skipped: a
//	                       machine that could not fetch a module is a supported
//	                       state.
//	FLEET_MODULES_DIR      where module executables live, one file per module named
//	                       by the module. Defaults to
//	                       <prefix>/libexec/muster/modules, <prefix> being the
//	                       parent of this binary's directory after symlinks
//	                       resolve — set it explicitly when the binary is reached
//	                       through a symlink. When the binary was installed by npm
//	                       (it runs out of a platform package) <prefix> is the npm
//	                       install prefix instead, so both install shapes share
//	                       one default (#414).
//	FLEET_DELIVERY_MODULE_ENV
//	                       comma-separated environment names forwarded to a module
//	                       child; nothing else is, beyond PATH HOME USER LANG
//	                       TMPDIR FLEET_STATE_DIR, and a FLEET_ name never is.
//	FLEET_AUTO_CLOSE       `on` (default), `off` or `dry-run`: whether this
//	                       service closes a session that carries `done` and has
//	                       been quiet for FLEET_DONE_IDLE, or `idle-close=<minutes>`
//	                       and has been quiet that long. `dry-run` closes nothing
//	                       and lists what it would on GET /v1/health. muster #694.
//	FLEET_DONE_IDLE        how long a `done` session must be quiet before it is
//	                       closed. A Go duration of at least 1m; absent means 5m.
//	FLEET_STALL_AFTER      how long a session that reads `working` may show
//	                       the identical screen before it reads stalled
//	                       (`state.stalled`, and a send to it is answered
//	                       `stalled`). A Go duration, e.g. 45m; `0` or `off`
//	                       turns the judgement off. Absent means 30m; an
//	                       unparsable value is logged and ignored. muster #391.
//	FLEET_CAPTURE_IDLE_AFTER, FLEET_CAPTURE_IDLE_MAX
//	                       a listing reads a pane's screen only when the
//	                       multiplexer reports the pane moved (output, resize,
//	                       cursor, scrollback), and otherwise serves the last
//	                       capture. IDLE_AFTER is how long a pane must have been
//	                       quiet before that starts (default 2s; it was 2m before
//	                       muster #877, and setting 2m restores that); IDLE_MAX is
//	                       the longest a captured screen is reused before it is
//	                       read again regardless (default 30s). Go durations;
//	                       `0` or `off` on either reads every pane every pass.
//	                       A pane that changes where two listings in a row said
//	                       nothing moved is read on every pass from then on, and
//	                       three such panes switch the saving off until restart
//	                       (counter capture.reuse_missed). muster #449, #472.
//	FLEET_CAPTURE_LINES    how many lines of each pane this driver captures
//	                       to classify it. Absent, or not a positive
//	                       integer, means the built-in default is used and
//	                       this option is never called. muster #148:
//	                       the default was effectively hard-coded — the
//	                       option existed with no caller — and a composer
//	                       pushed past the capture window by accumulated
//	                       notices becomes unreadable, at which point the
//	                       driver correctly refuses to act on what it cannot
//	                       see (#134) and an operator's only exit was to
//	                       attach to the multiplexer by hand. This is the
//	                       lever that was missing. muster #169: a
//	                       composer is now read only from the visible
//	                       pane, so a wider margin no longer makes a tall
//	                       composer readable; it widens the transcript
//	                       context above the pane for the rest of the
//	                       classification.
//
// # Subcommands
//
// Operator subcommands run and exit without starting the service:
//
//	muster principal add|list|grant|revoke  enrol a client, change its grants (enrol.go, grants.go)
//	muster principal ensure --from=FILE     add what a client's needs file asks and the config lacks (ensure.go)
//	muster doctor [--json]      read-only check that this installation is
//	                                  complete — token, config, grants, state
//	                                  directory, peers (doctor.go,
//	                                  muster #160). Run it under the service
//	                                  unit's environment.
//	muster compat --claude PATH     check a candidate terminal-runtime build
//	muster compat --opencode PATH   check a candidate HTTP-runtime build
//	muster compat --codex DIR       check a candidate codex app-server package
//	                                  against the assumptions this service makes
//	                                  about it, each in its own isolated runtime,
//	                                  and print a versioned report (compat.go,
//	                                  docs/compat.md, muster #183). Reports only;
//	                                  never installs, pins or promotes a build.
//	muster serve                      start the service
//	muster --version                  print the release tag (when stamped) and the build, exit 0
//	muster -h | --help          print usage and exit 0
//
// Any other argument is a usage error (exit 2) and starts nothing
// (muster #177). The service takes no further arguments: it is started with
// `serve` alone, and configured entirely by its environment. A bare `muster`
// is a usage error too; only the legacy name (below) still starts bare.
//
// # Legacy name
//
// The service was released as colab-fleetd and started with no arguments.
// When the binary is invoked under that name with no arguments it behaves as
// `muster serve`, so an installed unit or symlink keeps working while a
// machine moves to the new name. This compatibility is removed in the release
// after every machine has moved.
package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/createpolicy"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/drivers/acp"
	"github.com/futurelastic/muster/internal/drivers/opencode"
	"github.com/futurelastic/muster/internal/drivers/stub"
	"github.com/futurelastic/muster/internal/drivers/tmux"
	"github.com/futurelastic/muster/internal/grant"
	"github.com/futurelastic/muster/internal/humanproof"
	"github.com/futurelastic/muster/internal/keeper"
	"github.com/futurelastic/muster/internal/sandbox"
	"github.com/futurelastic/muster/internal/service"
	"github.com/futurelastic/muster/internal/sessioncred"
	"github.com/futurelastic/muster/internal/sessionenv"
	"github.com/futurelastic/muster/internal/state"
	"github.com/futurelastic/muster/internal/trustseed"
)

// retryProbeTimeout bounds the opencode version check on every retry after the
// first (muster #297). The first try gates startup and keeps the driver's own
// short default; a retry exists because that was too short for a busy machine,
// and nothing waits on it.
const retryProbeTimeout = 30 * time.Second

func main() {
	// The Linux sandbox launcher (muster #439) is this same binary, started where
	// macOS starts sandbox-exec: it confines itself and becomes the agent. It is the
	// FIRST thing main does, before any configuration is read and before another
	// subcommand can claim the arguments, because it must start nothing the
	// confinement has not yet covered. It is not a command an operator types.
	if len(os.Args) > 1 && os.Args[1] == sandbox.LauncherArg {
		os.Exit(sandbox.LauncherMain(os.Args[2:]))
	}
	// The status line relay (muster #577) runs every time the agent CLI redraws its
	// status line, so it comes before anything that reads configuration or the
	// environment, and it never starts the service.
	if len(os.Args) > 1 && os.Args[1] == statusLineRelayArg {
		os.Exit(runStatusLineRelay(os.Args[2:], os.Stdin, os.Stdout))
	}
	// The hook a session runs for waiting messages (muster #749) is the same
	// case: it runs inside the agent's own turn and reads nothing but its spool.
	if len(os.Args) > 1 && os.Args[1] == nextTurnHookArg {
		os.Exit(runNextTurnHook(os.Args[2:], os.Stdin, os.Stderr))
	}
	// And the hook that keeps the prompts a session's agent raises (muster #663).
	if len(os.Args) > 1 && os.Args[1] == promptHookArg {
		os.Exit(runPromptHook(os.Args[2:], os.Stdin))
	}
	// The keeper (muster #890) is this same binary, started once per agent
	// server. `__keeper` reads its start spec from standard input and holds the
	// agent's pipes and journal for the life of the turn; `__keeper-exec` waits
	// for its release byte and becomes the agent program. Both run before any
	// configuration is read, like the launchers above.
	if len(os.Args) > 1 && os.Args[1] == keeper.KeeperArg {
		keeper.Build = fleet.SelfBuild().Short()
		os.Exit(keeper.KeeperMain(os.Stdin, os.Stdout))
	}
	if len(os.Args) > 1 && os.Args[1] == keeper.KeeperExecArg {
		os.Exit(keeper.ExecMain())
	}
	// Name this executable as that launcher before any driver is built: the Linux
	// mechanism is offered only when there is one to start a session through.
	sandbox.SetLauncher(sandbox.SelfLauncher())
	args := os.Args[1:]
	if legacyBare(os.Args) {
		args = []string{"serve"}
	}
	// Operator subcommands run and exit — they never start a service. Handled
	// before anything else so that enrolling a principal does not require the
	// environment a running instance needs.
	//
	// doctor (muster #160) is read-only and never needs the environment
	// to be complete either — reporting that it is not is its whole job.
	if handled, code := runDoctor(args, os.Getenv, os.Stdout, os.Stderr); handled {
		os.Exit(code)
	}
	// compat (muster #183) checks a candidate runtime build in a private
	// multiplexer server. It never starts the service and never touches the
	// service's own sessions, so like doctor it needs none of its environment.
	if handled, code := runCompat(args, os.Getenv, os.Stdout, os.Stderr); handled {
		os.Exit(code)
	}
	// service installs, checks and removes the per-user service unit
	// (muster #341). Like the others it needs none of the service's environment.
	if handled, code := runService(args, os.Stdout, os.Stderr); handled {
		os.Exit(code)
	}
	if handled, code := runKey(args, os.Getenv, os.Stdout, os.Stderr); handled {
		os.Exit(code)
	}
	if handled, code := runMachineList(args, os.Getenv, os.Stdout, os.Stderr); handled {
		os.Exit(code)
	}
	// grant (muster #451) signs this machine in to a ChatGPT subscription once and
	// reads or forgets that sign-in. It touches the state directory only.
	if handled, code := runGrant(args, os.Getenv, os.Stdout, os.Stderr); handled {
		os.Exit(code)
	}
	// run-default (muster #985) becomes the command it is given, on the default account.
	if handled, code := runRunDefault(args, os.Getenv, os.Stdout, os.Stderr); handled {
		os.Exit(code)
	}
	// guide (muster #745) prints the text built into this binary.
	if handled, code := runGuide(args, os.Stdout, os.Stderr); handled {
		os.Exit(code)
	}
	if handled, err := runPrincipal(args); handled {
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		return
	}
	// human-proof (muster #742) edits humanProof.trust in the config file.
	if handled, err := runHumanProof(args, os.Getenv, os.Stdout); handled {
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		return
	}
	// Anything else on the command line is refused here, before any startup
	// work (muster #177). The service is configured by its environment
	// alone, so the only way to start it is with no arguments at all; a
	// typo or a help flag used to fall through and count as "start", which
	// from an operator's shell means starting as the installed service.
	if handled, code := runUsage(args, os.Stdout, os.Stderr); handled {
		os.Exit(code)
	}

	// muster #920: a state directory that lost its owner bits gets them back
	// before anything opens a file in it — the log file may be one — and before
	// the lock is taken. It is said below, once the log is wired.
	repaired, repairErr := state.RepairAccess(os.Getenv("FLEET_STATE_DIR"))

	// From here on this process is the service. FLEET_LOG_FILE is wired before
	// anything can log or fail, so a refusal to start is in the file too.
	if path := os.Getenv("FLEET_LOG_FILE"); path != "" {
		f, err := openLogFile(path)
		if err != nil {
			logAccessRepair(repaired, repairErr)
			log.Fatalf("muster: %v", err)
		}
		defer f.Close()
		log.SetOutput(newTeeLog(f, os.Stderr))
	}
	// A scheduler starts the service with a console window of its own; release
	// it when nothing else is using it (console_windows.go). A no-op elsewhere.
	detachConsole()

	self := fleet.MachineId(getenv("FLEET_MACHINE", "local"))

	// Logged before anything else can fail, so a crash report says which
	// code crashed. See fleet.Build.
	selfBuild := fleet.SelfBuild()
	log.Printf("muster: build %s (%s)", selfBuild.Short(), selfBuild.Go)
	startedAt := time.Now()
	logAccessRepair(repaired, repairErr)

	// A principal table, when configured, decides everything about who may
	// do what (§6). Without one the service runs in single-token mode,
	// which is honest for one machine and unstatable for a fleet.
	//
	// Loaded BEFORE the token gate below (muster #95): the doc comment
	// on FLEET_CONFIG promises that a configured principal table makes
	// FLEET_TOKEN irrelevant, but a fatal token check that runs first can
	// never see that table, so it refused a deployment the documentation
	// said was fine. loadConfig itself is already a closed gate — it fatals
	// on a file that cannot be read, cannot be parsed, or names no
	// principals at all (config.go) — so reaching the token check below
	// with cfgFile != nil means a non-empty, validated principal table is
	// in hand, not merely a path that was set.
	var cfgFile *fileConfig
	var cfgRaw []byte
	if path := os.Getenv("FLEET_CONFIG"); path != "" {
		var err error
		cfgFile, cfgRaw, err = loadConfigRaw(path)
		if err != nil {
			log.Fatalf("muster: %v", err)
		}
	}

	// There is no unauthenticated mode (api-http.md §5) — not for
	// loopback, not for development. A missing token is a refusal to
	// start UNLESS the principal table loaded above already decides who
	// may do what, per FLEET_CONFIG's own doc comment. requireToken is a
	// pure function precisely so this gate has a test that does not have
	// to invoke main()'s os.Exit path.
	token := os.Getenv("FLEET_TOKEN")
	if requireToken(cfgFile) && token == "" {
		log.Fatal("muster: FLEET_TOKEN must be set — there is no unauthenticated mode")
	}

	// Every start-up check that depends only on the file and the environment, in
	// the one function `muster doctor` and a reload's restart-only refusal call
	// too (muster #374), so the three cannot disagree about whether this file
	// starts: trust roots, sessionEnv, defaultRuntime naming a runtime this machine
	// runs, maxInputBytes, the retention days, a machine list that must verify.
	// What only the running process can judge (is the default runtime's driver
	// registered right now) stays below, where the drivers are.
	if err := validateConfigExtras(cfgFile, os.Getenv); err != nil {
		log.Fatalf("muster: %v", err)
	}

	// One service per state directory (muster #507), taken before anything reads
	// or changes what is in it. A runtime driver's start-up sweep stops every
	// server it finds under the directory as an earlier service's leftover, which
	// is right after a crash and wrong when the earlier service is alive, and it
	// runs while the driver is built, before this process has bound an address.
	// A second start therefore stops here, saying who has the directory, instead
	// of finding that out by stopping the first one's servers. Held until this
	// process ends, however it ends (the system drops it); a clean stop gives it
	// back when main returns, after the last write.
	stateLock, err := state.Acquire(os.Getenv("FLEET_STATE_DIR"))
	if err != nil {
		log.Fatalf("muster: %v", err)
	}
	defer stateLock.Release()

	// Durable state (§7.3, §10, §12). Nil is a valid configuration; a
	// configured directory that cannot be opened is not, because starting
	// anyway would silently be the in-memory behaviour this replaces.
	store, err := state.Open(os.Getenv("FLEET_STATE_DIR"))
	if err != nil {
		log.Fatalf("muster: %v", err)
	}
	if store != nil {
		log.Printf("muster: state directory %s", store.Dir())
	}
	// Per-session credentials (muster #637). Opened once, beside everything else
	// that is durable: the drivers are handed it so a create mints a credential,
	// and the service so it accepts one. Nil when the operator did not switch the
	// feature on, which is the default and changes nothing. validateConfigExtras
	// refused a config that names it with no state directory, so a nil store
	// here means exactly "not configured".
	var sessionCreds *sessioncred.Store
	if cfgFile != nil && cfgFile.SessionCredentials {
		st, err := sessioncred.Open(store)
		if err != nil {
			log.Fatalf("muster: %v", err)
		}
		sessionCreds = st
		log.Print("muster: per-session credentials ON (#637) — each create mints a token scoped to listing, sending input and answering, kept in the state directory; restart to turn it off")
	} else if store != nil {
		// muster #637: the feature is off, so no session may present a
		// credential. A run that had it on leaves records and token files
		// behind, and the sessions that hold them may still be alive: a restart
		// with it off must end them, or a session from the previous run keeps
		// reading the fleet as itself. Fatal on failure — starting anyway would
		// leave credentials working that the operator just switched off.
		if err := sessioncred.Purge(store); err != nil {
			log.Fatalf("muster: %v", err)
		}
	}
	// muster #554: say how the run before this one ended, then record how this one
	// began; a clean stop completes the record below, with the signal that ended it.
	var thisRun *runMarker
	if dir := os.Getenv("FLEET_STATE_DIR"); dir != "" && store != nil {
		if line := describePreviousRun(readRunMarker(dir), time.Now()); line != "" {
			log.Print("muster: " + line)
		}
		thisRun = &runMarker{Pid: os.Getpid(), Ppid: os.Getppid(), Parent: parentName(os.Getppid()), StartedAt: startedAt}
		if err := writeRunMarker(dir, thisRun); err != nil {
			log.Printf("muster: could not record this run's start (%v); the next start will not be able to say how this one ended", err)
			thisRun = nil
		}
	}

	svc, err := service.NewWithState(self, store)
	if err != nil {
		log.Fatalf("muster: %v", err)
	}
	// The credentials a session presents as itself (#637). Nil unless the
	// operator switched the feature on; the service then accepts no session
	// bearer, exactly as before.
	svc.SetSessionCredentials(sessionCreds)
	// The service's own authority for long-lived peer reads (event
	// subscriptions, §14 D9). Never used for a proxied unary call — those
	// authenticate as this machine and assert the caller (§6, §13).
	svc.SetPeerCredential(peerCredential(token, cfgFile, self))

	// muster issue #94: an identity this machine's sessions carry, declared
	// once here instead of every caller passing the same variable on every
	// create forever. Config-file-only, like TrustRoots and DefaultRuntime —
	// which credential a machine's sessions should hold is a fact about this
	// machine, not the fleet. Validated once at startup (sessionenv.Validate)
	// for the same reason DefaultRuntime is: a typo here should be a message an
	// operator reads once, not a refusal every later caller meets. Parsed
	// BEFORE the runtime switch because more than one driver applies it (the
	// multiplexer driver and, since #280, the opencode driver).
	var sessionEnvEntries []sessionenv.Entry
	if cfgFile != nil && len(cfgFile.SessionEnv) > 0 {
		sessionEnvEntries = cfgFile.sessionEnv() // validated by validateConfigExtras above
	}

	// --- local runtime -------------------------------------------------
	var (
		localDriver driver.Driver
		runtimeID   fleet.RuntimeId
		// #185: the optional external delivery modules this machine enabled.
		// The zero value (nothing enabled) is the default and changes nothing.
		deliveryModules deliveryModuleSetup
		// #679: the driver whose trust-seed pass runs after the listeners bind, so
		// a slow pass cannot keep the port from answering. Nil for a runtime with
		// no tmux driver behind it.
		seedDriver *tmux.Driver
		// #679: the roots that pass seeds, carried out of the tmux case so the
		// interval loop can follow it after the listeners bind.
		trustSeedRoots []string
		// muster #640: the listeners, once they are made. The tmux driver is
		// built before them and asks where the messaging tool is at each start.
		boundListeners atomic.Pointer[listenerSet]
	)
	runtimeName := getenv("FLEET_RUNTIME", defaultRuntime())
	// Refused before anything is built, so a build that cannot run a driver never
	// reaches the case that would construct it (ADR 303).
	if err := checkRuntimeName(hostOS(), runtimeName); err != nil {
		log.Fatalf("muster: %v", err)
	}
	// muster #677: a retired key that is still set warns once here, driven from
	// the key table so every future retirement gets the warning for free. One
	// line per key, naming the release that stopped reading it and the issue
	// that retired it — never its value.
	for _, line := range retiredKeyWarnings(os.Getenv) {
		log.Print(line)
	}
	// muster #706: on Linux, every session runtime starts in one low-weight
	// systemd slice, so this service keeps its CPU under load. One launcher for
	// both runtimes, so what it finds out is said once.
	sessionSlice := newSessionSlice(hostOS(), os.LookupEnv, log.Printf)
	switch runtimeName {
	case runtimeTmux:
		// FLEET_TMUX_BIN exists because a non-interactive ssh session gets a
		// bare PATH (/usr/bin:/bin:/usr/sbin:/sbin on the machines this was
		// deployed to), and the multiplexer lives in a package manager's
		// prefix that differs by architecture. Relying on PATH resolution
		// here fails only under remote invocation, which is precisely how
		// this service gets deployed.
		opts := []tmux.Option{tmux.WithState(store), tmux.WithSessionSlice(sessionSlice)}
		// #637: the credential a session acts as itself with, minted at create.
		opts = append(opts, tmux.WithSessionCredentials(sessionCreds))
		// muster #640: and the messaging tool that credential authenticates.
		opts = append(opts, tmux.WithMessagingTool(func() string {
			if set := boundListeners.Load(); set != nil {
				return loopbackURL(set.status(), service.MCPPath)
			}
			return ""
		}))
		// #272/#275: the remote-control (or human-relay) grant for /rc and
		// /remote-control typed through `input`; see remoteControlInputGateOptions.
		opts = append(opts, remoteControlInputGateOptions(cfgFile)...)
		if bin := os.Getenv("FLEET_TMUX_BIN"); bin != "" {
			opts = append(opts, tmux.WithBinary(bin))
		}
		// #545: the sessions run on a server of their own, so a bare
		// multiplexer command inside one cannot reach the server that holds them.
		opts = append(opts, tmux.WithServer(tmuxServerName(os.Getenv("FLEET_STATE_DIR"), os.Getenv("FLEET_TMUX_SERVER"))))
		// #336: the explicit override of the macOS server-context guard. Never
		// the default; says so in the log, because it widens what a create may do.
		if os.Getenv("FLEET_TMUX_ALLOW_DESKTOP_SERVER") == "1" {
			opts = append(opts, tmux.WithAllowDesktopServer(true))
			log.Print("muster: FLEET_TMUX_ALLOW_DESKTOP_SERVER=1 — a create may start the session server from a non-Background macOS context (#336)")
		}
		// Where the runtime keeps its own record of each conversation. The
		// driver defaults this to OFF so that constructing one never reads a
		// real store; enabling it is a deployment decision, taken here.
		//
		// FLEET_RECORD_ROOT overrides the location, and setting it empty
		// turns the lookup off — at which point every session reports the
		// absent field, meaning nobody looked, rather than claiming no record
		// exists.
		if root, ok := os.LookupEnv("FLEET_RECORD_ROOT"); ok {
			opts = append(opts, tmux.WithRecordRoot(root))
		} else if home, err := os.UserHomeDir(); err == nil {
			opts = append(opts, tmux.WithRecordRoot(filepath.Join(home, ".claude", "projects")))
		}
		// Terminal path v2 (item c / D6) and #182: the runtime's per-process
		// identity directory. It names the conversation each running process
		// is in, which is how a session is identified that the record-root
		// lookup above cannot answer by name — a resumed session, or one
		// created without a name — and how a delivery is confirmed against the
		// right transcript. Same override/off pattern as FLEET_RECORD_ROOT
		// immediately above — FLEET_PROCESS_SESSIONS_ROOT set empty turns it
		// off, and every session then resolves by name alone.
		if root, ok := os.LookupEnv("FLEET_PROCESS_SESSIONS_ROOT"); ok {
			opts = append(opts, tmux.WithProcessSessionsRoot(root))
		} else if home, err := os.UserHomeDir(); err == nil {
			opts = append(opts, tmux.WithProcessSessionsRoot(filepath.Join(home, ".claude", "sessions")))
		}
		// muster #301: report each session's agent from its runtime process's
		// own command line, so Session.agent and the `agent` list filter hold
		// for a session this service did not create and for one older than the
		// create record. One process-table query per listing.
		opts = append(opts, tmux.WithProcessAgent())
		// muster #345: let a create confine the agent in the host's sandbox. On by
		// default, because an unattended session on this runtime otherwise runs
		// prompt-free with nothing confined; whether it is OFFERED is still the
		// host's answer, measured at the first capability read (the agent CLI must
		// start and authenticate under the profile), so a host where it does not
		// keeps refusing with the reason. FLEET_TMUX_SANDBOX=off opts out.
		if strings.ToLower(os.Getenv("FLEET_TMUX_SANDBOX")) != "off" {
			opts = append(opts, tmux.WithSandbox(tmux.SandboxOptions{}))
		}
		// muster #873: give each new session a fixed id the service makes,
		// apart from the name the multiplexer holds it under. Off by default;
		// turning it off again keeps the ids already made.
		if strings.ToLower(os.Getenv("FLEET_TMUX_FIXED_IDS")) == "on" {
			opts = append(opts, tmux.WithFixedIDs())
			log.Print("muster: FLEET_TMUX_FIXED_IDS=on — new terminal sessions get a fixed id of their own, apart from their name (#873)")
		}
		// Where the runtime keeps its own local credential material —
		// stat'ed, never read, to answer #12 (SessionState.CredentialGeneration,
		// EventMachineAccount). Same off-by-default reasoning as
		// FLEET_RECORD_ROOT above: a driver built for a test must not go
		// stat'ing a real file merely because it was constructed.
		//
		// FLEET_CREDENTIAL_PATH overrides the location, and setting it empty
		// turns the feature off — every session then reports the field
		// absent rather than a guessed value.
		if path, ok := os.LookupEnv("FLEET_CREDENTIAL_PATH"); ok {
			opts = append(opts, tmux.WithCredentialPath(path))
		} else if home, err := os.UserHomeDir(); err == nil {
			opts = append(opts, tmux.WithCredentialPath(filepath.Join(home, ".claude.json")))
		}
		// #47: pre-answer the runtime's folder-trust question — and, since
		// #211, its external-imports question — under a configured root: for
		// every session in a repository or worktree within the sweep's depth
		// bound, whoever started it, and for a plain folder or a deeper
		// repository only once a session is created there through this
		// service. See internal/trustseed and tmux.WithTrustSeed. Off by default, the
		// same way every feature above it is: no roots configured means no
		// state file is ever opened.
		//
		// FLEET_TRUST_ROOTS is a comma list, same shape as FLEET_PEERS
		// below; FLEET_CONFIG's own trustRoots is read when the env var is
		// unset, same precedence as peers. Neither ever names a real path
		// in this repository — both are machine-local configuration an
		// operator supplies, exactly like FLEET_PEERS' addresses.
		trustRoots := splitList(os.Getenv("FLEET_TRUST_ROOTS"))
		if cfgFile != nil && len(trustRoots) == 0 {
			trustRoots = cfgFile.TrustRoots
		}
		// Each root is absolute: validateConfigExtras refused the start otherwise.
		if len(trustRoots) > 0 {
			trustStatePath := os.Getenv("FLEET_TRUST_STATE_PATH")
			home, homeErr := os.UserHomeDir()
			if trustStatePath == "" {
				if homeErr != nil {
					log.Fatalf("muster: trust roots are configured but the home directory "+
						"could not be determined (needed for the state file path and the "+
						"never-seed-home guard): %v", homeErr)
				}
				trustStatePath = filepath.Join(home, ".claude.json")
			}
			if homeErr != nil {
				log.Fatalf("muster: trust roots are configured but the home directory "+
					"could not be determined (needed for the never-seed-home guard): %v", homeErr)
			}
			opts = append(opts, tmux.WithTrustSeed(trustStatePath, home, trustRoots))
			// The roots the seeder is ACTIVE under, not the length of the list: a
			// root it dropped must not be reported as configured (muster #469).
			log.Print(trustSeedStartLine(len(trustRoots), trustseed.ActiveRoots(home, trustRoots)))
		}
		// muster #790: one configuration folder per account, under the state
		// directory. Nothing happens until a create points the runtime at one.
		accountOpts := tmux.AccountFolderOptions{}
		if p := os.Getenv("FLEET_TRUST_STATE_PATH"); p != "" {
			accountOpts.StateFile = p
		}
		opts = append(opts, tmux.WithAccountFolders(accountOpts))
		// muster issue #94: this machine's declared session identity,
		// parsed and validated above the runtime switch.
		if len(sessionEnvEntries) > 0 {
			opts = append(opts, tmux.WithSessionEnv(sessionEnvEntries))
			log.Printf("muster: sessionEnv configured for %d entry(ies) (#94)", len(sessionEnvEntries))
		}
		// muster #148: the capture window had no caller, so its default
		// was hard-coded in practice. A pane whose composer has been pushed
		// past the window cannot be classified, #134's guard then correctly
		// refuses to send a key it cannot reason about, and the documented
		// way out ("wait for the composer to shrink") never arrives on an
		// unattended session. This lever keeps a composer from crossing the
		// window; it does not recover one already past it — #149 found no
		// in-driver proof that would, and the refusal now says so. Off by
		// default — an absent or non-positive value calls nothing and leaves
		// the built-in default in place.
		if raw := os.Getenv("FLEET_CAPTURE_LINES"); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n <= 0 {
				log.Printf("muster: ignoring FLEET_CAPTURE_LINES=%q (want a positive integer)", raw)
			} else {
				opts = append(opts, tmux.WithCaptureLines(n))
				log.Printf("muster: pane capture window set to %d lines (#148)", n)
			}
		}
		// muster #391: how long a `working` session's screen may hold still
		// before it reads stalled. The driver has a default (30m); this only
		// overrides it, or turns the judgement off.
		stallAfter, stallSet, stallNote := parseStallAfter(os.Getenv("FLEET_STALL_AFTER"))
		if stallNote != "" {
			log.Print("muster: " + stallNote)
		}
		if stallSet {
			opts = append(opts, tmux.WithStallAfter(stallAfter))
		}
		// muster #449: a listing reads a pane's screen only when the multiplexer
		// reports the pane moved, or the screen is older than the ceiling. On by
		// default; either bound set to 0/off puts every pane back to being read on
		// every pass.
		reuseAfter, reuseMax, reuseOn, reuseNotes := parseCaptureReuse(
			os.Getenv("FLEET_CAPTURE_IDLE_AFTER"), os.Getenv("FLEET_CAPTURE_IDLE_MAX"))
		for _, n := range reuseNotes {
			log.Print("muster: " + n)
		}
		if reuseOn {
			opts = append(opts, tmux.WithCaptureReuse(reuseAfter, reuseMax))
			log.Printf("muster: a pane quiet for %s is not read again until it moves or its screen is %s old (#449)",
				reuseAfter, reuseMax)
		}
		// muster #525: the multiplexer's read commands (listing, capturing) go over
		// persistent control-mode clients instead of one process per call, so the
		// fork rate does not grow with the number of sessions. On by default;
		// FLEET_TMUX_COMMAND_CHANNEL=off puts every read back on its own process.
		switch strings.ToLower(strings.TrimSpace(os.Getenv("FLEET_TMUX_COMMAND_CHANNEL"))) {
		case "off", "0", "false", "no":
			log.Print("muster: FLEET_TMUX_COMMAND_CHANNEL is off — every multiplexer read starts its own process (#525)")
		default:
			opts = append(opts, tmux.WithCommandChannel())
		}
		// #185: optional external delivery modules. Off unless
		// FLEET_DELIVERY_MODULES names one; resolved here, started after
		// reconciliation below, so a slow module never delays startup.
		exe, _ := os.Executable()
		deliveryModules = loadDeliveryModules(os.Getenv, exe, os.Getenv("FLEET_STATE_DIR"))
		for _, line := range deliveryModules.describe() {
			log.Print("muster: " + line)
		}
		if len(deliveryModules.Enabled) > 0 {
			deliveryModules.Config.Logf = log.Printf
			opts = append(opts, tmux.WithDeliveryModules(deliveryModules.Config))
		}
		// muster #400: the models a client may offer for a create here. Empty
		// keeps the CLI's documented aliases.
		if ids := cfgFile.declaredModels(tmux.DefaultRuntime); len(ids) > 0 {
			opts = append(opts, tmux.WithModels(ids))
		}
		// muster #526: the effort levels a client may switch a running session to.
		if levels := cfgFile.declaredEfforts(tmux.DefaultRuntime); len(levels) > 0 {
			opts = append(opts, tmux.WithEfforts(levels))
		}
		// muster #577: the opt-in to relaying the engine's status line, for the plan
		// usage on the runtime's credential row. Off unless the config file says so.
		opts = append(opts, statusLineRelayOptions(cfgFile)...)
		opts = append(opts, nextTurnOptions()...)
		d := tmux.New(self, opts...)
		// #180: this machine's own sessionEnv may not name a variable the
		// delivery module reserves either — the module is the sole setter.
		if err := d.ValidateSessionEnvReserved(); err != nil {
			log.Fatalf("muster: %v", err)
		}
		// An unreadable key table is surfaced, never absorbed: continuing
		// with an empty one is exactly the behaviour §10 calls a disaster.
		if err := d.StateError(); err != nil {
			log.Fatalf("muster: %v", err)
		}
		// Startup is reconciliation for trust seeding too: a worktree that
		// existed before this process started should not have to wait for
		// the first interval tick, any more than the reconciliation block
		// below waits to report what it found. The pass is recorded here and
		// run below, once the listeners are bound (muster #679): a pass a
		// wedged filesystem makes slow must not hold the port closed.
		seedDriver = d
		trustSeedRoots = trustRoots
		localDriver, runtimeID = d, tmux.DefaultRuntime
	case runtimeStub:
		localDriver, runtimeID = &stub.Driver{DeadlineMs: 5000}, "stub"
	case runtimeNone:
		// No primary driver. localDriver stays nil, and nothing below needs one:
		// the reconcile and module blocks type-assert it (a nil interface fails
		// the assertion), and the sweep, listings and /v1/runtimes read only what
		// is registered. An optional runtime enabled below is then the machine's
		// one local runtime; none enabled leaves a service that fronts its peers.
		log.Print("muster: FLEET_RUNTIME=none — no primary local runtime on this machine")
	}
	if localDriver != nil {
		if err := svc.RegisterLocalDriver(runtimeID, localDriver); err != nil {
			log.Fatalf("muster: registering local runtime: %v", err)
		}
	}

	// --- second local driver (muster issue #55) --------------------
	//
	// Additive and optional, unlike the switch above: this machine may run
	// tmux (or stub) AND opencode at once, which is the entire proof #55
	// exists to make — a second local driver, registered alongside the
	// first, against a genuinely different runtime.
	//
	// A missing opencode binary is logged and skipped, never fatal
	// (log.Fatalf above, for FLEET_RUNTIME, is deliberately NOT mirrored
	// here). tmux is this daemon's baseline runtime, present at every
	// deployment; opencode is optional and additive, so its absence must
	// not take the whole fleet daemon down. This is opencode.New /
	// opencode.Probe's own "absent install is a first-class answer, not a
	// startup crash" contract, discharged at the one place that decides
	// what to do about it.
	//
	// "Skipped" no longer means "gone" (muster #297). A runtime the operator
	// enabled is recorded as unavailable with the reason and listed on
	// GET /v1/runtimes; and a probe that merely did not answer in time — the
	// machine was busy — is retried in the background and registered when it
	// does, instead of staying out until the next restart.
	var opencodeDriver atomic.Pointer[opencode.Driver]
	stopOpencode := func() {}
	stopCodex := func() {}
	var stopACP []func()

	// --- listeners ------------------------------------------------------
	//
	// Bind narrowly by default (§6.1: "Default to loopback. Exposure
	// beyond it is explicit configuration, never a side effect of
	// enabling federation.") No specific host or port is hardcoded here —
	// the fleet's actual port assignment is an operational fact, not a
	// specification one. Loopback is always among them (see withLoopback).
	//
	// They are made here and, for most of a start, bound far below. muster #639:
	// with the opencode runtime and per-session credentials both on, the loopback
	// ones are bound now, because the runtimes that driver starts — the sessions
	// it starts again as it is built — connect the messaging tool as they come
	// up and never try a failed connection again. Until the service is ready
	// they answer that handshake and nothing else (service.StartupHandler).
	addrs := withLoopback(splitList(getenv("FLEET_ADDR", "127.0.0.1:0")))
	serving := &handlerSwitch{}
	srv := &http.Server{Handler: serving}
	announceListening := func(addr string) {
		log.Printf("muster: listening on %s (machine=%s runtime=%s)", addr, self, runtimeLabel(runtimeID))
	}
	var ready atomic.Bool
	listeners := newListenerSet(srv, func(ln net.Listener) {
		if !ready.Load() {
			log.Printf("muster: startup: %s is bound for the sessions' messaging tool only until the service is ready (#639)", ln.Addr())
			return
		}
		announceListening(ln.Addr().String())
	})
	boundListeners.Store(listeners)
	// The messaging tool's address, empty when a session is not given it.
	messagingURL := ""
	codexCfg, codexOn := codexDriverConfig(cfgFile, os.Getenv)
	if sessionCreds != nil && (getenv("FLEET_RUNTIME_OPENCODE", "") == "1" || codexOn || len(cfgFile.acpRuntimes()) > 0) {
		first, rest := splitLoopback(addrs)
		serving.use(svc.StartupHandler())
		if err := listeners.start(first); err != nil {
			log.Fatalf("muster: %v", err)
		}
		addrs = rest
		messagingURL = loopbackURL(listeners.status(), service.MCPPath)
	}
	// muster #451: the one refresher of this machine's ChatGPT sign-in. It idles —
	// one small file read every half minute — until someone runs `muster grant
	// login`, so a machine that never does behaves exactly as it did before. It is
	// the only party that ever refreshes the sign-in; sessions get an access token.
	stopGrant := func() {}
	var grantRefresher *grant.Refresher
	// muster #532: the plan's usage figures, read on the poller's own interval with
	// the sign-in's access token; a client's request only returns the last reading.
	var planUsage *grant.UsagePoller
	// muster #498: the sign-in's start-and-poll pair for the credentials routes, and the
	// variables clients link over them. Both live under the state directory, so a
	// machine with none has neither and those routes answer unsupported.
	var grantLogins *grant.Logins
	var linkedEnv *sessionenv.Linked
	if stateDir := os.Getenv("FLEET_STATE_DIR"); stateDir != "" && getenv("FLEET_RUNTIME_OPENCODE", "") == "1" {
		grantStore := grant.NewStore(stateDir)
		grantRefresher = grant.NewRefresher(grantStore, grant.NewClient(),
			grant.WithLogf(func(format string, args ...any) { log.Printf("muster: "+format, args...) }))
		grantCtx, grantCancel := context.WithCancel(context.Background())
		grantLogins = grant.NewLogins(grantCtx, grantStore, grant.NewClient())
		linkedEnv = sessionenv.NewLinked(stateDir)
		grantDone := make(chan struct{})
		go func() {
			defer close(grantDone)
			grantRefresher.Run(grantCtx)
		}()
		var waitPlanUsage func()
		planUsage, waitPlanUsage = startPlanUsagePoller(grantCtx, grantRefresher,
			splitList(os.Getenv("FLEET_OPENCODE_PROVIDERS")),
			grant.WithUsageLogf(func(format string, args ...any) { log.Printf("muster: "+format, args...) }))
		stopGrant = func() {
			grantCancel()
			<-grantDone
			waitPlanUsage()
		}
	}
	if getenv("FLEET_RUNTIME_OPENCODE", "") == "1" {
		bin := os.Getenv("FLEET_OPENCODE_BIN")
		idleStop, idleStopNote := parseIdleStop(os.Getenv("FLEET_OPENCODE_IDLE_STOP"))
		if idleStopNote != "" {
			log.Print("muster: " + idleStopNote)
		}
		memLimit, memLimitNote := parseMemoryLimit(os.Getenv("FLEET_OPENCODE_MEMORY_LIMIT"))
		if memLimitNote != "" {
			log.Print("muster: " + memLimitNote)
		}
		memBudget, memBudgetNote := parseMemoryBudget(os.Getenv("FLEET_OPENCODE_MEMORY_BUDGET"), memLimit)
		if memBudgetNote != "" {
			log.Print("muster: " + memBudgetNote)
		}
		listBudget, listBudgetNote := parseListBudget(os.Getenv("FLEET_OPENCODE_LIST_BUDGET"))
		if listBudgetNote != "" {
			log.Print("muster: " + listBudgetNote)
		}
		resumeGap, resumeGapNote := parseResumeGap(os.Getenv("FLEET_OPENCODE_RESUME_GAP"))
		if resumeGapNote != "" {
			log.Print("muster: " + resumeGapNote)
		}
		resumeParallel, resumeParallelNote := parseResumeParallel(os.Getenv("FLEET_OPENCODE_RESUME_PARALLEL"))
		if resumeParallelNote != "" {
			log.Print("muster: " + resumeParallelNote)
		}
		adoptRuntimes, adoptNote := parseAdoption(os.Getenv("FLEET_OPENCODE_ADOPT"))
		if adoptNote != "" {
			log.Print("muster: " + adoptNote)
		}
		if cfgFile.operatorAgentsFile() != "" {
			log.Printf("muster: opencode operator agents configured (#396)")
		}
		if n := len(cfgFile.operatorInstructionFiles()); n > 0 {
			log.Printf("muster: opencode operator instruction files configured: %d (#504)", n)
		}
		// muster #466: the operator's tool servers. The count only: a name, a command or
		// an address in a log line is how a credential-adjacent detail leaks.
		toolServers, err := opencode.ParseOperatorToolServers(cfgFile.operatorToolServers())
		if err != nil {
			log.Fatalf("muster: %v", err) // validateConfigExtras refused this already; unreachable
		}
		if n := toolServers.Len(); n > 0 {
			log.Printf("muster: opencode operator tool servers configured: %d (#466)", n)
		}
		// muster #631: the operator's plugin files. The count only, as above.
		plugins, err := opencode.ParseOperatorPlugins(cfgFile.operatorPlugins())
		if err != nil {
			log.Fatalf("muster: %v", err) // validateConfigExtras refused this already; unreachable
		}
		if n := plugins.Len(); n > 0 {
			log.Printf("muster: opencode operator plugins configured: %d (#631)", n)
		}
		stopOpencode = svc.StartOptionalRuntime(context.Background(), service.OptionalRuntime{
			Runtime:    opencode.DefaultRuntime,
			DeadlineMs: opencode.DefaultDeadlineMs,
			// muster #1025: a runtime enabled but not up yet still names the
			// engine it would run.
			Engine: opencode.Engine,
			Build: func(ctx context.Context, attempt int) (driver.Driver, error) {
				opts := []opencode.Option{
					opencode.WithBinary(bin),
					opencode.WithSessionSlice(sessionSlice),
					// #637: the credential a session acts as itself with, minted at
					// create and handed over in MUSTER_SESSION_TOKEN_FILE.
					opencode.WithSessionCredentials(sessionCreds),
					// muster #639: and the messaging tool that credential authenticates,
					// written into every session's own configuration.
					opencode.WithMessagingTool(messagingURL),
					// muster #280: opencode sessions run in a process of their own with a
					// BUILT environment. The machine's sessionEnv reaches them too, and
					// FLEET_OPENCODE_PATH (comma-separated, absolute, none under the
					// service user's home) adds directories to the PATH they get, ahead of
					// the system ones.
					opencode.WithSessionEnv(sessionEnvEntries),
					// muster #458: which credential an openai session runs on when both a
					// sign-in and an API key reach the machine. Unset keeps the default.
					opencode.WithCredentialRules(cfgFile.credentialRules()),
					// muster #282: with a state directory, opencode sessions survive a
					// restart of this service; without one they are forgotten, as before.
					opencode.WithStateDir(os.Getenv("FLEET_STATE_DIR")),
					opencode.WithRuntimePath(splitList(os.Getenv("FLEET_OPENCODE_PATH"))),
					opencode.WithSandboxReadPaths(splitList(os.Getenv("FLEET_OPENCODE_SANDBOX_READ"))),
					// muster #293: which providers a session may use. Unset keeps the
					// runtime's built-in hosted provider off.
					opencode.WithProviders(splitList(os.Getenv("FLEET_OPENCODE_PROVIDERS"))),
					// muster #396: agents the operator defines once, written into every
					// session's own configuration. The path is fixed here; the file is
					// read again on every create. Empty defines none.
					opencode.WithOperatorAgents(cfgFile.operatorAgentsFile()),
					// muster #504: instruction files the operator names, copied into every
					// session's own directory. The paths are fixed here; each file is read
					// again on every create. Empty names none.
					opencode.WithOperatorInstructions(cfgFile.operatorInstructionFiles()),
					// muster #466: tool servers the operator defines, given to each session
					// its selector matches. Fixed here; judged again against every create and
					// relaunch. Empty defines none.
					opencode.WithOperatorToolServers(toolServers),
					// muster #631: plugin files the operator names, given only to a session
					// whose agent definition names one. Fixed here; read at every start.
					opencode.WithOperatorPlugins(plugins),
					// muster #398: the driver says, one line per process, when it stops a
					// server an earlier service left running.
					opencode.WithLogf(func(format string, args ...any) { log.Printf("muster: "+format, args...) }),
				}
				// muster #421: stop a session's server after this long with nothing to do and
				// start it again on the next input. Off unless set; needs FLEET_STATE_DIR.
				if idleStop > 0 {
					opts = append(opts, opencode.WithIdleStop(idleStop))
				}
				// muster #534, #541: stop a session's runtime that holds more than this
				// much resident memory; the next input starts it again. On by default
				// at 25% of physical memory, `0`/`off` to disable; needs
				// FLEET_STATE_DIR, and measures on Linux only.
				if memLimit > 0 {
					opts = append(opts, opencode.WithMemoryLimit(memLimit))
				}
				// muster #554: the same measurement against all the sessions together;
				// over the budget, one session is stopped per pass, the largest idle one
				// first. On by default at 50% of physical memory, `0`/`off` to disable.
				if memBudget > 0 {
					opts = append(opts, opencode.WithMemoryBudget(memBudget))
				}
				// muster #554: a restart relaunches the recorded sessions a few at a
				// time with a pause after each process start, so many sessions are a
				// trickle of starts and not a wall. On by default; `0`/`off` removes
				// the pause.
				opts = append(opts, opencode.WithResumePacing(resumeParallel, resumeGap))
				// muster #576: a clean stop leaves the runtimes running and the next start adopts them.
				opts = append(opts, opencode.WithAdoption(adoptRuntimes))
				// muster #549: how long one listing waits for one server's status
				// before answering from the last state it read. Unset keeps the
				// driver's 5s bound, well inside the 30s deadline one busy server
				// used to spend.
				if listBudget > 0 {
					opts = append(opts, opencode.WithListBudget(listBudget))
				}
				// muster #451: sessions whose provider policy permits openai get this
				// machine's ChatGPT sign-in as an access token, and follow its renewals.
				if grantRefresher != nil {
					opts = append(opts, opencode.WithGrant(grantRefresher))
					// muster #578: only a started poller is handed on; a nil
					// *grant.UsagePoller would become a non-nil interface and
					// Usage() would panic.
					if planUsage != nil {
						opts = append(opts, opencode.WithPlanUsage(planUsage))
					}
				}
				// muster #498: what the credentials routes link and sign in, reaching sessions
				// beside the declared sessionEnv entries.
				if linkedEnv != nil {
					opts = append(opts, opencode.WithLinkedEnv(linkedEnv), opencode.WithLogins(grantLogins))
				}
				if attempt > 0 {
					// The first try gates startup, so it is short. The retries
					// gate nothing, and the reason they exist is a binary that
					// was too slow: give it the time a loaded machine needs.
					opts = append(opts, opencode.WithProbeTimeout(retryProbeTimeout))
				}
				d, err := opencode.New(ctx, self, opts...)
				if err != nil {
					return nil, err
				}
				// Held before it is registered, so the shutdown below can stop
				// it however registration goes.
				opencodeDriver.Store(d)
				return d, nil
			},
		})
	}
	if codexOn {
		// muster #1037: the count only, as for opencode above. The paths are fixed at
		// start; the files are read on every create.
		if n := len(cfgFile.codexInstructions()); n > 0 {
			log.Printf("muster: codex operator instruction files configured: %d (#1037)", n)
		}
		codexCfg.Machine, codexCfg.SessionEnv, codexCfg.Slice = self, sessionEnvEntries, sessionSlice
		codexCfg.Credentials, codexCfg.MessagingURL = sessionCreds, messagingURL
		stopCodex = startCodex(svc, codexCfg)
	}
	for _, id := range cfgFile.acpRuntimes() {
		c := cfgFile.ACP[string(id)]
		stopACP = append(stopACP, startACP(svc, acp.Config{Machine: self, Runtime: id, Profile: c.Profile, Binary: c.Binary,
			Path: c.Path, Guard: c.guard(), GuardService: c.guardService(), StateDir: os.Getenv("FLEET_STATE_DIR"), SessionEnv: sessionEnvEntries, Slice: sessionSlice,
			Credentials: sessionCreds, MessagingURL: messagingURL, ServiceFiles: serviceFiles(os.Getenv)}))
	}

	// The bare-id tiebreak once a second local driver is registered
	// (muster issue #60, ⚖ ruling). Config-file-only, like TrustRoots
	// and Peers: which runtimes exist is a fact about this machine, not the
	// fleet, and belongs in the file an operator already edits per machine.
	//
	// Validated HERE, against every local driver this instance will ever
	// register, so a typo fails startup once (guardrail 1) instead of
	// turning every ambiguous bare-id call into a `not_found` that reads
	// exactly like sessions having disappeared.
	if cfgFile != nil && cfgFile.DefaultRuntime != "" {
		if err := svc.SetDefaultRuntime(fleet.RuntimeId(cfgFile.DefaultRuntime)); err != nil {
			log.Fatalf("muster: %v", err)
		}
		log.Printf("muster: default runtime %q configured for bare-id resolution (§60)", cfgFile.DefaultRuntime)
	}

	// The `prompt` (create) / `text` (input) length limit, made a machine
	// setting by muster #130 instead of a compiled-in constant.
	// Config-file-only and validated here for the same reason DefaultRuntime
	// is just above: a typo or a meaningless value should fail startup once,
	// not turn into a confusing refusal on the first caller that hits it.
	// Zero (absent from the file) is left alone deliberately — Service
	// already starts with the shipped default in force, and #130 requires
	// an unconfigured deployment to behave exactly as it did before this
	// setting existed.
	if cfgFile != nil && cfgFile.MaxInputBytes != 0 {
		if err := svc.SetMaxInputBytes(cfgFile.MaxInputBytes); err != nil {
			log.Fatalf("muster: %v", err)
		}
		log.Printf("muster: input length limit %d bytes configured (#130)", cfgFile.MaxInputBytes)
	}
	// #509: the operator's policy over what a create may be given (today the access
	// of a portable agent definition). Validated by validateConfigExtras above; read
	// once, so changing it needs a restart.
	if policy := cfgFile.createPolicy(); len(policy) > 0 {
		if err := svc.SetCreatePolicy(policy); err != nil {
			log.Fatalf("muster: %v", err)
		}
		log.Printf("muster: createPolicy configured (%d rules: %s) (#509)", len(policy), policy.Describe())
	}
	// #1026: the operator's machine-wide sleep bounds (docs/adr/engine-sleep.md,
	// decision 8). Validated by validateConfigExtras above, so a bad object has
	// already stopped the start; read once, so changing it needs a restart.
	if sleep := cfgFile.sleepPolicy(); sleep != (createpolicy.SleepPolicy{}) {
		if err := svc.SetSleepPolicy(sleep); err != nil {
			log.Fatalf("muster: %v", err)
		}
		log.Printf("muster: sleep configured (%s) (#1026)", sleep.Describe())
	}
	// #185: the names a caller may force with `route`. The service checks them
	// in its request-shape switch, before any driver is resolved, so this is
	// set whether or not the module's executable is present.
	if err := svc.SetDeliveryModuleRoutes(deliveryModules.Enabled); err != nil {
		log.Fatalf("muster: %v", err)
	}
	// #414: what GET /v1/health says about them — enabled, found, and skipped
	// with the reason — so a module the log says was skipped is visible to a
	// poller too. Nothing is reported when none was configured.
	svc.SetDeliveryModulesStatus(deliveryModules.healthStatus())
	// A negative number of days was refused above (validateConfigExtras); zero is
	// "not set" and leaves the default in force.
	if cfgFile != nil && cfgFile.ClosedRetentionDays != 0 {
		svc.SetClosedRetention(time.Duration(cfgFile.ClosedRetentionDays) * 24 * time.Hour)
		log.Printf("muster: closed-session records kept %d days (#179)", cfgFile.ClosedRetentionDays)
	}
	if cfgFile != nil && cfgFile.InputAuditRetentionDays != 0 {
		svc.SetInputAuditRetention(time.Duration(cfgFile.InputAuditRetentionDays) * 24 * time.Hour)
		log.Printf("muster: input audit records kept %d days (#330)", cfgFile.InputAuditRetentionDays)
	}

	if cfgFile != nil && cfgFile.DeferredExpiryHours != 0 {
		svc.SetHoldExpiry(time.Duration(cfgFile.DeferredExpiryHours) * time.Hour)
		log.Printf("muster: deferred sends kept %d hours (#588)", cfgFile.DeferredExpiryHours)
	}

	// muster #750: how often messages from other sessions may start one
	// session's turns. The service starts with the default in force; the file
	// changes it only when it says so, including "off".
	if cfgFile != nil && cfgFile.SessionMessagesPerHour.set {
		svc.SetSessionMessagesPerHour(cfgFile.SessionMessagesPerHour.perHour)
		if n := cfgFile.SessionMessagesPerHour.perHour; n == 0 {
			log.Printf("muster: no bound on messages from other sessions (#750): they are neither counted nor kept")
		} else {
			log.Printf("muster: a session takes %d messages from other sessions per hour (#750)", n)
		}
	}

	// muster #623: resuming the sessions a usage limit cut off. Off by default;
	// the manual call works either way.
	quotaMode, quotaText := cfgFile.quotaResume()
	svc.SetQuotaResume(quotaMode, quotaText)
	if quotaMode == fleet.QuotaResumeOn {
		log.Printf("muster: sessions a usage limit cut off are resumed after the reset (quota.resumeAfterReset, #623)")
	}

	// muster #735: continuing past the account-changed dialog. Off by default.
	if cfgFile.continuesAccountChanged() {
		svc.SetAccountChangedContinue(true)
		log.Printf("muster: the account-changed dialog is continued without asking (accountChanged, #735): " +
			"the new account's organization may be able to read the conversation")
	}

	// muster #694: the closer. On by default; it acts only on a session that carries
	// `done` or `idle-close`, so a fleet that never sets either sees no change.
	closerCfg, closerNotes := parseCloser(os.Getenv("FLEET_AUTO_CLOSE"), os.Getenv("FLEET_DONE_IDLE"))
	for _, n := range closerNotes {
		log.Print("muster: " + n)
	}
	svc.SetCloser(closerCfg)

	// #565, #604: the key lists whose signed human proofs make an input the
	// user's own turn, and the host's people file that names each proof person
	// id. Split into a helper so a test can drive it without a whole start.
	configureHumanProof(svc, cfgFile)
	// #566: proof-only retires the grant, humanRelayFor and peer assertions, so
	// only a valid proof above makes an input the user's own turn.
	if cfgFile.humanRelayProofOnly() {
		svc.SetHumanRelayProofOnly(true)
		log.Printf("muster: human relay is proof-only: only a signed human proof makes an input a person's own (#566)")
	}

	// --- peers ---------------------------------------------------------
	//
	// A peer that is unreachable right now is still a configured peer:
	// §5.7 requires it to surface as a source reporting unreachable, not to
	// vanish from the fleet because it happened to be down at startup. So
	// registration never probes and never fails on reachability.
	handPeers, err := resolvePeers(os.Getenv("FLEET_PEERS"), cfgFile)
	if err != nil {
		log.Fatalf("muster: bad peer list: %v", err)
	}
	// The owner-signed machine list (muster #351), over the hand-written peers.
	// In only mode a list that does not verify stops the start; in prefer it is
	// reported and the hand-written peers stand; in shadow it only reports.
	listOut := loadMachineList(cfgFile, os.Getenv("FLEET_STATE_DIR"), self)
	if listOut.mode != listModeOff {
		log.Printf("muster: %s", listOut.describe())
		if listOut.mode == listModeShadow {
			for _, line := range listOut.shadowDiff(handPeers) {
				log.Printf("muster:   (shadow, not applied) %s", line)
			}
		}
	}
	// validateConfigExtras already refused a list that must verify and does not.
	// This outcome is a second read of the same file, kept because the peers below
	// are built from it; it differs from the first only if the file changed
	// between the two, and then it is this one the service would run on.
	if err := listOut.fatal(); err != nil {
		log.Fatalf("muster: %v", err)
	}
	peerList := listOut.peers(handPeers)
	if err := listOut.commit(); err != nil {
		log.Fatalf("muster: recording the machine list sequence: %v", err)
	}
	// Peers are built and registered through the same code a live reload uses
	// (reload.go), so a start and a reload cannot disagree about how a peer is
	// made. A peer that is down stays configured (§5.7).
	rl := &reloader{
		path:   os.Getenv("FLEET_CONFIG"),
		getenv: os.Getenv,
		self:   self,
		svc:    svc,
		builder: &peerBuilder{
			self: self, stateDir: os.Getenv("FLEET_STATE_DIR"),
			token: token, selfBuild: selfBuild,
		},
		token:     token,
		listOut:   listOut,
		statusDir: os.Getenv("FLEET_STATE_DIR"),
		applied:   cfgFile,
		lastHash:  contentHash(cfgRaw),
		peers:     map[fleet.MachineId]appliedPeer{},
	}
	if err := rl.startPeers(peerList, cfgFile); err != nil {
		log.Fatalf("muster: %v", err)
	}

	// Two independent grants (§6, and defect D6 for why one was not enough):
	// what this HOST exposes, and what this instance may do as a CLIENT.
	allowLocal := os.Getenv("FLEET_ALLOW_MUTATIONS") == "1"
	allowRelay := os.Getenv("FLEET_ALLOW_RELAY") == "1"
	log.Printf("muster: local mutations=%v · relay to peers=%v (§6; both default off)",
		allowLocal, allowRelay)
	svcCfg := service.Config{
		Token:               token,
		AllowLocalMutations: allowLocal,
		AllowPeerRelay:      allowRelay,
	}
	if cfgFile != nil {
		principals, err := cfgFile.principals()
		if err != nil {
			log.Fatalf("muster: %v", err)
		}
		principals = listOut.principalsFor(principals, handPeers)
		// A live table, so a reload swaps it without rebuilding the mux (#347).
		rl.table = service.NewPrincipalTable(principals)
		svcCfg.Table = rl.table
		// A peer may fetch the list in force and, holding push-list, hand over a
		// newer one (muster #352). Only a service with a config file has the
		// reloader that puts a list into force.
		svcCfg.MachineList = machineListAPI{rl}
		// The profiling endpoint (muster #450): off unless the operator switched it
		// on, and then still only for a principal that holds `debug`.
		svcCfg.Profiling = cfgFile.ProfilingEndpoint
		if svcCfg.Profiling {
			log.Printf("muster: profiling endpoint ON (profilingEndpoint) — GET /v1/debug/pprof/ for principals holding the debug grant; restart to turn it off")
		}
		// The record route (muster #441): served unless the operator refused it
		// wholesale here. The grant that guards it is nobody's by default.
		svcCfg.RefuseRecord = cfgFile.RefuseRecordReads
		if svcCfg.RefuseRecord {
			log.Printf("muster: record route REFUSED (refuseRecordReads) — GET …/record answers 501 \"record-off\" for every caller; restart to turn it back on")
		}
		for _, p := range principals {
			log.Printf("muster: principal %q grants=%v", p.Name, p.Grants)
		}
	}
	mux := service.NewMux(svc, svcCfg)

	// --- reconciliation (§12) ------------------------------------------
	//
	// Startup is reconciliation, not initialisation: sessions outlive the
	// service that manages them. The reconcile itself runs below, in the
	// background, AFTER the listeners are open (muster #508): on a machine with
	// about a hundred sessions it takes over a minute, and the port used to stay
	// closed for all of it. What has to happen BEFORE the first request can be
	// accepted is only this: the baseline it will classify against is read, and the
	// record store is held (BeginReconcile), because an ordinary read records the
	// live set and the reconcile must not compare the world against what its own
	// clients just wrote (F30). And a call that would change a session is refused,
	// retryably, until the result is applied (service.SetReconciling).
	reconciles := takeBaseline(svc, localDriver)

	// Said of the whole configured list, loopback entries already bound included.
	for _, a := range splitList(getenv("FLEET_ADDR", "127.0.0.1:0")) {
		if strings.HasPrefix(a, "0.0.0.0:") {
			log.Print("muster: WARNING binding 0.0.0.0 — this service can read paths and (when mutations are enabled) start processes; bind a specific interface instead")
		}
	}

	// Listen on every configured address, and always on loopback (see
	// withLoopback). Each entry is wanted, not required (#335): one whose
	// address is not on this machine yet waits and is bound when it appears,
	// so a machine known by several addresses, only some present at a time,
	// stays reachable on whichever exists. Every other bind failure is still
	// fatal at startup: a service that came up on some of its addresses
	// because the rest were misconfigured is a service whose reachability
	// depends on which client you ask, and that is the ambiguity F36 was about.
	//
	// The baseline is read and the record store held: everything is served from
	// here on, by the listeners bound early as well as by the rest.
	serving.use(mux)
	ready.Store(true)
	for _, st := range listeners.status() {
		if st.Listening != "" {
			announceListening(st.Listening)
		}
	}
	if err := listeners.start(addrs); err != nil {
		log.Fatalf("muster: %v", err)
	}
	go listeners.run(addrRetryInterval)

	// muster #679: the trust-seed startup pass runs here, in the background, its
	// place in the order kept — before the reconcile — but only after the port is
	// open, so a worktree on a wedged filesystem cannot keep /v1/health from
	// answering within the bound the rest of startup keeps (#508).
	if seedDriver != nil {
		go runTrustSeedStart(seedDriver, trustSeedRoots)
		go runAccountAnswersLoop(seedDriver, trustSeedInterval())
	}

	// Pick up edits to the principal and peer tables without a restart (#347).
	if rl.table != nil {
		reloadCtx, stopReload := context.WithCancel(context.Background())
		defer stopReload()
		// The service is up on this file: say so before the first poll can say
		// anything else, and drop what the previous process recorded (#370).
		rl.recordStart()
		go rl.run(reloadCtx, reloadPollInterval)
		log.Printf("muster: watching the config file for principal and peer changes (SIGHUP applies it now)")
	}

	// The rest of startup, in order, in the background: the reconcile, the delivery
	// lanes it decides, the modules, the sweep. Cancelled, and waited for briefly,
	// at shutdown so nothing here starts a process after the stop below.
	startupCtx, stopStartup := context.WithCancel(context.Background())
	startupDone := make(chan struct{})
	if reconciles {
		log.Printf("muster: startup: reconciling in the background — reads are served; changes to sessions answer 504 reason=%s until it finishes", fleet.ReasonReconciling)
	}
	go func() {
		defer close(startupDone)
		finishStartup(startupCtx, svc, localDriver, reconciles, startedAt)
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	sig := <-stop
	log.Printf("muster: stopping on %s after %s (pid %d, started by pid %d %s) — the service's runtimes stop with it (#554)",
		sig, time.Since(startedAt).Round(time.Second), os.Getpid(), os.Getppid(), parentName(os.Getppid()))
	if thisRun != nil {
		now := time.Now()
		thisRun.StoppedAt, thisRun.Signal = &now, sig.String()
		if err := writeRunMarker(os.Getenv("FLEET_STATE_DIR"), thisRun); err != nil {
			log.Printf("muster: could not record this stop: %v", err)
		}
	}

	// muster #993: before anything is taken down, so that a session that goes
	// away from here on is left for the next start to find.
	svc.StopSweeps()
	stopStartup()
	// muster #714: first of all, so a paced relaunch closes no further session
	// while the rest is being taken down.
	svc.StopRelaunches()
	// muster #623: and sends nothing more to a session.
	svc.StopQuotaResume()
	// muster #735: and answers no more dialogs.
	svc.StopAccountChanged()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	listeners.stop()
	_ = srv.Shutdown(ctx)
	// A startup still running has been told to stop; give it a moment so a module
	// it was about to start is not started after the stop below.
	select {
	case <-startupDone:
	case <-time.After(5 * time.Second):
	}

	// #868, then #525, then #185: the local driver's substitute readers and
	// writers, in the order they must go. A driver without any of these
	// interfaces is left alone.
	stopLocalDriver(localDriver)

	// This process spawned an opencode server for each live session (#280);
	// nothing else will stop them.
	// Stop the background registration first: after it returns nothing more
	// is registered, so the driver held below is the last one there will be.
	stopOpencode()
	if d := opencodeDriver.Load(); d != nil {
		if err := d.Shutdown(); err != nil {
			log.Printf("muster: stopping opencode server: %v", err)
		}
	}
	stopCodex() // ends a sign-in or a create in progress; its sessions go on
	for _, stop := range stopACP {
		stop() // ends a create in progress; the sessions go on
	}
	stopGrant() // after the driver: a renewal in flight finishes into a driver that has stopped listening

	// Last, once nothing is left to publish: make the persisted event cursor the
	// exact one, so a subscriber that was caught up before this stop resumes after
	// the restart instead of being told cursor_expired (#418). A failure is not
	// fatal — the file keeps its ceiling, the next start reads as a crash, and
	// every subscriber refetches.
	if err := svc.Close(); err != nil {
		log.Printf("muster: persisting the exact event cursor on stop: %v — the next start will ask subscribers to resync", err)
	}
}

// stopLocalDriver takes down a local driver's substitute readers and writers
// before the process exits, in the order they must go: the reads still waiting on
// a stopped multiplexer server are refused and their clients killed first (muster
// #868, #960), then the clients kept for the multiplexer's command
// channel are detached (#525), and last the delivery modules' stdin is closed
// so they keep their on-disk state (#185). Anything that does not implement an
// interface is left alone.
func stopLocalDriver(localDriver any) {
	if dr, ok := localDriver.(interface{ StopDefaultReads() }); ok {
		dr.StopDefaultReads()
	}
	if cc, ok := localDriver.(interface{ CloseCommandChannel() }); ok {
		cc.CloseCommandChannel()
	}
	if sm, ok := localDriver.(interface{ StopDeliveryModules() }); ok {
		sm.StopDeliveryModules()
	}
}

func getenv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// remoteControlInputGateOptions is the tmux driver option for #272's gate:
// require the remote-control or human-relay grant for /rc and /remote-control
// typed through `input`. The gate is ON unless the config file sets
// gateRemoteControlInput to false (muster #275, the flip #272 promised after
// one release), and on when there is no config file at all — a nil cfgFile is
// "no file", which gatesRemoteControlInput reads as the default, not as "off".
// The driver's own zero value is off, so the gate is switched on here rather
// than left to it, and the opt-out is logged so an operator reading the log
// can see which way this machine came up.
func remoteControlInputGateOptions(cfgFile *fileConfig) []tmux.Option {
	if !cfgFile.gatesRemoteControlInput() {
		log.Printf("muster: input gate OFF — gateRemoteControlInput is false in the config file, so a caller holding only send can turn remote control on through input (#272, #275)")
		return nil
	}
	log.Printf("muster: input gate on — /rc and /remote-control need the remote-control or human-relay grant (#272)")
	return []tmux.Option{tmux.WithRemoteControlInputGate(true)}
}

// requireToken reports whether the absence of FLEET_TOKEN is fatal, given
// the outcome of loading FLEET_CONFIG (muster #95). cfgFile is nil for
// two different reasons that must be treated alike here: FLEET_CONFIG was
// never set, or main already called log.Fatal on a loadConfig error before
// this is ever consulted — either way, nil means no validated principal
// table is in hand, so a token is the only authentication left and its
// absence must refuse to start.
//
// cfgFile non-nil means loadConfig returned successfully, which — see
// config.go's loadConfig — is only possible for a file that parsed and
// named at least one principal with both a name and a token. So a non-nil
// cfgFile is never "an empty or malformed table slipped through"; it is
// always a validated one, and FLEET_TOKEN becomes optional exactly as
// FLEET_CONFIG's doc comment promises.
func requireToken(cfgFile *fileConfig) bool {
	return cfgFile == nil
}

// peerCredential decides what this service presents for its OWN long-lived
// peer subscriptions (internal/service.Service.SetPeerCredential, §14 D9;
// muster #98). token is FLEET_TOKEN as read in main; self is this
// machine's own id, the same one Service.peerRequest names ("system:"+self).
//
// FLEET_TOKEN wins when set — single-token mode, and the "config and token
// both set" state main_test.go's TestStartupAuthGateNeverStartsUnauthenticated
// already exercises, are unchanged by #98 and stay exactly as they were.
//
// Only when there is no token does the principal table get a say: a
// table-only deployment (FLEET_CONFIG present, FLEET_TOKEN absent) may name
// its own system identity as a principal and give it a credential there
// (fileConfig.selfCredential) — closing the #98 gap without adding a new
// config surface for a fact the table can already state.
//
// No token AND no matching principal returns "", same as before #98: this
// function never invents a credential, so the fail-closed posture from #95
// (an absent credential refuses the peer subscription rather than attempting
// it unauthenticated — enforced downstream by internal/drivers/remote.Driver.
// bearerFor and the peer's own principalFor, neither of which this function
// touches) is exactly as strict for a deployment that never opts into a
// self-credential as it always was.
func peerCredential(token string, cfgFile *fileConfig, self fleet.MachineId) string {
	if token != "" {
		return token
	}
	if cfgFile == nil {
		return ""
	}
	v, _ := cfgFile.selfCredential(self)
	return v
}

// withLoopback guarantees the service is reachable from its own machine.
//
// # Why this is not just a convenience
//
// A service bound only to a tunnel address disappears when the tunnel does —
// and it disappears from ITS OWN MACHINE, where every diagnostic is run. The
// observed incident: the interface still reported UP and RUNNING while passing
// nothing, so the process looked wedged. It was not; it was unaddressable. The
// thing that would have distinguished those two in one command was a loopback
// listener, which is precisely what was missing.
//
// So loopback is not an optional extra binding, it is the binding that keeps
// the failure diagnosable. An operator who configures a specific interface is
// making a statement about who ELSE may reach the service, never about whether
// the machine may reach itself.
//
// The added listener reuses the configured port so that a local probe is the
// same URL with the host swapped — a diagnostic nobody has to look up. When
// the configured port is ephemeral there is nothing to mirror, and the
// configured address is loopback anyway in the only case that produces one.
func withLoopback(addrs []string) []string {
	const loopback = "127.0.0.1"
	port := ""
	for _, a := range addrs {
		host, p, err := net.SplitHostPort(a)
		if err != nil {
			continue
		}
		// Already reachable locally: an explicit loopback bind, or a
		// wildcard, which includes it.
		if host == "" || host == loopback || host == "localhost" ||
			host == "::1" || host == "0.0.0.0" || host == "::" {
			return addrs
		}
		if p != "" && p != "0" && port == "" {
			port = p
		}
	}
	if port == "" {
		return addrs
	}
	return append(addrs, net.JoinHostPort(loopback, port))
}

func splitList(raw string) []string {
	var out []string
	for _, p := range strings.Split(raw, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// startPlanUsagePoller starts the subscription plan-usage poller (muster #532)
// only when the provider policy permits openai (muster #578): under a policy
// that rules openai out, no session can use the stored sign-in, so polling
// would send its access token to the provider for figures no client may see.
// It returns nil and a no-op wait when nothing was started.
func startPlanUsagePoller(ctx context.Context, src grant.UsageSource, providerEntries []string, opts ...grant.UsageOption) (*grant.UsagePoller, func()) {
	if !opencode.ProviderPermitted(providerEntries, grant.ProviderOpenAI) {
		return nil, func() {}
	}
	p := grant.NewUsagePoller(src, opts...)
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.Run(ctx)
	}()
	return p, func() { <-done }
}

// trustSeedInterval reads FLEET_TRUST_SEED_INTERVAL, defaulting to two
// minutes — frequent enough that a worktree created between passes is still
// well within the window the per-create seed (Driver.Create, #47 point 5)
// closes on its own, rare enough that the periodic pass is genuinely the
// secondary mechanism its doc comment says it is.
func trustSeedInterval() time.Duration {
	const def = 2 * time.Minute
	raw := os.Getenv("FLEET_TRUST_SEED_INTERVAL")
	if raw == "" {
		return def
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		log.Printf("muster: FLEET_TRUST_SEED_INTERVAL %q invalid, using %s", raw, def)
		return def
	}
	return d
}

// runTrustSeedStart is the trust-seed pass a start owes a worktree that existed
// before it, run in the background after the listeners bind so a slow pass cannot
// delay the port (muster #679). It is the same pass runTrustSeedLoop then repeats
// on an interval; with no roots configured only this one startup pass runs.
func runTrustSeedStart(d *tmux.Driver, roots []string) {
	if got, err := d.SeedTrustRoots(); err != nil {
		log.Printf("muster: trust-seed: %v", err)
	} else if got.Islands > 0 {
		log.Printf("muster: trust-seed: startup pass — %s", got)
	}
	if len(roots) > 0 {
		runTrustSeedLoop(d, trustSeedInterval())
	}
}

// runTrustSeedLoop is #47's "on an interval" half of the trust-seed
// maintainer (point 4 of the issue's proposed shape); the startup pass
// above is the other half. Runs for the life of the process — there is
// nothing held here that process exit does not already release, unlike the
// HTTP listeners below, which is why this has no shutdown signal wired to
// it the way srv.Shutdown does.
func runTrustSeedLoop(d *tmux.Driver, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for range t.C {
		got, err := d.SeedTrustRoots()
		if err != nil {
			log.Printf("muster: trust-seed: %v", err)
			continue
		}
		if got.Granted > 0 || got.ImportsGranted > 0 || len(got.RootsMissing) > 0 || got.LostRace {
			log.Printf("muster: trust-seed: %s", got)
		}
	}
}

// runAccountAnswersLoop keeps the one-time answers of the account folders in
// step on the same interval as the trust seed (muster #790), and removes what an
// unfinished add left among them, at start and on each pass (muster #794). With
// no account folder a pass reads nothing.
func runAccountAnswersLoop(d *tmux.Driver, interval time.Duration) {
	for {
		d.SweepAccountLogins()
		got, err := d.SyncAccountAnswers()
		if err != nil {
			log.Printf("muster: account answers: %v", err)
		}
		if got.Files > 0 || got.LostRace > 0 {
			log.Printf("muster: account answers: files=%d lost_race=%d", got.Files, got.LostRace)
		}
		time.Sleep(interval)
	}
}

// usageTop is the binary's own usage: the service form, then the operator
// subcommands, whose detailed usage each prints for itself.
func usageTop() string {
	return strings.Join([]string{
		"usage: muster serve                    start the service (configured by FLEET_* environment only)",
		"       muster guide [setup|repair|api]  how to set up, repair and call the service (works offline)",
		"       muster run-default -- <command>  start a command on the default account (muster run-default -h)",
		"       muster doctor [--json] ...      read-only installation check (muster doctor --help)",
		"       muster compat --claude|--opencode|--codex PATH   check a candidate runtime build (muster compat --help)",
		"       muster service " + strings.Join(svcSubcommands, "|") + "  set up this binary as a per-user service (muster service -h)",
		"       muster principal add|list|grant|revoke|ensure   enrol, list, re-grant or bring clients up to date (muster principal -h)",
		"       muster human-proof trust|untrust|list    the key lists whose signed human proofs are believed (muster human-proof -h)",
		"       muster key init|show|rotate     this machine's signing key for peers that authenticate by key (muster key -h)",
		"       muster machine-list keygen|create|sign|verify|show|push|fetch   the owner-signed machine list (muster machine-list -h)",
		"       muster grant login|import|status|logout   sign this machine in to a ChatGPT subscription once (muster grant -h)",
		"       muster --version                print the build",
		"       muster version                  the same",
		"       muster help | -h | --help       print this usage",
		"",
		"`muster <command> --help` describes one command, with an example.",
		"The service takes no arguments beyond `serve`. Anything else is refused before any startup work.",
	}, "\n")
}

// legacyBare reports whether the binary was invoked under its former name
// with no arguments, which used to mean "start the service".
func legacyBare(argv []string) bool {
	return len(argv) == 1 && filepath.Base(argv[0]) == "colab-fleetd"
}

// runUsage decides what remains of the command line once the subcommands
// have had their turn. `serve` alone means "start the service" and is left to
// main. A help flag prints usage and exits 0; --version prints the build and
// exits 0. Anything else — a bare invocation, a typo, an unknown flag, a stray
// word — is refused with exit 2, because the alternative is starting a full
// instance nobody asked for (muster #177). A refusal is one line: what is wrong
// and what to run next (muster #745). Pure, so the gate has a test that does
// not go through os.Exit.
func runUsage(args []string, stdout, stderr io.Writer) (handled bool, code int) {
	if len(args) == 1 && args[0] == "serve" {
		return false, 0
	}
	refuse := func(format string, a ...any) (bool, int) {
		fmt.Fprintf(stderr, "muster: "+format+"\n", a...)
		return true, 2
	}
	if len(args) == 0 {
		return refuse("no command given — nothing was started. Run: muster --help")
	}
	switch args[0] {
	case "-h", "-help", "--help":
		fmt.Fprintln(stdout, usageTop())
		return true, 0
	case "serve":
		p, done, err := parseVerb("serve", args[1:], stdout)
		if done {
			return true, 0
		}
		if err == nil {
			// Even a bare `--`: only `serve` alone starts.
			err = badUsage("serve", "it takes no argument, got %q", args[1])
		}
		if len(p.pos) > 0 {
			err = noArgs("serve", p.pos)
		}
		return refuse("nothing was started — %s", strings.TrimPrefix(err.Error(), "muster serve: "))
	case "help":
		return true, runHelp(args[1:], stdout, stderr)
	case "--version", "version":
		p, done, err := parseVerb("version", args[1:], stdout)
		if done {
			return true, 0
		}
		if err == nil {
			err = noArgs("version", p.pos)
		}
		if err != nil {
			fmt.Fprintln(stderr, err)
			return true, 2
		}
		b := fleet.SelfBuild()
		if p.JSON {
			if err := writeJSON(stdout, b); err != nil {
				return refuse("%v", err)
			}
			return true, 0
		}
		// The release tag leads when the build was stamped with one: it is
		// the only part of this line a downloader can compare against the
		// name a release binary was published under (#241).
		if b.Version != nil {
			fmt.Fprintf(stdout, "muster %s (%s, %s)\n", *b.Version, b.Short(), b.Go)
		} else {
			fmt.Fprintf(stdout, "muster %s (%s)\n", b.Short(), b.Go)
		}
		return true, 0
	}
	what := "command"
	if strings.HasPrefix(args[0], "-") {
		what = "flag"
	}
	if near := nearest(args[0], topWords()); near != "" {
		return refuse("unknown %s %q — nothing was started; did you mean %q? Run: muster --help", what, args[0], "muster "+near)
	}
	return refuse("unknown %s %q — nothing was started. Run: muster --help", what, args[0])
}

// runHelp is `muster help [<command>]`.
func runHelp(args []string, stdout, stderr io.Writer) int {
	p, done, err := parseVerb("help", args, stdout)
	if done {
		return 0
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	if len(p.pos) > 0 {
		word := strings.Join(p.pos, " ")
		if v, ok := findVerb(word); ok {
			fmt.Fprintln(stdout, verbHelp(v))
			return 0
		}
		if g, ok := findGroup(word); ok {
			fmt.Fprintln(stdout, groupHelp(g))
			return 0
		}
		fmt.Fprintln(stderr, unknownWord("", word, topWords()))
		return 2
	}
	if !p.JSON {
		fmt.Fprintln(stdout, usageTop())
		return 0
	}
	type command struct {
		Command string `json:"command"`
		Summary string `json:"summary"`
	}
	var list []command
	for _, v := range cliVerbs {
		list = append(list, command{v.path, v.summary})
	}
	if err := writeJSON(stdout, map[string]any{"commands": list}); err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	return 0
}

// configureHumanProof wires the signed human proofs (muster #565) and the host's
// people file (muster #604) into a service. Split out of the start path so a test
// can drive exactly what a config file would, without a whole start. cfgFile may
// be nil (no config file at all).
//
// Each file is re-read when it changes, so only the paths are fixed here. A
// people file with no trusted key list would be dead config — no proof could
// ever verify, so no person line could ever be added — but config validation
// already refuses a humanProof block without trust, so that combination does
// not reach here.
func configureHumanProof(svc *service.Service, cfgFile *fileConfig) {
	if cfgFile == nil || cfgFile.HumanProof == nil {
		return
	}
	svc.SetHumanProof(humanproof.NewVerifier(cfgFile.HumanProof.Trust))
	log.Printf("muster: signed human proofs trusted from %d key list(s) (#565)", len(cfgFile.HumanProof.Trust))
	if cfgFile.HumanProof.People != "" {
		svc.SetPeople(humanproof.NewPeople(cfgFile.HumanProof.People))
		log.Printf("muster: people named for signed turns from %s (#604)", cfgFile.HumanProof.People)
	}
}
