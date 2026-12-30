package tmux

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	fleet "github.com/futurelastic/muster"
)

// Reading the record: sources, pairing, paging and the cursor (muster #442).
//
// docs/adr/442-… is the argument; this file is the mechanism. In short:
//
//   - A record is read from SOURCES: the conversation file and, in the directory
//     the runtime keeps beside it, one file per delegated sub-task. Every entry
//     from a sub-task file carries `parent`, the id of the call that started it,
//     which the runtime writes next to the file.
//   - A tool call and its result are two lines. A call is sent where it was
//     recorded; its result is folded in when the same page reads it too, and
//     otherwise the call goes out `running` and a LATER page sends it again,
//     complete, with the same tool id (an update a client applies by id). Nothing
//     about a pending call is carried in the cursor.
//   - The cursor holds a position in each source. A position is a byte offset and
//     the number of that line's entries already sent, so a page may end inside a
//     line.

const (
	// recordCursorVersion2 is the cursor that carries sub-task positions. The
	// first version (recordCursorVersion, "r1") is still accepted: it names only a
	// position in the conversation file.
	recordCursorVersion2 = "r2"

	// recordSourcesMax bounds how many sub-task files one read follows, and so how
	// long a cursor can get.
	recordSourcesMax = 64

	// recordWatermarkSlack is how far behind the moment a cursor is issued its
	// watermark sits. It absorbs the difference between the runtime's file times
	// and this process's clock.
	recordWatermarkSlack = 2 * time.Minute

	// recordMetaMax bounds the sidecar file that names a sub-task's parent call.
	recordMetaMax = 64 << 10

	// recordScanWorkers bounds how many of a page's sources are scanned at once.
	recordScanWorkers = 8
)

var errInvalidRecordCursor = errors.New("since is not a cursor this API issued")

// ---------------------------------------------------------------------------
// Positions and the cursor

// recPos is a place in one source: the byte offset of a line, and how many of the
// entries that line yields were already sent.
type recPos struct {
	off int64
	k   int
}

func (p recPos) less(o recPos) bool { return p.off < o.off || (p.off == o.off && p.k < o.k) }

func (p recPos) String() string {
	if p.k == 0 {
		return strconv.FormatInt(p.off, 10)
	}
	return strconv.FormatInt(p.off, 10) + "." + strconv.Itoa(p.k)
}

func parseRecPos(s string) (recPos, bool) {
	offS, kS, hasK := strings.Cut(s, ".")
	off, err := strconv.ParseInt(offS, 10, 64)
	if err != nil || off < 0 {
		return recPos{}, false
	}
	k := 0
	if hasK {
		k, err = strconv.Atoi(kS)
		if err != nil || k <= 0 {
			return recPos{}, false
		}
	}
	return recPos{off: off, k: k}, true
}

// recCursor is what a cursor says.
type recCursor struct {
	// legacy is a cursor of the first version: a position in the conversation file
	// and nothing about sub-tasks.
	legacy bool
	main   recPos
	// water is the watermark: the moment (less slack) the cursor was issued.
	water time.Time
	// subs are the positions the cursor names, by sub-task id.
	subs map[string]recPos
}

func validRecordID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

// parseRecordCursor reads a cursor issued for this route against conv. A cursor
// that is not one this route issued — a turns cursor included — is a plain error;
// one issued against another conversation is a conflict, as turns' is.
func parseRecordCursor(cursor, conv string) (recCursor, error) {
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return recCursor{}, errInvalidRecordCursor
	}
	parts := strings.SplitN(string(raw), "|", 5)
	var (
		cur     recCursor
		cursorC string
	)
	switch {
	case parts[0] == recordCursorVersion && len(parts) == 3:
		pos, ok := parseRecPos(parts[2])
		if !ok {
			return recCursor{}, errInvalidRecordCursor
		}
		cur = recCursor{legacy: true, main: pos}
		cursorC = parts[1]
	case parts[0] == recordCursorVersion2 && len(parts) == 5:
		pos, ok := parseRecPos(parts[2])
		ms, err := strconv.ParseInt(parts[3], 10, 64)
		if !ok || err != nil || ms < 0 {
			return recCursor{}, errInvalidRecordCursor
		}
		cur = recCursor{main: pos, water: time.UnixMilli(ms).UTC(), subs: map[string]recPos{}}
		if parts[4] != "" {
			for _, kv := range strings.Split(parts[4], ",") {
				id, ps, ok := strings.Cut(kv, ":")
				p, pok := parseRecPos(ps)
				if !ok || !pok || !validRecordID(id) {
					return recCursor{}, errInvalidRecordCursor
				}
				cur.subs[id] = p
			}
		}
		cursorC = parts[1]
	default:
		return recCursor{}, errInvalidRecordCursor
	}
	if cursorC != conv {
		return recCursor{}, fmt.Errorf(
			"%w: the cursor was issued for another conversation; this session's record has been replaced since (a /clear or a relaunch). Read the turns again from a fresh page (without `since` or `rest`) to start again",
			fleet.ErrAmbiguousTarget)
	}
	return cur, nil
}

// recordCursor builds a cursor. subs are the sub-task positions to carry; at most
// recordSourcesMax are listed, the most recently written first.
func recordCursor(conv string, main recPos, now time.Time, subs []recListed) string {
	if len(subs) > recordSourcesMax {
		sort.SliceStable(subs, func(i, j int) bool { return subs[i].mtime.After(subs[j].mtime) })
		subs = subs[:recordSourcesMax]
	}
	sort.SliceStable(subs, func(i, j int) bool { return subs[i].id < subs[j].id })
	var sb strings.Builder
	for i, s := range subs {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteString(s.id + ":" + s.pos.String())
	}
	water := now.Add(-recordWatermarkSlack).UnixMilli()
	if water < 0 {
		water = 0
	}
	payload := recordCursorVersion2 + "|" + conv + "|" + main.String() + "|" + strconv.FormatInt(water, 10) + "|" + sb.String()
	return base64.RawURLEncoding.EncodeToString([]byte(payload))
}

