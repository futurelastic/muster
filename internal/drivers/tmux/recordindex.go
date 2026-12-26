package tmux

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/futurelastic/muster/internal/privfs"
	"github.com/futurelastic/muster/internal/state"
)

// An append-only offset index per conversation (muster #651).
//
// docs/adr/442-… is the reader's argument; this file is a cache beside it. A
// newest page and a `before=` page (recordsources.go's tailScan, recordback.go's
// backScan) begin with a window of turnsTailStart bytes and widen it by four up
// to turnsTailMax, rescanning from the window start each time; on a record of
// tens of megabytes a single page therefore reads many times the bytes it
// returns, and reading it backward from a cursor does so on every page of a long
// session.
//
// The record is append-only. Every place a page could begin is fixed once the
// line before it is written, so the byte offset of each visible entry, and
// whether each tool call has a result recorded later, can be remembered and
// grown from the last read instead of measured again. The index is Muster's own
// (the state directory, never beside the runtime's file, which the runtime
// rewrites).
//
// The index is a HINT and never an authority. It chooses only the offset a scan
// begins at; the scan itself (scanRecordSource) and the filters that follow it
// (selectTail, filterBefore, dropAhead) still decide what a page holds. An index
// that cannot be read, does not match the file, or fails to find enough entries
// costs the plain widening read and nothing else. Over-inclusion is always safe
// (selectTail keeps the last `limit`, backKeep keeps the first after the
// cursor); under-inclusion is caught by the caller's `visible() < limit` check
// and falls back.

const (
	// recordIndexDirName is the directory under the state directory the per
	// conversation indexes live in.
	recordIndexDirName = "record-index"

	// recordIndexGrace is how stale an index with no live session may be before
	// a sweep removes it, as statusLineDirGrace is for the relay directories.
	recordIndexGrace = 10 * time.Minute

	// recordIndexSweepEvery is the least time between two sweeps of the index
	// directory, so an ordinary List does not read it every pass.
	recordIndexSweepEvery = time.Minute

	// recIndexVersion lets a later on-disk shape be told from this one. v2 added
	// HeadLen, so a head fingerprint records how many bytes it covers (muster
	// #690). v3 added IDs, each row uuid's first line offset (muster #851).
	recIndexVersion = 3

	// recIndexHeadBytes is how much of the head of the file is fingerprinted.
	// Enough to tell a replaced file from an appended one without reading it
	// whole.
	recIndexHeadBytes = 64 << 10

	// recordIndexPersistBytes is how much a conversation may grow before the
	// in-memory index is written back. The disk copy is a starting point across
	// restarts, never the live index, so it may lag; bounding the lag keeps a
	// restart from rescanning an unbounded tail.
	recordIndexPersistBytes = 4 << 20
)

// errRecIndexUnavailable means this file cannot be fingerprinted at all: the
// index cannot be trusted to describe it, so the caller uses the plain reader.
var errRecIndexUnavailable = errors.New("record index: file cannot be fingerprinted")

// recIndexEntry is one classified place of one conversation, in file order.
type recIndexEntry struct {
	// Off is the byte offset of the line the entry sits on.
	Off int64 `json:"off"`
	// K is which entry of that line, as the cursor counts entries.
	K int `json:"k,omitempty"`
	// Kind is the recEntryKind, as an int so the wire stays small.
	Kind int `json:"kind"`
	// At is keyAt of the entry's sort time: the place the merge order puts it.
	At int64 `json:"at"`
	// Pair is true for a tool call whose result was recorded later, so the pair
	// takes one page slot at the result's place and the call's own place takes
	// none.
	Pair bool `json:"pair,omitempty"`
}

// recOpenCall is a tool call still without a result as of the indexed size.
type recOpenCall struct {
	ID  string `json:"id"`
	Idx int    `json:"idx"`
}

