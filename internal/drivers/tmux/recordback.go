package tmux

import (
	"bufio"
	"cmp"
	"encoding/base64"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
)

// Reading the record backward (muster #529).
//
// docs/adr/529-… is the argument; this file is the mechanism. In short:
//
//   - The place a backward read starts from is the KEY of the oldest entry the
//     page before it held: the entry's time, its source (the conversation file
//     sorts before every sub-task, sub-tasks by id) and its position in that
//     source. This is the same order the merge of a page already uses to break a
//     tie between sources, so "the entries before the key" is the same set
//     whichever side of a page boundary a read starts from, and no entry is read
//     twice or skipped.
//   - A per-source position cannot be the whole cursor, as it is for reading
//     forward: a sub-task file that was never read has no position, and a file
//     the read had no reason to name must still be found when its time comes. So
//     the key decides what is before the cursor; the one position that is
//     carried besides it is where in the CONVERSATION file to look, because that
//     is the file that grows large, and a read must not widen its tail window
//     from the end of the file on every page of a long session.
//   - A tool call and its result are one message, served at the result's place.
//     A call that lies before the cursor while its result lies at or after it
//     was served already, as that completed call, and is dropped here rather
//     than read again as `running` (a client replaces a held tool message by id,
//     so a stale `running` copy would undo the completed one).

// recordBeforeVersion tells a backward cursor from a forward one: neither route
// parameter accepts the other's cursor.
const recordBeforeVersion = "p1"

// recordBackSourcesMax bounds how many sub-task files one backward read opens.
const recordBackSourcesMax = 256

// recKey is the place of one entry in the order the record is merged in.
type recKey struct {
	at   int64
	rank string // "" for the conversation file, the sub-task id otherwise
	off  int64
	k    int
}

func keyAt(t time.Time) int64 {
	if t.IsZero() {
		return math.MinInt64
	}
	return t.UnixNano()
}

func (a recKey) less(b recKey) bool {
	switch {
	case a.at != b.at:
		return a.at < b.at
	case a.rank != b.rank:
		return a.rank < b.rank
	case a.off != b.off:
		return a.off < b.off
	}
	return a.k < b.k
}

func itemKey(rank string, it recItem) recKey {
	return recKey{at: keyAt(it.sortAt), rank: rank, off: it.lineStart, k: it.idx}
}

// recBefore is what a backward cursor says: everything strictly before `key` is
// what is read next, and `mainEnd` is where in the conversation file to look for
// it.
type recBefore struct {
	key     recKey
	mainEnd int64
}

func recordBeforeCursor(conv string, b recBefore) string {
	pos := recPos{off: b.key.off, k: b.key.k}
	payload := recordBeforeVersion + "|" + conv + "|" + strconv.FormatInt(b.key.at, 10) + "|" + b.key.rank + "|" +
		pos.String() + "|" + strconv.FormatInt(b.mainEnd, 10)
	return base64.RawURLEncoding.EncodeToString([]byte(payload))
}

// parseBeforeCursor reads a backward cursor against conv. A value that is not
// one this parameter was issued is a plain error, a forward cursor included; one
// issued against another conversation is a conflict, as a forward one is.
func parseBeforeCursor(cursor, conv string) (recBefore, error) {
	invalid := fmt.Errorf("before is not a cursor this API issued (it is the `prev` of a record page)")
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return recBefore{}, invalid
	}
	parts := strings.SplitN(string(raw), "|", 6)
	if len(parts) != 6 || parts[0] != recordBeforeVersion {
		return recBefore{}, invalid
	}
	at, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil {
		return recBefore{}, invalid
	}
	if parts[3] != "" && !validRecordID(parts[3]) {
		return recBefore{}, invalid
	}
	pos, ok := parseRecPos(parts[4])
	end, err := strconv.ParseInt(parts[5], 10, 64)
	if !ok || err != nil || end < 0 {
		return recBefore{}, invalid
	}
	if parts[1] != conv {
		return recBefore{}, fmt.Errorf(
			"%w: the cursor was issued for another conversation; this session's record has been replaced since (a /clear or a relaunch). Read without `before` to start again",
			fleet.ErrAmbiguousTarget)
	}
	return recBefore{key: recKey{at: at, rank: parts[3], off: pos.off, k: pos.k}, mainEnd: end}, nil
}

