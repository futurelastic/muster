package opencode

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/privfs"
)

// Reading a parked session's history (muster #1033).
//
// Before this driver stops a session's server it copies what reads answer from
// the runtime's store into a file beside the session's record:
// <state>/opencode/history/<id>.history. A read of a parked session answers
// from that copy instead of starting a process, and the copy is deleted when
// the session starts again, closes, or is no longer the one the record names.
//
// # What is kept
//
// Only what the read routes can return, reduced to the fields they use:
//
//   - the session's id, parentID and time.created — never a title, permissions
//     or anything else;
//   - each message's info re-encoded from one fixed struct: id, role, modelID,
//     summary (a boolean), error (true when present and not null), time.created
//     and time.completed. A message whose info cannot be decoded is written with
//     its id and role, error: true, and no parts;
//   - full mode keeps each part as the runtime sent it;
//   - the sub-task sessions its calls name, verified by parentID, down to
//     recordMaxDepth, as recordResolver.children does. A 404 or another parent is a call
//     with no child, as it is live; any other failed read fails the whole copy.
//
// # Turns-only mode
//
// With turns-only mode on (WithHistoryTurnsOnly), the copy holds only what a
// turns read can return: no sub-tasks, the session's id and time.created, the
// info fields above without time.created, and one text part holding the joined
// turn text when the message is a turn and no parts otherwise. Such a copy
// serves turns only; record reads and record media answer parkedError.

const (
	historyVersion = 1

	// defaultHistoryCopyMaxBytes is the cap on one copy (muster #1033). A unit
	// is one message together with every sub-task session its calls reach; the
	// newest units that fit are kept and the rest are cut.
	defaultHistoryCopyMaxBytes int64 = 64 << 20

	// defaultHistoryCopyBudget bounds taking one copy at an idle park.
	defaultHistoryCopyBudget = 15 * time.Second

	// memoryHistoryCopyBudget bounds taking one copy at a memory stop.
	memoryHistoryCopyBudget = 2 * time.Second
)

// historySession is the reduced session answer kept in a copy.
type historySession struct {
	ID       string             `json:"id"`
	ParentID string             `json:"parentID,omitempty"`
	Time     historySessionTime `json:"time"`
}

type historySessionTime struct {
	Created int64 `json:"created"`
}

// historyChild is one verified sub-task session and its reduced messages.
type historyChild struct {
	Session  historySession    `json:"session"`
	Messages []json.RawMessage `json:"messages,omitempty"`
}

// historyCopy is the file written at a park and loaded by a read.
type historyCopy struct {
	Version   int                      `json:"version"`
	SessionID string                   `json:"sessionID"`
	ParkMs    int64                    `json:"parkMs"`
	TurnsOnly bool                     `json:"turnsOnly,omitempty"`
	Cut       bool                     `json:"cut,omitempty"`
	Session   historySession           `json:"session"`
	Messages  []json.RawMessage        `json:"messages,omitempty"`
	Children  map[string]*historyChild `json:"children,omitempty"`
}

// historyInfoOut is the one fixed struct every message's info is written from.
type historyInfoOut struct {
	ID      string         `json:"id"`
	Role    string         `json:"role"`
	ModelID string         `json:"modelID,omitempty"`
	Summary bool           `json:"summary,omitempty"`
	Error   bool           `json:"error,omitempty"`
	Time    historyTimeOut `json:"time"`
}

type historyTimeOut struct {
	Created   int64 `json:"created,omitempty"`
	Completed int64 `json:"completed,omitempty"`
}

// historyInfoIn decodes the fields above from what the runtime sent. Summary is
// decoded leniently (an object is an ordinary message, not a compaction summary)
// and Error is kept raw so only its presence matters.
type historyInfoIn struct {
	ID      string          `json:"id"`
	Role    string          `json:"role"`
	ModelID string          `json:"modelID"`
	Summary wireSummary     `json:"summary"`
	Error   json.RawMessage `json:"error"`
	Time    struct {
		Created   int64 `json:"created"`
		Completed int64 `json:"completed"`
	} `json:"time"`
}

