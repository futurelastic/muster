package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/state"
)

// Closed-session records — muster #179. See fleet.ClosedSession for what
// a record promises; this file is how the service keeps them.
//
// # Two maps, one document
//
// A tombstone has to carry what the session looked like, and by the time a
// session is gone nothing can be asked about it any more. So the service keeps
// a small "seen" record per live local session (runtime, id, name, cwd,
// startedAt, conversation, last sighting), refreshed from every create and
// every listing it answers, and turns that record into a tombstone when the
// session ends. Both halves live in one state document, so a restart keeps
// both: a session that ended while the service was down is found missing by
// the first complete read after start-up, and still has its metadata.
//
// # Where an end is learned
//
//   - A close through this service that the driver accepted: exact.
//   - A complete, unfiltered listing of a runtime that no longer contains a
//     seen session: an upper bound (fleet.ClosedByAbsent). A filtered or
//     partial listing proves nothing about absence (§5.7) and never ends
//     anything — the same rule the label store's retain follows.
//   - A driver that can capture a session's own exit before removing it
//     (muster #235, driver.ExitReporter) reports it alongside its
//     listing: exact, like a close, because the driver observed the pane
//     itself rather than merely noticing it missing later.
//   - A local session.closed event does NOT write a tombstone by itself: a
//     rename also retires the old id on the stream. It asks for a local
//     re-listing instead (requestSweep), which settles the question with the
//     rename-carry rule below and gives a timely closedAt whenever a stream
//     is live.
//
// # Renames and recycled ids
//
// A session missing under its old id and present under a new one is the same
// run, not an end: carried when exactly one newly-listed session of the same
// runtime has the missing record's startedAt. A seen id that now names a
// session with a DIFFERENT startedAt is §5.4's recycled id: the old occupant
// ended, and gets its tombstone.
//
// # Retention
//
// Tombstones older than the retention period are pruned on every write AND
// filtered on every read, so an idle service does not keep answering with
// records past their window. A seen record not sighted within the retention
// period is dropped too — it can only belong to a runtime no longer listed.
//
// A ClosedByExit tombstone (#235) also names a file under this store's own
// exit-screens/ directory. muster #236: that file follows the SAME
// retention as the record naming it — one rule, not two — so pruning a
// tombstone here removes its file too, and a start-up sweep removes any file
// left behind with no record at all (one saved by saveExitScreen just before
// a crash prevented the tombstone from ever being written, or one whose
// record was pruned by an older build that predates this file-aware prune).
// A "keep the newest N files" cap was considered and rejected: it is a
// second rule that could drift from the store's own retention instead of
// reusing it.

// historyStateName is this store's document in the state directory.
const historyStateName = "session-history"

// DefaultClosedRetention is how long a closed-session record is kept when the
// operator configures nothing.
const DefaultClosedRetention = 14 * 24 * time.Hour

// seenFlushInterval bounds how stale a persisted lastSeenAt may get. Writing
// on every listing would make every read a write; writing only on change
// would let a restart report a lastSeenAt from hours ago. Neither extreme is
// wrong, only wasteful or loose — this is the middle.
const seenFlushInterval = 5 * time.Minute

type seenRecord struct {
	Runtime       fleet.RuntimeId `json:"runtime,omitempty"`
	ID            string          `json:"id"`
	Name          string          `json:"name,omitempty"`
	PreviousNames []string        `json:"previousNames,omitempty"`
	// NameHeld marks a Name this service keeps itself (muster #872): a rename
	// set it on a session whose id is fixed. No sighting replaces it, since the
	// runtime may list its own older title or none.
	NameHeld bool `json:"nameHeld,omitempty"`
	// NameAt is when a rename through this service last moved a handle that
	// listings read (muster #873). Not saved: it only orders one process's
	// listings against its renames.
	NameAt time.Time          `json:"-"`
	Cwd    fleet.AbsolutePath `json:"cwd,omitempty"`
	Agent  fleet.AgentId      `json:"agent,omitempty"`
	// Account is the account a listing or the create named for this run (muster
	// #795).
	Account      string                 `json:"account,omitempty"`
	Labels       map[string]string      `json:"labels,omitempty"`
	StartedAt    *fleet.Timestamp       `json:"startedAt,omitempty"`
	Conversation *fleet.ConversationRef `json:"conversation,omitempty"`
	LastSeen     time.Time              `json:"lastSeen"`

	// ObsMode is the permission mode this session last reported
	// (state.permissionMode), kept only when the driver actually read one.
	// muster #256: the half of a launch record that a listing teaches.
	ObsMode string `json:"obsMode,omitempty"`
	// Launch is what this service launched the session with, when it
	// launched it. Absent for a session started some other way.
	Launch *launchFacts `json:"launch,omitempty"`

	// SetModel and SetEffort are the last CONFIRMED switch (muster #611). The
	// create's own are in Launch.Recipe; a switch wins over them.
	SetModel  string `json:"setModel,omitempty"`
	SetEffort string `json:"setEffort,omitempty"`
	// PendingModel and PendingEffort are a switch typed into this run that the
	// runtime had not answered when the call returned (muster #775); SetModelAt
	// and SetEffortAt are when the command behind SetModel and SetEffort was
	// typed, so an answer read late never replaces a later-typed one.
	PendingModel  *fleet.TypedSwitch `json:"pendingModel,omitempty"`
	PendingEffort *fleet.TypedSwitch `json:"pendingEffort,omitempty"`
	SetModelAt    time.Time          `json:"setModelAt,omitzero"`
	SetEffortAt   time.Time          `json:"setEffortAt,omitzero"`
	// ObservedModel is the last model the runtime was seen to name for this
	// run, so a listing that read none still answers.
	ObservedModel string `json:"observedModel,omitempty"`

	// FirstSeen is when this service first wrote the record; CreatedAt, for a
	// session it created, the time read just before the driver was asked. Both
	// tell one run of an id from another (sameRun).
	FirstSeen time.Time `json:"firstSeen,omitzero"`
	CreatedAt time.Time `json:"createdAt,omitzero"`

	// OpenedBy and Parent are written once, by the create that made the session
	// (muster #612).
	OpenedBy *fleet.Opener        `json:"openedBy,omitempty"`
	Parent   *fleet.ParentSession `json:"parent,omitempty"`

	// State is the last status read of this run (muster #993), saved in the
	// states document (statekeeper.go) and not in the history document.
	State *fleet.LastState `json:"-"`
	// restored marks a record loaded at start that this process has not seen
	// alive: its end, if one is found, was learned from the start-up read.
	restored bool
}