// dropItems rebuilds a scan without the items in drop, keeping the pairing of
// each kept result with its call.
func dropItems(s recScan, drop map[int]bool) recScan {
	if len(drop) == 0 {
		return s
	}
	out := recScan{consumed: s.consumed, from: s.from}
	remap := make(map[int]int, len(s.items))
	for i, it := range s.items {
		if drop[i] {
			continue
		}
		remap[i] = len(out.items)
		out.items = append(out.items, it)
	}
	for i := range out.items {
		it := &out.items[i]
		if !it.hidden {
			continue
		}
		if ni, ok := remap[it.into]; ok {
			it.into = ni
		} else {
			// Its call is gone from the read: the result stands for the call.
			it.hidden, it.orphan = false, true
		}
	}
	return out
}

// filterBefore keeps the items of a scan that lie before the cursor, and drops a
// call whose result does not (that call was served with its result). It also
// returns the kept calls that hold no result inside the scan.
func filterBefore(s recScan, rank string, cut recKey) (recScan, []int) {
	drop := map[int]bool{}
	for i, it := range s.items {
		if !itemKey(rank, it).less(cut) {
			drop[i] = true
		}
		if it.hidden {
			if drop[i] {
				drop[it.into] = true
			}
		}
	}
	kept := dropItems(s, drop)
	// Indexes of the open calls in the kept scan.
	var open []int
	hasResult := map[int]bool{}
	for _, it := range kept.items {
		if it.hidden {
			hasResult[it.into] = true
		}
	}
	for i, it := range kept.items {
		if it.call && !hasResult[i] {
			open = append(open, i)
		}
	}
	return kept, open
}

// resultsAhead reports which of the wanted call ids have a result recorded in
// the file between `from` and the end (or turnsScanMax bytes on). A call
// whose result is farther than that is read as the runtime shows it, running.
func resultsAhead(f *os.File, size int64, sc recScope, from int64, want map[string]bool) (map[string]bool, error) {
	found := map[string]bool{}
	if len(want) == 0 || from >= size {
		return found, nil
	}
	to := size
	if to-from > turnsScanMax {
		to = from + turnsScanMax
	}
	ids := make([][]byte, 0, len(want))
	for id := range want {
		ids = append(ids, []byte(id))
	}
	r := bufio.NewReaderSize(io.NewSectionReader(f, from, to-from), 64<<10)
	for {
		line, _, complete, rerr := readBoundedLine(r, recordEntryLineLimit)
		if !complete {
			if rerr != nil && rerr != io.EOF {
				return nil, rerr
			}
			return found, nil
		}
		if line == nil || !containsAnyID(line, ids) {
			continue
		}
		entries, _ := classifyRecordLine(line, recScope{conv: sc.conv, agent: sc.agent})
		for _, ent := range entries {
			if ent.kind == recResult && want[ent.res.id] {
				found[ent.res.id] = true
			}
		}
	}
}

// backKeep scans one source from `start` backward to `end` and keeps the items
// before the cursor, and the open calls within them. It is the body a widening
// read repeats and the one read an index start runs once.
func backKeep(rd *recRead, rank string, start, end int64, cut recKey, lookup idLookback) (recScan, []int, error) {
	raw, err := scanRecordSource(rd.f, rd.sc, start, 0, end, 0)
	if err != nil {
		return recScan{}, nil, err
	}
	if raw, err = dropPriorIDs(rd.f, raw, lookup); err != nil {
		return recScan{}, nil, err
	}
	kept, open := filterBefore(raw, rank, cut)
	kept.from = start
	return kept, open, nil
}

// dropAhead drops a kept call whose result lies in the file after `end`: it was
// served already, with that result (resultsAhead).
func dropAhead(rd *recRead, kept recScan, open []int, end int64) (recScan, error) {
	if len(open) > 0 && end < rd.size {
		want := map[string]bool{}
		for _, i := range open {
			want[kept.items[i].msg.Tool.ID] = true
		}
		found, err := resultsAhead(rd.f, rd.size, rd.sc, end, want)
		if err != nil {
			return recScan{}, err
		}
		drop := map[int]bool{}
		for _, i := range open {
			if found[kept.items[i].msg.Tool.ID] {
				drop[i] = true
			}
		}
		kept = dropItems(kept, drop)
	}
	return kept, nil
}

// backScan reads one source backward from `end` (a line boundary): a window that
// widens until it holds `limit` visible items before the cursor, reaches the
// start of the file or the ceiling.
func backScan(rd *recRead, rank string, end int64, cut recKey, limit int, lookup idLookback) (recScan, error) {
	window := turnsTailStart
	for {
		start := end - window
		if start < 0 {
			start = 0
		}
		start, err := alignToLine(rd.f, start)
		if err != nil {
			return recScan{}, err
		}
		kept, open, err := backKeep(rd, rank, start, end, cut, lookup)
		if err != nil {
			return recScan{}, err
		}
		if kept.visible() >= limit || start == 0 || window >= turnsTailMax {
			return dropAhead(rd, kept, open, end)
		}
		window *= 4
		if window > turnsTailMax {
			window = turnsTailMax
		}
	}
}