// recListed is a sub-task the cursor being built names.
type recListed struct {
	id    string
	pos   recPos
	mtime time.Time
}

// ---------------------------------------------------------------------------
// Sources

// recSource is one file a record read draws from.
type recSource struct {
	// id is empty for the conversation file, the sub-task's id otherwise.
	id       string
	path     string
	parent   string
	mtime    time.Time
	finished bool
}

func (s recSource) scope(conv string) recScope {
	sc := recScope{conv: conv, agent: s.id, parent: s.parent}
	return sc
}

// subTaskDir is where the runtime keeps the conversation's sub-task files.
func subTaskDir(convPath string) string {
	return strings.TrimSuffix(convPath, ".jsonl") + string(filepath.Separator) + "subagents"
}

// subTaskFile is a directory entry that might be a sub-task file: its name is the
// runtime's and it is a regular file. Nothing about it has been verified yet.
type subTaskFile struct {
	id    string
	mtime time.Time
	size  int64
}

// listSubTaskFiles lists the candidates of a conversation, by name and file time
// only: the sidecars are read for the ones a read actually needs, which on a
// session that has delegated hundreds of sub-tasks is a few.
func listSubTaskFiles(convPath string) []subTaskFile {
	dir := subTaskDir(convPath)
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []subTaskFile
	for _, ent := range ents {
		name := ent.Name()
		if !strings.HasPrefix(name, "agent-") || !strings.HasSuffix(name, ".jsonl") {
			continue
		}
		id := strings.TrimSuffix(strings.TrimPrefix(name, "agent-"), ".jsonl")
		if !validRecordID(id) {
			continue
		}
		fi, err := os.Lstat(filepath.Join(dir, name))
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		out = append(out, subTaskFile{id: id, mtime: fi.ModTime(), size: fi.Size()})
	}
	return out
}

// loadSubTask is one sub-task file by id, if it can be read with certainty. A file
// qualifies only with certainty: its name is the runtime's (`agent-<id>.jsonl` with
// an id of plain characters), it is a regular file and not a link, and the sidecar
// the runtime writes beside it names the call that started it. A file that fails
// any of that is not read, and a file that is not read leaks nothing.
func loadSubTask(dir, id string) (recSource, bool) {
	if !validRecordID(id) {
		return recSource{}, false
	}
	path := filepath.Join(dir, "agent-"+id+".jsonl")
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return recSource{}, false
	}
	parent, finished, ok := readSubTaskMeta(filepath.Join(dir, "agent-"+id+".meta.json"))
	if !ok {
		return recSource{}, false
	}
	return recSource{id: id, path: path, parent: parent, mtime: fi.ModTime(), finished: finished}, true
}

// readSubTaskMeta reads the sidecar that names a sub-task's parent call.
func readSubTaskMeta(path string) (parent string, finished, ok bool) {
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > recordMetaMax {
		return "", false, false
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", false, false
	}
	var m struct {
		ToolUseID string `json:"toolUseId"`
		Finished  bool   `json:"finished"`
	}
	if err := json.Unmarshal(b, &m); err != nil || !validRecordID(m.ToolUseID) || len(m.ToolUseID) > 256 {
		return "", false, false
	}
	return m.ToolUseID, m.Finished, true
}

// firstTimestamp is the time on the first line of a file, which never changes. It
// tells a sub-task that began after a watermark from one that began before it.
func firstTimestamp(path string) (time.Time, bool) {
	f, err := os.Open(path)
	if err != nil {
		return time.Time{}, false
	}
	defer f.Close()
	line, _, complete, _ := readBoundedLine(bufio.NewReaderSize(f, 64<<10), recordEntryLineLimit)
	if !complete || line == nil {
		return time.Time{}, false
	}
	var e struct {
		Timestamp string `json:"timestamp"`
	}
	if json.Unmarshal(line, &e) != nil {
		return time.Time{}, false
	}
	ts, err := time.Parse(time.RFC3339Nano, e.Timestamp)
	if err != nil {
		return time.Time{}, false
	}
	return ts.UTC(), true
}

// ---------------------------------------------------------------------------
// Scanning one source

// recItem is one place of one source's scan: a message, a call, a result.
type recItem struct {
	msg    fleet.RecordMessage
	sortAt time.Time

	// where it is: the line, and which entry of it
	lineStart int64
	lineEnd   int64
	idx       int

	// id is the line's own uuid, or "" when the line carries none (muster #851).
	// Together with idx it names one entry of one row across repeated rows.
	id string

	// call: a tool call, folded into by a later result of the same scan
	call bool

	// A result. hidden: the scan holds its call, so it completes that call and
	// sends nothing of its own (into is the call's index). orphan: the scan does
	// not hold the call, so the result is resolved against the file before it.
	hidden   bool
	into     int
	orphan   bool
	res      recResultData
	resolved bool
}

// recScan is one source's items from one scan, in file order.
type recScan struct {
	items []recItem
	// consumed is the offset just past the last complete line the scan finished.
	consumed int64
	// from is the offset the scan began at. Zero means it reached the start of the
	// file, which is how a page knows nothing lies before it (muster #529).
	from int64
}

func (s recScan) visible() int {
	n := 0
	for i := range s.items {
		if !s.items[i].hidden {
			n++
		}
	}
	return n
}

