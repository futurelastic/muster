package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/drivers/codex"
	"github.com/futurelastic/muster/internal/sandbox"
	"github.com/futurelastic/muster/internal/service"
)

// startCodex brings up the codex runtime (muster #911, #902) as an optional one:
// whatever keeps it from starting is recorded on its row and never stops the service.
// The returned stop ends a sign-in or a create in progress; the sessions go on.
func startCodex(svc *service.Service, cfg codex.Config) (stop func()) {
	cfg.Logf = func(format string, args ...any) { log.Printf("muster: "+format, args...) }
	cfg.Logf("codex: %d operator tool server(s) configured", cfg.ToolServers.Len())
	var built atomic.Pointer[codex.Driver]
	stopStart := svc.StartOptionalRuntime(context.Background(), service.OptionalRuntime{
		Runtime:    codex.DefaultRuntime,
		DeadlineMs: codex.DefaultDeadlineMs,
		// muster #1025: a runtime enabled but not up yet still names its engine.
		Engine: codex.Engine,
		Build: func(context.Context, int) (driver.Driver, error) {
			d, err := codex.New(cfg)
			if err != nil {
				return nil, err
			}
			built.Store(d)
			return d, nil
		},
	})
	return func() {
		stopStart()
		if d := built.Load(); d != nil {
			_ = d.Shutdown()
		}
	}
}

// codexDriverConfig is what the config file and the environment say of the runtime,
// with the service's own files, which no session may reach; on is false when the file
// does not turn it on.
func codexDriverConfig(cfg *fileConfig, getenv func(string) string) (out codex.Config, on bool) {
	dir, on := cfg.codexPackage()
	if !on {
		return codex.Config{}, false
	}
	toolServers, _ := codex.ParseCodexToolServers(cfg.codexToolServers())
	return codex.Config{Package: dir, StateDir: getenv("FLEET_STATE_DIR"), Guard: cfg.codexGuard(),
		Instructions: cfg.codexInstructions(), ServiceFiles: serviceFiles(getenv), ToolServers: toolServers}, true
}

// serviceFiles are the service's own, which no sandboxed session may reach: its
// binary and its configuration file.
func serviceFiles(getenv func(string) string) []string {
	files := serviceBinary()
	if path := getenv("FLEET_CONFIG"); path != "" {
		if abs, err := filepath.Abs(path); err == nil {
			path = abs
		}
		files = append(files, path)
	}
	return files
}

// serviceBinary is the running executable, by its own path and by the one it was
// started with, which can be a link that says which build runs next.
func serviceBinary() []string {
	var out []string
	if exe := sandbox.SelfLauncher(); exe != "" {
		out = append(out, exe)
	}
	if as, err := exec.LookPath(os.Args[0]); err == nil {
		if as, err = filepath.Abs(as); err == nil && !slices.Contains(out, as) {
			out = append(out, as)
		}
	}
	return out
}

const codexOff = "the config file has no \"codex\" object — the codex runtime is not enabled"

// checkCodexRuntime is the runtime.codex row (muster #911): whether this machine can
// run the runtime at all, from the platform and the package's files. It runs nothing.
func checkCodexRuntime(cfg *fileConfig, goos string) doctorRow {
	row := doctorRow{ID: "runtime.codex", Refs: []int{911}}
	pkg, on := cfg.codexPackage()
	if !on {
		row.Status, row.Summary = statusSkip, codexOff
		return row
	}
	if !codex.RunsOn(goos) {
		row.Status = statusSkip
		row.Summary = codex.OtherSystem + " — it is listed unavailable here"
		return row
	}
	if f := codex.CheckPackage(pkg); f != nil {
		row.Status = statusFail
		row.Summary = "codex runtime enabled, but " + f.Problem + " (" + string(f.Cause) + ")"
		row.Detail = "`muster guide setup`, \"Codex\", has the download and its checksum"
		return row
	}
	row.Status = statusPass
	row.Summary = "codex runtime enabled; its server package is version " + codex.PinnedVersion + " and complete"
	row.Detail = "this build runs sessions, and starts one again whose server has ended; in permission mode default a person is asked before every command and file change: create with auto or bypass where nobody watches"
	return row
}

