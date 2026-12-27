// Package promptevent is what the runtime's hooks say about a prompt an agent
// raised (muster #663, docs/adr/663): the hook's side that keeps it, and the
// matching that lets it fill in what the screen shows of the open dialog.
//
// The screen still decides that a dialog is open. Nothing here is a source of a
// prompt on its own.
//
// Measured on the runtime this was written against:
//
//   - `PermissionRequest` fires for a tool permission and for `AskUserQuestion`,
//     also in bypass mode for the latter, and not for a call nobody is asked
//     about. It carries the tool's name and input, no id of the call and none of
//     the labels of a permission menu;
//   - it runs beside the dialog, not before it, so the first look at a new dialog
//     can find no event yet;
//   - an approval or an answer is followed by `PostToolUse`, whose input holds
//     the request's and, for a question, the answers too. A refusal or Escape is
//     followed by nothing until the next `UserPromptSubmit`;
//   - a sub-agent's request carries `agent_id`, and the main turn's `Stop` can
//     run while a background sub-agent is still waiting on one.
package promptevent

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"time"
)

// DirName is the directory of a session's open prompts, inside the session's
// own directory. It is deliberately not the part a sandboxed session may write.
const DirName = "prompts"

// The hook events this package reads.
const (
	EventPermissionRequest = "PermissionRequest"
	EventPostToolUse       = "PostToolUse"
	EventPostToolFailure   = "PostToolUseFailure"
	EventUserPromptSubmit  = "UserPromptSubmit"
	EventStop              = "Stop"
	EventSubagentStop      = "SubagentStop"
)

const (
	// MaxHookInput bounds how much of one hook call is read. A call's result
	// travels with its input, so this is far above what is kept.
	MaxHookInput = 16 << 20
	// maxInput is the largest tool input that is kept. A larger one is left to
	// the screen.
	maxInput = 256 << 10
	// maxEvents is how many open prompts one session keeps, newest first.
	maxEvents = 16
	// maxEntries bounds how much of the directory is listed.
	maxEntries = 256

	suffix = ".json"
)

// HookInput is the part of a hook call this package reads. The field names are
// the runtime's; `muster compat` checks them (F-PROMPTHOOK).
type HookInput struct {
	Event string          `json:"hook_event_name"`
	Tool  string          `json:"tool_name"`
	Input json.RawMessage `json:"tool_input"`
	Agent string          `json:"agent_id"`
}

// Event is one prompt the runtime said it was about to ask.
type Event struct {
	At    time.Time       `json:"at"`
	Tool  string          `json:"tool"`
	Input json.RawMessage `json:"input"`
	Agent string          `json:"agent,omitempty"`
	// File is the event's file in the spool, set when it is read.
	File string `json:"-"`
}

// Spool is a session's directory of open prompts.
type Spool struct{ Dir string }

// Hook takes one hook call: it keeps a request, and drops what the call says is
// over. A call it does not read changes nothing.
func (s Spool) Hook(in HookInput, now time.Time) error {
	switch in.Event {
	case EventPermissionRequest:
		return s.record(in, now)
	case EventPostToolUse, EventPostToolFailure:
		return s.settle(in)
	case EventUserPromptSubmit, EventStop:
		return s.dropWhere(func(e Event) bool { return e.Agent == "" })
	case EventSubagentStop:
		if in.Agent == "" {
			return nil
		}
		return s.dropWhere(func(e Event) bool { return e.Agent == in.Agent })
	}
	return nil
}

func (s Spool) record(in HookInput, now time.Time) error {
	if in.Tool == "" || len(in.Input) == 0 || len(in.Input) > maxInput {
		return nil
	}
	raw, err := json.Marshal(Event{At: now.UTC(), Tool: in.Tool, Input: in.Input, Agent: in.Agent})
	if err != nil {
		return err
	}
	var r [6]byte
	if _, err := rand.Read(r[:]); err != nil {
		return err
	}
	// Named by time, so the directory's order is the order of asking.
	name := fmt.Sprintf("%019d-%s%s", now.UnixNano(), hex.EncodeToString(r[:]), suffix)
	tmp := filepath.Join(s.Dir, name+".tmp")
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(s.Dir, name)); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	names, err := s.names()
	for i := 0; i+maxEvents < len(names); i++ {
		s.Drop(names[i])
	}
	return err
}

// settle drops the one request a finished call answers: the oldest of the same
// tool whose every input field the call still carries. One, not all: two
// sub-agents can be waiting on the very same command.
func (s Spool) settle(in HookInput) error {
	events, err := s.Open()
	var done map[string]any
	if json.Unmarshal(in.Input, &done) != nil {
		return err
	}
	for i := len(events) - 1; i >= 0; i-- {
		e := events[i]
		if e.Tool != in.Tool || e.Agent != in.Agent {
			continue
		}
		var asked map[string]any
		if json.Unmarshal(e.Input, &asked) != nil {
			continue
		}
		if holds(done, asked) {
			s.Drop(e.File)
			break
		}
	}
	return err
}

// holds is whether every field of asked is in done with the same value.
func holds(done, asked map[string]any) bool {
	for k, v := range asked {
		if !reflect.DeepEqual(done[k], v) {
			return false
		}
	}
	return true
}

func (s Spool) dropWhere(gone func(Event) bool) error {
	events, err := s.Open()
	for _, e := range events {
		if gone(e) {
			s.Drop(e.File)
		}
	}
	return err
}

// Drop removes one event by its file name.
func (s Spool) Drop(file string) {
	if file == "" || file != filepath.Base(file) {
		return
	}
	_ = os.Remove(filepath.Join(s.Dir, file))
}

// names are the event files, oldest first. A directory that is not there holds
// none; any other failure to list it is an error.
func (s Spool) names() ([]string, error) {
	f, err := os.Open(s.Dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	entries, err := f.ReadDir(maxEntries)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if e.Type().IsRegular() && strings.HasSuffix(e.Name(), suffix) {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out, nil
}

// Open is the session's open prompts, newest first. A file that cannot be read
// or does not hold an event is left out.
func (s Spool) Open() ([]Event, error) {
	names, err := s.names()
	var out []Event
	for i := len(names) - 1; i >= 0 && len(out) < maxEvents; i-- {
		raw, ok := readBounded(filepath.Join(s.Dir, names[i]), maxInput+4<<10)
		if !ok {
			continue
		}
		var e Event
		if json.Unmarshal(raw, &e) != nil || e.Tool == "" {
			continue
		}
		e.File = names[i]
		out = append(out, e)
	}
	return out, err
}

// readBounded reads a regular file of at most max bytes.
func readBounded(path string, max int64) ([]byte, bool) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > max {
		return nil, false
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil || int64(len(raw)) > max {
		return nil, false
	}
	return raw, true
}