// mediaRef is the reference an image entry carries: where in which source's file
// the image block sits, bound to the conversation it was read from. It holds no
// content and no path.
func mediaRef(conv, agent string, lineOff int64, path string) string {
	src := "main"
	if agent != "" {
		src = agent
	}
	return base64.RawURLEncoding.EncodeToString([]byte("m1|" + conv + "|" + src + "|" + strconv.FormatInt(lineOff, 10) + "|" + path))
}

// scanRecordSource reads whole lines of one file from `from` (skipping the first
// `skip` entries of the first line) to `to`, and classifies them. It stops after
// the line that brings the visible items to maxVisible (when that is above zero).
// A final line with no newline yet is the runtime mid-append and is left for the
// next read, never half-parsed.
func scanRecordSource(f *os.File, sc recScope, from int64, skip int, to int64, maxVisible int) (recScan, error) {
	out := recScan{consumed: from, from: from}
	if to <= from {
		return out, nil
	}
	r := bufio.NewReaderSize(io.NewSectionReader(f, from, to-from), 64<<10)
	pos := from
	visible := 0
	open := map[string]int{}
	first := true
	// seen names the entries of rows with a uuid already met in this scan: an
	// index in out.items, or -1 for an entry the cursor already sent (muster #851).
	seen := map[string]int{}
	// prior is the time of the nearest earlier line that has one, for a message
	// absorbed mid-turn (see timeBefore). It is looked for before the scan's first
	// line only when such a message is met before any line of the scan gave one.
	var (
		prior       time.Time
		priorLooked bool
	)
	for {
		line, n, complete, rerr := readBoundedLine(r, recordEntryLineLimit)
		if !complete {
			if rerr != nil && !errors.Is(rerr, io.EOF) {
				return out, rerr
			}
			return out, nil
		}
		lineStart := pos
		pos += int64(n)
		out.consumed = pos
		if line != nil {
			lsc := sc
			lsc.ref = func(path string) string { return mediaRef(sc.conv, sc.agent, lineStart, path) }
			entries, ts, queued := classifyRecordLineQ(line, lsc)
			if queued {
				// Its own time is when it was sent: never the file's time at this
				// place. A message that is admitted takes the time of the line
				// before it.
				if len(entries) > 0 {
					if prior.IsZero() && !priorLooked {
						priorLooked = true
						prior = timeBefore(f, sc, lineStart)
					}
					if !prior.IsZero() {
						ts = prior
					}
				}
			} else if !ts.IsZero() {
				prior = ts
			}
			for i, ent := range entries {
				if ent.sentAt {
					ent.msg.At = ts
				}
				key := ""
				if ent.id != "" {
					key = recItemIDKey(ent.id, i)
				}
				if first && i < skip {
					if key != "" {
						seen[key] = -1 // its first copy is before this scan: a repeat is not shown
					}
					continue
				}
				if key != "" {
					if j, dup := seen[key]; dup {
						if j < 0 {
							continue // already sent before this scan
						}
						// One uuid is one message (muster #851): in the place of the first
						// copy, with the content of the last copy. Only a message takes
						// another message's content: a call or a result keeps its own.
						old := out.items[j]
						if ent.kind == recMessage && !old.call && !old.hidden && !old.orphan {
							old.msg = ent.msg
							if old.msg.Kind != "" {
								old.msg.Parent = sc.parent
							}
							out.items[j] = old
						}
						continue
					}
				}
				it := recItem{sortAt: ts, lineStart: lineStart, lineEnd: pos, idx: i, id: ent.id}
				switch ent.kind {
				case recMessage:
					it.msg = ent.msg
					visible++
				case recCall:
					it.msg, it.call = ent.msg, true
					if _, dup := open[ent.msg.Tool.ID]; !dup {
						open[ent.msg.Tool.ID] = len(out.items)
					}
					visible++
				case recResult:
					it.res = ent.res
					if ci, ok := open[ent.res.id]; ok {
						it.hidden, it.into = true, ci
						delete(open, ent.res.id)
					} else {
						it.orphan = true
						visible++
					}
				}
				if it.msg.Kind != "" {
					it.msg.Parent = sc.parent
				}
				if key != "" {
					seen[key] = len(out.items)
				}
				out.items = append(out.items, it)
			}
		}
		first = false
		if maxVisible > 0 && visible >= maxVisible {
			return out, nil
		}
	}
}

// recItemIDKey names one entry of one transcript row by the row's uuid and the
// entry's place in it (muster #851).
func recItemIDKey(id string, idx int) string {
	return id + "\x00" + strconv.Itoa(idx)
}

// recordIDLookback bounds how far before a scan's start the plain reader looks
// for an earlier copy of a row's uuid (muster #851). A file's index answers the
// question without reading it back; a `since` read of a sub-task file, or a read
// with no index, uses this fixed 64 KiB window. That holds many
// ordinary transcript rows — enough for a row the runtime wrote twice close
// together — and keeps the lookback a constant cost instead of widening up to
// turnsTailMax (32 MiB) for every new uuid. A first copy further apart than this
// is served again when no index covers the file.
const recordIDLookback = 64 << 10

// idLookback reports which of ids appear on a line before `before` (muster
// #851). nil means the bounded plain lookback.
type idLookback func(f *os.File, before int64, ids []string) (map[string]bool, error)

// indexedLookback prefers the ids the file's index remembers and falls back to
// lineIDsBefore's fixed window when the index does not cover this file or place
// (muster #851). sub is the sub-task's id, empty for the conversation file.
func indexedLookback(ix *recIndexStore, session, sub, path string, lineID func([]byte) string) idLookback {
	return func(f *os.File, before int64, ids []string) (map[string]bool, error) {
		if ix != nil && session != "" {
			if prior, ok := ix.idsBefore(session, sub, path, before, ids); ok {
				return prior, nil
			}
		}
		return lineIDsBefore(f, before, ids, lineID)
	}
}

