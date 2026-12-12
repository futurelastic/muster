package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// The service.domain row (macOS) says which launchd domain `muster service
// install`'s unit is loaded in, and warns when it is the wrong one (muster #480).
//
// The unit is a Background job for user/<uid>. A copy loaded into gui/<uid>, the
// domain launchd restores at a GUI login, makes the next update fail (a bootstrap
// into user/<uid> is refused while that copy holds the label, so the installer
// reports "did not come up healthy" and rolls back), and every session server it
// starts runs in the desktop context, where an agent runtime's login can move into
// the Keychain. That alone does not stop the service, so it is a warn.
//
// It is a fail when the copy is the ONLY one and the named session server (#545)
// is not running (muster #567): the service then runs in the desktop context, will
// not start a server from there (#336), and so refuses every create. Sessions on a
// server that already runs keep working, which is why nothing else shows it.
// `muster service install` is the command that moves the copy, so it runs doctor
// with this row skipped; a failing row must not stop the repair.

// serviceDomains is where launchd has the unit loaded.
type serviceDomains struct {
	UID  int
	GUI  bool // loaded in gui/<uid>
	User bool // loaded in user/<uid>
	// Server is whether the service's own session server (#545) is running. Only
	// read when the unit is loaded in gui/<uid>, and serverUnknown when it could
	// not be told.
	Server serverState
}

// serverState is what a probe of the session server answered.
type serverState int

const (
	serverUnknown serverState = iota // could not be told (no multiplexer to ask, a probe error)
	serverRunning
	serverAbsent // the multiplexer says no server answers
)

// doctorServiceDomain reads where the unit is loaded. ok is false where there is
// nothing to say: not macOS. A variable for the same reason as doctorServiceTask:
// the generic doctor tests must not depend on what launchd on the machine they run
// on has loaded; main_run_test.go replaces it, and the tests that are about the
// row pass their own answer.
var doctorServiceDomain = readServiceDomains

// doctorTmuxServer asks whether the named session server answers. A variable so
// the tests never reach a real multiplexer.
var doctorTmuxServer = probeTmuxServer

func readServiceDomains(getenv func(string) string) (serviceDomains, bool) {
	if hostOS() != "darwin" {
		return serviceDomains{}, false
	}
	d := serviceDomains{UID: os.Getuid()}
	loaded := func(domain string) bool {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		// An absolute path: `muster service install` runs doctor under the unit's own
		// environment, which has no PATH, and a bare name would be "not found" there.
		return exec.CommandContext(ctx, "/bin/launchctl", "print", fmt.Sprintf("%s/%d/%s", domain, d.UID, svcLabel)).Run() == nil
	}
	d.GUI, d.User = loaded("gui"), loaded("user")
	// The server is only asked about when it decides the row.
	if d.GUI && !d.User {
		bin, name := sessionServerOf(getenv)
		d.Server = doctorTmuxServer(bin, name)
	}
	return d, true
}

// sessionServerOf is the multiplexer binary and the session server's name the
// service uses: the environment of this run, and for what it does not set the
// installed unit's (a doctor run from a shell has none of the unit's variables).
func sessionServerOf(getenv func(string) string) (bin, name string) {
	bin, stateDir, override := getenv("FLEET_TMUX_BIN"), getenv("FLEET_STATE_DIR"), getenv("FLEET_TMUX_SERVER")
	if bin == "" || stateDir == "" {
		if home, err := os.UserHomeDir(); err == nil {
			if p, err := svcLayout(hostOS(), home); err == nil {
				if raw, err := os.ReadFile(p.Unit); err == nil {
					vars, _ := parseUnitVars(hostOS(), string(raw))
					if bin == "" {
						bin = vars["FLEET_TMUX_BIN"]
					}
					if stateDir == "" {
						stateDir = vars["FLEET_STATE_DIR"]
						if override == "" {
							override = vars["FLEET_TMUX_SERVER"]
						}
					}
				}
			}
		}
	}
	if bin == "" {
		bin, _ = exec.LookPath("tmux")
	}
	return bin, tmuxServerName(stateDir, override)
}

