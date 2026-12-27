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

// runCompat handles `muster compat ...` and reports whether it consumed
// the invocation, and the exit code to use when it did.
func runCompat(args []string, getenv func(string) string, stdout, stderr io.Writer) (handled bool, code int) {
	if len(args) == 0 || args[0] != "compat" {
		return false, 0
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

	// bad ends a run whose command line was wrong; no report is produced.
	bad := func(format string, a ...any) (bool, int) {
		fmt.Fprintln(stderr, badUsage("compat", format, a...))
		return true, 2
	}
	p, done, err := parseVerb("compat", args[1:], stdout)
	if done {
		return true, 0
	}
	if err == nil {
		err = noArgs("compat", p.pos)
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return true, 2
	}
	for _, name := range []string{"claude", "opencode", "codex", "pack"} {
		if v, given := p.set[name]; given && v == "" {
			return bad("--%s needs a value", name)
		}
	}
	if _, given := p.set["only"]; given {
		// An empty list must not mean "everything": a check list that
		// silently widens is the typo this flag exists to catch.
		if strings.TrimSpace(p.Only) == "" {
			return bad("--only needs at least one check id")
		}
		ids, err := compat.ResolveOnly(splitList(p.Only))
		if err != nil {
			return bad("--only: %v", err)
		}
		opts.Only = ids
	}
	if _, given := p.set["timeout"]; given {
		d, err := time.ParseDuration(p.Timeout)
		if err != nil || d <= 0 {
			return bad("bad --timeout %q", p.Timeout)
		}
		timeout = d
	}
	asJSON := p.JSON
	opts.Claude, oopts.Bin, copts.Package, opts.PackDir = p.Claude, p.Opencode, p.Codex, p.Pack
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
	// After the command line is judged, so --help and a typo are answered on every
	// system.
	if why := compatRefusal(hostOS()); why != "" {
		fmt.Fprintf(stderr, "muster compat: %s\n", why)
		return true, 2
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