// scanBackFrom reads one source backward from where its index says the page
// begins in it (muster #651, #898). The index is a hint, never an authority: a
// scan that holds fewer slots than the index said widens the plain way
// (backScan).
func scanBackFrom(rd *recRead, rank string, end int64, cut recKey, limit int, st recStart, lookup idLookback) (recScan, error) {
	switch {
	case st.none:
		return recScan{}, nil
	case st.older:
		// Every entry is older than the page: nothing is read, and `from` says
		// there is something behind it.
		return recScan{from: end}, nil
	}
	kept, open, err := backKeep(rd, rank, st.from, end, cut, lookup)
	if err != nil {
		return recScan{}, err
	}
	if kept.visible() >= st.need || st.from == 0 {
		return dropAhead(rd, kept, open, end)
	}
	return backScan(rd, rank, end, cut, limit, lookup)
}

// anyOlder reports whether a file holds a visible item before `from`.
func anyOlder(rd *recRead, from int64) bool {
	if from <= 0 {
		return false
	}
	probe, err := scanRecordSource(rd.f, rd.sc, 0, 0, from, 1)
	return err == nil && probe.visible() > 0
}

// pageEdge is what a page says about the entries behind it: the cursor to read
// them from and whether there are any. reads and scans are the sources of the
// read in the order the page was merged in, order what the page took, and
// mainSize/mainEnd where in the conversation file the next read should look when
// the page took nothing from it.
func pageEdge(conv string, reads []*recRead, scans []recScan, order []itemRef, mainEnd int64, prior recKey, more bool) (string, bool) {
	taken := make([]map[int]bool, len(scans))
	for i := range taken {
		taken[i] = map[int]bool{}
	}
	for _, ref := range order {
		taken[ref.s][ref.i] = true
	}

	older := more
	if len(order) > 0 {
		for si := range scans {
			for i, it := range scans[si].items {
				if !it.hidden && !taken[si][i] {
					older = true
				}
			}
		}
	}
	for si, rd := range reads {
		if !older && anyOlder(rd, scans[si].from) {
			older = true
		}
	}

	if len(order) == 0 {
		// Nothing was read: say there is more only when the conversation file
		// does, and then move the place along so the next read makes progress.
		if len(reads) == 0 || !anyOlder(reads[0], scans[0].from) {
			return "", false
		}
		return recordBeforeCursor(conv, recBefore{key: prior, mainEnd: scans[0].from}), true
	}
	if !older {
		return "", false
	}
	first := order[0]
	cut := itemKey(reads[first.s].src.id, scans[first.s].items[first.i])
	for _, ref := range order {
		if ref.s == 0 {
			mainEnd = scans[0].items[ref.i].lineEnd
			break
		}
	}
	return recordBeforeCursor(conv, recBefore{key: cut, mainEnd: mainEnd}), true
}

// olderOfTail is what the newest page says about what lies behind it.
func olderOfTail(conv string, reads []*recRead, scans []recScan, order []itemRef, mainSize int64, more bool) (string, bool) {
	prior := recKey{at: math.MaxInt64}
	return pageEdge(conv, reads, scans, order, mainSize, prior, more)
}

// readRecordBefore answers a backward read of one conversation file.
func readRecordBefore(path, before string, limit int) (fleet.RecordPage, error) {
	return readRecordBeforeIdx(path, before, limit, "", nil)
}

