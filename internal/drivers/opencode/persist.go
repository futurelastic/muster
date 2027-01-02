package opencode

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/privfs"
)

// The per-session record (muster #282).
//
// A service restart used to drop every session from listings although the
// runtime's own store still had them. What lets this driver find a session
// again is small and none of it is secret: the runtime's session id, where the
// session works, the directory holding its database, the sandbox it was asked
// for, and the NAMES of the environment variables its create carried.
//
// What is never written, by construction rather than by care: any environment
// value, and the server credential. The record type below has nowhere to put
// either, and the test that creates a session with a recognisable value greps
// the file for it.
//
// # What a restart can and cannot give back
//
// The session's database lives in its own scoped directory (env.go), which is
// why that directory moves under the state directory and survives the service:
// a relaunched process reads the same store, and a by-id read confirms it. The
// process is new — new port, new credential — and its environment is rebuilt
// from the machine's sessionEnv files, which are read fresh exactly as at create.
// The one thing that cannot be rebuilt is a value the CALLER supplied: this
// driver never kept it, so a session created with one is listed `unknown`, with
// the reason, rather than relaunched with less environment than it was given.
// Its caller can hand the values back (Revive, revive.go, muster #427): they go to
// the one relaunch and nowhere else, so this record still holds no value.

// recordVersion is the format of the record; a file with another is not
// understood and is reported rather than guessed at.
const recordVersion = 1

