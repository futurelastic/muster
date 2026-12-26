package keeper

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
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
// which says how much is gone.
//
// A record's head carries k, s (sequence, never restarts in a directory), t
// (time) and, with a body, n and c (CRC-32 of the body).
//
// The files are the journal. What is kept in memory is one small entry per
// segment, so a keeper costs the same whether its journal is empty or full, and
// a reader is given the bytes that are on disk.

const (
	defaultSegment = 8 << 20   // 8 MiB
	defaultBound   = 128 << 20 // 128 MiB
	defaultMaxLine = 32 << 20  // 32 MiB
	segmentVersion = 1

	segmentHeader = `{"journal":1}` + "\n"
	tmpPrefix     = ".tmp-"
)

// ErrJournalNewer is what a build answers to a journal written by a higher
// version: it writes, trims and deletes nothing.
var ErrJournalNewer = errors.New("keeper: journal was written by a newer version")

// ErrJournalCorrupt is a record this build cannot read in a place it cannot
// repair. The newest segment is cut at its first bad record; anywhere else a bad
// record is refused.
var ErrJournalCorrupt = errors.New("keeper: journal is corrupt")

// errBodyTooLarge is a body no reader would accept. Nothing was written.
var errBodyTooLarge = errors.New("keeper: body too large for the journal")

// floor is the floor file's content. Everything up to through is gone; trimmed
// is the highest sequence the service itself trimmed; lines and bytes count,
// cumulatively, the lines (in, out and cut) the bound discarded and the size of
// their bodies.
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
	// Head carries every field of the record's head.
	Head Frame
}

// segment is what the keeper remembers of one segment file.
type segment struct {
	name string // the file's name; a rewrite keeps it, so first can be higher
	head int64  // length of the header line
	size int64  // header and whole records; anything past it is not journal
	gen  int    // goes up when the file is replaced

	count       int // records held
	first, last uint64
	lines, body int64 // what the bound would add to the floor's counts
}

func (s *segment) add(f Frame, size int64) {
	if s.count == 0 {
		s.first = f.S
	}
	s.last = f.S
	s.count++
	s.size += size
	if isLine(f.K) {
		s.lines++
		s.body += f.N
	}
}

func isLine(kind string) bool { return kind == kIn || kind == kOut || kind == kCut }

// Journal is one keeper directory's journal. It is safe for concurrent use. The
// keeper is its only writer.
type Journal struct {
	mu      sync.Mutex
	dir     string
	segSize int64
	bound   int64

	fl   floor
	segs []*segment // oldest first
	next uint64

	// The last segment while records are still added to it. out is opened at the
	// first write, so opening a journal changes nothing.
	open  bool
	out   *os.File
	dirty bool // the file may hold part of a record past the segment's size

	ch chan struct{} // closed and replaced on every change

	// fault, in a test, makes a step fail or stops the work at it, the way a full
	// disk or a crash would. It is nil otherwise.
	fault func(step string) error
	// stamp, in a test, fixes the time a record carries and with it the record's
	// length. It is nil otherwise.
	stamp func() string
}

func (j *Journal) step(name string) error {
	if j.fault == nil {
		return nil
	}
	return j.fault(name)
}

// openJournal opens (creating if needed) the journal in dir and finishes what a
// crash interrupted: it cuts a torn tail, removes leftover temporary files, and
// removes what the floor already declared gone. A journal with nothing to repair
// is only read.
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
	fl, err := readFloor(dir)
	if err != nil {
		return nil, err
	}
	j := &Journal{dir: dir, segSize: segSize, bound: bound, fl: fl, ch: make(chan struct{})}
	names, err := segmentNames(dir)
	if err != nil {
		return nil, err
	}
	// Every version is looked at before anything is changed: a build that meets a
	// newer one leaves the directory exactly as it was.
	for i, name := range names {
		if _, err := segmentStart(filepath.Join(dir, name), i == len(names)-1); err != nil {
			return nil, err
		}
	}
	if err := j.load(names); err != nil {
		return nil, err
	}
	if err := removeTemporary(dir); err != nil {
		return nil, err
	}
	if err := j.applyFloorLocked(); err != nil {
		return nil, fmt.Errorf("keeper: finishing a trim: %w", err)
	}
	if n := len(j.segs); n > 0 {
		s := j.segs[n-1]
		j.open = s.count == 0 || s.size < j.segSize
	}
	return j, nil
}