// readRecordBeforeIdx is readRecordBefore with the session's indexes (muster
// #651, #898): session names them and ix, when non-nil, lets each file's part of
// the page start where its index says the items before the cursor begin instead
// of widening a window back. A nil session or index is the plain read.
func readRecordBeforeIdx(path, before string, limit int, session string, ix *recIndexStore, links ...*recLinks) (fleet.RecordPage, error) {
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
	cut, err := parseBeforeCursor(before, conv)
	if err != nil {
		return fleet.RecordPage{}, err
	}
	if cut.mainEnd > info.Size() {
		return fleet.RecordPage{}, fmt.Errorf(
			"%w: the cursor points past the end of this session's record (it was truncated or replaced since); read without `before` to start again",
			fleet.ErrAmbiguousTarget)
	}

	// muster #738: nothing past an entry whose send is in flight.
	var ls *recLinks
	if len(links) > 0 {
		ls = links[0]
	}
	end := ls.end(info.Size())
	main := &recRead{src: recSource{path: path}, f: f, size: end}
	main.sc = main.src.scope(conv)
	ls.read()
	main.sc.links = ls

	// Each source is asked where its part of the page begins before any is read,
	// since that is decided by all of them together (muster #898); a source with
	// no index is read the plain way at once. newest holds the times of the
	// newest `limit` slots met so far.
	type source struct {
		rd    *recRead
		end   int64
		reach *recReach
		scan  recScan
	}
	var newest []int64
	open := func(rd *recRead, scanEnd int64) (source, error) {
		s := source{rd: rd, end: scanEnd, reach: indexReach(ix, session, rd, scanEnd, &cut.key, limit)}
		if s.reach != nil {
			for _, e := range s.reach.window {
				if e.takesSlot() {
					newest = append(newest, e.At)
				}
			}
		} else {
			var err error
			lookup := indexedLookback(ix, session, rd.src.id, rd.src.path, envelopeID)
			if s.scan, err = backScan(rd, rd.src.id, scanEnd, cut.key, limit, lookup); err != nil {
				return source{}, err
			}
			for _, it := range s.scan.items {
				if !it.hidden {
					newest = append(newest, keyAt(it.sortAt))
				}
			}
		}
		slices.SortFunc(newest, func(a, b int64) int { return cmp.Compare(b, a) })
		newest = newest[:min(len(newest), limit)]
		return s, nil
	}
	mainSource, err := open(main, min(cut.mainEnd, end))
	if err != nil {
		return fleet.RecordPage{}, err
	}
	subs := []source{}

	// The sub-tasks, newest first, until the ones left cannot hold an entry the
	// page would take.
	cands := listSubTaskFiles(path)
	sort.SliceStable(cands, func(i, j int) bool {
		if !cands[i].mtime.Equal(cands[j].mtime) {
			return cands[i].mtime.After(cands[j].mtime)
		}
		return cands[i].id < cands[j].id
	})
	more := false
	for _, c := range cands {
		if len(subs) >= recordBackSourcesMax {
			more = true
			break
		}
		if len(newest) >= limit && limit > 0 && c.mtime.Add(recordWatermarkSlack).Before(time.Unix(0, newest[limit-1])) {
			more = true // entries older than the page's oldest
			break
		}
		sdir := subTaskDir(path)
		if first, ok := firstTimestamp(filepath.Join(sdir, "agent-"+c.id+".jsonl")); ok && keyAt(first) > cut.key.at {
			continue // began after the cursor: nothing of it is before
		}
		s, ok := loadSubTask(sdir, c.id)
		if !ok {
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
		rd := &recRead{src: s, f: sf, size: sfi.Size()}
		rd.sc = s.scope(conv)
		src, err := open(rd, rd.size)
		if err != nil {
			return fleet.RecordPage{}, err
		}
		subs = append(subs, src)
	}
	// The order a page merges in: the conversation, then sub-tasks by id.
	sort.SliceStable(subs, func(i, j int) bool { return subs[i].rd.src.id < subs[j].rd.src.id })
	sources := append([]source{mainSource}, subs...)
	reaches := make([]*recReach, len(sources))
	for i, s := range sources {
		reaches[i] = s.reach
	}
	starts := pageStarts(reaches, limit)
	reads := make([]*recRead, len(sources))
	scans := make([]recScan, len(sources))
	for i, s := range sources {
		reads[i], scans[i] = s.rd, s.scan
	}
	err = eachSource(len(sources), func(i int) (err error) {
		s := sources[i]
		if s.reach == nil {
			return nil
		}
		lookup := indexedLookback(ix, session, s.rd.src.id, s.rd.src.path, envelopeID)
		scans[i], err = scanBackFrom(s.rd, s.rd.src.id, s.end, cut.key, limit, starts[i], lookup)
		return err
	})
	if err != nil {
		return fleet.RecordPage{}, err
	}

	order := selectTail(scans, limit)
	msgs, err := foldPage(reads, scans, order)
	if err != nil {
		return fleet.RecordPage{}, err
	}
	prev, older := pageEdge(conv, reads, scans, order, cut.mainEnd, cut.key, more)
	return fleet.RecordPage{Messages: msgs, Next: "", Prev: prev, HasOlder: &older, Format: fleet.RecordFormat}, nil
}