// recIndex is one conversation's index. Session and Path name the file it was
// built for; Size is the offset of the last complete line it covers; Head
// fingerprints the file's start, so a replaced file rebuilds.
type recIndex struct {
	Version int    `json:"v"`
	Session string `json:"session"`
	Path    string `json:"path"`
	Size    int64  `json:"size"`
	Head    string `json:"head,omitempty"`
	// HeadLen is how many bytes Head covers (capped at recIndexHeadBytes). It is
	// stored so an append is told from a replacement by the same prefix: an append
	// leaves the first HeadLen bytes alone, and a record under the window would
	// otherwise rehash a longer prefix on every append and rebuild each time
	// (muster #690).
	HeadLen int64           `json:"headLen,omitempty"`
	PriorAt int64           `json:"priorAt"`
	PriorOK bool            `json:"priorOK,omitempty"`
	Entries []recIndexEntry `json:"entries,omitempty"`
	Open    []recOpenCall   `json:"open,omitempty"`
	// IDs maps each row uuid to the offset of the first line that carried it
	// (muster #851): one uuid is one message, so a later read knows which ids
	// already occurred before its window without reading the file back.
	IDs map[string]int64 `json:"ids,omitempty"`

	// loaded is true once the first refresh has looked on disk, so the disk copy
	// is read once and not on every read.
	loaded bool
	// persisted is the Size last written to disk, so the growth since then
	// bounds how often the index is written back.
	persisted int64
	// mu serialises refresh and lookup of one conversation's index. Held across
	// a scan of the file, so two reads of one conversation run in turn while
	// reads of different ones run in parallel.
	mu sync.Mutex
}

// recIndexStore holds the indexes of the sessions this driver has read, and the
// directory their on-disk copies live in. A nil *recIndexStore is a driver with
// no state directory: every lookup reports unavailable and the reader falls back.
type recIndexStore struct {
	dir string
	mu  sync.Mutex
	mem map[string]*recIndex
}

// newRecIndexStore builds the store for a driver's state store, or nil when
// there is none (running without durable state is a legitimate configuration).
func newRecIndexStore(st *state.Store) *recIndexStore {
	if st == nil || st.Dir() == "" {
		return nil
	}
	return &recIndexStore{dir: filepath.Join(st.Dir(), recordIndexDirName), mem: map[string]*recIndex{}}
}

// recordIndexPathFor is one session's on-disk index, named by a hash of the
// session id for the reason the sandbox's and the relay's directories are: the
// id is not a filesystem name.
func recordIndexPathFor(root, session string) string {
	sum := sha256.Sum256([]byte(session))
	return filepath.Join(root, "s-"+hex.EncodeToString(sum[:])[:24]+".json")
}

// get returns the (possibly empty) in-memory index of a session, creating it if
// this is the first time the session is read.
func (s *recIndexStore) get(session string) *recIndex {
	s.mu.Lock()
	defer s.mu.Unlock()
	ix := s.mem[session]
	if ix == nil {
		ix = &recIndex{Session: session}
		s.mem[session] = ix
	}
	return ix
}

// tailStart returns where a newest-page scan of `limit` visible entries should
// begin, or false when the index cannot answer.
func (s *recIndexStore) tailStart(session, path string, f *os.File, size int64, limit int) (int64, bool) {
	ix := s.get(session)
	ix.mu.Lock()
	defer ix.mu.Unlock()
	if err := s.refreshLocked(ix, path, f, size); err != nil {
		return 0, false
	}
	return tailStartOf(ix.Entries, size, limit)
}

// beforeStart returns where a `before=` scan of `limit` visible entries should
// begin: entries before `end`, before the cursor key `cut`, or false when the
// index cannot answer.
func (s *recIndexStore) beforeStart(session, path string, f *os.File, size, end int64, cut recKey, limit int) (int64, bool) {
	ix := s.get(session)
	ix.mu.Lock()
	defer ix.mu.Unlock()
	if err := s.refreshLocked(ix, path, f, size); err != nil {
		return 0, false
	}
	return beforeStartOf(ix.Entries, end, cut, limit)
}

// refresh brings one index up to at least `size` and reports whether it could.
func (s *recIndexStore) refresh(session, path string, f *os.File, size int64) bool {
	if s == nil || session == "" {
		return false
	}
	ix := s.get(session)
	ix.mu.Lock()
	defer ix.mu.Unlock()
	return s.refreshLocked(ix, path, f, size) == nil
}

// idsBefore reports which of ids first occur on a line before `before` in a
// conversation's index, and whether the index can answer for that place: it must
// be loaded, current for this path, and cover at least `before` (muster #851).
// A false answer costs the caller the bounded plain lookback.
func (s *recIndexStore) idsBefore(session, path string, before int64, ids []string) (map[string]bool, bool) {
	if s == nil || session == "" {
		return nil, false
	}
	ix := s.get(session)
	ix.mu.Lock()
	defer ix.mu.Unlock()
	if !ix.loaded || ix.Version != recIndexVersion || ix.Path != path || ix.Size < before {
		return nil, false
	}
	found := map[string]bool{}
	for _, id := range ids {
		if off, ok := ix.IDs[id]; ok && off < before {
			found[id] = true
		}
	}
	return found, true
}

