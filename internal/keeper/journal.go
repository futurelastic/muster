package keeper

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The journal is the record of every line in both directions (ADR 890 § 6). A
// turn survives a restart because the lines are here, not in the process that
// held the pipes.
//
// Layout: <dir>/journal/<first seq>.j, owner-only segments of about segSize
// bytes, each opening with the line {"journal":1}; and <dir>/journal/floor,
// which says how much has been discarded.
//
// A record's head carries k, s (sequence, never restarts in a directory), t
// (time) and, with a body, n and c (CRC-32 of the body).

const (
	defaultSegment = 8 << 20   // 8 MiB
	defaultBound   = 128 << 20 // 128 MiB
	defaultMaxLine = 32 << 20  // 32 MiB
	segmentVersion = 1
)

// ErrJournalNewer is what a build answers to a journal written by a higher
// version: it writes, trims and deletes nothing.
var ErrJournalNewer = errors.New("keeper: journal was written by a newer version")

// ErrJournalCorrupt is a record this build cannot read in a place it cannot
// repair. A torn last record in the newest segment is cut off; anything else is
// refused.
var ErrJournalCorrupt = errors.New("keeper: journal is corrupt")

// floor is the floor file's content. through is everything discarded by the
// bound; trimmed is the highest the service itself trimmed; lines and bytes
// count, cumulatively, what the bound discarded.
type floor struct {
	Journal int    `json:"journal"`
	Through uint64 `json:"through"`
	Trimmed uint64 `json:"trimmed"`
	Lines   int64  `json:"lines"`
	Bytes   int64  `json:"bytes"`
}

// Record is one journal entry. Body is the raw bytes for in, out and cut; it is
// nil for a record that carries none.
type Record struct {
	Kind string
	Seq  uint64
	T    string
	Body []byte
	// Head carries the record's own structural fields (run/agent/build, id, of,
	// error, code/signal, size). Its K, S, T, N and C are set by the journal.
	Head Frame

	segFirst uint64 // first sequence of the segment this record lives in
	sz       int64  // encoded size in bytes
}

// Journal is one keeper directory's journal. It is safe for concurrent use. The
// keeper is its only writer; readers walk the in-memory mirror it keeps, which
// is bounded by the same bound as the files.
type Journal struct {
	mu      sync.Mutex
	dir     string
	segSize int64
	bound   int64

	fl      floor
	records []Record
	size    int64
	next    uint64

	seg      *os.File
	segFirst uint64
	segBytes int64

	version uint64
	ch      chan struct{} // closed and replaced on every change
}

// openJournal opens (creating if needed) the journal in dir, repairing a torn
// tail, dropping what the floor already discarded, and applying the bound.
func openJournal(dir string, segSize, bound int64) (*Journal, error) {
	if segSize <= 0 {
		segSize = defaultSegment
	}
	if bound <= 0 {
		bound = defaultBound
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("keeper: journal directory: %w", err)
	}
	j := &Journal{dir: dir, segSize: segSize, bound: bound, ch: make(chan struct{})}
	if err := j.loadFloor(); err != nil {
		return nil, err
	}
	if err := j.loadSegments(); err != nil {
		return nil, err
	}
	floorSeq := j.floorSeq()
	kept := j.records[:0]
	for _, r := range j.records {
		if r.Seq > floorSeq {
			kept = append(kept, r)
		}
	}
	j.records = kept
	j.next = floorSeq + 1
	if n := len(j.records); n > 0 && j.records[n-1].Seq >= j.next {
		j.next = j.records[n-1].Seq + 1
	}
	// Files still hold what the floor discarded after a crash between the floor
	// write and the delete; rewrite them to match memory.
	if err := j.rebuild(); err != nil {
		return nil, err
	}
	j.mu.Lock()
	over := j.size > j.bound
	j.mu.Unlock()
	if over {
		j.mu.Lock()
		j.enforceBoundLocked()
		j.mu.Unlock()
	}
	return j, nil
}

func (j *Journal) floorSeq() uint64 {
	if j.fl.Trimmed > j.fl.Through {
		return j.fl.Trimmed
	}
	return j.fl.Through
}