// lineIDsBefore reports which of ids appear as a line's own id on a line before
// `before` that lineID reads as one of the wanted lines (muster #851). It reads
// at most recordIDLookback bytes backward from `before`, whole lines only, and
// decodes only lines that mention one of the ids.
func lineIDsBefore(f *os.File, before int64, ids []string, lineID func([]byte) string) (map[string]bool, error) {
	found := map[string]bool{}
	if before <= 0 || len(ids) == 0 {
		return found, nil
	}
	want := make(map[string]bool, len(ids))
	raw := make([][]byte, len(ids))
	for i, id := range ids {
		want[id] = true
		raw[i] = []byte(id)
	}
	ws := before - recordIDLookback
	if ws < 0 {
		ws = 0
	}
	ws, err := alignToLine(f, ws)
	if err != nil {
		return nil, err
	}
	if ws >= before {
		return found, nil
	}
	r := bufio.NewReaderSize(io.NewSectionReader(f, ws, before-ws), 64<<10)
	for {
		line, _, complete, rerr := readBoundedLine(r, recordEntryLineLimit)
		if !complete {
			if rerr != nil && !errors.Is(rerr, io.EOF) {
				return nil, rerr
			}
			return found, nil
		}
		if line == nil || !containsAnyID(line, raw) {
			continue
		}
		if id := lineID(line); want[id] {
			found[id] = true
			if len(found) == len(want) {
				return found, nil
			}
		}
	}
}

// envelopeID reads a line's uuid without classifying the line.
func envelopeID(line []byte) string {
	var l struct {
		UUID json.RawMessage `json:"uuid"`
	}
	if json.Unmarshal(line, &l) != nil {
		return ""
	}
	return rawString(l.UUID)
}

// dropPriorIDs removes from a scan the items of a row whose own uuid already
// occurs before the scan window (muster #851). One uuid is one message, placed at
// its first copy, so a later copy inside a window that begins after the first
// belongs to the page that holds the first copy — or, on a forward cursor read,
// was sent already and is not served again. A result folded into a dropped call
// is not dropped with it: its own uuid did not occur before, so it stands as an
// orphan and resolveOrphans completes it from the call's first copy.
func dropPriorIDs(f *os.File, s recScan, lookup idLookback) (recScan, error) {
	if s.from <= 0 || len(s.items) == 0 {
		return s, nil
	}
	var ids []string
	seen := map[string]bool{}
	for _, it := range s.items {
		if it.id != "" && !seen[it.id] {
			seen[it.id] = true
			ids = append(ids, it.id)
		}
	}
	if len(ids) == 0 {
		return s, nil
	}
	if lookup == nil {
		lookup = func(f *os.File, before int64, ids []string) (map[string]bool, error) {
			return lineIDsBefore(f, before, ids, envelopeID)
		}
	}
	prior, err := lookup(f, s.from, ids)
	if err != nil {
		return recScan{}, err
	}
	if len(prior) == 0 {
		return s, nil
	}
	drop := map[int]bool{}
	for i, it := range s.items {
		if it.id != "" && prior[it.id] {
			drop[i] = true
		}
	}
	if len(drop) == 0 {
		return s, nil
	}
	return dropItems(s, drop), nil
}

// timeBefore is the time of the nearest line before `before` (a line start) that
// has one and is not itself a queued message: the time a scan that
// begins at `before` could not see for itself (muster #538).
//
// A message absorbed mid-turn is recorded as one line whose own time is when it
// was SENT; it is placed at the time of the line written just ahead of it (the
// result of the tool call the runtime was waiting on when it took the message in),
// so the record is in time order and the key a backward read orders by is the same
// whichever line a window begins at. The rule is local (the nearest earlier line
// with a time, any run of absorbed messages looked through) and so is the same
// answer from every window that reaches that line. It reads back from `before`,
// widening as a tail read does, and reports no time when it reaches the start of
// the file or the ceiling first: the message then keeps the time it was sent.
func timeBefore(f *os.File, sc recScope, before int64) time.Time {
	window := turnsTailStart
	for before > 0 {
		start := before - window
		if start < 0 {
			start = 0
		}
		start, err := alignToLine(f, start)
		if err != nil {
			return time.Time{}
		}
		if start < before {
			if at := lastLineTime(f, sc, start, before); !at.IsZero() {
				return at
			}
		}
		if start == 0 || window >= turnsTailMax {
			return time.Time{}
		}
		window *= 4
		if window > turnsTailMax {
			window = turnsTailMax
		}
	}
	return time.Time{}
}

// lastLineTime is the time of the last line of [from, to) that has one and is not
// a queued message.
func lastLineTime(f *os.File, sc recScope, from, to int64) time.Time {
	r := bufio.NewReaderSize(io.NewSectionReader(f, from, to-from), 64<<10)
	var last time.Time
	for {
		line, _, complete, _ := readBoundedLine(r, recordEntryLineLimit)
		if !complete {
			return last
		}
		if line == nil {
			continue
		}
		_, ts, queued := classifyRecordLineQ(line, recScope{conv: sc.conv, agent: sc.agent})
		if ts.IsZero() || queued {
			continue
		}
		last = ts
	}
}

// tailScan reads the most recent part of one file: a window back from the end,
// widened until it holds enough or reaches the start or the ceiling.
func tailScan(f *os.File, size int64, sc recScope, limit int, lookup idLookback) (recScan, error) {
	window := turnsTailStart
	for {
		start := size - window
		if start < 0 {
			start = 0
		}
		start, err := alignToLine(f, start)
		if err != nil {
			return recScan{}, err
		}
		out, err := scanRecordSource(f, sc, start, 0, size, 0)
		if err != nil {
			return recScan{}, err
		}
		if out, err = dropPriorIDs(f, out, lookup); err != nil {
			return recScan{}, err
		}
		if out.visible() >= limit || start == 0 || window >= turnsTailMax {
			return out, nil
		}
		window *= 4
		if window > turnsTailMax {
			window = turnsTailMax
		}
	}
}

