package tmux

// Messages that wait for a session's next turn (muster #749, docs/adr/749):
// this driver's half.
//
// Nothing is typed. The session is started with two of the engine's hooks
// pointing at this service's own binary, and a directory of its own, which is one
// more of the directories that belong to the start command naming them
// (sessiondirs.go, muster #755): nothing here finds, moves or removes it by the
// session's name. At the end
// of a turn that something else started, the `Stop` hook takes what waits there
// and hands it to the model as hook feedback, which arrives with role `user`.
// internal/nextturn holds both the handover and what was measured about the
// engine.
//
// Only a session this driver started carries the hooks. Any other is refused,
// never typed into.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/nextturn"
	"github.com/futurelastic/muster/internal/promptevent"
)

const (
	// nextTurnDirName is where the per-session directories live, under the
	// state directory.
	nextTurnDirName = "nextturn"
	// nextTurnRunFile holds the token of the run a directory was made for. Its
	// id can be given out again once the directories under it are gone
	// (claimDirID), so the id alone cannot say which run a message was kept
	// for. It is beside the box a sandboxed session writes, never in it.
	nextTurnRunFile = "run"
	// nextTurnRunPrefix opens that token.
	nextTurnRunPrefix = "r-"
	// nextTurnHookTimeout is what the engine gives one hook call, in seconds.
	nextTurnHookTimeout = 10
)

// nextTurnHookEvents are the engine's hooks a session is started with: the one
// that proves hooks run, and the end of a turn.
var nextTurnHookEvents = []string{"SessionStart", "Stop"}

// WithNextTurnHook names the service's own binary, which a session's hooks run
// as `exe next-turn-hook` (muster #749). Without it this driver cannot deliver
// a waiting message and refuses one.
func WithNextTurnHook(exe string) Option {
	return func(d *Driver) { d.nextTurnExe = exe }
}

var _ driver.NextTurnDeliverer = (*Driver)(nil)

// nextTurnRoot is where the directories live, "" when this driver cannot
// deliver a waiting message: no binary for the hooks, nowhere to keep them, or
// a command builder of someone else's, whose program may take no hooks.
func (d *Driver) nextTurnRoot() string {
	if d.nextTurnExe == "" || !d.buildsClaudeArgv || d.store == nil || d.store.Dir() == "" {
		return ""
	}
	return filepath.Join(d.store.Dir(), nextTurnDirName)
}

// A run of a session is named by its directory's id and its token.
func nextTurnInstance(id, run string) string { return id + "." + run }

func nextTurnRun(dir string) (string, error) {
	raw, err := os.ReadFile(filepath.Join(dir, nextTurnRunFile))
	return string(raw), err
}

// nextTurnSpool is the directory of the run instance names. ok is false when it
// has none any more. The error is a directory that could not be looked at, which
// is neither.
func (d *Driver) nextTurnSpool(instance string) (nextturn.Spool, bool, error) {
	root := d.nextTurnRoot()
	id, run, cut := strings.Cut(instance, ".")
	if root == "" || !cut || !isDirID(id) {
		return nextturn.Spool{}, false, nil
	}
	dir := filepath.Join(root, id)
	have, err := nextTurnRun(dir)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nextturn.Spool{}, false, nil
	case err != nil:
		return nextturn.Spool{}, false, err
	case have != run:
		return nextturn.Spool{}, false, nil
	}
	return nextturn.Spool{Dir: dir}, true, nil
}

// sessionNextTurn is the run of the session in row: the one whose hooks are in
// the settings file its start command is given, "" when it has none. known is
// false when that could not be read, which says nothing about the session.
func (d *Driver) sessionNextTurn(ctx context.Context, rows []paneRow, row paneRow) (instance string, known bool) {
	root := d.nextTurnRoot()
	m, read := d.sessionDirsFor(ctx, rows, onlySession(row.session))[row.paneID]
	if !read {
		// Nothing is read where no session has a directory: then none has one.
		return "", !d.anySessionDir()
	}
	for _, id := range m.hooked {
		run, err := nextTurnRun(filepath.Join(root, id))
		switch {
		case err == nil:
			return nextTurnInstance(id, run), true
		case !errors.Is(err, os.ErrNotExist):
			return "", false
		}
	}
	return "", true
}

