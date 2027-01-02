package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/drivers/acp"
	"github.com/futurelastic/muster/internal/drivers/codex"
	"github.com/futurelastic/muster/internal/drivers/opencode"
	"github.com/futurelastic/muster/internal/drivers/tmux"
	"github.com/futurelastic/muster/internal/guardfiles"
	"github.com/futurelastic/muster/internal/service"
)

// The config file's "acp" object (ADR 805): one runtime per entry, keyed by the
// id the operator chose.

// acpConfig is one entry of it.
type acpConfig struct {
	// Profile names the measured agent the runtime runs: "opencode" or
	// "deepseek".
	Profile string `json:"profile"`
	// Binary is the agent's program, an absolute path.
	Binary string `json:"binary"`
	// Guard is what judges every tool call of a session. Without it no session
	// starts.
	Guard *acpGuardConfig `json:"guard,omitempty"`
	// Path is folders put in front of the system's in a session's PATH.
	Path []string `json:"path,omitempty"`
}

type acpGuardConfig struct {
	// Plugin is the plugin the agent loads in each session.
	Plugin string `json:"plugin"`
	// Files is what the plugin needs beside it.
	Files []string `json:"files,omitempty"`
	// Service is the name of the service the plugin provides in DeepSeek
	// Harness; the acp row's inject must require it (muster #819).
	Service string `json:"service,omitempty"`
}

func (c acpConfig) guard() guardfiles.Set {
	if c.Guard == nil {
		return guardfiles.Set{}
	}
	return guardfiles.Set{Program: c.Guard.Plugin, Files: c.Guard.Files}
}

func (c acpConfig) guardService() string {
	if c.Guard == nil {
		return ""
	}
	return c.Guard.Service
}

// acpRuntimes is the ids of the configured runtimes, in order. Safe on a nil
// receiver.
func (c *fileConfig) acpRuntimes() []fleet.RuntimeId {
	if c == nil {
		return nil
	}
	ids := make([]fleet.RuntimeId, 0, len(c.ACP))
	for id := range c.ACP {
		ids = append(ids, fleet.RuntimeId(id))
	}
	slices.Sort(ids)
	return ids
}

// acpLoopbackRuntimes is the configured runtimes whose agent opens a listener of
// its own. DeepSeek Harness opens none, so a closed network is offered there.
func (c *fileConfig) acpLoopbackRuntimes() []fleet.RuntimeId {
	if c == nil {
		return nil
	}
	var ids []fleet.RuntimeId
	for _, id := range c.acpRuntimes() {
		if c.ACP[string(id)].Profile != acp.ProfileDeepseek {
			ids = append(ids, id)
		}
	}
	return ids
}

// An id names the runtime on the wire and the folder of its sessions.
var acpRuntimeID = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)

var builtInRuntimes = []string{string(tmux.DefaultRuntime), string(opencode.DefaultRuntime), string(codex.DefaultRuntime), "stub", "none"}

// validateACPConfig judges the settings' shape, so the start, the doctor and a
// reload agree. The binary and the guard's files are judged by the driver, which
// leaves the runtime refusing and never stops the service.
func validateACPConfig(cfg *fileConfig) error {
	for _, rt := range cfg.acpRuntimes() {
		id := string(rt)
		c := cfg.ACP[id]
		at := "acp." + id
		switch {
		case !acpRuntimeID.MatchString(id):
			return fmt.Errorf("acp: runtime id %q must be a lower-case letter followed by up to 31 lower-case letters, digits or hyphens", id)
		case slices.Contains(builtInRuntimes, id):
			return fmt.Errorf("acp: runtime id %q is one of this service's own", id)
		case c.Profile == "":
			return errors.New(at + ".profile is required: " + strings.Join(acp.Profiles(), ", "))
		case !slices.Contains(acp.Profiles(), c.Profile):
			return fmt.Errorf("%s.profile %q is not one this build has (%s)", at, c.Profile, strings.Join(acp.Profiles(), ", "))
		case !filepath.IsAbs(c.Binary):
			return fmt.Errorf("%s.binary %q must be the absolute path of the agent's program", at, c.Binary)
		}
		if c.Guard != nil {
			for _, p := range append([]string{c.Guard.Plugin}, c.Guard.Files...) {
				if !filepath.IsAbs(p) {
					return fmt.Errorf("%s.guard: %q must be an absolute path (`plugin` names the guard, `files` what it needs beside it)", at, p)
				}
			}
		}
		if c.Profile == acp.ProfileDeepseek {
			switch {
			case c.Guard == nil || c.Guard.Service == "":
				return fmt.Errorf("%s.guard.service is required for the deepseek profile: name the service the guard plugin provides, so the acp row's inject requires it", at)
			case !acp.ValidGuardService(c.Guard.Service):
				return fmt.Errorf("%s.guard.service %q must be a plain service name", at, c.Guard.Service)
			}
		}
		for _, p := range c.Path {
			if !filepath.IsAbs(p) || strings.ContainsRune(p, filepath.ListSeparator) {
				return fmt.Errorf("%s.path: %q must be one absolute folder", at, p)
			}
		}
	}
	return nil
}