// refreshLocked brings one index up to at least `size`. It holds the disk copy
// once, then extends from the last covered offset; a shorter or differently
// headed file is rebuilt from the start. A rebuild is the only time the index is
// written back soon after, so it does not cost a write per read.
//
// `size` was read from the caller's own Stat before it waited for this lock, so
// a concurrent read of the same growing record may already have carried the
// index past it. An index larger than `size` is not by itself a truncation: the
// file is re-statted under the lock and the index is kept when the file is still
// at least as long and its head is unchanged. Only a file that really is shorter
// is rebuilt (muster #690).
func (s *recIndexStore) refreshLocked(ix *recIndex, path string, f *os.File, size int64) error {
	// The file as it is under the lock, which may be longer than the caller saw.
	fileSize := size
	if ix.Size > size {
		if fi, err := f.Stat(); err == nil {
			fileSize = fi.Size()
		}
	}
	if !ix.loaded {
		ix.loaded = true
		if d, ok := s.readDisk(ix.Session); ok {
			if d.Version == recIndexVersion && d.Session == ix.Session && d.Path == path &&
				d.Size <= fileSize && headMatches(f, d.Head, d.HeadLen) {
				ix.adopt(d)
			}
		}
	}
	rebuild := ix.Version != recIndexVersion || ix.Path != path
	if !rebuild && fileSize < ix.Size {
		rebuild = true // the file is shorter than the index covers: it was cut
	}
	if !rebuild && !headMatches(f, ix.Head, ix.HeadLen) {
		rebuild = true // a different file now sits at this path
	}
	if rebuild {
		ix.reset(path)
	}
	if ix.Size < fileSize {
		if err := extendRecIndex(f, ix, fileSize); err != nil {
			return err
		}
	}
	// Keep the fingerprint covering as much of the file as the window allows, so
	// a record under the window stops rehashing a longer prefix (and rebuilding)
	// on every append, and a replaced one is still told once it outgrows a short
	// first window.
	if fileSize > ix.HeadLen || ix.Head == "" {
		head, headLen, ok := headFor(f, fileSize)
		if !ok {
			return errRecIndexUnavailable
		}
		ix.Head, ix.HeadLen = head, headLen
	}
	if ix.persisted == 0 || fileSize-ix.persisted >= recordIndexPersistBytes {
		s.writeDisk(ix)
		ix.persisted = fileSize
	}
	return nil
}

// reset makes the index describe a file from the start. It keeps mu and loaded,
// which are this process's, not the file's. Head and HeadLen are left to the
// refresh that follows an extend, so the fingerprint always covers the offset
// the index ends up at.
func (ix *recIndex) reset(path string) {
	ix.Version = recIndexVersion
	ix.Path = path
	ix.Head = ""
	ix.HeadLen = 0
	ix.Size = 0
	ix.PriorAt = 0
	ix.PriorOK = false
	ix.Entries = nil
	ix.Open = nil
	ix.IDs = nil
	ix.persisted = 0
}

// adopt takes the fields of a disk copy. mu and loaded stay this process's.
func (ix *recIndex) adopt(d *recIndex) {
	ix.Version = d.Version
	ix.Path = d.Path
	ix.Head = d.Head
	ix.HeadLen = d.HeadLen
	ix.Size = d.Size
	ix.PriorAt = d.PriorAt
	ix.PriorOK = d.PriorOK
	ix.Entries = d.Entries
	ix.Open = d.Open
	ix.IDs = d.IDs
	ix.persisted = d.Size
}

// headFor fingerprints the first n bytes of a file and reports how many bytes
// that is, capped at recIndexHeadBytes. ok is false when n is not positive or the
// bytes cannot be read (a file shorter than n, or an I/O error). ReadAt is used
// so the file's own offset is not consulted.
func headFor(f *os.File, n int64) (string, int64, bool) {
	if n <= 0 {
		return "", 0, false
	}
	if n > recIndexHeadBytes {
		n = recIndexHeadBytes
	}
	buf := make([]byte, n)
	if _, err := f.ReadAt(buf, 0); err != nil {
		return "", 0, false
	}
	sum := sha256.Sum256(buf)
	return hex.EncodeToString(sum[:]), n, true
}