// awaitedStartDirs are the ids a create with no answer yet put its hooks under
// and where no hook has run: the start may still arrive, and it carries the path.
// No start command names it until it does, so the sweep is told.
func (d *Driver) awaitedStartDirs() map[string]bool {
	root := d.nextTurnRoot()
	if root == "" || d.idem == nil {
		return nil
	}
	ids := d.idem.openNextTurnDirs()
	for id := range ids {
		if (nextturn.Spool{Dir: filepath.Join(root, id)}).Ready() {
			delete(ids, id)
		}
	}
	return ids
}

// removeSessionDir removes one of a session's directories that is no longer any
// session's. The hooks' directory stays while it holds a message or a result the
// service has yet to read: its run is marked over, which starts the time it is
// kept for, and a later sweep takes it.
func (d *Driver) removeSessionDir(dir string) {
	if root := d.nextTurnRoot(); root != "" && filepath.Dir(dir) == root {
		if s := (nextturn.Spool{Dir: dir}); s.Holds() {
			if err := s.Retire(d.now()); err != nil {
				log.Printf("tmux: a waiting message's directory could not be marked over: %v (#749)", err)
			}
			if s.Unsettled(d.now()) {
				return
			}
		}
	}
	_ = os.RemoveAll(dir)
}

// nextTurnPrep is one create's directory.
type nextTurnPrep struct {
	// id is the directory's name.
	id   string
	dir  string
	args []string
	drop func()
}

// prepareNextTurn makes the session's directory under the create's id and puts
// the hooks into the launch settings it starts with. relay, when the create
// relays its status line, has already written the one settings file, which the
// hooks go into; otherwise the create's own settings move from the command line
// into a file here. Either way the session gets exactly one --settings, and it
// is under the id, which is how the session's directory is found again.
//
// nil means this session starts without the hooks, and a waiting message to it
// is refused later: never a failed create.
func (d *Driver) prepareNextTurn(name, id string, built *fleet.SessionSpec, relay *statusLinePrep) *nextTurnPrep {
	root := d.nextTurnRoot()
	if root == "" || id == "" {
		return nil
	}
	prep, err := func() (_ *nextTurnPrep, err error) {
		dir, err := makeSessionDir(root, id)
		if err != nil {
			return nil, err
		}
		drop := func() { _ = os.RemoveAll(dir) }
		defer func() {
			if err != nil {
				drop()
			}
		}()
		if err := (nextturn.Spool{Dir: dir}).Prepare(); err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(dir, nextTurnRunFile), []byte(nextturn.NewID(nextTurnRunPrefix)), 0o600); err != nil {
			return nil, err
		}
		var path string
		var doc []byte
		if relay != nil {
			path = filepath.Join(relay.dir, "settings.json")
			raw, err := os.ReadFile(path)
			if err != nil {
				return nil, err
			}
			doc = raw
		} else {
			path = filepath.Join(dir, "settings.json")
			doc = built.Settings
		}
		// muster #663: the hooks that keep the prompts the agent raises, in the
		// same file. A sandboxed session gets none (promptfacts.go).
		if built.Sandbox == nil {
			prompts := filepath.Join(dir, promptevent.DirName)
			if err := os.Mkdir(prompts, 0o700); err != nil {
				return nil, err
			}
			if doc, err = withHooks(doc, promptHooks(d.nextTurnExe, prompts)); err != nil {
				return nil, err
			}
		}
		merged, err := withNextTurnHooks(doc, nextTurnCommand(d.nextTurnExe, dir))
		if err != nil {
			return nil, err
		}
		if err := os.WriteFile(path, merged, 0o600); err != nil {
			return nil, err
		}
		p := &nextTurnPrep{id: id, dir: dir, drop: drop}
		if relay == nil {
			p.args = []string{"--settings", path}
			built.Settings = nil
		}
		return p, nil
	}()
	if err != nil {
		log.Printf("tmux: a waiting message will be refused for session %q — its hooks could not be set up: %v (#749)", name, err)
		return nil
	}
	return prep
}