// launchFacts is what a create through this service gave a session at launch
// (muster #256) — the half of a launch record that only the create knows.
type launchFacts struct {
	// Mode is the permission mode the create asked for: "bypass" or "".
	Mode string `json:"mode,omitempty"`
	// Settings is the compact launch-time settings object the create carried.
	Settings json.RawMessage `json:"settings,omitempty"`
	// SendAuth records that whoever made this launch held the `send` grant,
	// which is what a bypass mode or a settings object needs on top of
	// `create`. A later resume by a principal without it may carry them
	// forward only because this is true.
	SendAuth bool `json:"sendAuth,omitempty"`
	// IsolateConfiguration records that the create asked for a session whose
	// configuration is only what it named (muster #392), so a resume that names
	// no posture configuration launches the same way.
	IsolateConfiguration bool `json:"isolateConfiguration,omitempty"`
	// Conversation is the conversation the create named (resume or
	// conversationId), known before the session's own record shows up.
	Conversation string `json:"conversation,omitempty"`
	// Account is the account the session was bound to (muster #795), as the
	// driver answered it, for a resume and a relaunch to start on the same one.
	Account string `json:"account,omitempty"`
	// Recipe is how the create launched the session (muster #713): the caller's
	// environment by name, the model and effort, the sandbox the create asked
	// for, and the rest of what a relaunch needs to start it the same way. A
	// create through this service always sets it; a session started some other
	// way has no launchFacts at all and so no recipe.
	Recipe *launchRecipe `json:"recipe,omitempty"`
	// FromRepeat marks a launch stored from a REPEAT of a create whose first
	// call was not recorded. It relaunches like any other, but a repeat says
	// which session its key has, not who made it or with what, so none of it is
	// reported on the session (muster #611).
	FromRepeat bool `json:"fromRepeat,omitempty"`
}

// launchRecord is what a conversation's last session launched with and last
// reported (muster #256), keyed by runtime and conversation id. It outlives
// the session and its tombstone's seen record: a restart-resume asks for it
// after the old process is gone, which is the whole point.
type launchRecord struct {
	Runtime      fleet.RuntimeId `json:"runtime,omitempty"`
	Conversation string          `json:"conversation"`
	// Mode is the permission mode the conversation's last session reported,
	// or — when no listing has yet read one — the mode it was launched with.
	Mode     string          `json:"mode,omitempty"`
	Settings json.RawMessage `json:"settings,omitempty"`
	SendAuth bool            `json:"sendAuth,omitempty"`
	// IsolateConfiguration is launchFacts.IsolateConfiguration, kept for the
	// next resume (muster #392).
	IsolateConfiguration bool `json:"isolateConfiguration,omitempty"`
	// Account is the account the conversation's last session ran on (muster
	// #795), empty when it was bound to none.
	Account string    `json:"account,omitempty"`
	At      time.Time `json:"at"`
}

type historyDoc struct {
	Seen     []seenRecord          `json:"seen"`
	Closed   []fleet.ClosedSession `json:"closed"`
	Launches []launchRecord        `json:"launches,omitempty"`
	// Ended holds the records of runs that ended within endedRetention
	// (recordrun.go). A document without it reads as none.
	Ended []endedRecord `json:"ended,omitempty"`
}

type historyStore struct {
	mu       sync.Mutex
	self     fleet.MachineId
	seen     map[labelKey]*seenRecord
	launches map[labelKey]*launchRecord
	closed   []fleet.ClosedSession
	// ended holds the records of recently ended runs, newest last (recordrun.go).
	ended map[labelKey][]*endedRecord
	// closeKeys is the set of (runtime, id, startedAt) that hold a tombstone in
	// closed, so closedByRunLocked can answer "there is none" — its answer for
	// nearly every newly listed session — without
	// walking the whole retained history (#415). Built on demand and dropped
	// (nil) by every change to closed (closedChangedLocked); a stale entry
	// could only cost a scan, but a MISSING one would leave a premature
	// tombstone standing, so the rule is rebuild, never patch.
	closeKeys map[tombKey]struct{}
	// pending holds the final usage a driver kept for a session it removed, until
	// the tombstone for that session is written and takes it (muster #485). In
	// memory only: it spans one request (a close) or one listing (an absence or
	// an exit), and the tombstone that takes it is what persists.
	pending map[labelKey]pendingFinal
	// reserved holds the names creates and moving renames have claimed, and
	// claimCalls numbers those calls (muster #926). In memory only.
	reserved   map[string]nameReservation
	claimCalls uint64
	// scanned counts the tombstones withdrawLocked has examined. It exists so a
	// test can measure what the index removes; nothing reads it in production.
	scanned   int64
	retention time.Duration
	st        *state.Store
	// savedAt is when a save was last tried, whether or not it succeeded; saved
	// says which it was.
	savedAt time.Time
	saved   saveStanding
	now     func() time.Time

	// statesDirty says a state was read since the states document was last
	// written; statesSaved is that document's standing (muster #993).
	statesDirty bool
	statesSaved saveStanding
	// listed is when each runtime was last listed completely.
	listed map[fleet.RuntimeId]time.Time
	// closing holds the closes asked of a driver and not yet recorded.
	closing map[labelKey][]*closeIntent
	// foundEnds are records written for sessions found gone from before this
	// process started, waiting to be put on the feed.
	foundEnds []fleet.ClosedSession
	// frozen is set when the service is told to stop.
	frozen bool
}

// pendingFinal is one driver-kept figure waiting for its tombstone, and when it
// was stashed.
type pendingFinal struct {
	usage fleet.ClosedUsage
	at    time.Time
}

// pendingFinalTTL is how long a figure waits for a tombstone that never comes
// (a close the service did not record, a rename that carried the session on) before
// it is dropped. Far longer than the one listing a real figure waits for; short
// enough that nothing accumulates.
const pendingFinalTTL = time.Hour

// tombKey identifies the one run a tombstone describes: the same runtime, id
// and start instant closedByRunLocked matches on. The instant is
// compared as nanoseconds because time.Equal is by instant, not by
// representation.
type tombKey struct {
	runtime   fleet.RuntimeId
	id        string
	startedAt int64
}

// closedChangedLocked drops the withdraw index. Called wherever closed gains,
// loses or is replaced.
func (h *historyStore) closedChangedLocked() { h.closeKeys = nil }

func newHistoryStore(self fleet.MachineId) *historyStore {
	return &historyStore{
		self:      self,
		seen:      map[labelKey]*seenRecord{},
		launches:  map[labelKey]*launchRecord{},
		ended:     map[labelKey][]*endedRecord{},
		reserved:  map[string]nameReservation{},
		listed:    map[fleet.RuntimeId]time.Time{},
		closing:   map[labelKey][]*closeIntent{},
		retention: DefaultClosedRetention,
		now:       time.Now,
	}
}

// load adopts a persisted document. A document that will not parse is an
// error the operator sees — state.Store's own rule.
func (h *historyStore) load(st *state.Store) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.st = st
	var doc historyDoc
	found, err := st.Load(historyStateName, &doc)
	if err != nil || !found {
		// muster #236: even a first run (found == false) or a store
		// with nothing to load may have exit-screens/ files left over from
		// a previous process — e.g. a crash between saveExitScreen and the
		// tombstone write. h.closed is empty either way, so this call
		// removes every file the directory holds; that is correct, not
		// aggressive, because there is by construction no live record for
		// any of them yet.
		h.sweepOrphanExitScreensLocked()
		return err
	}
	for i := range doc.Seen {
		r := doc.Seen[i]
		if r.ID == "" {
			continue
		}
		r.restored = true
		h.seen[labelKey{r.Runtime, r.ID}] = &r
	}
	h.loadStatesLocked()
	h.closed = doc.Closed
	h.closedChangedLocked()
	for i := range doc.Ended {
		e := doc.Ended[i]
		if e.ID == "" {
			continue
		}
		k := labelKey{e.Runtime, e.ID}
		h.ended[k] = append(h.ended[k], &e)
	}
	for i := range doc.Launches {
		l := doc.Launches[i]
		if l.Conversation == "" {
			continue
		}
		// The state store writes indented JSON; settings are compared and put on
		// argv compact, so they are read back compact.
		var buf bytes.Buffer
		if json.Compact(&buf, l.Settings) == nil {
			l.Settings = buf.Bytes()
		}
		h.launches[labelKey{l.Runtime, l.Conversation}] = &l
	}
	h.savedAt = h.now()
	h.sweepOrphanExitScreensLocked()
	return nil
}