// headMatches reports whether the file still begins with the bytes a fingerprint
// covers. A length of zero (a fresh index) cannot match.
func headMatches(f *os.File, head string, headLen int64) bool {
	if head == "" || headLen <= 0 {
		return false
	}
	h, _, ok := headFor(f, headLen)
	return ok && h == head
}

// extendRecIndex classifies every complete line of [ix.Size, to) and appends
// their entries. It pairs a call with a later result of the same id, carrying
// the calls still open at ix.Size so a result of this segment completes a call
// of the last. Nothing is committed unless the whole segment reads: a partial
// scan leaves the index exactly as it was, and the caller falls back.
func extendRecIndex(f *os.File, ix *recIndex, to int64) error {
	if to <= ix.Size {
		return nil
	}
	base := len(ix.Entries)
	sc := recScope{conv: strings.TrimSuffix(filepath.Base(ix.Path), ".jsonl")}
	r := bufio.NewReaderSize(io.NewSectionReader(f, ix.Size, to-ix.Size), 64<<10)

	open := map[string]int{}
	for _, c := range ix.Open {
		open[c.ID] = c.Idx
	}
	prior := time.Time{}
	if ix.PriorOK {
		prior = time.Unix(0, ix.PriorAt).UTC()
	}
	var added []recIndexEntry
	var paired []int
	newIDs := map[string]int64{}
	pos := ix.Size
	priorAt, priorOK := ix.PriorAt, ix.PriorOK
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
		if line == nil {
			continue // over the line limit: drained and skipped, never half-parsed
		}
		entries, ts, queued := classifyRecordLineQ(line, sc)
		if len(entries) > 0 && entries[0].id != "" {
			if _, seen := ix.IDs[entries[0].id]; !seen {
				if _, staged := newIDs[entries[0].id]; !staged {
					newIDs[entries[0].id] = lineStart
				}
			}
		}
		if queued {
			// Its own time is when it was sent; the entry sits at the time of the
			// nearest earlier line that has one (see classifyQueued, timeBefore).
			// The scan carries that time from the index's own seed instead of
			// reading back for it.
			if len(entries) > 0 && !prior.IsZero() {
				ts = prior
			}
		} else if !ts.IsZero() {
			prior = ts
			priorAt, priorOK = ts.UnixNano(), true
		}
		for i, ent := range entries {
			e := recIndexEntry{Off: lineStart, K: i, Kind: int(ent.kind), At: keyAt(ts)}
			switch ent.kind {
			case recCall:
				if _, dup := open[ent.msg.Tool.ID]; !dup {
					open[ent.msg.Tool.ID] = base + len(added)
				}
			case recResult:
				if ci, ok := open[ent.res.id]; ok {
					paired = append(paired, ci)
					delete(open, ent.res.id)
				}
			}
			added = append(added, e)
		}
	}
	ix.Entries = append(ix.Entries, added...)
	if len(newIDs) > 0 {
		if ix.IDs == nil {
			ix.IDs = map[string]int64{}
		}
		for id, off := range newIDs {
			ix.IDs[id] = off
		}
	}
	for _, ci := range paired {
		if ci >= 0 && ci < len(ix.Entries) {
			ix.Entries[ci].Pair = true
		}
	}
	ix.Size = pos
	ix.PriorAt, ix.PriorOK = priorAt, priorOK
	ix.Open = openCalls(open)
	return nil
}