type sessionRecord struct {
	Version int `json:"version"`
	// ID is the runtime's own session id.
	ID string `json:"id"`
	// Cwd is the working directory the session was created in, as the CALLER
	// named it.
	Cwd string `json:"cwd"`
	// RuntimeDir is the directory the runtime itself reported for the session at
	// create (muster #704 finding 4, rework 3): on the 2.x line the kernel's
	// getcwd returns the REAL directory behind any symbolic link the caller named,
	// and that is the folder the runtime keys its project by. A relaunch starts the
	// process in it and grants the sandbox it, so a link repointed between the
	// create and the relaunch cannot move a running session or widen what it may
	// write. Optional, so a record from before it existed reads as "the caller's
	// path is also the runtime's" and the record's version is unchanged; a build
	// that does not know the field ignores it. Absent on a 1.x record, where Cwd
	// already holds the runtime's own directory.
	RuntimeDir string `json:"runtimeDir,omitempty"`
	// Name and Agent are the title and agent the runtime reported at create.
	Name  string `json:"name,omitempty"`
	Agent string `json:"agent,omitempty"`
	// SpecAgent is what the create asked for, kept because a sessionEnv entry
	// is scoped by it: rebuilding the environment needs the same answer the
	// create got.
	SpecAgent string `json:"specAgent,omitempty"`
	// SpecModel is the model the create asked for, "provider/model" (muster #437),
	// kept so a read after a restart can still say what the pin requested. Optional,
	// so a record from before it existed reads as "no model pin recorded" and the
	// record's version is unchanged; a build that does not know the field ignores it.
	SpecModel string `json:"specModel,omitempty"`
	// SpecEffort is the reasoning effort the create asked for (muster #657),
	// carried as the model's variant, kept so a read after a restart can still say
	// what the effort pin requested. Optional, like SpecModel.
	SpecEffort string `json:"specEffort,omitempty"`
	// SpecEffortChecked is whether that effort was checked against the model's
	// listed values (muster #657), kept so the pin resolves from a turn's record
	// after a restart only when it was. Optional: absent reads as false, the same
	// as a session whose catalog could not be read.
	SpecEffortChecked bool `json:"specEffortChecked,omitempty"`
	// StartedAtMs is the runtime's own creation time, which Close corroborates.
	StartedAtMs int64 `json:"startedAtMs"`
	// Dir is the session's scoped directory (HOME, TMPDIR, XDG_*).
	Dir string `json:"dir"`
	// Wire is the protocol the session's server spoke, as a person reads it
	// ("1.x" or "2.x"), so a restart reads a session back on the line it ran on
	// and never relaunches it on the other (muster #696). Optional: a record from
	// before the field existed has none and reads as the 1.x line every session
	// created before it ran on.
	Wire string `json:"wire,omitempty"`
	// EnvNames are the NAMES of the variables the create carried. Never values.
	EnvNames []string `json:"envNames,omitempty"`
	// Sandbox is the profile the create asked for: paths and a network posture.
	Sandbox *fleet.SandboxSpec `json:"sandbox,omitempty"`
	// AgentSpec is the name and the access of the portable agent definition the
	// create carried (muster #509), never its text: that is in the session's own
	// directory (agentspec.go). Optional, so a record from before it existed reads as
	// "no definition" and the record's version is unchanged; a build that does not
	// know the field ignores it.
	AgentSpec *recordedAgentSpec `json:"agentSpec,omitempty"`
	// MessagingTool is what the session's server was started with of the service's
	// messaging tool (muster #639), so a session found parked, or a runtime taken
	// over, is described by what it has. Optional: a record from before it existed
	// reads as a runtime that was never offered it.
	MessagingTool *recordedMessaging `json:"messagingTool,omitempty"`
	// Asked is what is known of the turns under a runtime that had not yet said
	// whether the messaging tool connected, and CutReply the reply a start found
	// cut by the end of the service (muster #992; cutreply.go). Both optional: a
	// record from before they existed has no evidence, and its aborted turns read
	// as the runtime stored them; the record's version is unchanged.
	Asked    *askedRecord `json:"asked,omitempty"`
	CutReply string       `json:"cutReply,omitempty"`
	// PermissionMode is the posture the create asked for ("bypass", "auto" or
	// empty), so a relaunch writes the same configuration and starts with the same
	// arguments. A build that predates "auto" reads it as the ordinary mode, which
	// asks: narrower, never wider.
	PermissionMode string `json:"permissionMode,omitempty"`
	// SleepNever is true when the create asked for `sleepAfter: "never"` (muster
	// #1026): FLEET_OPENCODE_IDLE_STOP does not park such a session, also after a
	// restart. Optional, so a record from before it existed reads as "no promise"
	// (the idle stop still applies) and a build that does not know the field
	// ignores it — which is exactly how an older build behaved before this.
	SleepNever bool `json:"sleepNever,omitempty"`
	// SleepAfter is the session's own sleep time (muster #1033), as the caller
	// spelled it ("0s", "5m", "never"); empty when nobody said and the machine's
	// idle stop applies. Optional, so a record from before it existed reads as
	// "no own time" and a build that does not know the field ignores it. SleepNever
	// is still written for "never" so an older build reads it too.
	SleepAfter string `json:"sleepAfter,omitempty"`
	// ContextRef is the PATH of the context file the create named (muster #371),
	// never its text: a restart reads the file again, so the record holds nothing
	// a brief might contain.
	ContextRef string `json:"contextRef,omitempty"`
	// CacheCopy says how a private package cache in Dir was made, so a relaunch
	// reuses it instead of copying again.
	CacheCopy string `json:"cacheCopy,omitempty"`
	// Pid, Port and Bin identify the last server process, so a restart can tell
	// a survivor of the previous service from a stranger before relaunching.
	Pid  int    `json:"pid,omitempty"`
	Port int    `json:"port,omitempty"`
	Bin  string `json:"bin,omitempty"`
	// Parked is present while the session's server is stopped for being idle (muster
	// #423): written by the park, cleared by the write that records the process
	// started in its place. It is what lets a service restart leave the session
	// stopped instead of starting a process that would be stopped again one bound
	// later. Optional, so a record from before it existed reads as "not parked" and
	// the record's version is unchanged; a build that does not know the field
	// ignores it and starts the session, as every build before #423 did.
	Parked *parkedRecord `json:"parked,omitempty"`
	// RelaunchFailedAtMs is when a start of the service listed the session `unknown`
	// because its relaunch failed for a reason that may pass (muster #446): the runtime
	// would not start, a sandbox that cannot be enforced now, a context file that is
	// gone. Zero when no start has. Written by resumeOne, cleared by the write that
	// records a process started in the session's place (relaunch) or by a start that
	// leaves the session parked, so a record that carries it says what the LAST start
	// did. It is the one fact about that start that outlives the service, which is what
	// lets `muster doctor` count the session from disk without guessing from a service
	// that is merely stopped (unknown.go). It holds no reason, only the time: the
	// reason is in the listing, and may name a path. Optional, so a record from before
	// it existed reads as "no failed start recorded" and the record's version is
	// unchanged; a build that does not know the field ignores it.
	RelaunchFailedAtMs int64 `json:"relaunchFailedAtMs,omitempty"`
	// Wedge is what this driver did when the session's server answered the session's
	// store with a 5xx and did not stop (muster #513; wedge.go): when it restarted it,
	// so the budget survives a service restart, and when it gave up. Optional, so a
	// record from before it existed reads as "never wedged" and the record's version
	// is unchanged; a build that does not know the field ignores it.
	Wedge *wedgeRecord `json:"wedge,omitempty"`
}