func floorPath(dir string) string { return filepath.Join(dir, "floor") }

func readFloor(dir string) (floor, error) {
	fl := floor{Journal: segmentVersion}
	b, err := os.ReadFile(floorPath(dir))
	if errors.Is(err, os.ErrNotExist) {
		return fl, nil
	}
	if err != nil {
		return fl, fmt.Errorf("keeper: reading the journal floor: %w", err)
	}
	if err := checkVersion(b, "the floor file"); err != nil {
		return fl, err
	}
	fl = floor{}
	if err := json.Unmarshal(b, &fl); err != nil {
		return fl, fmt.Errorf("%w: the floor file does not parse", ErrJournalCorrupt)
	}
	return fl, nil
}

// checkVersion reads the version a journal file carries, and nothing else of it:
// of a later version nothing else is promised to be what it is here.
func checkVersion(b []byte, what string) error {
	var v struct {
		Journal int `json:"journal"`
	}
	if err := json.Unmarshal(b, &v); err != nil || v.Journal < 1 {
		return fmt.Errorf("%w: %s carries no version", ErrJournalCorrupt, what)
	}
	if v.Journal > segmentVersion {
		return fmt.Errorf("%w: %s is v%d", ErrJournalNewer, what, v.Journal)
	}
	return nil
}

// segmentNames lists the segment files, oldest first.
func segmentNames(dir string) ([]string, error) {
	ents, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("keeper: listing the journal: %w", err)
	}
	type named struct {
		name string
		seq  uint64
	}
	var found []named
	for _, e := range ents {
		stem, ok := strings.CutSuffix(e.Name(), ".j")
		if !ok || !e.Type().IsRegular() {
			continue
		}
		if seq, err := strconv.ParseUint(stem, 10, 64); err == nil {
			found = append(found, named{e.Name(), seq})
		}
	}
	sort.Slice(found, func(a, b int) bool { return found[a].seq < found[b].seq })
	names := make([]string, len(found))
	for i, f := range found {
		names[i] = f.name
	}
	return names, nil
}

func removeTemporary(dir string) error {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("keeper: looking for leftover files: %w", err)
	}
	for _, e := range ents {
		if !strings.HasPrefix(e.Name(), tmpPrefix) {
			continue
		}
		if err := os.Remove(filepath.Join(dir, e.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("keeper: removing a leftover file: %w", err)
		}
	}
	return nil
}

// segmentStart reads a segment's header line and returns its length. In the
// newest segment a header that was never finished answers 0: the file was being
// created when the machine stopped, and holds nothing.
func segmentStart(path string, newest bool) (int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, fmt.Errorf("keeper: opening a segment: %w", err)
	}
	defer f.Close()
	return headerLen(bufio.NewReader(f), filepath.Base(path), newest)
}

func headerLen(br *bufio.Reader, name string, newest bool) (int64, error) {
	line, err := readHeadLine(br, 4096)
	if err != nil {
		if newest && (errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, errBadFrame)) {
			return 0, nil
		}
		return 0, fmt.Errorf("%w: %s has no header: %v", ErrJournalCorrupt, name, err)
	}
	if err := checkVersion(line, name); err != nil {
		return 0, err
	}
	return int64(len(line)) + 1, nil
}

// scan reads the segment at path record by record, up to byte end (-1 for the
// whole file), and calls each with a record's head, its place in the file and,
// when keep is set, its bytes exactly as they are on disk. It returns how long
// the header is, how many bytes are header and whole records and, separately,
// what is wrong with the record after them.
func scan(path string, end int64, newest, keep bool, each func(f Frame, at, size int64, raw []byte) error) (head, good int64, bad, err error) {
	file, err := os.Open(path)
	if err != nil {
		return 0, 0, nil, fmt.Errorf("keeper: opening a segment: %w", err)
	}
	defer file.Close()
	if end < 0 {
		st, err := file.Stat()
		if err != nil {
			return 0, 0, nil, err
		}
		end = st.Size()
	}
	br := bufio.NewReaderSize(io.NewSectionReader(file, 0, end), 64<<10)
	head, err = headerLen(br, filepath.Base(path), newest)
	if err != nil {
		return 0, 0, nil, err
	}
	if head == 0 {
		return 0, 0, errors.New("the header was never finished"), nil
	}
	for good = head; good < end; {
		f, size, raw, rerr := readRecord(br, end-good, keep)
		if rerr != nil {
			return head, good, fmt.Errorf("record at byte %d: %w", good, rerr), nil
		}
		if err := each(f, good, size, raw); err != nil {
			return head, good, nil, err
		}
		good += size
	}
	return head, good, nil, nil
}