func (j *Journal) floorPath() string { return filepath.Join(j.dir, "floor") }

func (j *Journal) loadFloor() error {
	b, err := os.ReadFile(j.floorPath())
	if errors.Is(err, os.ErrNotExist) {
		j.fl = floor{Journal: segmentVersion}
		return nil
	}
	if err != nil {
		return fmt.Errorf("keeper: reading the journal floor: %w", err)
	}
	if err := json.Unmarshal(b, &j.fl); err != nil {
		return fmt.Errorf("%w: floor: %v", ErrJournalCorrupt, err)
	}
	if j.fl.Journal > segmentVersion {
		return fmt.Errorf("%w: floor v%d", ErrJournalNewer, j.fl.Journal)
	}
	return nil
}

// writeFloor replaces the floor file atomically and syncs it, so the next open
// finishes any delete it was in the middle of.
func (j *Journal) writeFloor() error {
	b, err := json.Marshal(j.fl)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	return writeFileSync(j.floorPath(), b)
}

// segmentFiles lists the segment files, oldest first.
func (j *Journal) segmentFiles() ([]string, error) {
	ents, err := os.ReadDir(j.dir)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range ents {
		if !e.Type().IsRegular() || !strings.HasSuffix(e.Name(), ".j") {
			continue
		}
		if _, err := strconv.ParseUint(strings.TrimSuffix(e.Name(), ".j"), 10, 64); err != nil {
			continue
		}
		names = append(names, e.Name())
	}
	sort.Strings(names)
	return names, nil
}

func (j *Journal) loadSegments() error {
	names, err := j.segmentFiles()
	if err != nil {
		return err
	}
	for i, name := range names {
		newest := i == len(names)-1
		path := filepath.Join(j.dir, name)
		first, _ := strconv.ParseUint(strings.TrimSuffix(name, ".j"), 10, 64)
		recs, good, err := readSegment(path, newest)
		if err != nil {
			if errors.Is(err, ErrJournalNewer) {
				return fmt.Errorf("%w: %s", ErrJournalNewer, name)
			}
			return fmt.Errorf("%w: %s: %v", ErrJournalCorrupt, name, err)
		}
		if st, serr := os.Stat(path); serr == nil && good < st.Size() {
			if err := os.Truncate(path, good); err != nil {
				return fmt.Errorf("keeper: repairing %s: %w", name, err)
			}
		}
		for k := range recs {
			recs[k].segFirst = first
		}
		j.records = append(j.records, recs...)
	}
	sort.Slice(j.records, func(a, b int) bool { return j.records[a].Seq < j.records[b].Seq })
	return nil
}

// readSegment parses one segment file from bytes. It returns the whole records
// and the offset just past the last one. A torn tail is repaired only in the
// newest segment; in an older one it is an error.
func readSegment(path string, newest bool) ([]Record, int64, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, 0, err
	}
	return parseSegment(data, newest)
}

