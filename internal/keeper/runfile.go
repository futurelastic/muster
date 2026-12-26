package keeper

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// run.json is what survives a restart (ADR 890 § 3). It is replaced
// atomically, and only ever added to: a later build can still read an earlier
// file well enough to stop the keeper and check the agent.
//
//	{"v":1,"boot","run","socket",
//	 "keeper":{"pid","started"},
//	 "agent":{"pid","started","pgrp"}|null,
//	 "exit":{"code"|"signal"}|null}

// RunVersion is the run.json version this build writes.
const RunVersion = 1

// KeeperInfo names the keeper process itself.
type KeeperInfo struct {
	Pid     int    `json:"pid"`
	Started string `json:"started"`
}

// Run is run.json. Fields are added, never renamed or removed.
type Run struct {
	V      int        `json:"v"`
	Boot   string     `json:"boot"`
	Run    string     `json:"run"`
	Socket string     `json:"socket"`
	Keeper KeeperInfo `json:"keeper"`
	Agent  *AgentInfo `json:"agent"`
	Exit   *Exit      `json:"exit"`
}

// runPath is where run.json lives in a keeper directory.
func runPath(dir string) string { return filepath.Join(dir, "run.json") }

// readRun reads run.json. A missing file is not an error: it reads as empty.
func readRun(dir string) (Run, error) {
	b, err := os.ReadFile(runPath(dir))
	if errors.Is(err, os.ErrNotExist) {
		return Run{}, nil
	}
	if err != nil {
		return Run{}, fmt.Errorf("keeper: reading run.json: %w", err)
	}
	var r Run
	if err := json.Unmarshal(b, &r); err != nil {
		// An unreadable run.json is treated as absent, not fatal: Stop still
		// needs only the lock, and the next keeper settles from a fresh file.
		return Run{}, nil
	}
	return r, nil
}

// writeRun replaces run.json atomically.
func writeRun(dir string, r Run) error {
	r.V = RunVersion
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	return writeFileSync(runPath(dir), b)
}

// nowStamp is the time format both run.json and the journal use for a moment.
func nowStamp() string { return time.Now().UTC().Format(time.RFC3339Nano) }