// checkCodexGuard is the runtime.codex.guard row (muster #902): whether there is a
// guard a session could be started under. That it judges well is the operator's to
// know, and that it is loaded is proved at every start.
func checkCodexGuard(cfg *fileConfig, goos string) doctorRow {
	row := doctorRow{ID: "runtime.codex.guard", Refs: []int{902}}
	if _, on := cfg.codexPackage(); !on {
		row.Status, row.Summary = statusSkip, codexOff
		return row
	}
	if !codex.RunsOn(goos) {
		row.Status, row.Summary = statusSkip, codex.OtherSystem
		return row
	}
	if why := codex.CheckGuard(cfg.codexGuard()); why != "" {
		row.Status = statusFail
		row.Summary = "codex runtime enabled, and it starts no session: " + why
		row.Detail = "`muster guide setup`, \"Codex\", says what the program has to answer"
		return row
	}
	row.Status = statusPass
	row.Summary = "the codex runtime's guard is there and can be run; every session proves it before it is answered"
	return row
}

// checkCodexSandbox is the runtime.codex.sandbox row (muster #902): no session of the
// runtime starts on a host that cannot confine it, nor on a macOS where the end of a
// session cannot be shown or its certificates cannot be read (muster #906). host and
// problem (codex.SystemProblem) are asked only when it matters.
// checkCodexMCP names the operator's Codex tool servers without printing any
// credential: the parser already validated every name and shape at config.load.
func checkCodexMCP(cfg *fileConfig, cfgFailed bool) doctorRow {
	row := doctorRow{ID: "runtime.codex.mcp", Refs: []int{1038}}
	if cfgFailed {
		row.Status, row.Summary = statusSkip, "undecidable until config.load passes"
		return row
	}
	if cfg == nil || cfg.Codex == nil || len(cfg.Codex.MCP) == 0 {
		row.Status, row.Summary = statusPass, "no operator tool servers configured"
		return row
	}
	set, err := codex.ParseCodexToolServers(cfg.Codex.MCP)
	if err != nil {
		row.Status, row.Summary = statusFail, "codex.mcp: "+err.Error()
		return row
	}
	names := make([]string, 0, set.Len())
	for _, srv := range set.Servers() {
		names = append(names, srv.Name)
	}
	row.Status = statusPass
	if set.Len() == 0 {
		row.Summary = "no operator tool servers configured"
	} else {
		row.Summary = strings.Join(names, ", ")
		row.Summary = fmt.Sprintf("%d operator tool server(s): %s", len(names), row.Summary)
	}
	return row
}

func checkCodexSandbox(cfg *fileConfig, goos string, host func() *sandbox.HostReport, problem func() string) doctorRow {
	row := doctorRow{ID: "runtime.codex.sandbox", Refs: []int{902, 906}}
	if _, on := cfg.codexPackage(); !on {
		row.Status, row.Summary = statusSkip, codexOff
		return row
	}
	if !codex.RunsOn(goos) {
		row.Status, row.Summary = statusSkip, codex.OtherSystem
		return row
	}
	rep := host()
	if rep.Support == nil {
		row.Status = statusFail
		row.Summary = "codex runtime enabled, and it starts no session: this machine cannot enforce the sandbox each one needs"
		row.Detail = rep.Reason
		return row
	}
	if why := problem(); why != "" {
		row.Status = statusFail
		row.Summary = "codex runtime enabled, and it starts no session on this system"
		row.Detail = why
		return row
	}
	row.Status = statusPass
	row.Summary = "this machine can enforce the sandbox every codex session runs in (" + rep.Support.Mechanism + ")"
	if goos == "darwin" {
		row.Detail = "the end of a session can be shown here, and the system's certificate file can be read"
	}
	return row
}