// parseSegment is readSegment's body, over bytes, so a test can pin a record
// without a file.
func parseSegment(data []byte, newest bool) ([]Record, int64, error) {
	nl := bytes.IndexByte(data, '\n')
	if nl < 0 {
		if newest {
			return nil, 0, nil
		}
		return nil, 0, fmt.Errorf("no header")
	}
	var hv struct {
		Journal int `json:"journal"`
	}
	if err := json.Unmarshal(data[:nl], &hv); err != nil {
		return nil, 0, fmt.Errorf("header does not parse")
	}
	if hv.Journal > segmentVersion {
		return nil, 0, fmt.Errorf("%w: segment v%d", ErrJournalNewer, hv.Journal)
	}
	if hv.Journal < 1 {
		return nil, 0, fmt.Errorf("header has no version")
	}
	pos := nl + 1
	var recs []Record
	for pos < len(data) {
		start := pos
		idx := bytes.IndexByte(data[pos:], '\n')
		if idx < 0 {
			break // torn tail
		}
		var head Frame
		if err := json.Unmarshal(data[pos:pos+idx], &head); err != nil {
			if newest {
				break
			}
			return nil, 0, fmt.Errorf("bad record at %d", start)
		}
		pos += idx + 1
		var body []byte
		if head.N > 0 {
			if head.N > maxFrameBody || int64(len(data)-pos) < head.N+1 {
				if newest {
					return recs, int64(start), nil
				}
				return nil, 0, fmt.Errorf("bad body at %d", start)
			}
			body = append([]byte(nil), data[pos:pos+int(head.N)]...)
			if data[pos+int(head.N)] != '\n' {
				if newest {
					return recs, int64(start), nil
				}
				return nil, 0, fmt.Errorf("body did not end in LF at %d", start)
			}
			pos += int(head.N) + 1
			if head.C != 0 && bodyCRC(body) != head.C {
				return nil, 0, fmt.Errorf("checksum mismatch at %d", start)
			}
		}
		head.N, head.C = 0, 0
		recs = append(recs, Record{Kind: head.K, Seq: head.S, T: head.T, Body: body, Head: head, sz: int64(pos - start)})
	}
	return recs, int64(pos), nil
}

// encodeRecord renders one record to its on-disk bytes.
func encodeRecord(rec Record) []byte {
	f := rec.Head
	f.K = rec.Kind
	f.S = rec.Seq
	f.T = rec.T
	f.N = int64(len(rec.Body))
	f.R = 0
	f.C = 0
	if len(rec.Body) > 0 {
		f.C = bodyCRC(rec.Body)
	}
	head, _ := json.Marshal(f)
	buf := append([]byte(nil), head...)
	buf = append(buf, '\n')
	if len(rec.Body) > 0 {
		buf = append(buf, rec.Body...)
		buf = append(buf, '\n')
	}
	return buf
}

// append adds a record, assigns its sequence and time, writes it, and enforces
// the bound. head carries the record-specific fields; its K, S and T are set
// here.
func (j *Journal) append(kind string, head Frame, body []byte) uint64 {
	j.mu.Lock()
	defer j.mu.Unlock()
	seq, err := j.appendLocked(kind, head, body)
	if err != nil {
		return seq
	}
	return seq
}

// appendErr is append for a caller that must know whether the journal took it.
func (j *Journal) appendErr(kind string, head Frame, body []byte) (uint64, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.appendLocked(kind, head, body)
}

func (j *Journal) appendLocked(kind string, head Frame, body []byte) (uint64, error) {
	rec := Record{Kind: kind, Seq: j.next, T: time.Now().UTC().Format(time.RFC3339Nano), Body: body, Head: head}
	j.next++
	if err := j.writeRecord(&rec); err != nil {
		return rec.Seq, err
	}
	j.records = append(j.records, rec)
	j.size += rec.sz
	j.enforceBoundLocked()
	j.broadcastLocked()
	return rec.Seq, nil
}

func (j *Journal) writeRecord(rec *Record) error {
	if err := j.ensureSegment(rec.Seq); err != nil {
		return err
	}
	b := encodeRecord(*rec)
	if _, err := j.seg.Write(b); err != nil {
		return err
	}
	rec.segFirst = j.segFirst
	rec.sz = int64(len(b))
	j.segBytes += int64(len(b))
	return nil
}

func (j *Journal) ensureSegment(seq uint64) error {
	if j.seg != nil && j.segBytes < j.segSize {
		return nil
	}
	if j.seg != nil {
		_ = j.seg.Sync()
		_ = j.seg.Close()
		j.seg = nil
	}
	name := fmt.Sprintf("%016d.j", seq)
	f, err := os.OpenFile(filepath.Join(j.dir, name), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return err
	}
	header := []byte(`{"journal":1}` + "\n")
	if st.Size() == 0 {
		if _, err := f.Write(header); err != nil {
			_ = f.Close()
			return err
		}
		st, _ = f.Stat()
	}
	j.seg, j.segFirst, j.segBytes = f, seq, st.Size()
	return nil
}