// openCalls is the still-open calls as a sorted slice, so the on-disk bytes do
// not depend on map order.
func openCalls(open map[string]int) []recOpenCall {
	out := make([]recOpenCall, 0, len(open))
	for id, idx := range open {
		out = append(out, recOpenCall{ID: id, Idx: idx})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// readDisk loads one session's on-disk index. A missing or corrupt file is not
// an error: the index is rebuilt.
func (s *recIndexStore) readDisk(session string) (*recIndex, bool) {
	raw, err := os.ReadFile(recordIndexPathFor(s.dir, session))
	if err != nil {
		return nil, false
	}
	var d recIndex
	if err := json.Unmarshal(raw, &d); err != nil {
		return nil, false
	}
	return &d, true
}

// writeDisk writes one session's index atomically. A failure is not worth
// reporting: the in-memory index is the live one and the disk copy is only a
// warmer start next time.
func (s *recIndexStore) writeDisk(ix *recIndex) {
	if err := privfs.MkdirAll(s.dir); err != nil {
		return
	}
	raw, err := json.Marshal(ix)
	if err != nil {
		return
	}
	raw = append(raw, '\n')
	tmp, err := privfs.CreateTemp(s.dir, ".s-*.tmp")
	if err != nil {
		return
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return
	}
	if err := tmp.Close(); err != nil {
		return
	}
	_ = os.Rename(tmpName, recordIndexPathFor(s.dir, ix.Session))
}

// drop forgets one session's index, in memory and on disk: its reader is gone
// (killCorroborated, muster #651).
func (s *recIndexStore) drop(session string) {
	s.mu.Lock()
	delete(s.mem, session)
	s.mu.Unlock()
	_ = os.Remove(recordIndexPathFor(s.dir, session))
}

// sweep removes the on-disk indexes no live session owns and forgets the
// in-memory ones, as sweepSessionDirs does for its own directories.
func (s *recIndexStore) sweep(live map[string]bool, now time.Time) {
	entries, err := os.ReadDir(s.dir)
	if err == nil {
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() || !strings.HasPrefix(name, "s-") || !strings.HasSuffix(name, ".json") {
				continue
			}
			path := filepath.Join(s.dir, name)
			if live[path] {
				continue
			}
			info, err := e.Info()
			if err != nil || now.Sub(info.ModTime()) < recordIndexGrace {
				continue
			}
			_ = os.Remove(path)
		}
	}
	s.mu.Lock()
	for session := range s.mem {
		if !live[recordIndexPathFor(s.dir, session)] {
			delete(s.mem, session)
		}
	}
	s.mu.Unlock()
}

// tailStartOf is where a newest-page scan of `limit` visible entries begins: the
// offset of the oldest entry that fits. It walks the entries backward, counting
// a finished message or a result as one slot and a call with a result as none
// (the result that follows it is the slot, as selectTail counts them). An entry
// at or past the caller's `size` is skipped: the index may cover a longer file
// than this read saw, and the caller wants the page as of its own size (muster
// #690). Reaching the start returns false, and the caller widens as before.
func tailStartOf(entries []recIndexEntry, size int64, limit int) (int64, bool) {
	v := 0
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		if e.Off >= size {
			continue
		}
		if recEntryKind(e.Kind) == recCall {
			if !e.Pair {
				v++
			}
		} else {
			v++
		}
		if v >= limit {
			return e.Off, true
		}
	}
	return 0, false
}

// beforeStartOf is where a `before=` scan of `limit` visible entries begins. It
// walks backward over the entries that lie before the scan end `end` and before
// the cursor key `cut` (the ones filterBefore keeps), counting as tailStartOf
// does. An entry at or after the end or at or after the cursor is skipped, as
// filterBefore drops it; a call at or after the cursor is dropped with its
// result, and one whose result is only ahead of the end is dropped by dropAhead,
// so a paired call takes no slot here either way.
func beforeStartOf(entries []recIndexEntry, end int64, cut recKey, limit int) (int64, bool) {
	v := 0
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		if e.Off >= end {
			continue
		}
		if !(recKey{at: e.At, off: e.Off, k: e.K}.less(cut)) {
			continue
		}
		if recEntryKind(e.Kind) == recCall {
			if !e.Pair {
				v++
			}
		} else {
			v++
		}
		if v >= limit {
			return e.Off, true
		}
	}
	return 0, false
}

// dropRecordIndex forgets a session's index when its reader is gone.
func (d *Driver) dropRecordIndex(session string) {
	if d.recIndex != nil {
		d.recIndex.drop(session)
	}
}

// sweepRecordIndexes removes the indexes no live session owns, as
// sweepSessionDirs does for its own directories, throttled by
// recordIndexSweepEvery under sandboxMu.
func (d *Driver) sweepRecordIndexes(rows []paneRow) {
	if d.recIndex == nil {
		return
	}
	now := d.now()
	d.sandboxMu.Lock()
	if now.Sub(d.recIndexSwept) < recordIndexSweepEvery {
		d.sandboxMu.Unlock()
		return
	}
	d.recIndexSwept = now
	d.sandboxMu.Unlock()

	live := map[string]bool{}
	for _, r := range rows {
		if r.session != "" {
			live[recordIndexPathFor(d.recIndex.dir, r.session)] = true
		}
	}
	d.recIndex.sweep(live, now)
}
