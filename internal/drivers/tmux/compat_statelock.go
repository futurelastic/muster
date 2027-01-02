package tmux

// # F-STATELOCK: a save waits for the lock the service writes under (#1002)
//
// The service writes the runtime's state file under the runtime's own lock of
// that file (#981, internal/trustseed/lock.go), so a save cannot read it before
// such a write and put it back after. Where the lock is, and that the runtime
// reads the file inside it, is behaviour read from one build, not a contract. So
// this asks: in home directories of its own the candidate saves its state file
// once with the lock free, then again while the lock is held. Under the lock the
// check writes a folder-trust answer, as a create does, and the candidate's save
// has to wait, land in the same file and keep that answer. `mcp add` is what
// makes it save: no account, no model request and no session.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/futurelastic/muster/internal/compat"
	"github.com/futurelastic/muster/internal/trustseed"
)

// The waits are variables only so that a test can shorten them.
var (
	// compatStateHold is how long the lock is held, or four times what a save
	// takes with the lock free when that is longer: the candidate has to have
	// reached its save by then, or a save that does not wait would look like
	// one that does.
	compatStateHold = 2 * time.Second
	// compatStateHoldMax stays under the ten seconds at which a lock is taken
	// over. A candidate that needs a longer hold cannot be judged.
	compatStateHoldMax = 6 * time.Second
	// compatStateFinish bounds one save. A runtime that waits tries again with
	// growing pauses: measured, a lock held 4s delayed the save to 9s.
	compatStateFinish = 30 * time.Second
)

const (
	compatStateFree = "cfc-statelock-free"
	compatStateHeld = "cfc-statelock-held"
)

// compatStateSave is what the saves of one state file showed.
type compatStateSave struct {
	what string // which state file this is, for the report

	// The save with the lock free.
	freeErr   string // why the command failed, "" when it did not
	freeSaved bool
	elsewhere []string // files that hold the save when the state file does not
	freeTook  time.Duration

	// The save against the held lock.
	hold       time.Duration // 0 when this half was not run
	lockLeft   bool          // the free save left its lock behind
	wroteHeld  bool          // the file changed while the lock was held
	quitHeld   bool          // the candidate ended while the lock was held
	unfinished bool          // it had not ended compatStateFinish after the release
	saved      bool
	kept       bool // the answer written under the lock is still there
	output     string
}

type compatStateLock struct{ saves []compatStateSave }

func (h *compatHarness) addStateLock(s *compat.Suite) {
	const probe = "state.lock"
	s.Probes = append(s.Probes, compat.Probe{ID: probe, Stage: 1, Budget: 3 * time.Minute, Run: h.probeStateLock})
	s.Checks = append(s.Checks, compat.Check{ID: "F-STATELOCK", Probes: []string{probe}, Eval: h.evalStateLock})
}

// probeStateLock saves the two shapes of state file the service writes: the
// default one, which a person may keep elsewhere behind a link, and an account
// folder's.
func (h *compatHarness) probeStateLock(ctx context.Context) error {
	for _, account := range []bool{false, true} {
		save, err := h.probeStateSave(ctx, account)
		if err != nil {
			return err
		}
		h.ev.stateLock.saves = append(h.ev.stateLock.saves, save)
	}
	return nil
}