// probeTmuxServer runs `list-sessions` against the named server. Only the
// multiplexer's own "no server" answer is absent; a missing binary or any other
// failure is unknown. -L (or the default server for an empty name) is always
// explicit: a client with neither follows $TMUX onto whatever server the caller
// sits in.
func probeTmuxServer(bin, name string) serverState {
	if bin == "" {
		return serverUnknown
	}
	args := []string{"list-sessions", "-F", "#{session_id}"}
	if name != "" {
		args = append([]string{"-L", name}, args...)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, args...).CombinedOutput()
	if err == nil {
		return serverRunning
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		msg := string(out)
		if strings.Contains(msg, "no server running") || strings.Contains(msg, "error connecting to") ||
			strings.Contains(msg, "No such file or directory") {
			return serverAbsent
		}
	}
	return serverUnknown
}

// judgeServiceDomain turns where the unit is loaded into the row. Loaded nowhere
// is a skip, not an absent row: a --skip that names a row this host does not have
// is refused (exit 2), and the row must exist wherever launchd does.
func judgeServiceDomain(d serviceDomains) doctorRow {
	row := doctorRow{ID: "service.domain"}
	switch {
	case d.GUI && !d.User && d.Server == serverAbsent:
		row.Status = statusFail
		row.Summary = fmt.Sprintf("the service is loaded in gui/%d and no session server is running: it will not start one from the desktop context, so EVERY session create is refused (unsafe_server_context)", d.UID)
		row.Detail = "sessions already running keep working, which is why nothing else shows this. Run `muster service restore` to move it into user/" +
			fmt.Sprint(d.UID) + " (it works from a remote shell; it also puts LimitLoadToSessionType=Background back in a unit that lost it, the usual reason the load " +
			"is refused with an I/O error: see the service.unit row). `muster service install` makes the same move while it updates"
		row.Refs = []int{567}
	case d.GUI:
		row.Status = statusWarn
		row.Summary = fmt.Sprintf("the service is loaded in gui/%d, not user/%d: the next update fails, and the session server it starts runs in the desktop context", d.UID, d.UID)
		row.Detail = "run `muster service restore` to move it into the Background domain. That is refused, naming the command, when the loaded copy would take its sessions with it as it stops"
	case d.User:
		row.Status = statusPass
		row.Summary = fmt.Sprintf("the service is loaded in user/%d, the Background domain", d.UID)
	default:
		row.Status = statusSkip
		row.Summary = "the service is not loaded in either launchd domain (`muster service status`)"
	}
	return row
}

// The service.unit row (macOS) says whether the unit carries
// LimitLoadToSessionType=Background (muster #567). Without it launchd refuses the
// load into user/<uid> with an I/O error from any shell, so the unit stays in the
// desktop domain and, since #545, refuses every session create. A fail, and not a
// warn: nothing else says so until a create is attempted. `muster service install`
// rewrites the unit before it runs doctor, so the row cannot stop the repair, and
// `muster service restore` puts the key back.

// unitLimit is what the installed unit says about the session type it loads in.
type unitLimit struct {
	Path    string
	Present bool // the unit file exists
	Limited bool // and says LimitLoadToSessionType=Background
}

// doctorServiceUnit reads the installed unit. ok is false off macOS. A variable for
// the same reason as doctorServiceDomain.
var doctorServiceUnit = readServiceUnit

func readServiceUnit() (unitLimit, bool) {
	if hostOS() != "darwin" {
		return unitLimit{}, false
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return unitLimit{}, true
	}
	p, err := svcLayout(hostOS(), home)
	if err != nil {
		return unitLimit{}, true
	}
	u := unitLimit{Path: p.Unit}
	if raw, err := os.ReadFile(p.Unit); err == nil {
		u.Present, u.Limited = true, unitLimitsToBackground(string(raw))
	}
	return u, true
}

func judgeServiceUnit(u unitLimit) doctorRow {
	row := doctorRow{ID: "service.unit"}
	switch {
	case !u.Present:
		row.Status = statusSkip
		row.Summary = "no installed unit to read (`muster service install`)"
	case u.Limited:
		row.Status = statusPass
		row.Summary = "the unit loads only in the Background session (LimitLoadToSessionType=Background)"
	default:
		row.Status = statusFail
		row.Summary = "the unit does not say LimitLoadToSessionType=Background: launchd refuses to load it into the Background domain (I/O error), so it stays in the desktop context, where no session can be created"
		row.Detail = "`muster service restore` puts the key back and loads the unit; `muster service install` rewrites the unit with it"
		row.Refs = []int{567}
	}
	return row
}
