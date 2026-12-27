package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"os/signal"
	"strings"
	"syscall"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/compat"
	"github.com/futurelastic/muster/internal/drivers/codex"
	"github.com/futurelastic/muster/internal/drivers/opencode"
	"github.com/futurelastic/muster/internal/drivers/tmux"
)

// muster compat (muster #183): checks a candidate build of the agent
// runtime against this service's assumptions and prints a versioned report.
// The contract — report, catalogue, exit codes — is docs/compat.md and
// internal/compat; the checks themselves live beside the driver code they
// exercise (compat*.go in internal/drivers/tmux, internal/drivers/opencode and
// internal/drivers/codex), one suite per runtime.

// compatDefaultTimeout bounds a whole run. A full run costs a handful of model
// turns and a few minutes; this is the ceiling, not the expectation.
const compatDefaultTimeout = 20 * time.Minute

// runCompatFn is the checker. A variable so a test can exercise flag parsing,
// output and exit codes without a runtime.
var runCompatFn = tmux.RunCompat

// runOpencodeCompatFn is the opencode checker, the same seam for the HTTP
// runtime.
var runOpencodeCompatFn = opencode.RunCompat

// runCodexCompatFn is the codex checker, the same seam.
var runCodexCompatFn = codex.RunCompat

func usageCompat() string {
	return strings.Join([]string{
		"usage: muster compat --claude <absolute path to a claude binary> [--json]",
		"                    |  --opencode <absolute path to an opencode binary> [--json]",
		"                    |  --codex <absolute path of an unpacked codex app-server package> [--json]",
		"                           [--pack <dir>] [--only <id[,id…]>] [--timeout <duration>]",
		"",
		"Checks a CANDIDATE build of the agent runtime against the assumptions this service",
		"makes about it and prints a versioned report. The claude runtime is checked in a",
		"private multiplexer server that never touches the service's own sessions; the",
		"opencode runtime is checked by driving its own HTTP server; the codex runtime is",
		"checked by running this service's own driver on it, with a scripted model on this",
		"machine: no account, no network. It only reports: installing, pinning and promoting",
		"a build are the caller's decision.",
		"",
		"  --claude PATH   the candidate claude binary, launched by this absolute path —",
		"                  never looked up on PATH",
		"  --opencode PATH the candidate opencode binary, launched by this absolute path —",
		"                  never looked up on PATH",
		"  --codex DIR     the folder the candidate codex-app-server-package was unpacked in,",
		"                  whole: the server alone cannot run a tool",
		"  --json          print the schema 1 report as JSON instead of a table",
		"  --pack DIR      save the raw evidence each check produced (a new or empty",
		"                  directory; captures are redacted)",
		"  --only IDS      run only these check IDs (comma-separated); the report is then a",
		"                  partial run, not a certification",
		"  --timeout D     overall limit for the whole run (default 20m)",
		"",
		"Exactly one of --claude, --opencode and --codex is required.",
		"",
		"Exit codes: 0 every must check passed · 1 a must check failed · 2 could not certify",
		"(a must check could not run) or a bad invocation. Progress goes to stderr.",
	}, "\n")
}