// checkCodexInstructions is the runtime.codex.instructions row (muster #1037): whether
// every instruction file the operator named can be used. Only the paths are declared at
// start; what a file holds is read on every create, so this reads them the same way the
// driver does and names the first one that cannot be used. It reads and reports, and
// changes nothing.
func checkCodexInstructions(cfg *fileConfig, goos string) doctorRow {
	row := doctorRow{ID: "runtime.codex.instructions", Refs: []int{1037}}
	if _, on := cfg.codexPackage(); !on {
		row.Status, row.Summary = statusSkip, codexOff
		return row
	}
	if !codex.RunsOn(goos) {
		row.Status, row.Summary = statusSkip, codex.OtherSystem
		return row
	}
	paths := cfg.codexInstructions()
	if len(paths) == 0 {
		row.Status, row.Summary = statusPass, "codex runtime enabled; no instruction files are configured"
		return row
	}
	if _, err := codex.ReadInstructions(paths); err != nil {
		row.Status = statusFail
		row.Summary = "codex runtime enabled, and a create would not start: " + err.Error()
		row.Detail = "codex.instructions names the files every codex session receives as developer instructions; repair the file it names, or remove it from the setting"
		return row
	}
	row.Status = statusPass
	row.Summary = fmt.Sprintf("codex runtime enabled; %d instruction file(s) every session receives can be used", len(paths))
	return row
}

// checkCodexSeats is the runtime.codex.seats row (muster #911): how many signed-in
// homes there are, and which ones a person has to look at. It names a home by its
// random id and no account.
func checkCodexSeats(cfg *fileConfig, stateDir string) doctorRow {
	row := doctorRow{ID: "runtime.codex.seats", Refs: []int{911}}
	switch _, on := cfg.codexPackage(); {
	case !on:
		row.Status, row.Summary = statusSkip, codexOff
		return row
	case stateDir == "":
		row.Status = statusFail
		row.Summary = "codex runtime enabled, and FLEET_STATE_DIR is not set — its signed-in homes have nowhere to be"
		return row
	}
	rep, err := codex.InspectSeats(stateDir)
	switch {
	case err != nil:
		row.Status = statusFail
		row.Summary = "the codex runtime's signed-in homes could not be read, so it does not start"
		row.Detail = err.Error()
		return row
	case rep.RegisterLost:
		row.Status = statusFail
		row.Summary = fmt.Sprintf("%d signed-in home(s) of the codex runtime and no register, so it does not start", rep.Unknown)
		row.Detail = "put codex/register.json back in the state directory, or sign the homes out and remove their folders (`muster guide repair`)"
		return row
	}
	row.Status = statusPass
	row.Summary = fmt.Sprintf("codex: %d account(s), %d signed-in home(s): %d free, %d in use", rep.Accounts, rep.Seats, rep.Free, rep.Held)
	var detail []string
	if n := rep.SignInRequired; n > 0 {
		detail = append(detail, fmt.Sprintf("%d need(s) signing in again and is not used", n))
	}
	if n := len(rep.NotSettled); n > 0 {
		detail = append(detail, fmt.Sprintf("%d is kept back after its session, because it could not be emptied or its session could not be ended; the service tries again when it starts: %s", n, strings.Join(rep.NotSettled, ", ")))
	}
	if n := len(rep.KeptBack); n > 0 {
		detail = append(detail, fmt.Sprintf("%d is kept back until this machine starts again, because something its session started may still run there (`muster guide repair`, \"runtime.codex.seats\", says how to give one up sooner): %s", n, strings.Join(rep.KeptBack, ", ")))
	}
	if len(detail) > 0 {
		row.Status = statusWarn
	}
	if n := rep.Unknown; n > 0 {
		detail = append(detail, fmt.Sprintf("%d folder(s) the register does not know: a sign-in in progress, or removed at the next start", n))
	}
	row.Detail = strings.Join(detail, "; ")
	return row
}