func (h *compatHarness) probeStateSave(ctx context.Context, account bool) (seen compatStateSave, err error) {
	home, err := os.MkdirTemp("", "cfc-lock-")
	if err != nil {
		return seen, fmt.Errorf("scratch directory: %w", err)
	}
	defer os.RemoveAll(home)

	env := append(compatBaseEnv(func(name string) string {
		switch name {
		case "HOME":
			return home
		case "SHELL":
			return "/bin/sh"
		}
		return h.getenv(name)
	}), "DISABLE_TELEMETRY=1", "DISABLE_ERROR_REPORTING=1")

	// state is the file as the service names it, real where it is stored.
	var state, real string
	if account {
		seen.what = "an account folder's state file"
		folder := filepath.Join(home, "account")
		env = append(env, "CLAUDE_CONFIG_DIR="+folder)
		state = stateFileFor(folder)
		real = state
	} else {
		seen.what = "the default state file, behind a link"
		state = filepath.Join(home, ".claude.json")
		real = filepath.Join(home, "kept", "state.json")
	}
	trusted := filepath.Join(home, "trusted")
	for _, dir := range []string{filepath.Dir(state), filepath.Dir(real), trusted} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return seen, fmt.Errorf("scratch directory: %w", err)
		}
	}
	if err := os.WriteFile(real, []byte("{}\n"), 0o600); err != nil {
		return seen, fmt.Errorf("scratch state file: %w", err)
	}
	if real != state {
		if err := os.Symlink(real, state); err != nil {
			return seen, fmt.Errorf("scratch state file: %w", err)
		}
	}

	// start runs one save and returns how it ended, once it has.
	var out bytes.Buffer
	start := func(ctx context.Context, server string) (<-chan error, error) {
		cmd := exec.CommandContext(ctx, h.cand.Resolved, "mcp", "add", "-s", "user", server, "--", "true")
		cmd.Env, cmd.Dir = env, home
		out.Reset()
		cmd.Stdout, cmd.Stderr = &out, &out
		cmd.WaitDelay = 2 * time.Second
		if err := cmd.Start(); err != nil {
			return nil, fmt.Errorf("running the candidate: %w", err)
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		return done, nil
	}

	freeCtx, cancel := context.WithTimeout(ctx, compatStateFinish)
	defer cancel()
	began := time.Now()
	done, err := start(freeCtx, compatStateFree)
	if err != nil {
		return seen, err
	}
	exit := <-done
	seen.freeTook = time.Since(began)
	if err := ctx.Err(); err != nil {
		return seen, err
	}
	seen.output = trimLine(out.String())
	if exit != nil {
		seen.freeErr = exit.Error()
	}
	if seen.freeSaved = stateHasServer(state, compatStateFree); !seen.freeSaved {
		seen.elsewhere = filesNaming(home, compatStateFree, 3)
		return seen, nil
	}
	hold := max(compatStateHold, 4*seen.freeTook)
	if hold > compatStateHoldMax {
		return seen, nil
	}

	// The service's own lock code: moving where it locks moves this check with it.
	release, err := trustseed.LockRuntimeState(state, trustseed.RuntimeLockWait)
	if errors.Is(err, trustseed.ErrLockHeld) {
		seen.lockLeft = true
		return seen, nil
	}
	if err != nil {
		return seen, fmt.Errorf("taking the state file's lock: %w", err)
	}
	held := true
	defer func() {
		if held {
			release()
		}
	}()
	before, err := os.ReadFile(state)
	if err != nil {
		return seen, fmt.Errorf("reading the scratch state file: %w", err)
	}

	heldCtx, cancelHeld := context.WithTimeout(ctx, hold+compatStateFinish)
	defer cancelHeld()
	seen.hold = hold
	done, err = start(heldCtx, compatStateHeld)
	if err != nil {
		return seen, err
	}
	// Nothing of the scratch home goes away under a running candidate.
	ended := false
	defer func() {
		if !ended {
			cancelHeld()
			<-done
		}
	}()

	select {
	case <-done:
		ended, seen.quitHeld = true, true
	case <-time.After(hold):
	}
	after, readErr := os.ReadFile(state)
	seen.wroteHeld = readErr != nil || !bytes.Equal(before, after)
	if !seen.wroteHeld && !seen.quitHeld {
		switch err := writeTrustAnswer(state, after, trusted); {
		case errors.Is(err, trustseed.ErrChanged):
			seen.wroteHeld = true
		case err != nil:
			return seen, fmt.Errorf("writing under the lock: %w", err)
		}
	}
	release()
	held = false

	if !ended {
		select {
		case <-done:
			ended = true
		case <-time.After(compatStateFinish):
			seen.unfinished = true
		}
	}
	if err := ctx.Err(); err != nil {
		return seen, err
	}
	if ended {
		seen.output = trimLine(out.String())
	}
	seen.saved = stateHasServer(state, compatStateHeld)
	seen.kept = stateTrusts(state, trusted)
	return seen, nil
}

// writeTrustAnswer adds the folder-trust answer for dir to the state file, whose
// content is raw, the way the service's own write does.
func writeTrustAnswer(state string, raw []byte, dir string) error {
	doc := map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return err
	}
	projects := map[string]json.RawMessage{}
	if pr, ok := doc["projects"]; ok {
		if err := json.Unmarshal(pr, &projects); err != nil {
			return err
		}
	}
	entry, err := json.Marshal(map[string]bool{trustseed.TrustKey: true})
	if err != nil {
		return err
	}
	projects[dir] = entry
	if doc["projects"], err = json.Marshal(projects); err != nil {
		return err
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	info, err := os.Stat(state)
	if err != nil {
		return err
	}
	return trustseed.WriteFileIfUnchanged(state, out, info)
}