// runCompat handles `muster compat ...` and reports whether it consumed
// the invocation, and the exit code to use when it did.
func runCompat(args []string, getenv func(string) string, stdout, stderr io.Writer) (handled bool, code int) {
	if len(args) == 0 || args[0] != "compat" {
		return false, 0
	}
	if why := compatRefusal(hostOS()); why != "" {
		fmt.Fprintf(stderr, "muster compat: %s\n", why)
		return true, 2
	}
	// A panic anywhere below has already run the harness's teardown while
	// unwinding (it is deferred), so all that is left to do is say so and exit
	// with "could not certify" rather than a stack trace and an ambiguous code.
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(stderr, "muster compat: internal error: %v\n", r)
			handled, code = true, 2
		}
	}()
	opts := tmux.CompatOptions{Getenv: getenv, Log: stderr}
	oopts := opencode.CompatOptions{Getenv: getenv, Log: stderr}
	copts := codex.CompatOptions{Log: stderr}
	timeout := compatDefaultTimeout
	asJSON := false

	bad := func(format string, a ...any) (bool, int) {
		fmt.Fprintf(stderr, "muster compat: "+format+"\n\n%s\n", append(a, usageCompat())...)
		return true, 2
	}
	rest := args[1:]
	for i := 0; i < len(rest); i++ {
		a := rest[i]
		// Both `--flag=value` (as doctor takes them) and `--flag value` (as
		// the usage line spells them).
		name, val, hasVal := strings.Cut(a, "=")
		value := func() (string, bool) {
			if hasVal {
				return val, true
			}
			if i+1 < len(rest) {
				i++
				return rest[i], true
			}
			return "", false
		}
		switch name {
		case "-h", "--help":
			fmt.Fprintln(stdout, usageCompat())
			return true, 0
		case "--json":
			if hasVal {
				return bad("--json takes no value")
			}
			asJSON = true
		case "--claude":
			v, ok := value()
			if !ok || v == "" {
				return bad("--claude needs a value")
			}
			opts.Claude = v
		case "--opencode":
			v, ok := value()
			if !ok || v == "" {
				return bad("--opencode needs a value")
			}
			oopts.Bin = v
		case "--codex":
			v, ok := value()
			if !ok || v == "" {
				return bad("--codex needs a value")
			}
			copts.Package = v
		case "--pack":
			v, ok := value()
			if !ok || v == "" {
				return bad("--pack needs a value")
			}
			opts.PackDir = v
		case "--only":
			v, ok := value()
			if !ok || strings.TrimSpace(v) == "" {
				// An empty list must not mean "everything": a check list that
				// silently widens is the typo this flag exists to catch.
				return bad("--only needs at least one check id")
			}
			ids, err := compat.ResolveOnly(splitList(v))
			if err != nil {
				return bad("--only: %v", err)
			}
			opts.Only = ids
		case "--timeout":
			v, ok := value()
			d, err := time.ParseDuration(v)
			if !ok || err != nil || d <= 0 {
				return bad("bad --timeout %q", v)
			}
			timeout = d
		default:
			return bad("unknown argument %q", a)
		}
	}
	named := 0
	for _, path := range []string{opts.Claude, oopts.Bin, copts.Package} {
		if path != "" {
			named++
		}
	}
	switch {
	case named > 1:
		return bad("--claude, --opencode and --codex are mutually exclusive")
	case named == 0:
		return bad("--claude, --opencode or --codex is required")
	}
	b := fleet.SelfBuild()
	build := compat.Build{Commit: b.Revision, Modified: b.Modified}
	if b.Version != nil {
		build.Version = *b.Version
	}
	opts.Build = build
	oopts.Build = build
	oopts.Only = opts.Only
	oopts.PackDir = opts.PackDir
	copts.Build, copts.Only, copts.PackDir = build, opts.Only, opts.PackDir

	// The driver logs through the standard logger; one line of it is expected in
	// every run (the trust seeder refusing the deliberately untrusted directory).
	// Give those lines this command's name and no timestamp, so they read as what
	// they are, and put the logger back afterwards for the tests that share it.
	oldFlags, oldPrefix := log.Flags(), log.Prefix()
	log.SetFlags(0)
	log.SetPrefix("muster compat: ")
	defer func() { log.SetFlags(oldFlags); log.SetPrefix(oldPrefix) }()

	// SIGINT, SIGTERM and SIGHUP cancel the run; the harness's teardown runs
	// under its own context, so a signal ends the checks and never the cleanup.
	// The handler stays installed until RunCompat has returned, so a second
	// signal cannot interrupt that teardown.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var rep compat.Report
	var err error
	switch {
	case oopts.Bin != "":
		rep, err = runOpencodeCompatFn(ctx, oopts)
	case copts.Package != "":
		rep, err = runCodexCompatFn(ctx, copts)
	default:
		rep, err = runCompatFn(ctx, opts)
	}
	if rep.Schema != 0 {
		if asJSON {
			if werr := compat.WriteJSON(stdout, rep); werr != nil {
				fmt.Fprintln(stderr, werr)
				return true, 2
			}
		} else {
			compat.WriteText(stdout, rep)
		}
	}
	if err != nil {
		fmt.Fprintf(stderr, "muster compat: %v\n", err)
		return true, 2
	}
	return true, rep.ExitCode()
}