func nextTurnCommand(exe, dir string) string {
	// The binary answers HandoverExit when it has something to hand over, and
	// only then does the hook exit 2, which is how a `Stop` hook hands text to
	// the model. Every other ending, a moved binary and a crash among them, is 0:
	// a hook that fails shows the person an error, and a `Stop` hook that exits 2
	// by accident keeps the turn going.
	return fmt.Sprintf("%s next-turn-hook --dir %s; test $? -ne %d || exit 2",
		shQuote(exe), shQuote(dir), nextturn.HandoverExit)
}

// withNextTurnGrant lets a sandboxed session run the hook: it reads the binary
// and its directory, and writes only the box in it.
func withNextTurnGrant(sb *fleet.SandboxSpec, exe, dir string) *fleet.SandboxSpec {
	out := *sb
	out.ReadPaths = slices.Clone(sb.ReadPaths)
	out.WritePaths = slices.Clone(sb.WritePaths)
	for _, p := range []string{exe, dir} {
		if !slices.Contains(out.ReadPaths, fleet.AbsolutePath(p)) {
			out.ReadPaths = append(out.ReadPaths, fleet.AbsolutePath(p))
		}
	}
	out.WritePaths = append(out.WritePaths, fleet.AbsolutePath((nextturn.Spool{Dir: dir}).Box()))
	return &out
}

// sessionHook is one command the engine runs on one of its events.
type sessionHook struct{ event, command string }

// withNextTurnHooks adds the hooks that deliver a waiting message to a launch
// settings document.
func withNextTurnHooks(doc []byte, command string) ([]byte, error) {
	var hooks []sessionHook
	for _, event := range nextTurnHookEvents {
		hooks = append(hooks, sessionHook{event: event, command: command})
	}
	return withHooks(doc, hooks)
}

// withHooks adds hooks to a launch settings document, after any the document
// already names for the same event.
func withHooks(doc []byte, add []sessionHook) ([]byte, error) {
	out := map[string]json.RawMessage{}
	if len(strings.TrimSpace(string(doc))) > 0 {
		if err := json.Unmarshal(doc, &out); err != nil {
			return nil, err
		}
		if out == nil {
			out = map[string]json.RawMessage{}
		}
	}
	hooks := map[string]json.RawMessage{}
	if raw, has := out["hooks"]; has {
		if err := json.Unmarshal(raw, &hooks); err != nil || hooks == nil {
			return nil, fmt.Errorf("the settings' own hooks are not an object")
		}
	}
	for _, h := range add {
		entry, err := json.Marshal(map[string]any{"matcher": "", "hooks": []any{map[string]any{
			"type": "command", "command": h.command, "timeout": nextTurnHookTimeout,
		}}})
		if err != nil {
			return nil, err
		}
		var list []json.RawMessage
		if raw, has := hooks[h.event]; has {
			if err := json.Unmarshal(raw, &list); err != nil {
				return nil, fmt.Errorf("the settings' own %s hooks are not a list", h.event)
			}
		}
		merged, err := json.Marshal(append(slices.Clone(list), entry))
		if err != nil {
			return nil, err
		}
		hooks[h.event] = merged
	}
	raw, err := json.Marshal(hooks)
	if err != nil {
		return nil, err
	}
	out["hooks"] = raw
	return json.Marshal(out)
}

