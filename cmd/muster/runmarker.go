package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// What ended the last run (muster #554).
//
// A service on a shared machine that is restarted five times in an afternoon, with the
// journal unable to say what asked for four of them, leaves its operator guessing:
// a deploy, a person, a crashed process, a session that restarted the live service.
// The service cannot see who sent it a signal, but it can keep what it does know and
// say it at the next start:
//
//   - a run marker in the state directory, written at start (who started this process:
//     its pid, its parent and the parent's name where the platform shows it) and
//     completed at a clean stop with the signal that ended it;
//   - at the next start, one log line: "the previous run ended by SIGTERM after 3h2m,
//     stopped at …", or, when the marker never got its stop, "did not stop cleanly".
//
// An unclean end is a kill -9, a crash, an OOM kill, a power loss — the absence of the
// stop record is the evidence. Nothing here is sensitive: pids, times and a signal name.

const runMarkerFile = "service-run.json"

type runMarker struct {
	Pid       int        `json:"pid"`
	Ppid      int        `json:"ppid,omitempty"`
	Parent    string     `json:"parent,omitempty"`
	StartedAt time.Time  `json:"startedAt"`
	StoppedAt *time.Time `json:"stoppedAt,omitempty"`
	Signal    string     `json:"signal,omitempty"`
}

func runMarkerPath(stateDir string) string { return filepath.Join(stateDir, runMarkerFile) }

// readRunMarker reads the marker the previous run left; nil when there is none or it
// cannot be read (a first start, or a file not written by this service).
func readRunMarker(stateDir string) *runMarker {
	raw, err := os.ReadFile(runMarkerPath(stateDir))
	if err != nil {
		return nil
	}
	var m runMarker
	if json.Unmarshal(raw, &m) != nil || m.Pid == 0 || m.StartedAt.IsZero() {
		return nil
	}
	return &m
}

// writeRunMarker replaces the marker atomically, so a crash between the two writes of a
// run leaves either the start record or the stop record, never half of one.
func writeRunMarker(stateDir string, m *runMarker) error {
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(stateDir, runMarkerFile+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), runMarkerPath(stateDir))
}

// describePreviousRun is the one line a start logs about the run before it, or "" when
// there was none to describe.
func describePreviousRun(prev *runMarker, now time.Time) string {
	if prev == nil {
		return ""
	}
	by := ""
	if prev.Ppid != 0 {
		by = fmt.Sprintf(" (pid %d, started by pid %d", prev.Pid, prev.Ppid)
		if prev.Parent != "" {
			by += " " + prev.Parent
		}
		by += ")"
	} else {
		by = fmt.Sprintf(" (pid %d)", prev.Pid)
	}
	if prev.StoppedAt == nil {
		return fmt.Sprintf("the previous run%s started %s ago did not stop cleanly: it was killed, crashed or lost power, "+
			"or this is the first start after a build without this record", by, now.Sub(prev.StartedAt).Round(time.Second))
	}
	sig := prev.Signal
	if sig == "" {
		sig = "an unnamed stop"
	}
	return fmt.Sprintf("the previous run%s was stopped by %s at %s, after %s; %s ago",
		by, sig, prev.StoppedAt.Format(time.RFC3339), prev.StoppedAt.Sub(prev.StartedAt).Round(time.Second),
		now.Sub(*prev.StoppedAt).Round(time.Second))
}

// parentName is the name of the process that started this one, where the platform
// shows it (Linux); empty elsewhere. The service manager's name — or a shell's, or a
// deploy script's — is most of what "what restarted it" needs.
func parentName(ppid int) string {
	if ppid <= 0 {
		return ""
	}
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/comm", ppid))
	if err != nil {
		return ""
	}
	n := string(raw)
	for len(n) > 0 && (n[len(n)-1] == '\n' || n[len(n)-1] == ' ') {
		n = n[:len(n)-1]
	}
	return n
}