// exitScreensDirLocked names the directory the tmux driver's saveExitScreen
// writes to (muster #235) — the same state.Store, so the same Dir(), as
// the one this history store persists into (cmd/muster wires both from
// one *state.Store). Empty when there is no store at all (a throwaway
// instance, a test): every caller here already treats that as "nothing to
// do", the same convention state.Store.Dir() itself uses.
func (h *historyStore) exitScreensDirLocked() string {
	dir := h.st.Dir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "exit-screens")
}

// removeExitScreenLocked deletes the file a pruned ClosedByExit tombstone
// named, if any (muster #236). Best-effort: a closed-session record is
// already gone from h.closed by the time this runs, and a leftover file a
// failed remove could not clear is exactly what the start-up sweep in load()
// exists to catch on the next restart.
func (h *historyStore) removeExitScreenLocked(c fleet.ClosedSession) {
	if c.Exit == nil || c.Exit.ScreenPath == "" {
		return
	}
	_ = os.Remove(c.Exit.ScreenPath)
}

// sweepOrphanExitScreensLocked removes every file under exit-screens/ that no
// live closed-session record names (muster #236). Run once at load —
// not on every prune, where removeExitScreenLocked already deletes a file the
// instant its own record ages out; this is only for a file whose record never
// made it into h.closed at all, or already left it by some path other than
// pruneLocked. A directory that does not exist yet, or cannot be read, is
// silently left alone — sweeping is a cleanliness pass, never load-bearing
// for correctness.
func (h *historyStore) sweepOrphanExitScreensLocked() {
	dir := h.exitScreensDirLocked()
	if dir == "" {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	live := make(map[string]bool, len(h.closed))
	for _, c := range h.closed {
		if c.Exit != nil && c.Exit.ScreenPath != "" {
			live[filepath.Base(c.Exit.ScreenPath)] = true
		}
	}
	for _, e := range entries {
		if e.IsDir() || live[e.Name()] {
			continue
		}
		_ = os.Remove(filepath.Join(dir, e.Name()))
	}
}

// setRetention changes how long tombstones are kept. Non-positive restores
// the default.
func (h *historyStore) setRetention(d time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if d <= 0 {
		d = DefaultClosedRetention
	}
	h.retention = d
}

func (h *historyStore) pruneLocked(now time.Time) bool {
	cut := now.Add(-h.retention)
	changed := false
	kept := h.closed[:0]
	for _, c := range h.closed {
		if c.ClosedAt.Before(cut) {
			changed = true
			// muster #236: this record is the only thing naming this
			// file (ScreenPath is never reused across records); once it
			// ages out here, nothing else will ever remove the file.
			h.removeExitScreenLocked(c)
			continue
		}
		kept = append(kept, c)
	}
	h.closed = kept
	if changed {
		h.closedChangedLocked()
	}
	for k, r := range h.seen {
		if r.LastSeen.Before(cut) {
			delete(h.seen, k)
			changed = true
		}
	}
	for k, l := range h.launches {
		if l.At.Before(cut) {
			delete(h.launches, k)
			changed = true
		}
	}
	h.pruneEndedLocked(now)
	return changed
}

// saveLocked prunes and writes the whole document. A failed write is not
// fatal to the request that caused it — the record is in force for this
// process, and the next successful write carries it. Until then saved says the
// document is behind (#776).
func (h *historyStore) saveLocked(now time.Time) {
	h.pruneLocked(now)
	h.savedAt = now
	if h.st == nil {
		return
	}
	doc := historyDoc{Seen: make([]seenRecord, 0, len(h.seen)), Closed: h.closed}
	for _, l := range h.launches {
		doc.Launches = append(doc.Launches, *l)
	}
	for _, list := range h.ended {
		for _, e := range list {
			doc.Ended = append(doc.Ended, *e)
		}
	}
	sort.SliceStable(doc.Ended, func(i, j int) bool {
		a, b := doc.Ended[i], doc.Ended[j]
		if a.Runtime != b.Runtime {
			return a.Runtime < b.Runtime
		}
		if a.ID != b.ID {
			return a.ID < b.ID
		}
		return a.EndedAt.Before(b.EndedAt)
	})
	sort.Slice(doc.Launches, func(i, j int) bool {
		if doc.Launches[i].Runtime != doc.Launches[j].Runtime {
			return doc.Launches[i].Runtime < doc.Launches[j].Runtime
		}
		return doc.Launches[i].Conversation < doc.Launches[j].Conversation
	})
	if doc.Closed == nil {
		doc.Closed = []fleet.ClosedSession{}
	}
	for _, r := range h.seen {
		doc.Seen = append(doc.Seen, *r)
	}
	sort.Slice(doc.Seen, func(i, j int) bool {
		if doc.Seen[i].Runtime != doc.Seen[j].Runtime {
			return doc.Seen[i].Runtime < doc.Seen[j].Runtime
		}
		return doc.Seen[i].ID < doc.Seen[j].ID
	})
	h.saved.note(historyStateName, now, h.st.Save(historyStateName, doc))
}

func knownConversation(c *fleet.ConversationRef) *fleet.ConversationRef {
	if c == nil || !c.Known {
		return nil
	}
	cp := *c
	return &cp
}

// sightLocked records one live sighting. It reports whether anything a
// tombstone would carry changed — the only reason a sighting alone is worth
// a write.
func (h *historyStore) sightLocked(rt fleet.RuntimeId, s fleet.Session, at time.Time) bool {
	k := labelKey{rt, s.ID}
	conv := knownConversation(s.Conversation)
	mode := observedMode(s)
	r, had := h.seen[k]
	if !had {
		r = &seenRecord{Runtime: rt, ID: s.ID, Name: s.Name, Cwd: s.Cwd, Agent: s.Agent, Account: s.Account,
			Labels: fleet.CopyLabels(s.Labels), StartedAt: s.StartedAt, Conversation: conv, LastSeen: at, ObsMode: mode,
			ObservedModel: s.ModelObserved, FirstSeen: at}
		h.seen[k] = r
		h.syncLaunchLocked(r, at)
		return true
	}
	r.restored = false
	changed := false
	replaced := false
	// §5.4: a sighting of another run under the same id. Nothing this record
	// holds about the OLD run — how it was launched (#713), what it was switched
	// to or seen to run (#611) — is this run's, and a relaunch that read it would
	// start the session the way another one was started. observe ends the old
	// record and starts a new one before it gets here; relabel comes here
	// directly (muster #714).
	if !sameRun(r, s.StartedAt, time.Time{}) {
		r.startRun(at)
		changed, replaced = true, true
	}
	if mode != "" && mode != r.ObsMode {
		r.ObsMode, changed = mode, true
	}
	if s.ModelObserved != "" && s.ModelObserved != r.ObservedModel {
		r.ObservedModel, changed = s.ModelObserved, true
	}
	if !r.NameHeld && s.Name != "" && s.Name != r.Name {
		// muster #871: a name that changes under a fixed id is the same run
		// renamed, so the old name joins the history. A new run has already
		// cleared the list in startRun above; its name is just set. So is the
		// first name of a record that has none (muster #928): a create, or a
		// write about a session not yet listed, makes the record before any
		// name is read, and the id it is still addressed by is no earlier name.
		if replaced || r.Name == "" {
			r.Name = s.Name
		} else {
			r.moveName(s.ID, s.Name)
		}
		changed = true
	}
	if s.Cwd != "" && s.Cwd != r.Cwd {
		r.Cwd, changed = s.Cwd, true
	}
	if s.Agent != "" && s.Agent != r.Agent {
		r.Agent, changed = s.Agent, true
	}
	if s.Account != "" && s.Account != r.Account {
		r.Account, changed = s.Account, true
	}
	// muster #613: a sighting carries the labels as of that listing. A nil
	// means the caller read none this time (a driver-only test, a path that
	// never learned them) and must not erase what an earlier sighting kept;
	// only an explicit, non-nil set replaces them.
	if s.Labels != nil && !labelsEqual(s.Labels, r.Labels) {
		r.Labels, changed = fleet.CopyLabels(s.Labels), true
	}
	if s.StartedAt != nil && (r.StartedAt == nil || !r.StartedAt.Equal(*s.StartedAt)) {
		r.StartedAt, changed = s.StartedAt, true
	}
	if conv != nil && (r.Conversation == nil || r.Conversation.ID != conv.ID) {
		r.Conversation, changed = conv, true
	}
	if at.After(r.LastSeen) {
		r.LastSeen = at
	}
	if h.syncLaunchLocked(r, at) {
		changed = true
	}
	return changed
}

// startRun clears everything a record holds about one run, so another can use
// it. Name, directory, agent, labels and conversation are replaced by the next
// sighting instead. The name history belongs to the run, so it goes too.
func (r *seenRecord) startRun(at time.Time) {
	r.Launch, r.ObsMode, r.Account = nil, "", ""
	r.SetModel, r.SetEffort, r.ObservedModel = "", "", ""
	r.PendingModel, r.PendingEffort = nil, nil
	r.SetModelAt, r.SetEffortAt = time.Time{}, time.Time{}
	r.OpenedBy, r.Parent = nil, nil
	r.PreviousNames = nil
	r.State = nil
	if r.NameHeld {
		r.Name, r.NameHeld = "", false
	}
	r.StartedAt, r.CreatedAt, r.FirstSeen = nil, time.Time{}, at
}

// maxPreviousNames caps how many earlier names one run keeps (muster #871). A
// script that renames in a loop would otherwise grow a document rewritten on
// every change; past this many, the oldest are dropped.
const maxPreviousNames = 100

// moveName records that a run previously held r.Name (or r.ID when it never had
// a name) and now holds id and name. The earlier name goes to the front,
// duplicates and the new current name are dropped — a→b→a leaves [b] — and the
// list is capped at maxPreviousNames (muster #871).
func (r *seenRecord) moveName(id, name string) {
	old := r.Name
	if old == "" {
		old = r.ID
	}
	r.ID, r.Name = id, name
	r.pushPrevious(old)
}

// pushPrevious adds name to the front of a run's earlier names, skipping an
// empty name, the name the run currently holds, and any entry already there.
func (r *seenRecord) pushPrevious(name string) {
	if name == "" {
		return
	}
	next := make([]string, 0, len(r.PreviousNames)+1)
	if name != r.Name {
		next = append(next, name)
	}
	for _, p := range r.PreviousNames {
		if p == name || p == r.Name {
			continue
		}
		if len(next) >= maxPreviousNames {
			break
		}
		next = append(next, p)
	}
	r.PreviousNames = next
}

// observedMode is the permission mode a listing read for s, or "" when the
// driver read none (absent) or could not name it (unknown). Only a mode the
// driver actually read may overwrite what the launch asked for — silence is
// not a report (§5.7).
func observedMode(s fleet.Session) string {
	m := s.State.PermissionMode
	if m == "" || m == fleet.PermissionModeUnknown {
		return ""
	}
	return string(m)
}

// labelsEqual reports whether two label sets hold exactly the same pairs. Used
// so a sighting that reports unchanged labels is not mistaken for a reason to
// write a tombstone's future metadata again.
func labelsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// syncLaunchLocked folds a seen record into the launch record of the
// conversation it belongs to (muster #256), and reports whether that record
// changed. A session whose conversation is not yet known — neither resolved
// nor named by its create — contributes nothing; the next sighting tries again.
//
// The mode is the last one the session reported, falling back to the one it
// was launched with while no listing has read one, and finally to what the
// conversation's previous record said. Settings, the send flag and the
// configuration choice are facts only a create knows, so a session this service
// did not launch (Launch nil) leaves the conversation's earlier ones standing
// instead of erasing them. The launch recipe (#713) is not one of them: it lives
// on the session's seen record, beside the run it describes, so a session
// started outside the service never inherits the conversation's earlier one.
func (h *historyStore) syncLaunchLocked(r *seenRecord, at time.Time) bool {
	conv := ""
	switch {
	case r.Conversation != nil && r.Conversation.ID != "":
		conv = r.Conversation.ID
	case r.Launch != nil:
		conv = r.Launch.Conversation
	}
	if conv == "" {
		return false
	}
	k := labelKey{r.Runtime, conv}
	prev := h.launches[k]
	next := launchRecord{Runtime: r.Runtime, Conversation: conv, At: at}
	if prev != nil {
		next.Mode, next.Settings, next.SendAuth = prev.Mode, prev.Settings, prev.SendAuth
		next.IsolateConfiguration = prev.IsolateConfiguration
		next.Account = prev.Account
	}
	if r.Launch != nil {
		next.Account = r.Launch.Account
		next.Mode, next.Settings, next.SendAuth = r.Launch.Mode, r.Launch.Settings, r.Launch.SendAuth
		next.IsolateConfiguration = r.Launch.IsolateConfiguration
	}
	if r.ObsMode != "" {
		next.Mode = r.ObsMode
	}
	if r.Account != "" {
		next.Account = r.Account
	}
	if prev != nil && prev.Mode == next.Mode && prev.SendAuth == next.SendAuth &&
		prev.IsolateConfiguration == next.IsolateConfiguration && prev.Account == next.Account &&
		string(prev.Settings) == string(next.Settings) {
		// Nothing a resume would read has changed, so this is not a reason to
		// write — but the conversation is still being seen, and its record must
		// not age out of retention underneath a live session.
		if at.After(prev.At) {
			prev.At = at
		}
		return false
	}
	h.launches[k] = &next
	return true
}

// launchFor returns the launch record of a conversation, if one is held and
// still inside the retention period.
func (h *historyStore) launchFor(rt fleet.RuntimeId, conversation string) (launchRecord, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	l, ok := h.launches[labelKey{rt, conversation}]
	if !ok || l.At.Before(h.now().Add(-h.retention)) {
		return launchRecord{}, false
	}
	return *l, true
}

// seenRecipe returns a copy of the seen record for a session, if the store holds
// one. It is how recipeFor (#713) reads a session's run and recipe by its own id,
// rather than through the conversation record a session started outside the
// service could share. The copy is taken under the lock so a caller outside it
// never races a sighting folding in.
func (h *historyStore) seenRecipe(rt fleet.RuntimeId, id string) (seenRecord, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	r, ok := h.seen[labelKey{rt, id}]
	if !ok {
		return seenRecord{}, false
	}
	return *r, true
}

// stashFinal keeps the final usage a local driver reported for sessions it
// removed, for the tombstone that is about to be written for each (muster #485).
// It is called before the listing or the close is folded in, so the figure is
// there when the end is recorded, whichever of the three ways the end is learned.
func (h *historyStore) stashFinal(rt fleet.RuntimeId, finals []driver.CapturedUsage) {
	if len(finals) == 0 {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.now()
	if h.pending == nil {
		h.pending = map[labelKey]pendingFinal{}
	}
	for k, p := range h.pending {
		if now.Sub(p.at) > pendingFinalTTL {
			delete(h.pending, k)
		}
	}
	for _, f := range finals {
		if f.ID == "" {
			continue
		}
		h.pending[labelKey{rt, f.ID}] = pendingFinal{usage: f.Usage, at: now}
	}
}

// takeFinalLocked returns the figure stashed for a session being tombstoned, and
// forgets it. nil when its driver kept none — the record then carries no usage,
// which says "not known".
func (h *historyStore) takeFinalLocked(rt fleet.RuntimeId, id string) *fleet.ClosedUsage {
	k := labelKey{rt, id}
	p, ok := h.pending[k]
	if !ok {
		return nil
	}
	delete(h.pending, k)
	u := p.usage
	return &u
}

func (h *historyStore) tombstoneLocked(r *seenRecord, at time.Time, by fleet.ClosureKind, evidence string) {
	h.appendClosedLocked(r, at, by, evidence, nil, at)
}

// appendClosedLocked writes the closed record of r's run and keeps r for a
// while (recordrun.go). now is when the end is recorded, which for a captured
// exit is later than closedAt.
func (h *historyStore) appendClosedLocked(r *seenRecord, closedAt time.Time, by fleet.ClosureKind, evidence string, exit *fleet.SessionExit, now time.Time) {
	name := r.Name
	if name == "" {
		name = r.ID
	}
	found := r.restored
	c := fleet.ClosedSession{
		LastState:     copyOf(r.State),
		FoundAtStart:  &found,
		SessionRef:    fleet.SessionRef{Machine: h.self, ID: r.ID, Name: name},
		Runtime:       r.Runtime,
		Cwd:           r.Cwd,
		Agent:         r.Agent,
		Account:       r.Account,
		Model:         r.model(),
		Effort:        r.effort(),
		ModelObserved: r.ObservedModel,
		OpenedBy:      r.OpenedBy,
		Parent:        r.Parent,
		Labels:        fleet.CopyLabels(r.Labels),
		StartedAt:     r.StartedAt,
		Conversation:  r.Conversation,
		LastSeenAt:    r.LastSeen,
		ClosedAt:      closedAt,
		ClosedBy:      by,
		Evidence:      evidence,
		Exit:          exit,
		Usage:         h.takeFinalLocked(r.Runtime, r.ID),
	}
	h.closed = append(h.closed, c)
	h.closedChangedLocked()
	h.keepLocked(r, c, now)
	if found {
		h.foundEnds = append(h.foundEnds, c)
	}
}

// tombstoneExitLocked writes the tombstone for a session an ExitReporter
// driver captured and already removed (muster #235). ClosedAt is the
// driver's own capture moment (e.Exit.At), not `now`: the capture happened
// synchronously inside the List call this observe is folding in, and using
// that moment keeps ClosedByExit exact the same way ClosedByClose's is,
// rather than backdating it to whenever this fold-in happened to run.
func (h *historyStore) tombstoneExitLocked(r *seenRecord, e driver.CapturedExit, now time.Time) {
	exit := e.Exit
	h.appendClosedLocked(r, exit.At, fleet.ClosedByExit, exitEvidence(exit), &exit, now)
}

func exitEvidence(exit fleet.SessionExit) string {
	return fmt.Sprintf("captured its own exit status (%d) before removing the session", exit.Status)
}

// exitsLocked records every captured exit against the run it ended: the live
// record of that run; else the closed record that run already has for being
// found absent; else a thin record. It reports whether anything changed.
func (h *historyStore) exitsLocked(rt fleet.RuntimeId, exits []driver.CapturedExit, now time.Time) bool {
	for _, e := range exits {
		k := labelKey{rt, e.ID}
		if r, ok := h.seen[k]; ok && sameRun(r, e.StartedAt, e.Exit.At) {
			delete(h.seen, k)
			h.tombstoneExitLocked(r, e, now)
			continue
		}
		if end := h.keptLocked(k, e.StartedAt, e.Exit.At, now); end != nil && end.By == fleet.ClosedByAbsent {
			exit := e.Exit
			if h.completeLocked(end, exit.At, fleet.ClosedByExit, exitEvidence(exit), &exit, now) {
				continue
			}
		}
		// Never sighted by this service — its own process exited before any
		// listing reached it. The end is still a fact worth keeping with the
		// exit the driver captured; only the rest of the metadata is thin, and
		// it says so by being absent, same as closedByRequest's fallback.
		h.tombstoneExitLocked(&seenRecord{Runtime: rt, ID: e.ID, StartedAt: e.StartedAt}, e, now)
	}
	return len(exits) > 0
}

// captured records exits drained outside a listing: a create drains them once
// its own record exists, so an exit during the create finds it.
func (h *historyStore) captured(rt fleet.RuntimeId, exits []driver.CapturedExit) {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.now()
	if h.exitsLocked(rt, exits, now) {
		h.saveLocked(now)
	}
}

// createdFacts is what a create knows about the session it just answered for.
type createdFacts struct {
	// launch is what this create gave the session (muster #256), recorded so a
	// later resume of the conversation can carry it. Nil for a caller with
	// nothing to record.
	launch *launchFacts
	// at is the time read just before the driver was asked to create.
	at time.Time
	// replayed: the driver answered a repeat of an idempotency key with the
	// session the key already has.
	replayed bool
	// openedBy and parent are who asked for the session (muster #612). A repeat
	// says which session its key has, not who made it, so it sets neither.
	openedBy *fleet.Opener
	parent   *fleet.ParentSession
}

// created records a session this service just started, so a close that
// arrives before any listing still has something to describe.
//
// A create that is not a repeat starts a clean record: one found under the id
// that belongs to an earlier run is closed as absent first, with its own values,
// while one a listing wrote during this create is this session's and is kept. A
// repeat changes nothing that is already stored; where nothing is, it stores its
// launch marked as a repeat's (launchFacts.FromRepeat). A repeat that adopted
// its session (muster #757) first closes an earlier run's record the same way.
func (h *historyStore) created(rt fleet.RuntimeId, s fleet.Session, c createdFacts) {
	if s.ID == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.now()
	k := labelKey{rt, s.ID}
	if c.replayed {
		// muster #757: an adopted session was never recorded by the create that
		// started it, so a record under its id may be an earlier session's. It
		// is closed before the sighting, so that nothing of it is read as this
		// session's: not its model, its opener, its parent or its labels.
		if a := s.Adopted; a != nil {
			if r, ok := h.seen[k]; ok && (earlierRun(r, a.FirstAsked) || !sameRun(r, s.StartedAt, time.Time{})) {
				delete(h.seen, k)
				h.tombstoneLocked(r, now, fleet.ClosedByAbsent, "a new session was created under this id")
			}
		}
		h.sightLocked(rt, s, now)
		if r := h.seen[k]; r.Launch == nil && c.launch != nil {
			launch := *c.launch
			launch.FromRepeat = true
			r.Launch = &launch
			h.syncLaunchLocked(r, now)
		}
		h.saveLocked(now)
		return
	}
	if r, ok := h.seen[k]; ok && earlierRun(r, c.at) {
		delete(h.seen, k)
		h.tombstoneLocked(r, now, fleet.ClosedByAbsent, "a new session was created under this id")
	}
	r, ok := h.seen[k]
	if !ok {
		r = &seenRecord{Runtime: rt, ID: s.ID, FirstSeen: now, LastSeen: now}
		h.seen[k] = r
	}
	r.CreatedAt = c.at
	r.OpenedBy, r.Parent = c.openedBy, c.parent
	// This answer IS this run's: a start it carries needs no test against it.
	if s.StartedAt != nil {
		r.StartedAt = s.StartedAt
	}
	h.sightLocked(rt, s, now)
	h.noteStateLocked(h.seen[k], s.State.Status, now)
	if c.launch != nil {
		r.Launch = c.launch
		h.syncLaunchLocked(r, now)
	}
	h.saveLocked(now)
}

// renamed moves a seen record to its new id (a rename accepted through this
// service). at is the time read before the driver renamed: a record of a session
// that took the old name after that is not the one renamed. A rename that later
// reverts is settled by observe's carry rule. It reports whether a record was
// carried; false means this service holds none under from, which the caller
// settles with renamedUnseen (muster #871).
func (h *historyStore) renamed(rt fleet.RuntimeId, from, to string, at time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	r, ok := h.seen[labelKey{rt, from}]
	if !ok || from == to || !sameRun(r, nil, at) {
		return false
	}
	delete(h.seen, labelKey{rt, from})
	r.restored = false
	r.moveName(to, to)
	h.seen[labelKey{rt, to}] = r
	h.saveLocked(h.now())
	return true
}

// renamedUnseen records a rename through this service of a run the service has
// no record under from for — it was never listed, or already ended. The name it
// left is added to the record under to, making a thin one when there is none, so
// a later read by the old name still resolves (muster #871). A record of another
// run already under to is never written over: a different startedAt there means
// somebody else holds the id now.
func (h *historyStore) renamedUnseen(rt fleet.RuntimeId, from, to string, startedAt *fleet.Timestamp) {
	if from == "" || to == "" || from == to {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.now()
	k := labelKey{rt, to}
	tr, has := h.seen[k]
	if !has {
		tr = &seenRecord{Runtime: rt, ID: to, Name: to, StartedAt: startedAt, FirstSeen: now, LastSeen: now}
		h.seen[k] = tr
	} else if tr.StartedAt != nil && startedAt != nil && !tr.StartedAt.Equal(*startedAt) {
		return
	}
	tr.pushPrevious(from)
	h.saveLocked(now)
}

// handleRenamed records a rename that moved a runtime's handle and left the id
// where it is (muster #873). The name is not held: the runtime's own is the
// live one, so a later rename from outside this service is still seen. at is
// when the rename took effect; a name read by a listing that began before it is
// not believed. previous is the name the session had, "" when it had none.
func (h *historyStore) handleRenamed(rt fleet.RuntimeId, id, previous, name string, startedAt *fleet.Timestamp) {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.now()
	k := labelKey{rt, id}
	r, ok := h.seen[k]
	if !ok {
		r = &seenRecord{Runtime: rt, ID: id, Name: previous, StartedAt: startedAt, FirstSeen: now, LastSeen: now}
		h.seen[k] = r
	} else if r.StartedAt != nil && startedAt != nil && !r.StartedAt.Equal(*startedAt) {
		return // the id holds another run
	}
	r.NameAt, r.restored = now, false
	if r.Name != name {
		r.Name = name
		r.pushPrevious(previous)
	}
	h.saveLocked(now)
}

// nameMatch is one way a session answers to a name that is not its id: its
// current name, or one it held earlier in this run. Current tells the two apart
// so a caller can prefer the session that holds the name now (muster #871).
type nameMatch struct {
	Runtime   fleet.RuntimeId
	Ref       fleet.SessionRef
	StartedAt *fleet.Timestamp
	Current   bool
}

// named returns the live sessions this machine has seen whose current name, or
// one of whose earlier names, is address (muster #871). It reads the store's
// memory only — no driver is asked — so a lookup by an old name costs the same
// as one by id. A record whose id IS address is skipped, since the id is the
// caller's first and strongest key; so is a record of another runtime when rt is
// set. Names are compared exactly, never as prefixes.
func (h *historyStore) named(address string, rt fleet.RuntimeId) []nameMatch {
	if address == "" {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []nameMatch
	for k, r := range h.seen {
		if k.id == address || (rt != "" && k.runtime != rt) {
			continue
		}
		current := r.Name == address
		if !current {
			found := false
			for _, p := range r.PreviousNames {
				if p == address {
					found = true
					break
				}
			}
			if !found {
				continue
			}
		}
		out = append(out, nameMatch{
			Runtime:   k.runtime,
			StartedAt: r.StartedAt,
			Current:   current,
			Ref: fleet.SessionRef{
				Machine:       h.self,
				ID:            r.ID,
				Name:          r.Name,
				PreviousNames: append([]string(nil), r.PreviousNames...),
			},
		})
	}
	return out
}

// relabel refreshes what a live session's seen record carries after a label
// write through POST …/labels (muster #613), so the tombstone it leaves when it
// ends still carries the labels it ended with. A session this service has never
// sighted gets a thin record, exactly as closedByRequest's fallback does; the
// write is worth persisting only when sightLocked reports a change. began is
// when the write started: a session whose end was recorded after that is not
// brought back by it, and a newer run under the id is left alone.
func (h *historyStore) relabel(rt fleet.RuntimeId, s fleet.Session, began time.Time) {
	if s.ID == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.now()
	k := labelKey{rt, s.ID}
	changed := false
	if r, live := h.seen[k]; live {
		if !sameRun(r, s.StartedAt, time.Time{}) && r.FirstSeen.After(began) {
			return
		}
	} else {
		v, _ := h.afterEndLocked(k, s.StartedAt, began, began, now)
		if v == endIgnore {
			return
		}
		changed = v == endRevived
	}
	if h.sightLocked(rt, s, now) || changed {
		h.saveLocked(now)
	}
}

// closedByRequest writes the tombstone for a close this service relayed to a
// local driver and the driver accepted. at is the time read before the driver
// acted, which is what finds the run: a session that took the name afterwards is
// left alone.
func (h *historyStore) closedByRequest(rt fleet.RuntimeId, id string, at time.Time) {
	h.recordClose(rt, id, at, nil)
}

// recordClose is closedByRequest for a close whose caller was noted with
// beginClose; in is nil when none was.
func (h *historyStore) recordClose(rt fleet.RuntimeId, id string, at time.Time, in *closeIntent) {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.now()
	k := labelKey{rt, id}
	const evidence = "closed through this service"
	// written is the kept record of the run this close ends.
	var written *endedRecord
	newest := func() *endedRecord { list := h.ended[k]; return list[len(list)-1] }
	if r, ok := h.seen[k]; ok && sameRun(r, nil, at) {
		delete(h.seen, k)
		// Asked for, so not the start-up read's finding.
		r.restored = false
		h.tombstoneLocked(r, now, fleet.ClosedByClose, evidence)
		written = newest()
	} else if end := h.keptLocked(k, nil, at, now); end != nil && end.By == fleet.ClosedByAbsent &&
		h.completeLocked(end, now, fleet.ClosedByClose, evidence, nil, now) {
		written = end
	} else {
		// Never sighted by this service (it started before any listing and
		// was closed before one ran). The end is still a fact worth keeping;
		// only the metadata is thin, and it says so by being absent.
		h.tombstoneLocked(&seenRecord{Runtime: rt, ID: id}, now, fleet.ClosedByClose, evidence)
		written = newest()
	}
	if i := h.closedIndexLocked(written); i >= 0 {
		h.closed[i].FoundAtStart = new(bool)
		if in != nil {
			h.closed[i].ClosedFor = copyOf(&in.closedFor)
			written.announced = in.announced
		}
	}
	h.saveLocked(now)
}

// observe folds one local runtime's listing in. complete is true only for an
// unfiltered listing every source answered ok; only such a listing may end a
// session. listedAt is when the listing was requested: a record sighted after
// it (a create that finished while the listing ran) is not missing, merely
// later than the snapshot. exits is whatever an ExitReporter driver (#235)
// captured and already removed in the SAME call that produced items — every
// id in it is guaranteed absent from items, by construction of the driver
// side of this contract.
//
// It returns the runs a row showed to be alive after their end was recorded, for
// the caller to put their labels back, and the runs a listing showed under a new
// id, for the caller to move its own per-session state along with.
func (h *historyStore) observe(rt fleet.RuntimeId, items []fleet.Session, complete bool, listedAt time.Time, exits []driver.CapturedExit) ([]revivedRun, []movedRun) {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.now()

	// muster #235: settle every captured exit before the ordinary
	// present/absent bookkeeping below ever sees its id. The driver already
	// removed these sessions, so none of them can appear in items this round —
	// without this they would fall through to the complete-scan's generic
	// "absent from a listing" tombstone below, the very thing an ExitReporter
	// exists to do better than.
	changed := h.exitsLocked(rt, exits, now)
	if complete {
		h.listed[rt] = listedAt
	}
	// A row is a sighting, and its state was read at listedAt.
	sight := func(s fleet.Session) bool {
		c := h.sightLocked(rt, s, now)
		h.noteStateLocked(h.seen[labelKey{rt, s.ID}], s.State.Status, listedAt)
		return c
	}

	var revived []revivedRun
	var moved []movedRun
	present := make(map[string]bool, len(items))
	fresh := make([]fleet.Session, 0)
	for _, s := range items {
		present[s.ID] = true
		k := labelKey{rt, s.ID}
		replaced := false
		if r, had := h.seen[k]; had {
			if sameRun(r, s.StartedAt, time.Time{}) {
				// muster #873: a name read before a rename of this session
				// took effect does not move it back.
				if r.NameAt.After(listedAt) {
					s.Name = ""
				}
				if sight(s) {
					changed = true
				}
				continue
			}
			if r.FirstSeen.After(listedAt) {
				// A row read before the run this record holds began.
				continue
			}
			// §5.4: the id now names a session that started at a different
			// time. Any listing showing that proves the old occupant ended —
			// complete or not — and the new one starts a record of its own.
			delete(h.seen, k)
			h.tombstoneLocked(r, now, fleet.ClosedByAbsent,
				"id is now held by a session that started at a different time")
			changed, replaced = true, true
		}
		// No live record of this run: has its end been recorded?
		switch v, back := h.afterEndLocked(k, s.StartedAt, time.Time{}, listedAt, now); v {
		case endIgnore:
			// Read before the end was recorded: the row still goes out in the
			// answer, and nothing kept changes.
			continue
		case endRevived:
			// The labels came back with the record. This listing's empty set was
			// read from a label store the end had already cleared.
			if len(s.Labels) == 0 {
				s.Labels = nil
			}
			sight(s)
			revived = append(revived, *back)
			changed = true
			continue
		}
		if replaced {
			sight(s)
			continue
		}
		fresh = append(fresh, s)
	}

	claimed := make(map[string]bool)
	if complete {
		for k, r := range h.seen {
			if k.runtime != rt || present[k.id] || !r.LastSeen.Before(listedAt) {
				continue
			}
			if i := h.carryIndex(rt, r, items, claimed); i >= 0 {
				// Same run under a new id — a rename, not an end. The name it
				// held joins the new one, so a later read by either resolves.
				s := items[i]
				delete(h.seen, k)
				r.moveName(s.ID, s.Name)
				r.restored = false
				h.noteStateLocked(r, s.State.Status, listedAt)
				h.seen[labelKey{rt, s.ID}] = r
				claimed[s.ID] = true
				moved = append(moved, movedRun{runtime: rt, from: k.id, to: s.ID})
				changed = true
				continue
			}
			delete(h.seen, k)
			h.tombstoneLocked(r, now, fleet.ClosedByAbsent,
				"absent from a complete listing of its runtime; it ended after lastSeenAt")
			changed = true
		}
	}

	for _, s := range fresh {
		if claimed[s.ID] {
			continue
		}
		sight(s)
		changed = true
	}

	if changed || now.Sub(h.savedAt) >= seenFlushInterval {
		h.saveLocked(now)
	}
	return revived, moved
}

// carryIndex finds the one listed session that is r's run under a new id.
// Ambiguity carries nothing: two candidates with r's startedAt could each be it,
// and guessing would attribute one session's history to another.
//
// A candidate is a row whose own record this store does not hold — a name it has
// not seen — or a thin record written after r was last seen (a filtered or
// partial listing that sighted the new name first, muster #871). A row with a
// full record of its own is another run and is never a candidate.
func (h *historyStore) carryIndex(rt fleet.RuntimeId, r *seenRecord, items []fleet.Session, claimed map[string]bool) int {
	// A held name means the runtime's ids are fixed: this run cannot reappear
	// under another one.
	if r.StartedAt == nil || r.NameHeld {
		return -1
	}
	found := -1
	for i, s := range items {
		if claimed[s.ID] || s.StartedAt == nil || !s.StartedAt.Equal(*r.StartedAt) {
			continue
		}
		if !h.carryCandidate(rt, s, r) {
			continue
		}
		if found >= 0 {
			return -1
		}
		found = i
	}
	return found
}

// carryCandidate reports whether a listed row may be r carried to a new id: the
// store holds no record of it, or only a thin one written after r was last seen.
func (h *historyStore) carryCandidate(rt fleet.RuntimeId, s fleet.Session, r *seenRecord) bool {
	rb, ok := h.seen[labelKey{rt, s.ID}]
	if !ok {
		return true
	}
	return rb.CreatedAt.IsZero() && rb.FirstSeen.After(r.LastSeen)
}

// closeKeysLocked returns the index of tombstoned runs, building it from closed
// when a change has dropped it.
func (h *historyStore) closeKeysLocked() map[tombKey]struct{} {
	if h.closeKeys == nil {
		keys := make(map[tombKey]struct{}, len(h.closed))
		for _, c := range h.closed {
			if c.StartedAt != nil {
				keys[tombKey{c.Runtime, c.ID, c.StartedAt.UnixNano()}] = struct{}{}
			}
		}
		h.closeKeys = keys
	}
	return h.closeKeys
}

// list returns the retained tombstones that closed at or after since (zero
// means everything retained), newest first.
func (h *historyStore) list(since time.Time) []fleet.ClosedSession {
	h.mu.Lock()
	defer h.mu.Unlock()
	cut := h.now().Add(-h.retention)
	out := make([]fleet.ClosedSession, 0, len(h.closed))
	for _, c := range h.closed {
		if c.ClosedAt.Before(cut) || c.ClosedAt.Before(since) {
			continue
		}
		out = append(out, c)
	}
	sortClosed(out)
	return out
}

// sortClosed orders records newest first. Records that closed at one instant
// are common — a single sweep that finds several sessions gone stamps them all
// with the same time — so the order among them is fixed rather than left to
// whichever machine answered first: session id, then machine, then runtime.
// A reader that pages (muster #482) sees the same sequence on every read.
func sortClosed(items []fleet.ClosedSession) {
	sort.SliceStable(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if !a.ClosedAt.Equal(b.ClosedAt) {
			return a.ClosedAt.After(b.ClosedAt)
		}
		if a.ID != b.ID {
			return a.ID < b.ID
		}
		if a.Machine != b.Machine {
			return a.Machine < b.Machine
		}
		return a.Runtime < b.Runtime
	})
}

// pageClosed applies Before and Limit to records already sorted newest first
// (muster #482), and is the same function for this machine's own records, for
// the merged fleet answer, and for whatever an older peer returned unbounded.
//
// Before is exclusive and Since is inclusive, so a page that ends at some
// closedAt is continued with Before set to that value and no record is read
// twice. For that to also mean no record is skipped, a page never splits a
// run of records that share one closedAt: when Limit falls inside such a run,
// the whole run is kept and the page is longer than Limit. A cursor that was
// only a timestamp could not name "the third of five records at this instant",
// so the page does not end there.
func pageClosed(items []fleet.ClosedSession, before time.Time, limit int) []fleet.ClosedSession {
	if !before.IsZero() {
		i := 0
		for i < len(items) && !items[i].ClosedAt.Before(before) {
			i++
		}
		items = items[i:]
	}
	if limit > 0 && len(items) > limit {
		edge := items[limit-1].ClosedAt
		end := limit
		for end < len(items) && items[end].ClosedAt.Equal(edge) {
			end++
		}
		items = items[:end]
	}
	return items
}

// ListClosedSessions answers GET /v1/sessions/closed. ScopeLocal reads this
// machine's own records only (§13.1); ScopeFleet adds every peer that can
// answer, and a peer that cannot contributes a SourceStatus saying so — never
// a silent absence (§9).
//
// Before and Limit (muster #482) are asked of every peer and then applied to
// the merged list here: the newest Limit records of the union are all among
// the newest Limit of whichever machine holds them, so each peer's page is
// enough. A peer that ignores them returns more than needed and the cut here
// still makes the answer the same; it costs that peer's read time and nothing
// else.
func (s *Service) ListClosedSessions(ctx context.Context, req fleet.Request, scope Scope, q driver.ClosedQuery, callerDeadline time.Duration) (fleet.Collection[fleet.ClosedSession], error) {
	items := s.history.list(q.Since)
	sources := []fleet.SourceStatus{{Machine: s.self, Status: fleet.SourceOK, ObservedAt: time.Now()}}

	if scope == ScopeFleet {
		for machine, d := range s.peerDrivers() {
			cl, ok := d.(driver.ClosedLister)
			if !ok {
				sources = append(sources, fleet.SourceStatus{
					Machine: machine, Status: fleet.SourceDegraded,
					Error: "this peer's driver cannot report closed sessions", ObservedAt: time.Now(),
				})
				continue
			}
			deadline := effectiveDeadline(d.Capabilities().DeadlineMs, callerDeadline)
			callCtx, cancel := context.WithTimeout(ctx, deadline)
			col, err := cl.ListClosed(callCtx, req, q)
			cancel()
			if err != nil {
				sources = append(sources, fleet.SourceStatus{
					Machine: machine, Status: fleet.SourceUnreachable,
					Error: err.Error(), ObservedAt: time.Now(),
				})
				continue
			}
			items = append(items, col.Items()...)
			sources = append(sources, col.Sources()...)
		}
		sortClosed(items)
	}
	// muster #613: the same `label=` filter the live list applies, over this
	// machine's records and every peer's. A peer on a build that predates
	// closed-session labels ignores the parameter and answers with everything
	// it has; the remote driver already turns that into a degraded source, and
	// filtering again here is what keeps any such answer from ever being
	// counted as a match.
	if len(q.Labels) > 0 {
		kept := items[:0]
		for _, c := range items {
			if fleet.MatchesLabels(c.Labels, q.Labels) {
				kept = append(kept, c)
			}
		}
		items = kept
	}
	return fleet.NewCollection(pageClosed(items, q.Before, q.Limit), sources)
}

// SetClosedRetention configures how long closed-session records are kept
// (#179). Call it at startup; non-positive restores the default.
func (s *Service) SetClosedRetention(d time.Duration) { s.history.setRetention(d) }

// SweepLocal lists every local runtime once, unfiltered, so the history store
// can notice sessions that ended unobserved. cmd/muster calls it at
// start-up (sessions that ended while the service was down); requestSweep
// calls it when a local event stream reports a session gone.
func (s *Service) SweepLocal(ctx context.Context) {
	ctx = driver.WithPassReason(ctx, driver.PassSweep) // #730
	_, _ = s.ListSessions(ctx, fleet.SystemRequest(), ScopeLocal, driver.ListFilter{}, 0)
}

// requestSweep runs SweepLocal in the background, at most one at a time; a
// request arriving while one runs schedules exactly one more, so the last
// change is always read after it happened.
func (s *Service) requestSweep() {
	if s.history.stopping() {
		return
	}
	s.sweepMu.Lock()
	if s.sweeping {
		s.sweepAgain = true
		s.sweepMu.Unlock()
		return
	}
	s.sweeping = true
	s.sweepMu.Unlock()
	go func() {
		for {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			s.SweepLocal(ctx)
			cancel()
			s.sweepMu.Lock()
			if !s.sweepAgain {
				s.sweeping = false
				s.sweepMu.Unlock()
				return
			}
			s.sweepAgain = false
			s.sweepMu.Unlock()
		}
	}()
}