// NextTurnCheck implements driver.NextTurnDeliverer.
func (d *Driver) NextTurnCheck(ctx context.Context, ref fleet.SessionRef) (driver.NextTurnTarget, string, error) {
	var none driver.NextTurnTarget
	if d.nextTurnRoot() == "" {
		return none, "this service cannot deliver a message that waits for a next turn here: it has no binary for the session's hooks to run, or no state directory", nil
	}
	ctx, cancel := d.bounded(ctx)
	defer cancel()
	_, s, instance, ok, err := d.hookedRun(ctx, driver.PassVerb, ref)
	if err != nil {
		return none, "", err
	}
	if !ok {
		return none, "this session was started without the hook that delivers a waiting message (before this service had it, or not by this service); it can take one once it is started again through this service", nil
	}
	target := driver.NextTurnTarget{MaxChars: nextturn.MaxMessageChars, Instance: instance}
	if !s.Ready() {
		return target, "this session has not run the hook that delivers a waiting message yet: it is still starting, or hooks are switched off in its settings", nil
	}
	return target, "", nil
}

// rowOfSession is the first row of the session called name, or nil.
func rowOfSession(rows []paneRow, name string) *paneRow {
	for i := range rows {
		if rows[i].session == name {
			return &rows[i]
		}
	}
	return nil
}

// StageNextTurn implements driver.NextTurnDeliverer. It reads no listing: the
// pass has just asked NextTurnPoll whether the session is there, and instance
// names one run whatever its session is called now.
func (d *Driver) StageNextTurn(_ context.Context, ref fleet.SessionRef, msg driver.NextTurnMessage) error {
	s, ok, err := d.nextTurnSpool(msg.Instance)
	if err != nil {
		return err
	}
	if !ok || s.Retired() {
		return fmt.Errorf("%w: the run of %q this message was sent to has ended", fleet.ErrNoSuchSession, ref.ID)
	}
	return s.Stage(nextturn.Message{ID: msg.ID, Seq: msg.Seq, Text: msg.Text,
		ExpiresAt: time.Time(msg.ExpiresAt), Delivery: msg.Delivery})
}

// WithdrawNextTurn implements driver.NextTurnDeliverer.
func (d *Driver) WithdrawNextTurn(_ fleet.SessionRef, instance, id string) bool {
	s, ok, err := d.nextTurnSpool(instance)
	if err != nil || !ok {
		return false // what was in it cannot be told any more
	}
	return s.Withdraw(id)
}

// NextTurnPoll implements driver.NextTurnDeliverer. A directory can outlive its
// session, so the listing and the session's start command are what say the run
// is still there.
//
// What the box says arrived is checked here against the transcript this driver
// resolves for the session itself: a session that may write the box names no file
// the service opens.
func (d *Driver) NextTurnPoll(ctx context.Context, ref fleet.SessionRef, instance string) ([]driver.NextTurnResult, error) {
	s, ok, err := d.nextTurnSpool(instance)
	if err != nil {
		return nil, err
	}
	lctx, cancel := d.bounded(ctx)
	defer cancel()
	rows, listErr := d.enumerateRowsOf(lctx, driver.PassHold, ref.ID)
	row := rowOfSession(rows, ref.ID)
	current, known := false, true
	if listErr == nil && row != nil {
		var have string
		have, known = d.sessionNextTurn(lctx, rows, *row)
		current = ok && have == instance && !s.Retired()
	}
	var out []driver.NextTurnResult
	if ok {
		if current && len(s.Claimed()) > 0 {
			if src, found := d.resolveTranscriptSource(lctx, ref, row); found {
				s.Confirm(src.path)
			}
		}
		for _, r := range s.Results() {
			out = append(out, driver.NextTurnResult{ID: r.ID, Outcome: r.Outcome, Reason: r.Reason})
		}
	}
	switch {
	case listErr != nil:
		return out, listErr
	case !known:
		return out, fmt.Errorf("next turn: the command %q was started with could not be read", ref.ID)
	case !current:
		return out, fmt.Errorf("%w: %q", fleet.ErrNoSuchSession, ref.ID)
	}
	return out, nil
}

// ForgetNextTurn implements driver.NextTurnDeliverer.
func (d *Driver) ForgetNextTurn(_ fleet.SessionRef, instance, id string) {
	if s, ok, _ := d.nextTurnSpool(instance); ok {
		s.Forget(id)
	}
}