// readRecord reads one record of a segment that has left more bytes. The body is
// always checked; it is returned, inside raw, only when keep is set.
func readRecord(br *bufio.Reader, left int64, keep bool) (f Frame, size int64, raw []byte, err error) {
	line, err := br.ReadBytes('\n')
	if err != nil {
		return f, 0, nil, err
	}
	f, err = parseHead(line[:len(line)-1])
	if err != nil {
		return f, 0, nil, err
	}
	if f.S == 0 {
		return f, 0, nil, errors.New("no sequence number")
	}
	size = int64(len(line))
	if f.N == 0 {
		return f, size, line, nil
	}
	if f.N > maxFrameBody || f.N+1 > left-size {
		return f, 0, nil, fmt.Errorf("a body of %d bytes does not fit", f.N)
	}
	sum := crc32.NewIEEE()
	if keep {
		raw = make([]byte, size+f.N)
		copy(raw, line)
		if _, err := io.ReadFull(br, raw[size:]); err != nil {
			return f, 0, nil, err
		}
		_, _ = sum.Write(raw[size:])
		raw = append(raw, '\n')
	} else if _, err := io.CopyN(sum, br, f.N); err != nil {
		return f, 0, nil, err
	}
	if lf, err := br.ReadByte(); err != nil || lf != '\n' {
		return f, 0, nil, errors.New("the body does not end in LF")
	}
	if sum.Sum32() != f.C {
		return f, 0, nil, errors.New("checksum mismatch")
	}
	return f, size + f.N + 1, raw, nil
}

// load reads every segment and cuts the newest at its first bad record. A
// segment is synced before the next one is begun, so damage from a power cut can
// be in the newest only; a bad record anywhere else is refused.
func (j *Journal) load(names []string) error {
	last := j.fl.Through
	for i, name := range names {
		newest := i == len(names)-1
		s := &segment{name: name}
		path := filepath.Join(j.dir, name)
		head, good, bad, err := scan(path, -1, newest, false, func(f Frame, _, size int64, _ []byte) error {
			// Records the floor covers may be there or not. From there on the
			// numbers have no hole.
			if f.S > j.fl.Through && f.S != last+1 {
				return fmt.Errorf("%w: %s: record %d follows %d", ErrJournalCorrupt, name, f.S, last)
			}
			last = max(last, f.S)
			s.add(f, size)
			return nil
		})
		if err != nil {
			return err
		}
		s.head, s.size = head, good
		if bad != nil {
			if !newest {
				return fmt.Errorf("%w: %s: %v", ErrJournalCorrupt, name, bad)
			}
			if good == 0 {
				if err := os.Remove(path); err != nil {
					return fmt.Errorf("keeper: repairing %s: %w", name, err)
				}
				continue
			}
			if err := os.Truncate(path, good); err != nil {
				return fmt.Errorf("keeper: repairing %s: %w", name, err)
			}
		}
		j.segs = append(j.segs, s)
	}
	j.next = last + 1
	return nil
}

// encodeRecord renders one record to its on-disk bytes.
func encodeRecord(f Frame, body []byte) ([]byte, error) {
	f.N, f.R, f.C = int64(len(body)), nil, 0
	if len(body) > 0 {
		f.C = bodyCRC(body)
	}
	head, err := json.Marshal(f)
	if err != nil {
		return nil, err
	}
	buf := make([]byte, 0, len(head)+len(body)+2)
	buf = append(buf, head...)
	buf = append(buf, '\n')
	if len(body) > 0 {
		buf = append(buf, body...)
		buf = append(buf, '\n')
	}
	return buf, nil
}