// enforceBoundLocked drops whole oldest segments while the journal is over
// bound, records it in the floor, and rewrites the files once. Called with mu
// held; it only touches disk when something was actually dropped.
func (j *Journal) enforceBoundLocked() {
	if j.size <= j.bound {
		return
	}
	dropped := false
	for j.size > j.bound && len(j.records) > 0 {
		first := j.records[0].segFirst
		var n, bytes int64
		var through uint64
		i := 0
		for ; i < len(j.records) && j.records[i].segFirst == first; i++ {
			n++
			bytes += j.records[i].sz
			through = j.records[i].Seq
		}
		j.records = j.records[i:]
		j.size -= bytes
		j.fl.Through = through
		j.fl.Lines += n
		j.fl.Bytes += bytes
		dropped = true
	}
	if !dropped {
		return
	}
	// The floor file is replaced before the files are rewritten, so a crash
	// between the two finishes at the next open.
	_ = j.writeFloor()
	_ = j.rebuildFilesLocked()
}

// trim removes every record numbered through or lower from the files and from
// memory. It is a promise about files, not about erased disk blocks.
func (j *Journal) trim(through uint64) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if through > j.fl.Trimmed {
		j.fl.Trimmed = through
	}
	kept := j.records[:0]
	for _, r := range j.records {
		if r.Seq > through {
			kept = append(kept, r)
		}
	}
	j.records = kept
	if err := j.writeFloor(); err != nil {
		return err
	}
	if err := j.rebuildFilesLocked(); err != nil {
		return err
	}
	j.broadcastLocked()
	return nil
}

// rebuild rewrites the segment files to match memory.
func (j *Journal) rebuild() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.rebuildFilesLocked()
}

// rebuildFilesLocked closes the open segment, deletes every segment file and
// writes memory back out. Called with mu held.
func (j *Journal) rebuildFilesLocked() error {
	if j.seg != nil {
		_ = j.seg.Sync()
		_ = j.seg.Close()
		j.seg = nil
	}
	names, err := j.segmentFiles()
	if err != nil {
		return err
	}
	for _, n := range names {
		if err := os.Remove(filepath.Join(j.dir, n)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	j.segFirst, j.segBytes, j.size = 0, 0, 0
	recs := j.records
	j.records = j.records[:0]
	for i := range recs {
		if err := j.writeRecord(&recs[i]); err != nil {
			return err
		}
		j.records = append(j.records, recs[i])
		j.size += recs[i].sz
	}
	return nil
}

// since returns a copy of the records numbered from or higher, and whether a
// record the caller asked for below the first returned one is gone (discarded
// by the bound or trimmed).
func (j *Journal) since(from uint64) (recs []Record, gap bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if from == 0 {
		from = j.fl.Through + 1
		if j.fl.Trimmed >= from {
			from = j.fl.Trimmed + 1
		}
	}
	earliest := j.next // one past the newest: nothing is available
	if len(j.records) > 0 {
		earliest = j.records[0].Seq
	}
	if from > 0 && from < earliest {
		gap = true
		from = earliest
	}
	for _, r := range j.records {
		if r.Seq < from {
			continue
		}
		cp := r
		cp.Body = append([]byte(nil), r.Body...)
		recs = append(recs, cp)
	}
	return recs, gap
}

func (j *Journal) last() uint64 {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.next == 0 {
		return 0
	}
	return j.next - 1
}

func (j *Journal) floorSnapshot() floor {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.fl
}

func (j *Journal) versionNow() uint64 {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.version
}

func (j *Journal) changed() <-chan struct{} {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.ch
}

func (j *Journal) broadcastLocked() {
	close(j.ch)
	j.ch = make(chan struct{})
	j.version++
}

func (j *Journal) close() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.seg != nil {
		serr := j.seg.Sync()
		cerr := j.seg.Close()
		j.seg = nil
		if serr != nil {
			return serr
		}
		return cerr
	}
	return nil
}

// writeFileSync writes data to path through a temporary file and rename, then
// syncs the directory, so a reader never sees a half-written floor.
func writeFileSync(path string, data []byte) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() { _ = os.Remove(tmp) }()
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}