// stateHasServer says the state file at path holds the server a save added.
func stateHasServer(path, server string) bool {
	var doc struct {
		Servers map[string]json.RawMessage `json:"mcpServers"`
	}
	raw, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(raw, &doc) != nil {
		return false
	}
	_, ok := doc.Servers[server]
	return ok
}

// stateTrusts says the state file at path still answers the trust question for dir.
func stateTrusts(path, dir string) bool {
	var doc struct {
		Projects map[string]map[string]any `json:"projects"`
	}
	raw, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(raw, &doc) != nil {
		return false
	}
	return doc.Projects[dir][trustseed.TrustKey] == true
}

// filesNaming lists up to limit files under root that contain mark, relative to
// root: where a save went when it did not go to the state file.
func filesNaming(root, mark string, limit int) []string {
	var found []string
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return nil
		}
		if info, err := d.Info(); err != nil || info.Size() > 1<<20 {
			return nil
		}
		if raw, err := os.ReadFile(path); err == nil && bytes.Contains(raw, []byte(mark)) {
			rel, _ := filepath.Rel(root, path)
			found = append(found, rel)
		}
		if len(found) >= limit {
			return filepath.SkipAll
		}
		return nil
	})
	return found
}

// evalStateSave judges the saves of one state file.
func evalStateSave(s compatStateSave) compat.Verdict {
	switch {
	case !s.freeSaved && len(s.elsewhere) > 0:
		return compat.Failed(fmt.Sprintf("a save with nothing in its way went to %s, not to the file the service writes: its lock and its writes would miss it", strings.Join(s.elsewhere, ", ")))
	case !s.freeSaved && s.freeErr != "":
		return compat.Errored(fmt.Sprintf("the candidate did not save its state file (`mcp add`: %s; its first line of output: %s)", s.freeErr, s.output))
	case !s.freeSaved:
		return compat.Failed("`mcp add` reported success and the file the service writes does not hold the server: the save lands somewhere the service's write would miss (its first line of output: " + s.output + ")")
	case s.lockLeft:
		return compat.Failed("a save left the state file's lock behind: the service's next write would wait for it and give up")
	case s.hold == 0:
		return compat.Errored(fmt.Sprintf("a save with nothing in its way took %s, too long to tell a save that waits from one that has not got there yet", s.freeTook.Round(100*time.Millisecond)))
	case s.wroteHeld:
		return compat.Failed(fmt.Sprintf("the state file was rewritten while the service's lock was held (%s): a save no longer waits for `<state file>.lock` beside the path it is given, so it can put back a file read before the service's write", s.hold.Round(100*time.Millisecond)))
	case s.quitHeld:
		return compat.Failed("the candidate ended while the lock was held, without saving: a save that meets the service's write is lost (its first line of output: " + s.output + ")")
	case s.unfinished:
		return compat.Failed(fmt.Sprintf("the save had not finished %s after the lock was released", compatStateFinish))
	case !s.saved:
		return compat.Failed("after the lock was released the file the service writes does not hold the save (the candidate's first line of output: " + s.output + ")")
	case !s.kept:
		return compat.Failed("the folder-trust answer written under the lock was gone after the save: the candidate read the file before it had the lock, so a session created then stops on the folder-trust dialog")
	}
	return compat.Passed("")
}

func (h *compatHarness) evalStateLock() compat.Verdict {
	// A file that behaves differently outranks one that could not be judged.
	var errored *compat.Verdict
	for _, s := range h.ev.stateLock.saves {
		v := evalStateSave(s)
		if v.Pass {
			continue
		}
		v.Detail = s.what + ": " + v.Detail
		if !v.Err {
			return v
		}
		if errored == nil {
			errored = &v
		}
	}
	switch {
	case errored != nil:
		return *errored
	case len(h.ev.stateLock.saves) == 0:
		return compat.Errored("no save was made")
	}
	return compat.Passed("a save waited for the held lock, then landed in the file the service writes and kept the folder-trust answer written under it: the default state file behind a link, and an account folder's")
}