// historyTextPart is the single part a turns-only copy keeps for a turn.
type historyTextPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// historyCopyCap is the cap in force for this driver.
func (d *Driver) historyCopyCap() int64 {
	if d.historyCap > 0 {
		return d.historyCap
	}
	return defaultHistoryCopyMaxBytes
}

// historyCopyBudget is the budget in force for this driver.
func (d *Driver) historyCopyBudget() time.Duration {
	if d.historyBudget > 0 {
		return d.historyBudget
	}
	return defaultHistoryCopyBudget
}

// reduceHistoryMessage reduces one raw message to the shape a copy holds. parts
// are kept raw in full mode; in turns-only mode one text part carries
// classifyMessage(raw).whole when the message is a turn, and none otherwise. ok
// is false when the message's info could not be decoded (it is written with its
// id and role, error: true and no parts).
func reduceHistoryMessage(raw json.RawMessage, turnsOnly bool) json.RawMessage {
	var env struct {
		Info  json.RawMessage   `json:"info"`
		Parts []json.RawMessage `json:"parts"`
	}
	envErr := json.Unmarshal(raw, &env)

	var in historyInfoIn
	infoErr := envErr
	if infoErr == nil {
		if t := strings.TrimSpace(string(env.Info)); t == "" || t[0] != '{' {
			infoErr = fmt.Errorf("info is not an object")
		} else {
			infoErr = json.Unmarshal(env.Info, &in)
		}
	}
	if infoErr != nil {
		var lenient struct {
			Info struct {
				ID   string `json:"id"`
				Role string `json:"role"`
			} `json:"info"`
		}
		_ = json.Unmarshal(raw, &lenient)
		out, _ := json.Marshal(struct {
			Info historyInfoOut `json:"info"`
		}{Info: historyInfoOut{ID: lenient.Info.ID, Role: lenient.Info.Role, Error: true}})
		return out
	}

	outInfo := historyInfoOut{
		ID:      in.ID,
		Role:    in.Role,
		ModelID: in.ModelID,
		Summary: bool(in.Summary),
		Error:   len(in.Error) > 0 && strings.TrimSpace(string(in.Error)) != "null",
	}
	if turnsOnly {
		outInfo.Time.Completed = in.Time.Completed
	} else {
		outInfo.Time.Created = in.Time.Created
		outInfo.Time.Completed = in.Time.Completed
	}

	var parts []json.RawMessage
	if turnsOnly {
		if tr := classifyMessage(raw); tr.turn != nil {
			b, _ := json.Marshal(historyTextPart{Type: "text", Text: tr.whole})
			parts = []json.RawMessage{b}
		}
	} else {
		parts = env.Parts
	}
	out, _ := json.Marshal(struct {
		Info  historyInfoOut    `json:"info"`
		Parts []json.RawMessage `json:"parts,omitempty"`
	}{Info: outInfo, Parts: parts})
	return out
}

// historyChildIDs returns the child session ids a reduced full message's calls
// name, in the order the record walk would reach them. It mirrors classifyToolPart
// (a task call with a valid call id and state, on an admitted message).
func historyChildIDs(raw json.RawMessage, session string) []string {
	rec := classifyRecordMessage(raw, recordScope{session: session})
	var out []string
	seen := map[string]bool{}
	for i := range rec.parts {
		child := rec.parts[i].child
		if child == "" || seen[child] {
			continue
		}
		seen[child] = true
		out = append(out, child)
	}
	return out
}

// historyBuilder takes one copy from one live server.
type historyBuilder struct {
	d         *Driver
	ctx       context.Context
	srv       *server
	rootID    string
	turnsOnly bool

	children map[string]*historyChild // verified children, nil for a call with no child
	known    map[string]bool          // child ids already looked up
	direct   map[string][]string      // child id -> its direct grandchildren
}

func (d *Driver) newHistoryBuilder(ctx context.Context, srv *server, rootID string, turnsOnly bool) *historyBuilder {
	return &historyBuilder{
		d: d, ctx: ctx, srv: srv, rootID: rootID, turnsOnly: turnsOnly,
		children: map[string]*historyChild{}, known: map[string]bool{}, direct: map[string][]string{},
	}
}

