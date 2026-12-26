package keeper

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// run.json is what survives a restart (ADR 890 § 3). It is replaced
// atomically, and only ever added to: a later build can still read an earlier
// file well enough to stop the keeper and check the agent.
//
//	{"v":1,"boot","run","socket",
//	 "keeper":{"pid","started"},
//	 "agent":{"pid","started","pgrp"}|null,
//	 "exit":{"code"|"signal"}|null,
//	 "tree":"clear"|"lost"}

// RunVersion is the run.json version this build writes.
const RunVersion = 1

// KeeperInfo names the keeper process itself. Started is what processStart
// answers for it, the same as for the agent: it is compared, never read as a
// time.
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
	// Tree is written only by a keeper that is the reaper of its agent's tree. Absent
	// says that nothing was shown.
	Tree string `json:"tree,omitempty"`
}

// What Tree says.
const (
	// treeClear: nothing that was started in this directory in this boot runs.
	treeClear = "clear"
	// treeLost: an earlier run here, in this boot, was not shown to have ended with
	// all it started, so this one can never say treeClear.
	treeLost = "lost"
)

// Cleared reports whether it was shown that nothing which ran under a keeper in dir
// still runs: no keeper ever got as far as run.json, or that was in another boot, or
// the last keeper saw its whole tree end. false is "not shown" and not "something
// runs". An error means it could not be told, and is no answer.
//
// It does not look for a keeper: the caller has ended it (End).
func Cleared(dir string) (bool, error) {
	if _, err := os.Lstat(runPath(dir)); errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	run, err := readRun(dir)
	if err != nil {
		return false, err
	}
	if run.Tree == treeClear {
		return true, nil
	}
	boot, err := bootID()
	if err != nil {
		return false, err
	}
	return run.Boot != "" && run.Boot != boot, nil
}

// BootID is this boot's identity. No process outlives its boot.
func BootID() (string, error) { return bootID() }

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
		// Not the same as absent: it may name an agent that is still running.
		return Run{}, fmt.Errorf("keeper: run.json does not parse: %w", err)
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