// parkedRecord is the part of a parkNote (park.go) that outlives the service: when
// the stop happened, how long the session had been quiet, the idle bound in force
// when it was decided, and how the session's newest turn had ended — read before
// the stop, while there was a process to ask, so a session left stopped reports it
// without one.
type parkedRecord struct {
	AtMs      int64 `json:"atMs"`
	IdleForMs int64 `json:"idleForMs"`
	// BoundMs is FLEET_OPENCODE_IDLE_STOP when the park was decided. A restart with
	// a lower bound, or none, does not trust the fact: it starts the session.
	BoundMs  int64          `json:"boundMs"`
	LastTurn *fleet.TurnEnd `json:"lastTurn,omitempty"`
	// Cause and Detail are set when the stop was for the runtime's memory and not for
	// being idle (muster #534): a restart then leaves the session stopped whatever the
	// idle bound is, because starting it at once is how it grew in the first place.
	// Optional: a build that does not know them reads an idle park.
	Cause  string `json:"cause,omitempty"`
	Detail string `json:"detail,omitempty"`
}

// recreateReason is what a session created with caller-supplied env is listed
// with after a restart. It names the variables and not their values, and it says
// what a caller can do: supply them again (revive.go, muster #427) or close it.
func (r *sessionRecord) recreateReason() string {
	if len(r.EnvNames) == 0 {
		return ""
	}
	return fmt.Sprintf("the session was created with caller-supplied environment (%s), which this driver never "+
		"keeps, so it cannot be relaunched with the environment it was created with; it needs re-creation "+
		"(or its caller can revive it by supplying that environment again)",
		strings.Join(r.EnvNames, ", "))
}

// sleepValue is the session's own sleep time as this record states it: sleepAfter,
// else "never" when an older record only set sleepNever, else empty (muster #1033).
func (r *sessionRecord) sleepValue() fleet.SleepAfter {
	if r.SleepAfter != "" {
		return fleet.SleepAfter(r.SleepAfter)
	}
	if r.SleepNever {
		return fleet.SleepNever
	}
	return ""
}

// recordStore is the directory of records.
type recordStore struct {
	dir string
	// beforeWrite, when set, is called on every record just before it is encoded:
	// the driver uses it to keep the session's sleep fields from being undone by a
	// writer that read an older record (muster #1033).
	beforeWrite func(*sessionRecord)
}

func (s *recordStore) path(id string) string { return filepath.Join(s.dir, id+".json") }

// historyDir is where the copies of session history taken at a park are kept
// (muster #1033): a sibling of the records folder, so record listing and the
// record's own cleanup never see them.
func (s *recordStore) historyDir() string {
	return filepath.Join(filepath.Dir(s.dir), "history")
}

// historyPath is the copy kept for id. safeID is checked by the caller.
func (s *recordStore) historyPath(id string) string {
	return filepath.Join(s.historyDir(), id+".history")
}

// safeID reports whether id can be a file name: the runtime's ids are
// alphanumeric, and anything else is refused rather than escaped.
func safeID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for _, c := range id {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '_', c == '-':
		default:
			return false
		}
	}
	return true
}

