package main

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync/atomic"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/drivers/codex"
	"github.com/futurelastic/muster/internal/service"
)

// startCodex brings up the codex runtime (muster #911) as an optional one: whatever
// keeps it from starting is recorded on its row and never stops the service. The
// returned stop ends a sign-in in progress.
func startCodex(svc *service.Service, self fleet.MachineId, pkg, stateDir string) (stop func()) {
	var built atomic.Pointer[codex.Driver]
	stopStart := svc.StartOptionalRuntime(context.Background(), service.OptionalRuntime{
		Runtime:    codex.DefaultRuntime,
		DeadlineMs: codex.DefaultDeadlineMs,
		Build: func(context.Context, int) (driver.Driver, error) {
			d, err := codex.New(codex.Config{Machine: self, Package: pkg, StateDir: stateDir,
				Logf: func(format string, args ...any) { log.Printf("muster: "+format, args...) }})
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
	if goos != "linux" {
		row.Status = statusSkip
		row.Summary = "the codex runtime runs on Linux only in this build — it is listed unavailable here"
		return row
	}
	if f := codex.CheckPackage(pkg); f != nil {
		row.Status = statusFail
		row.Summary = "codex runtime enabled, but " + f.Problem + " (" + string(f.Cause) + ")"
		row.Detail = "docs/install.md, \"Codex: signing accounts in\", has the download and its checksum"
		return row
	}
	row.Status = statusPass
	row.Summary = "codex runtime enabled; its server package is version " + codex.PinnedVersion + " and complete"
	row.Detail = "this build signs accounts in and starts no session on the runtime yet (#902)"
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
		row.Detail = "put codex/register.json back in the state directory, or sign the homes out and remove their folders (docs/install.md)"
		return row
	}
	row.Status = statusPass
	row.Summary = fmt.Sprintf("codex: %d account(s), %d signed-in home(s): %d free, %d in use", rep.Accounts, rep.Seats, rep.Free, rep.Held)
	var detail []string
	if n := rep.SignInRequired; n > 0 {
		detail = append(detail, fmt.Sprintf("%d need(s) signing in again and is not used", n))
	}
	if n := len(rep.NotSettled); n > 0 {
		detail = append(detail, fmt.Sprintf("%d could not be emptied after its session and is not used again: %s", n, strings.Join(rep.NotSettled, ", ")))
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