// append adds a record and returns its sequence number. head carries the
// record's own fields; its kind, sequence and time are set here. After an error
// nothing was recorded: the number is not used up, and the next append takes the
// file from the last whole record.
func (j *Journal) append(kind string, head Frame, body []byte) (uint64, error) {
	if len(body) > maxFrameBody {
		return 0, errBodyTooLarge
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	stamp := nowStamp
	if j.stamp != nil {
		stamp = j.stamp
	}
	head.K, head.S, head.T = kind, j.next, stamp()
	b, err := encodeRecord(head, body)
	if err != nil {
		return 0, err
	}
	if err := j.closeFullLocked(); err != nil {
		return 0, err
	}
	if err := j.makeRoomLocked(int64(len(b))); err != nil {
		return 0, err
	}
	if err := j.openSegmentLocked(); err != nil {
		return 0, err
	}
	s := j.segs[len(j.segs)-1]
	if err := j.writeLocked(s, b); err != nil {
		return 0, err
	}
	head.N = int64(len(body))
	s.add(head, int64(len(b)))
	j.next++
	j.changedLocked()
	return head.S, nil
}

// writeLocked puts b after the last whole record. What a failed write left is
// taken off first, so a shorter record can never be followed by the rest of an
// earlier, longer one.
func (j *Journal) writeLocked(s *segment, b []byte) error {
	if j.dirty {
		if err := j.out.Truncate(s.size); err != nil {
			return fmt.Errorf("keeper: taking back a partial record: %w", err)
		}
		j.dirty = false
	}
	j.dirty = true
	if err := j.step("write"); err != nil {
		_, _ = j.out.WriteAt(b[:len(b)/2], s.size)
		return err
	}
	if _, err := j.out.WriteAt(b, s.size); err != nil {
		return fmt.Errorf("keeper: writing the journal: %w", err)
	}
	j.dirty = false
	return nil
}

// closeFullLocked ends the open segment once it is full. It is synced here: of
// all the segments only the newest can lose anything to a power cut.
func (j *Journal) closeFullLocked() error {
	if !j.open {
		return nil
	}
	s := j.segs[len(j.segs)-1]
	if s.count == 0 || s.size < j.segSize {
		return nil
	}
	if j.out != nil {
		if j.dirty {
			if err := j.out.Truncate(s.size); err != nil {
				return fmt.Errorf("keeper: taking back a partial record: %w", err)
			}
			j.dirty = false
		}
		if err := j.out.Sync(); err != nil {
			return fmt.Errorf("keeper: syncing a segment: %w", err)
		}
		_ = j.out.Close()
	}
	j.open, j.out = false, nil
	return nil
}

func (j *Journal) openSegmentLocked() error {
	if j.open {
		if j.out != nil {
			return nil
		}
		f, err := os.OpenFile(filepath.Join(j.dir, j.segs[len(j.segs)-1].name), os.O_RDWR, 0)
		if err != nil {
			return fmt.Errorf("keeper: opening a segment: %w", err)
		}
		j.out = f
		return nil
	}
	name := fmt.Sprintf("%016d.j", j.next)
	path := filepath.Join(j.dir, name)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("keeper: creating a segment: %w", err)
	}
	if _, err := f.Write([]byte(segmentHeader)); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return fmt.Errorf("keeper: creating a segment: %w", err)
	}
	syncDir(j.dir)
	j.segs = append(j.segs, &segment{name: name, head: int64(len(segmentHeader)), size: int64(len(segmentHeader))})
	j.open, j.out, j.dirty = true, f, false
	return nil
}

// makeRoomLocked applies the bound: whole oldest segments go until a record of
// extra bytes fits, with the header of the segment it will open when none is
// open. The segment being written is never one of them, so a journal can pass its
// bound by at most that segment.
func (j *Journal) makeRoomLocked(extra int64) error {
	total := extra
	if !j.open {
		total += int64(len(segmentHeader))
	}
	for _, s := range j.segs {
		total += s.size
	}
	if total <= j.bound {
		return nil
	}
	closed := len(j.segs)
	if j.open {
		closed--
	}
	fl := j.fl
	for _, s := range j.segs[:max(0, closed)] {
		if total <= j.bound {
			break
		}
		total -= s.size
		if s.last <= fl.Through {
			continue // counted already; its file could not be removed then
		}
		fl.Through = s.last
		fl.Lines += s.lines
		fl.Bytes += s.body
	}
	if err := j.setFloorLocked(fl); err != nil {
		return err
	}
	return j.applyFloorLocked()
}