// write stores r atomically, readable by the service user alone.
func (s *recordStore) write(r *sessionRecord) error {
	if !safeID(r.ID) {
		return fmt.Errorf("opencode: the runtime returned a session id (%q) that cannot be stored", r.ID)
	}
	r.Version = recordVersion
	if s.beforeWrite != nil {
		s.beforeWrite(r)
	}
	raw, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	if err := privfs.MkdirAll(s.dir); err != nil {
		return fmt.Errorf("opencode: creating the record directory: %w", err)
	}
	if err := writeFileAtomic(s.dir, s.path(r.ID), raw); err != nil {
		return fmt.Errorf("opencode: writing the session record: %w", err)
	}
	return nil
}

// writeFileAtomic writes raw to path through a temporary file in dir, readable by
// the service user alone.
func writeFileAtomic(dir, path string, raw []byte) error {
	tmp, err := privfs.CreateTemp(dir, ".rec-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	_, werr := tmp.Write(raw)
	cerr := tmp.Close()
	if werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Chmod(name, 0o600)
	}
	if werr == nil {
		werr = os.Rename(name, path)
	}
	if werr != nil {
		_ = os.Remove(name)
	}
	return werr
}

// trailPath is where the list of the processes id's engine started is kept
// (muster #913; trail.go).
func (s *recordStore) trailPath(id string) string { return filepath.Join(s.dir, id+trailSuffix) }

// remove deletes the record of id, and the list kept beside it; a record already
// gone is not an error.
func (s *recordStore) remove(id string) error {
	if !safeID(id) {
		return nil
	}
	_ = os.Remove(s.trailPath(id))   // a list left behind has no reader: nothing names the session
	_ = os.Remove(s.historyPath(id)) // a copy of a closed session is never read again
	if err := os.Remove(s.path(id)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// pruneHistory deletes every file in the history folder that is not the copy of an
// existing record, and every stray temporary file (muster #1033). A copy with no
// record has no reader; one left by a crash or by a build that did not delete it
// on close would otherwise stay at rest forever.
func (s *recordStore) pruneHistory() {
	dir := s.historyDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".history") {
			_ = os.Remove(filepath.Join(dir, name)) // a temporary file or anything else
			continue
		}
		id := strings.TrimSuffix(name, ".history")
		if !safeID(id) || s.load(id) == nil {
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
}

// load reads the record of id, or nil when there is none that this build can
// understand. Closing a session that was not relaunched needs it (muster #398):
// the in-memory entry for such a session does not keep which process the
// previous service left behind, and the record still does.
func (s *recordStore) load(id string) *sessionRecord {
	if s == nil || !safeID(id) {
		return nil
	}
	raw, err := os.ReadFile(s.path(id))
	if err != nil {
		return nil
	}
	var r sessionRecord
	if json.Unmarshal(raw, &r) != nil || r.Version != recordVersion || r.ID != id {
		return nil
	}
	return &r
}

// loaded is one record as read back; err is set when the file could not be
// understood, so the session is still reported (as unknown) rather than lost.
type loaded struct {
	rec  *sessionRecord
	file string
	err  error
}

// loadAll reads every record, in a stable order.
func (s *recordStore) loadAll() []loaded {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil
	}
	var out []loaded
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".json") {
			continue
		}
		file := filepath.Join(s.dir, name)
		raw, err := os.ReadFile(file)
		if err != nil {
			out = append(out, loaded{file: file, err: err})
			continue
		}
		var r sessionRecord
		switch {
		case json.Unmarshal(raw, &r) != nil:
			out = append(out, loaded{file: file, err: errors.New("the record is not valid JSON")})
		case r.Version != recordVersion:
			out = append(out, loaded{file: file, err: fmt.Errorf("the record has version %d, which this build does not read", r.Version)})
		case !safeID(r.ID) || r.ID+".json" != name:
			out = append(out, loaded{file: file, err: errors.New("the record's id does not match its file")})
		default:
			out = append(out, loaded{rec: &r, file: file})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].file < out[j].file })
	return out
}

// envNames returns the sorted names of env, never its values.
func envNames(env map[string]string) []string {
	if len(env) == 0 {
		return nil
	}
	out := make([]string, 0, len(env))
	for k := range env {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