// indexReach is one source's part of a page of `limit` as its index says it
// (muster #651, #898): the entries before `end` and before the cursor `cut`. nil
// means the index cannot answer and the source is read the plain way.
func indexReach(ix *recIndexStore, session string, rd *recRead, end int64, cut *recKey, limit int) *recReach {
	if ix == nil || session == "" {
		return nil
	}
	r, ok := ix.reach(session, rd.src.id, rd.src.path, rd.f, rd.size, end, cut, limit)
	if !ok {
		return nil
	}
	return &r
}

// eachSource runs scan for each of a page's n sources, a few at a time (muster
// #898): they are separate files, and a page taken from many of them decodes many
// lines. It returns the first error in source order. A panic in a worker is
// raised again here, on the caller's goroutine, where it is handled as one in a
// scan run inline would be.
func eachSource(n int, scan func(i int) error) error {
	errs := make([]error, n)
	var (
		next     atomic.Int64
		panicked atomic.Pointer[any]
		wg       sync.WaitGroup
	)
	for range min(n, recordScanWorkers, runtime.GOMAXPROCS(0)) {
		wg.Go(func() {
			defer func() {
				if p := recover(); p != nil {
					panicked.CompareAndSwap(nil, &p)
				}
			}()
			for i := int(next.Add(1)) - 1; i < n; i = int(next.Add(1)) - 1 {
				errs[i] = scan(i)
			}
		})
	}
	wg.Wait()
	if p := panicked.Load(); p != nil {
		panic(*p)
	}
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// scanTail reads the newest page's part of every source. With the indexes each
// is read from the offset the page as a whole needs of it (pageStarts), in one
// scan; a source with no index is read the plain way. Over-inclusion is
// harmless: selectTail keeps only the last `limit`.
func scanTail(reads []*recRead, limit int, session string, ix *recIndexStore) ([]recScan, error) {
	reaches := make([]*recReach, len(reads))
	for i, rd := range reads {
		reaches[i] = indexReach(ix, session, rd, rd.size, nil, limit)
	}
	starts := pageStarts(reaches, limit)
	scans := make([]recScan, len(reads))
	err := eachSource(len(reads), func(i int) (err error) {
		rd := reads[i]
		lookup := indexedLookback(ix, session, rd.src.id, rd.src.path, envelopeID)
		scans[i], err = scanTailFrom(rd, reaches[i], starts[i], limit, lookup)
		return err
	})
	if err != nil {
		return nil, err
	}
	return scans, nil
}

// scanTailFrom is one source of scanTail. The index is a hint, never an
// authority: a scan that holds fewer slots than the index said widens the plain
// way (tailScan).
func scanTailFrom(rd *recRead, reach *recReach, st recStart, limit int, lookup idLookback) (recScan, error) {
	if reach == nil {
		return tailScan(rd.f, rd.size, rd.sc, limit, lookup)
	}
	// A concurrent read may have carried the index past this read's size; its
	// covered offset then says nothing about where this read ends.
	current := reach.covered <= rd.size
	switch {
	case st.none && current:
		return recScan{consumed: reach.covered}, nil
	case st.none:
		return tailScan(rd.f, rd.size, rd.sc, limit, lookup)
	case st.older && current:
		// Every entry is older than the page: nothing is read, and `from` says
		// there is something behind it.
		return recScan{from: reach.covered, consumed: reach.covered}, nil
	case st.older:
		return tailScan(rd.f, rd.size, rd.sc, limit, lookup)
	}
	out, err := scanRecordSource(rd.f, rd.sc, st.from, 0, rd.size, 0)
	if err != nil {
		return recScan{}, err
	}
	if out, err = dropPriorIDs(rd.f, out, lookup); err != nil {
		return recScan{}, err
	}
	if out.visible() >= st.need || st.from == 0 {
		return out, nil
	}
	return tailScan(rd.f, rd.size, rd.sc, limit, lookup)
}

// resolveOrphans finds the call of each orphan result in the file before it and
// completes the pair. A result is attached only to a call with exactly its id,
// found in this file, recorded before it, with no other result for that id
// between them. An orphan for which that does not hold is left unresolved and the
// page omits it: a result is never attached to a call it was not for.
func resolveOrphans(f *os.File, sc recScope, orphans []*recItem) error {
	if len(orphans) == 0 {
		return nil
	}
	want := map[string][]*recItem{}
	minStart, maxStart := orphans[0].lineStart, orphans[0].lineStart
	ids := make([][]byte, 0, len(orphans))
	for _, o := range orphans {
		if _, seen := want[o.res.id]; !seen {
			ids = append(ids, []byte(o.res.id))
		}
		want[o.res.id] = append(want[o.res.id], o)
		if o.lineStart < minStart {
			minStart = o.lineStart
		}
		if o.lineStart > maxStart {
			maxStart = o.lineStart
		}
	}

	type foundCall struct {
		msg fleet.RecordMessage
		pos recPos
	}
	var (
		calls   map[string]foundCall
		results map[string][]recPos
	)
	window := turnsTailStart
	for {
		ws := minStart - window
		if ws < 0 {
			ws = 0
		}
		ws, err := alignToLine(f, ws)
		if err != nil {
			return err
		}
		calls, results = map[string]foundCall{}, map[string][]recPos{}
		if maxStart > ws {
			r := bufio.NewReaderSize(io.NewSectionReader(f, ws, maxStart-ws), 64<<10)
			pos := ws
			for {
				line, n, complete, rerr := readBoundedLine(r, recordEntryLineLimit)
				if !complete {
					if rerr != nil && !errors.Is(rerr, io.EOF) {
						return rerr
					}
					break
				}
				lineStart := pos
				pos += int64(n)
				if line == nil || !containsAnyID(line, ids) {
					continue
				}
				entries, _ := classifyRecordLine(line, recScope{conv: sc.conv, agent: sc.agent})
				for i, ent := range entries {
					at := recPos{off: lineStart, k: i}
					switch ent.kind {
					case recCall:
						if _, wanted := want[ent.msg.Tool.ID]; wanted {
							if _, have := calls[ent.msg.Tool.ID]; !have {
								m := ent.msg
								m.Parent = sc.parent
								calls[ent.msg.Tool.ID] = foundCall{msg: m, pos: at}
							}
						}
					case recResult:
						if c, have := calls[ent.res.id]; have && c.pos.less(at) {
							results[ent.res.id] = append(results[ent.res.id], at)
						}
					}
				}
			}
		}
		if len(calls) >= len(want) || ws == 0 || window >= turnsTailMax {
			break
		}
		window *= 4
		if window > turnsTailMax {
			window = turnsTailMax
		}
	}

	for id, group := range want {
		c, ok := calls[id]
		if !ok {
			continue
		}
		for _, o := range group {
			here := recPos{off: o.lineStart, k: o.idx}
			if !c.pos.less(here) {
				continue
			}
			dup := false
			for _, rp := range results[id] {
				if rp.less(here) {
					dup = true
				}
			}
			if dup {
				continue
			}
			o.msg = completeCall(c.msg, o.res)
			o.resolved = true
		}
	}
	return nil
}

func containsAnyID(line []byte, ids [][]byte) bool {
	for _, id := range ids {
		if bytes.Contains(line, id) {
			return true
		}
	}
	return false
}

// completeCall folds a result into a call's message. The message keeps the call's
// own time: an update is the same entry, finished, and sits where the call sat.
func completeCall(call fleet.RecordMessage, res recResultData) fleet.RecordMessage {
	t := *call.Tool
	t.Result = res.text
	t.Status = fleet.RecordToolCompleted
	if res.isError {
		t.Status = fleet.RecordToolError
	}
	call.Tool = &t
	call.Truncated = call.Truncated || res.truncated
	return call
}

// ---------------------------------------------------------------------------
// Reading a page

// recRead is one source in one read.
type recRead struct {
	src  recSource
	f    *os.File
	size int64
	sc   recScope
}

// itemRef names one item of one source's scan.
type itemRef struct{ s, i int }

// readRecord answers one query against one conversation file. Split from Record
// so the reading — the part that holds the boundary — is testable without a
// multiplexer.
func readRecord(path, since string, limit int) (fleet.RecordPage, error) {
	return readRecordAt(path, since, limit, time.Now())
}

func readRecordAt(path, since string, limit int, now time.Time) (fleet.RecordPage, error) {
	return readRecordAtIdx(path, since, limit, now, "", nil)
}

// readRecordAtIdx is readRecordAt with the session's indexes (muster #651,
// #898): session names them and ix, when non-nil, lets a newest page read each
// file from where the index says the entries the page will take begin instead of
// widening a tail window from its end. A nil session or index is the plain read.
//
// links, when given, names the entries this service delivered (muster #738).
func readRecordAtIdx(path, since string, limit int, now time.Time, session string, ix *recIndexStore, links ...*recLinks) (fleet.RecordPage, error) {
	conv := strings.TrimSuffix(filepath.Base(path), ".jsonl")

	f, err := os.Open(path)
	if err != nil {
		return fleet.RecordPage{}, fmt.Errorf("%w: %v", fleet.ErrNoTurnRecord, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return fleet.RecordPage{}, fmt.Errorf("%w: %v", fleet.ErrNoTurnRecord, err)
	}

	// muster #738: end is short of the file's size while a send in flight has not
	// said which line its message became.
	var ls *recLinks
	if len(links) > 0 {
		ls = links[0]
	}
	end := ls.end(info.Size())

	var cur recCursor
	if since != "" {
		if cur, err = parseRecordCursor(since, conv); err != nil {
			return fleet.RecordPage{}, err
		}
		if cur.main.off > info.Size() {
			return fleet.RecordPage{}, fmt.Errorf(
				"%w: the cursor points past the end of this session's record (it was truncated or replaced since); read without `since` to start again",
				fleet.ErrAmbiguousTarget)
		}
		if recordNothingNew(path, end, cur) {
			// Nothing has been appended since the cursor: the page is empty, and
			// the same cursor is handed back. The full scan — every sub-task
			// sidecar, every followed file — is skipped (muster #652).
			return fleet.RecordPage{Messages: []fleet.RecordMessage{}, Next: since, Format: fleet.RecordFormat}, nil
		}
	}

	if since != "" && ix != nil && session != "" {
		// A cursor read keeps the index's remembered ids current: the refresh
		// reads the head fingerprint and only the bytes appended, and lets
		// dropPriorIDs answer from ids instead of reading the file back (muster
		// #851).
		ix.refresh(session, path, f, end)
	}
	mainLookup := indexedLookback(ix, session, "", path, envelopeID)

	reads := []*recRead{{src: recSource{path: path}, f: f, size: end}}
	reads[0].sc = reads[0].src.scope(conv)
	ls.read()
	reads[0].sc.links = ls

	// Which sub-task files this read follows. Their sidecars are read only for the
	// ones that survive this choice.
	cands := listSubTaskFiles(path)
	if since == "" {
		// The most recent sub-tasks only: there is no backward paging, so what
		// matters is the tail and what follows it.
		sort.SliceStable(cands, func(i, j int) bool { return cands[i].mtime.After(cands[j].mtime) })
		if len(cands) > recordSourcesMax {
			cands = cands[:recordSourcesMax]
		}
	}
	var subs []recSource
	for _, c := range cands {
		if since != "" && !cur.legacy {
			if _, named := cur.subs[c.id]; !named && c.mtime.Before(cur.water) {
				continue // finished before the cursor was issued, and consumed
			}
		}
		if s, ok := loadSubTask(subTaskDir(path), c.id); ok {
			subs = append(subs, s)
		}
	}
	// One order of sources for every read, so the tie-break between entries of the
	// same instant (the conversation first, then by sub-task id) is the one a
	// backward read cuts by (muster #529).
	sort.SliceStable(subs, func(i, j int) bool { return subs[i].id < subs[j].id })
	startPos := map[string]recPos{}
	water := cur.water
	for _, s := range subs {
		pos, read := subTaskStart(s, cur, since != "", water)
		if !read {
			continue
		}
		sf, err := os.Open(s.path)
		if err != nil {
			continue
		}
		defer sf.Close()
		sfi, err := sf.Stat()
		if err != nil || !sfi.Mode().IsRegular() {
			continue
		}
		if pos.off == -1 { // follow from the end
			pos = recPos{off: sfi.Size()}
		}
		if pos.off > sfi.Size() { // replaced since: its new content is all new
			pos = recPos{}
		}
		startPos[s.id] = pos
		rd := &recRead{src: s, f: sf, size: sfi.Size()}
		rd.sc = s.scope(conv)
		reads = append(reads, rd)
	}

	// Scan.
	var scans []recScan
	if since == "" {
		// Each file is read from where the indexes say the page begins in it
		// (muster #651, #898).
		if scans, err = scanTail(reads, limit, session, ix); err != nil {
			return fleet.RecordPage{}, err
		}
	} else {
		for ri, rd := range reads {
			var scan recScan
			if ri == 0 {
				scan, err = forwardScan(rd, cur.main, limit, mainLookup)
			} else {
				scan, err = forwardScan(rd, startPos[rd.src.id], limit, nil)
			}
			if err != nil {
				return fleet.RecordPage{}, err
			}
			scans = append(scans, scan)
		}
	}

	// Select what the page holds.
	var order []itemRef
	if since == "" {
		order = selectTail(scans, limit)
	} else {
		order = selectForward(scans, limit)
	}
	taken := make([]map[int]bool, len(scans))
	for i := range taken {
		taken[i] = map[int]bool{}
	}
	for _, ref := range order {
		taken[ref.s][ref.i] = true
	}

	msgs, err := foldPage(reads, scans, order)
	if err != nil {
		return fleet.RecordPage{}, err
	}

	// The cursor: where each source is now.
	var main recPos
	var listed []recListed
	for si, rd := range reads {
		var pos recPos
		if since == "" || len(scans[si].items) == 0 || nextUntaken(scans[si], taken[si]) < 0 {
			pos = recPos{off: scans[si].consumed}
		} else {
			it := scans[si].items[nextUntaken(scans[si], taken[si])]
			pos = recPos{off: it.lineStart, k: it.idx}
		}
		if si == 0 {
			main = pos
			continue
		}
		if rd.src.mtime.After(now.Add(-recordWatermarkSlack)) || !rd.src.finished || pos.off < rd.size || pos.k > 0 {
			listed = append(listed, recListed{id: rd.src.id, pos: pos, mtime: rd.src.mtime})
		}
	}
	page := fleet.RecordPage{Messages: msgs, Next: recordCursor(conv, main, now, listed), Format: fleet.RecordFormat}
	if since == "" {
		older := len(cands) > recordSourcesMax // sub-tasks left out of this read
		page.Prev, older = olderOfTail(conv, reads, scans, order, end, older)
		page.HasOlder = &older
	}
	return page, nil
}

// recordNothingNew reports whether a `since` read has nothing to return: the
// conversation is exactly where the cursor left it and every sub-task file is
// either named by the cursor and fully consumed, or finished before the cursor's
// watermark (muster #652). It answers from a stat of the conversation file and a
// listing of the sub-task directory, and opens no sub-task sidecar. A false
// answer only means the full read runs: it is never wrong to say "not sure".
//
// The rules are subTaskStart's, read for emptiness. A named sub-task is consumed
// when its file is exactly the cursor's position and no entry of its last line
// is left. An unnamed one older than the watermark was finished and consumed
// before the cursor was issued.
//
// Two cases answer false even though nothing has been appended, because only a
// full read can advance the cursor past them, and an empty answer would leave
// the cursor stuck there and lose what arrives next (muster #652 rework):
//
//   - A first-version cursor names no sub-task. A full read follows each from
//     its end and names the ones still being written; answering empty here would
//     follow every growing sub-task from its end again on each poll, so a line
//     appended after the cursor was issued would never be delivered.
//   - A sub-task the cursor does not name whose file time is not before the
//     watermark. A full read follows it from its end (or, if it began after the
//     cursor, from its start) and names it; saying "nothing new" would leave it
//     unnamed, and a line appended to it later would be skipped for good.
func recordNothingNew(convPath string, size int64, cur recCursor) bool {
	if cur.main.k != 0 || cur.main.off != size {
		return false // the conversation grew, or a line's entries are still owed
	}
	if cur.legacy {
		// A first-version cursor says nothing of sub-tasks: a full read follows
		// each from its end, names the growing ones, and upgrades the cursor.
		return false
	}
	for _, c := range listSubTaskFiles(convPath) {
		if p, named := cur.subs[c.id]; named {
			if c.size != p.off || p.k != 0 {
				return false // the cursor left entries of this sub-task unread
			}
			continue
		}
		if c.mtime.Before(cur.water) {
			continue // finished before the cursor was issued, and consumed
		}
		return false // not named and not old: the full read follows it, and names it
	}
	return true
}

// foldPage turns the items a page took into its messages: each taken result is
// folded into its taken call, and a result whose call the page does not hold is
// resolved against the file before it (a result is served as its completed call,
// so a page boundary never splits a pair: the call goes out only with its
// result, or running when the record holds none).
func foldPage(reads []*recRead, scans []recScan, order []itemRef) ([]fleet.RecordMessage, error) {
	taken := make([]map[int]bool, len(scans))
	for i := range taken {
		taken[i] = map[int]bool{}
	}
	for _, ref := range order {
		taken[ref.s][ref.i] = true
	}
	orphans := make([][]*recItem, len(scans))
	for _, ref := range order {
		it := &scans[ref.s].items[ref.i]
		switch {
		case it.hidden && taken[ref.s][it.into]:
			c := &scans[ref.s].items[it.into]
			c.msg = completeCall(c.msg, it.res)
		case it.hidden:
			// Its call is before the page: served as the completed call, here,
			// as a result whose call lies outside the read is (muster #529).
			it.hidden, it.orphan = false, true
			orphans[ref.s] = append(orphans[ref.s], it)
		case it.orphan:
			orphans[ref.s] = append(orphans[ref.s], it)
		}
	}
	for si, group := range orphans {
		if err := resolveOrphans(reads[si].f, reads[si].sc, group); err != nil {
			return nil, err
		}
	}
	msgs := make([]fleet.RecordMessage, 0, len(order))
	for _, ref := range order {
		it := scans[ref.s].items[ref.i]
		if it.hidden || (it.orphan && !it.resolved) {
			continue
		}
		msgs = append(msgs, it.msg)
	}
	return msgs, nil
}

// forwardScan reads one source from a cursor position: up to scanMax bytes, and
// until it holds a page's worth.
func forwardScan(rd *recRead, pos recPos, limit int, lookup idLookback) (recScan, error) {
	to := rd.size
	if rd.size-pos.off > turnsScanMax {
		to = pos.off + turnsScanMax
	}
	scan, err := scanRecordSource(rd.f, rd.sc, pos.off, pos.k, to, limit)
	if err != nil {
		return recScan{}, err
	}
	return dropPriorIDs(rd.f, scan, lookup)
}

// subTaskStart says whether a sub-task file is read in this read, and from where.
// read false means it is not read and not carried. A position with off -1 means
// "from the end of the file as it is now".
//
// A cursor names the sub-tasks it needs to: those still being written, those
// unread, and those written within its watermark. A file it does not name is
// either one that finished before the watermark (done) or one the cursor has
// never seen: its first line, which never changes, says which.
func subTaskStart(s recSource, cur recCursor, forward bool, water time.Time) (recPos, bool) {
	if !forward {
		return recPos{}, true // a tail read reads the tail of each; the scan places it
	}
	if p, ok := cur.subs[s.id]; ok {
		return p, true
	}
	if cur.legacy {
		return recPos{off: -1}, true // an older cursor says nothing of sub-tasks: follow from now
	}
	if s.mtime.Before(water) {
		return recPos{}, false // finished before the cursor was issued, and consumed
	}
	if first, ok := firstTimestamp(s.path); ok && first.After(water) {
		return recPos{}, true // began after the cursor was issued: all of it is new
	}
	return recPos{off: -1}, true // older than the cursor and not named by it: follow from now
}

// selectForward takes the next `limit` visible items across the scans in the
// order of their times (ties: the conversation file first, then by source). A
// result that completes a call already taken is free: it takes no room on the
// page.
func selectForward(scans []recScan, limit int) []itemRef {
	next := make([]int, len(scans))
	var order []itemRef
	visible := 0
	for {
		for s := range scans {
			for next[s] < len(scans[s].items) && scans[s].items[next[s]].hidden {
				order = append(order, itemRef{s, next[s]})
				next[s]++
			}
		}
		if visible >= limit {
			break
		}
		best := -1
		for s := range scans {
			if next[s] >= len(scans[s].items) {
				continue
			}
			if best < 0 || scans[s].items[next[s]].sortAt.Before(scans[best].items[next[best]].sortAt) {
				best = s
			}
		}
		if best < 0 {
			break
		}
		order = append(order, itemRef{best, next[best]})
		next[best]++
		visible++
	}
	return order
}

// selectTail merges every scan in time order and takes the last `limit` entries
// of the page, counting a call with its result as one.
func selectTail(scans []recScan, limit int) []itemRef {
	next := make([]int, len(scans))
	var all []itemRef
	for {
		best := -1
		for s := range scans {
			if next[s] >= len(scans[s].items) {
				continue
			}
			if best < 0 || scans[s].items[next[s]].sortAt.Before(scans[best].items[next[best]].sortAt) {
				best = s
			}
		}
		if best < 0 {
			break
		}
		all = append(all, itemRef{best, next[best]})
		next[best]++
	}
	// A result whose call the page does not reach is served as the completed call
	// (foldPage), so it takes a place on the page; one whose call is reached is
	// folded into it and takes none. The result is counted when met, and given back
	// when its call is (muster #529).
	cut, v := len(all), 0
	owed := map[itemRef]bool{}
	for cut > 0 && v < limit {
		cut--
		ref := all[cut]
		it := scans[ref.s].items[ref.i]
		v++
		if it.hidden {
			owed[itemRef{ref.s, it.into}] = true
		} else if owed[ref] {
			v--
		}
	}
	return all[cut:]
}

// nextUntaken is the index of the first item of a scan the page did not take, or
// -1 when it took them all.
func nextUntaken(s recScan, taken map[int]bool) int {
	for i := range s.items {
		if !taken[i] {
			return i
		}
	}
	return -1
}