// child reads a claimed sub-task once, as recordResolver.children does: a child
// is believed only when its session answers parentID == parent, and 404s are a
// call with no child. Any other failed read fails the whole copy.
func (b *historyBuilder) child(parent, childID string, depth int) (*historyChild, error) {
	if b.turnsOnly || childID == "" || depth >= recordMaxDepth || childID == parent {
		return nil, nil
	}
	if b.known[childID] {
		return b.children[childID], nil
	}
	// Break a malformed cycle: a session cannot be its own ancestor when each
	// parent check holds, but the runtime's answer is only a claim until read.
	b.known[childID] = true
	b.children[childID] = nil

	var sess wireSession
	if err := b.d.do(b.ctx, b.srv, "GET", "/session/"+url.PathEscape(childID), nil, &sess); err != nil {
		if isNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	if sess.ParentID != parent {
		return nil, nil
	}

	var raw []json.RawMessage
	if err := b.d.do(b.ctx, b.srv, "GET", "/session/"+url.PathEscape(childID)+"/message", nil, &raw); err != nil {
		if isNotFound(err) {
			return nil, nil
		}
		return nil, err
	}

	id := sess.ID
	if id == "" {
		id = childID
	}
	ch := &historyChild{Session: historySession{
		ID:       id,
		ParentID: sess.ParentID,
		Time:     historySessionTime{Created: sess.Time.Created},
	}}
	ch.Messages = make([]json.RawMessage, 0, len(raw))
	var grand []string
	seenGrand := map[string]bool{}
	for _, m := range raw {
		reduced := reduceHistoryMessage(m, false)
		ch.Messages = append(ch.Messages, reduced)
		for _, gc := range historyChildIDs(reduced, childID) {
			if seenGrand[gc] {
				continue
			}
			seenGrand[gc] = true
			grand = append(grand, gc)
			if _, err := b.child(childID, gc, depth+1); err != nil {
				return nil, err
			}
		}
	}
	b.children[childID] = ch
	b.direct[childID] = grand
	return ch, nil
}

// closure returns every child id reachable from a message's calls, itself
// included, in a stable order.
func (b *historyBuilder) closure(ids []string) []string {
	var out []string
	seen := map[string]bool{}
	var walk func(string)
	walk = func(id string) {
		if seen[id] || b.children[id] == nil {
			return
		}
		seen[id] = true
		out = append(out, id)
		for _, gc := range b.direct[id] {
			walk(gc)
		}
	}
	for _, id := range ids {
		walk(id)
	}
	return out
}

// historyUnit is one root message and the child sessions its calls reach.
type historyUnit struct {
	msg   json.RawMessage
	child []string // closure of child ids
}

// unit builds the message's unit and its children (fetching them if needed).
func (b *historyBuilder) unit(parent string, raw json.RawMessage) (*historyUnit, error) {
	var msg json.RawMessage
	if b.turnsOnly {
		msg = reduceHistoryMessage(raw, true)
		return &historyUnit{msg: msg}, nil
	}
	msg = reduceHistoryMessage(raw, false)
	var ids []string
	seen := map[string]bool{}
	for _, c := range historyChildIDs(msg, parent) {
		if seen[c] {
			continue
		}
		seen[c] = true
		ids = append(ids, c)
		if _, err := b.child(parent, c, 0); err != nil {
			return nil, err
		}
	}
	return &historyUnit{msg: msg, child: b.closure(ids)}, nil
}

// takeHistoryCopy reads the session's history from srv and returns the copy to
// store. The root messages are read through tail windows (32, 128, ... until
// the whole list), keeping the newest units that fit under the cap and marking
// Cut when an older unit does not.
func (d *Driver) takeHistoryCopy(ctx context.Context, srv *server, id string, parkAt time.Time) (*historyCopy, error) {
	turnsOnly := d.historyTurnsOnly
	b := d.newHistoryBuilder(ctx, srv, id, turnsOnly)

	var sess wireSession
	if err := d.do(ctx, srv, "GET", "/session/"+url.PathEscape(id), nil, &sess); err != nil {
		return nil, err
	}
	root := historySession{Time: historySessionTime{Created: sess.Time.Created}}
	if turnsOnly {
		root.ID = id
	} else {
		root.ID = sess.ID
		if root.ID == "" {
			root.ID = id
		}
		root.ParentID = sess.ParentID
	}

	capBytes := d.historyCopyCap()
	window := turnsWindowStart
	for {
		path := "/session/" + url.PathEscape(id) + "/message"
		if window > 0 {
			path += "?limit=" + strconv.Itoa(window)
		}
		var raw []json.RawMessage
		if err := d.do(ctx, srv, "GET", path, nil, &raw); err != nil {
			return nil, err
		}
		whole := window == 0 || len(raw) < window

		// Build units newest first, stopping at the first that does not fit; if
		// all fit and the window was not the whole list, widen the window.
		units := make([]*historyUnit, len(raw))
		keptMsgs := make([]json.RawMessage, 0, len(raw))
		keptChildren := map[string]*historyChild{}
		var used int64
		cut := false
		for i := len(raw) - 1; i >= 0; i-- {
			u, err := b.unit(id, raw[i])
			if err != nil {
				return nil, err
			}
			units[i] = u
			add := int64(len(u.msg)) + 1
			var fresh []string
			for _, cid := range u.child {
				if _, ok := keptChildren[cid]; ok {
					continue
				}
				if b.children[cid] == nil {
					continue
				}
				cb, err := json.Marshal(b.children[cid])
				if err != nil {
					return nil, err
				}
				add += int64(len(cb)) + 1
				fresh = append(fresh, cid)
			}
			if used+add > capBytes {
				cut = true
				break
			}
			used += add
			keptMsgs = append(keptMsgs, u.msg)
			for _, cid := range fresh {
				keptChildren[cid] = b.children[cid]
			}
		}
		if cut {
			// newest first; put the held messages back in oldest-first order
			for i, j := 0, len(keptMsgs)-1; i < j; i, j = i+1, j-1 {
				keptMsgs[i], keptMsgs[j] = keptMsgs[j], keptMsgs[i]
			}
			cp := &historyCopy{
				Version: historyVersion, SessionID: id, ParkMs: parkAt.UnixMilli(),
				TurnsOnly: turnsOnly, Cut: true, Session: root,
				Messages: keptMsgs,
			}
			if len(keptChildren) > 0 {
				cp.Children = keptChildren
			}
			return cp, nil
		}
		if whole {
			// keptMsgs is newest first: reverse to the runtime's oldest first
			for i, j := 0, len(keptMsgs)-1; i < j; i, j = i+1, j-1 {
				keptMsgs[i], keptMsgs[j] = keptMsgs[j], keptMsgs[i]
			}
			cp := &historyCopy{
				Version: historyVersion, SessionID: id, ParkMs: parkAt.UnixMilli(),
				TurnsOnly: turnsOnly, Session: root, Messages: keptMsgs,
			}
			if len(keptChildren) > 0 {
				cp.Children = keptChildren
			}
			return cp, nil
		}
		window *= turnsWindowGrowth
		if window > turnsWindowMax {
			window = 0
		}
	}
}

// writeHistoryCopy writes a copy atomically, mode 0600, after removing any old
// file for the session.
func (d *Driver) writeHistoryCopy(cp *historyCopy) error {
	if d.store == nil || !safeID(cp.SessionID) {
		return fmt.Errorf("opencode: cannot store the history copy of %q", cp.SessionID)
	}
	dir := d.store.historyDir()
	if err := privfs.MkdirAll(dir); err != nil {
		return fmt.Errorf("opencode: creating the history directory: %w", err)
	}
	raw, err := json.Marshal(cp)
	if err != nil {
		return err
	}
	path := d.store.historyPath(cp.SessionID)
	_ = os.Remove(path) // delete the old copy before writing a new one
	if err := writeFileAtomic(dir, path, raw); err != nil {
		return fmt.Errorf("opencode: writing the history copy: %w", err)
	}
	return nil
}

// loadHistoryCopy reads the copy kept for id, or nil when there is none this
// build can understand.
func (d *Driver) loadHistoryCopy(id string) *historyCopy {
	if d.store == nil || !safeID(id) {
		return nil
	}
	raw, err := os.ReadFile(d.store.historyPath(id))
	if err != nil {
		return nil
	}
	var cp historyCopy
	if json.Unmarshal(raw, &cp) != nil || cp.Version != historyVersion || cp.SessionID != id {
		return nil
	}
	return &cp
}

// deleteHistoryCopy removes the copy kept for id; a copy already gone is not an
// error.
func (d *Driver) deleteHistoryCopy(id string) {
	if d.store == nil || !safeID(id) {
		return
	}
	_ = os.Remove(d.store.historyPath(id))
}

// shortCopy reports whether a tail window already covers every message this
// copy holds and the copy is cut: a read then stops widening and answers from
// what is held.
func (s *server) shortCopy(id string, window int) bool {
	if s == nil || s.copy == nil || s.copy.SessionID != id || !s.copy.Cut {
		return false
	}
	held := len(s.copy.Messages)
	return window == 0 || window >= held
}

// serve answers one request from the copy before any live call. It serves only
// the three read routes a reader can make: GET /session/{id}, its message list
// (last N with ?limit=N) and one message by id. Anything else is an error.
func (c *historyCopy) serve(d *Driver, method, path string, out any) error {
	if method != "GET" {
		return c.unsupported(d, method, path)
	}
	base := path
	query := ""
	if i := strings.IndexByte(path, '?'); i >= 0 {
		base, query = path[:i], path[i+1:]
	}
	segs := strings.Split(strings.TrimPrefix(base, "/"), "/")
	notFound := func() error {
		return &fleet.Error{
			Kind:    fleet.ErrorNotFound,
			Message: fmt.Sprintf("opencode: %s %s: no such session", method, path),
			Machine: d.machine,
		}
	}
	unescape := func(s string) string {
		if v, err := url.PathUnescape(s); err == nil {
			return v
		}
		return s
	}
	switch {
	case len(segs) == 2 && segs[0] == "session":
		id := unescape(segs[1])
		if id == c.SessionID {
			return c.decode(out, c.Session, method, path)
		}
		if ch, ok := c.Children[id]; ok && ch != nil {
			return c.decode(out, ch.Session, method, path)
		}
		return notFound()
	case len(segs) == 3 && segs[0] == "session" && segs[2] == "message":
		id := unescape(segs[1])
		msgs, ok := c.messagesFor(id)
		if !ok {
			return notFound()
		}
		if msgs == nil {
			msgs = []json.RawMessage{}
		}
		if n := copyLimit(query); n > 0 && n < len(msgs) {
			msgs = msgs[len(msgs)-n:]
		}
		return c.decode(out, msgs, method, path)
	case len(segs) == 4 && segs[0] == "session" && segs[2] == "message":
		id := unescape(segs[1])
		mid := unescape(segs[3])
		msgs, ok := c.messagesFor(id)
		if !ok {
			return notFound()
		}
		for _, m := range msgs {
			var info struct {
				Info struct {
					ID string `json:"id"`
				} `json:"info"`
			}
			if json.Unmarshal(m, &info) == nil && info.Info.ID == mid {
				return c.decode(out, m, method, path)
			}
		}
		if c.Cut {
			// A cut copy does not hold every message: one absent from it is
			// the answer a record media read gives while parked (409).
			return d.parkedError("record media")
		}
		return notFound()
	}
	return c.unsupported(d, method, path)
}

func (c *historyCopy) messagesFor(id string) ([]json.RawMessage, bool) {
	if id == c.SessionID {
		return c.Messages, true
	}
	if ch, ok := c.Children[id]; ok && ch != nil {
		return ch.Messages, true
	}
	return nil, false
}

func (c *historyCopy) decode(out any, v any, method, path string) error {
	if out == nil {
		return nil
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("opencode: encoding response from %s %s: %w", method, path, err)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("opencode: decoding response from %s %s: %w", method, path, err)
	}
	return nil
}

func (c *historyCopy) unsupported(d *Driver, method, path string) error {
	return &fleet.Error{
		Kind:    fleet.ErrorUnsupported,
		Message: fmt.Sprintf("opencode: %s %s: the history copy of a parked session serves reads only", method, path),
		Machine: d.machine,
	}
}

// copyLimit reads the ?limit=N of a message list request; zero means all.
func copyLimit(query string) int {
	if query == "" {
		return 0
	}
	v, err := url.ParseQuery(query)
	if err != nil {
		return 0
	}
	n, err := strconv.Atoi(v.Get("limit"))
	if err != nil || n <= 0 {
		return 0
	}
	return n
}