func (j *Journal) coveredLocked(s *segment) bool { return s.count > 0 && s.first <= j.fl.Through }

// setFloorLocked replaces the floor file. Only then does the floor move: a disk
// too full for it deletes nothing.
func (j *Journal) setFloorLocked(fl floor) error {
	if fl == j.fl {
		return nil
	}
	fl.Journal = segmentVersion
	b, err := json.Marshal(fl)
	if err != nil {
		return err
	}
	if err := writeFileSync(floorPath(j.dir), append(b, '\n')); err != nil {
		return fmt.Errorf("keeper: writing the journal floor: %w", err)
	}
	j.fl = fl
	return j.step("floor")
}

// applyFloorLocked makes the files agree with the floor: segments it covers are
// deleted, oldest first, and the one it covers in part is rewritten. It can be
// repeated after a failure, and does nothing when they already agree.
func (j *Journal) applyFloorLocked() error {
	for len(j.segs) > 0 && j.coveredLocked(j.segs[0]) {
		s := j.segs[0]
		if s.last > j.fl.Through {
			return j.rewriteLocked(s)
		}
		if err := os.Remove(filepath.Join(j.dir, s.name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("keeper: deleting a segment: %w", err)
		}
		j.segs = j.segs[1:]
		if len(j.segs) == 0 && j.open {
			if j.out != nil {
				_ = j.out.Close()
			}
			j.open, j.out, j.dirty = false, nil, false
		}
		if err := j.step("delete"); err != nil {
			return err
		}
	}
	return nil
}

// rewriteLocked replaces a segment's file by one without the records the floor
// covers. The rest is copied byte for byte, so what a later build wrote and this
// one cannot read is still there afterwards. The old file stays until the new one
// is whole and on disk, and the name does not change, so there is no moment at
// which a crash could lose a record or leave it twice.
func (j *Journal) rewriteLocked(s *segment) error {
	path := filepath.Join(j.dir, s.name)
	kept := &segment{name: s.name, head: s.head, size: s.head, gen: s.gen + 1}
	from := s.size
	_, _, bad, err := scan(path, s.size, false, false, func(f Frame, at, size int64, _ []byte) error {
		if f.S > j.fl.Through {
			from = min(from, at)
			kept.add(f, size)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if bad != nil {
		return fmt.Errorf("%w: %s: %v", ErrJournalCorrupt, s.name, bad)
	}

	old, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("keeper: opening a segment: %w", err)
	}
	defer old.Close()
	f, err := os.CreateTemp(j.dir, tmpPrefix+"*")
	if err != nil {
		return fmt.Errorf("keeper: rewriting a segment: %w", err)
	}
	tmp := f.Name()
	giveUp := func(err error) error {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("keeper: rewriting a segment: %w", err)
	}
	if _, err := io.Copy(f, io.NewSectionReader(old, 0, s.head)); err != nil {
		return giveUp(err)
	}
	if err := j.step("rewrite"); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := io.Copy(f, io.NewSectionReader(old, from, s.size-from)); err != nil {
		return giveUp(err)
	}
	if err := f.Sync(); err != nil {
		return giveUp(err)
	}
	if err := j.step("rename"); err != nil {
		_ = f.Close()
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return giveUp(err)
	}
	syncDir(j.dir)
	*s = *kept
	if j.open && s == j.segs[len(j.segs)-1] {
		if j.out != nil {
			_ = j.out.Close()
		}
		j.out, j.dirty = f, false
		return nil
	}
	return f.Close()
}

// trim removes every record numbered through or lower from the files. When it
// returns nil no file holds a byte of them. That is a promise about files, not
// about erased disk blocks.
func (j *Journal) trim(through uint64) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if through >= j.next {
		return fmt.Errorf("keeper: trim through %d, past the last record %d", through, j.next-1)
	}
	fl := j.fl
	fl.Trimmed = max(fl.Trimmed, through)
	fl.Through = max(fl.Through, through)
	if err := j.setFloorLocked(fl); err != nil {
		return err
	}
	err := j.applyFloorLocked()
	j.changedLocked()
	return err
}

// probe reports whether the journal's disk takes a write now.
func (j *Journal) probe() error {
	f, err := os.CreateTemp(j.dir, tmpPrefix+"*")
	if err != nil {
		return err
	}
	_, werr := f.Write(make([]byte, 4096))
	serr := f.Sync()
	_ = f.Close()
	return errors.Join(werr, serr, os.Remove(f.Name()))
}

func (j *Journal) last() uint64 {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.next - 1
}

func (j *Journal) floorNow() floor {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.fl
}

// changed is closed at the next change. A reader takes it before it reads, so a
// record written in between still wakes it.
func (j *Journal) changed() <-chan struct{} {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.ch
}

func (j *Journal) changedLocked() {
	close(j.ch)
	j.ch = make(chan struct{})
}

func (j *Journal) close() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.out == nil {
		return nil
	}
	err := errors.Join(j.out.Sync(), j.out.Close())
	j.out = nil
	return err
}

// reader walks the journal's files from one sequence number on, for one
// connection. It holds one open file and one buffer.
type reader struct {
	j    *Journal
	next uint64

	seg *segment
	gen int
	f   *os.File
	br  *bufio.Reader
	off int64 // how far into the file the next record starts
	end int64 // how far whole records go
	src int64 // how far the buffer has read
}

func (j *Journal) reader(from uint64) *reader { return &reader{j: j, next: max(1, from)} }

// Read serves the buffer from the part of the file that is whole records.
func (r *reader) Read(p []byte) (int, error) {
	if r.src >= r.end {
		return 0, io.EOF
	}
	n, err := r.f.ReadAt(p[:min(int64(len(p)), r.end-r.src)], r.src)
	r.src += int64(n)
	if n > 0 {
		return n, nil
	}
	return 0, err
}

func (r *reader) close() {
	if r.f != nil {
		_ = r.f.Close()
	}
	r.f, r.seg = nil, nil
}

// errCaughtUp is what read answers when the reader has had everything.
var errCaughtUp = errors.New("keeper: no more records")

// read returns the next record, its bytes exactly as they are on disk. When the
// record that is due is gone it returns the floor instead, once, and goes on
// after it.
func (r *reader) read() (f Frame, raw []byte, gone *floor, err error) {
	for {
		gone, err := r.place()
		if gone != nil || err != nil {
			return Frame{}, nil, gone, err
		}
		for r.off < r.end {
			f, size, raw, err := readRecord(r.br, r.end-r.off, true)
			if err != nil {
				return Frame{}, nil, nil, fmt.Errorf("%w: %v", ErrJournalCorrupt, err)
			}
			r.off += size
			if f.S < r.next {
				continue
			}
			r.next = f.S + 1
			return f, raw, nil, nil
		}
	}
}

// place finds the file that holds the next record and opens it. The file is
// opened while the journal cannot change, so it is never one a trim is replacing.
func (r *reader) place() (*floor, error) {
	j := r.j
	j.mu.Lock()
	defer j.mu.Unlock()
	if r.next <= j.fl.Through {
		fl := j.fl
		r.next = fl.Through + 1
		return &fl, nil
	}
	if r.next >= j.next {
		return nil, errCaughtUp
	}
	i := sort.Search(len(j.segs), func(i int) bool { return j.segs[i].count == 0 || j.segs[i].first > r.next }) - 1
	if i < 0 || j.segs[i].last < r.next {
		return nil, fmt.Errorf("%w: record %d is in no segment", ErrJournalCorrupt, r.next)
	}
	s := j.segs[i]
	if r.seg != s || r.gen != s.gen {
		r.close()
		f, err := os.Open(filepath.Join(j.dir, s.name))
		if err != nil {
			return nil, fmt.Errorf("keeper: opening a segment: %w", err)
		}
		r.seg, r.gen, r.f = s, s.gen, f
		r.off, r.src = s.head, s.head
		if r.br == nil {
			r.br = bufio.NewReaderSize(r, 64<<10)
		} else {
			r.br.Reset(r)
		}
	}
	r.end = s.size
	return nil, nil
}

// syncDir makes a file's creation or rename last. Not every file system can do
// it, and nothing here depends on it more than on the data's own sync.
func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}

// writeFileSync writes data to path through a temporary file and rename, then
// syncs the directory, so a reader never sees a half-written file.
func writeFileSync(path string, data []byte) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, tmpPrefix+"*")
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
	syncDir(dir)
	return nil
}

// nowStamp is the time format the journal uses.
func nowStamp() string { return time.Now().UTC().Format(time.RFC3339Nano) }