// startACP brings up one runtime of the Agent Client Protocol (muster #892) as an
// optional one: whatever keeps it from starting is recorded on its row and never
// stops the service. The returned stop ends a create in progress; the sessions go
// on.
func startACP(svc *service.Service, cfg acp.Config) (stop func()) {
	cfg.Logf = func(format string, args ...any) { log.Printf("muster: "+format, args...) }
	var built atomic.Pointer[acp.Driver]
	stopStart := svc.StartOptionalRuntime(context.Background(), service.OptionalRuntime{
		Runtime:    cfg.Runtime,
		DeadlineMs: acp.DefaultDeadlineMs,
		// muster #1025: an ACP runtime's engine is the profile the operator
		// configured, not the runtime id they chose for it.
		Engine: fleet.EngineId(cfg.Profile),
		Build: func(context.Context, int) (driver.Driver, error) {
			d, err := acp.New(cfg)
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

const acpInstallDoc = "`muster guide setup`, \"Agent Client Protocol runtimes\","

// checkACP is the runtime.acp rows (muster #892): for each configured runtime,
// whether its binary is one its profile was measured on, and whether it has a
// guard. The first runs `<binary> --version`, so a row named in --skip is not
// computed.
func checkACP(ctx context.Context, c *checker, cfg *fileConfig, stateDir, goos string) {
	refs := []int{892}
	ids := cfg.acpRuntimes()
	if len(ids) == 0 {
		c.add(doctorRow{ID: "runtime.acp", Refs: refs, Status: statusSkip,
			Summary: "the config file has no \"acp\" object — no Agent Client Protocol runtime is enabled"})
		return
	}
	for _, rt := range ids {
		id := "runtime.acp." + string(rt)
		for _, row := range []struct {
			id    string
			check func() doctorRow
		}{
			{id, func() doctorRow { return checkACPRuntime(ctx, rt, cfg.ACP[string(rt)], stateDir, goos) }},
			{id + ".guard", func() doctorRow { return checkACPGuard(rt, cfg.ACP[string(rt)], goos) }},
		} {
			got := doctorRow{}
			if !c.skipped(row.id) {
				got = row.check()
			}
			got.ID, got.Refs = row.id, refs
			c.add(got)
		}
	}
}

const acpPlatforms = "the Agent Client Protocol runtime runs on Linux and macOS only"

func checkACPRuntime(ctx context.Context, rt fleet.RuntimeId, c acpConfig, stateDir, goos string) doctorRow {
	var row doctorRow
	switch {
	case goos != "linux" && goos != "darwin":
		row.Status, row.Summary = statusSkip, acpPlatforms+" — "+string(rt)+" is listed unavailable here"
		return row
	case stateDir == "":
		row.Status = statusFail
		row.Summary = string(rt) + " runtime enabled, and FLEET_STATE_DIR is not set — its sessions have nowhere to be"
		return row
	}
	if f := acp.CheckBinary(ctx, c.Profile, c.Binary, c.Path, ""); f != nil {
		row.Status = statusFail
		row.Summary = string(rt) + " runtime enabled, and it starts no session: " + f.Problem + " (" + string(f.Cause) + ")"
		row.Detail = acpInstallDoc + " names the versions each profile was measured on"
		return row
	}
	row.Status = statusPass
	row.Summary = string(rt) + " runtime enabled; its binary is a version the " + c.Profile + " profile was measured on"
	row.Detail = "whether its agent starts inside the sandbox is said by the running service, in the runtime's row " +
		"(`sandbox`, `sandboxUnavailable`)"
	return row
}

// checkACPGuard judges the guard's files. That the guard judges well is the
// operator's to know, and that it is loaded is proved at every start.
func checkACPGuard(rt fleet.RuntimeId, c acpConfig, goos string) doctorRow {
	var row doctorRow
	if goos != "linux" && goos != "darwin" {
		row.Status, row.Summary = statusSkip, acpPlatforms
		return row
	}
	if why := acp.CheckGuardFor(rt, c.guard(), c.Profile, c.guardService()); why != "" {
		row.Status = statusFail
		row.Summary = string(rt) + " runtime enabled, and it starts no session: " + why
		row.Detail = acpInstallDoc + " says what the plugin has to be"
		return row
	}
	row.Status = statusPass
	row.Summary = "the " + string(rt) + " runtime's guard is there; every session proves it loaded before it is answered"
	return row
}
