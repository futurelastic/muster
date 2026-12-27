package keeper

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func openTestJournal(t *testing.T, dir string, seg, bound int64) *Journal {
	t.Helper()
	j, err := openJournal(filepath.Join(dir, "journal"), seg, bound)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = j.close() })
	return j
}

func add(t *testing.T, j *Journal, bodies ...string) {
	t.Helper()
	for _, b := range bodies {
		if _, err := j.append(kOut, Frame{}, []byte(b)); err != nil {
			t.Fatal(err)
		}
	}
}

// readAll follows a reader until it has caught up: bodies, numbers, and what it
// was told is gone.
func readAll(t *testing.T, r *reader) (text []string, seqs []uint64, gone []floor) {
	t.Helper()
	for {
		f, raw, fl, err := r.read()
		switch {
		case errors.Is(err, errCaughtUp):
			return text, seqs, gone
		case err != nil:
			t.Fatal(err)
		case fl != nil:
			gone = append(gone, *fl)
		default:
			_, body, _, err := readFrame(newReader(raw))
			if err != nil {
				t.Fatalf("record %d is not a frame: %v", f.S, err)
			}
			text, seqs = append(text, string(body)), append(seqs, f.S)
		}
	}
}

// files is every file of the journal, by name.
func files(t *testing.T, dir string) map[string]string {
	t.Helper()
	ents, err := os.ReadDir(filepath.Join(dir, "journal"))
	if err != nil {
		t.Fatal(err)
	}
	all := map[string]string{}
	for _, e := range ents {
		b, err := os.ReadFile(filepath.Join(dir, "journal", e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		all[e.Name()] = string(b)
	}
	return all
}

func kept(t *testing.T, dir string) (text []string, k Kept) {
	t.Helper()
	k, err := OpenJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range k.Records {
		text = append(text, string(r.Body))
	}
	return text, k
}

func want(t *testing.T, what string, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s = %v, want %v", what, got, want)
	}
}

func TestJournalAppendAndRead(t *testing.T) {
	dir := t.TempDir()
	j := openTestJournal(t, dir, 200, 0) // a few records a segment
	r := j.reader(0)
	add(t, j, "a", "", "c")
	text, seqs, gone := readAll(t, r)
	want(t, "text", text, []string{"a", "", "c"})
	want(t, "numbers", seqs, []uint64{1, 2, 3})
	want(t, "gone", len(gone), 0)
	// The same reader goes on, over segment edges.
	add(t, j, "d", "e", "f", "g")
	text, _, _ = readAll(t, r)
	want(t, "text", text, []string{"d", "e", "f", "g"})
	text, seqs, _ = readAll(t, j.reader(5))
	want(t, "text from 5", text, []string{"e", "f", "g"})
	want(t, "numbers from 5", seqs, []uint64{5, 6, 7})
	if n := len(files(t, dir)); n < 2 {
		t.Fatalf("%d segments; the edges were not tested", n)
	}
	for name, b := range files(t, dir) {
		if !strings.HasPrefix(b, segmentHeader) {
			t.Fatalf("%s has no header", name)
		}
	}
}

// TestJournalOpenChangesNothing: a journal with nothing to repair is only read.
func TestJournalOpenChangesNothing(t *testing.T) {
	dir := t.TempDir()
	j := openTestJournal(t, dir, 150, 0)
	add(t, j, "one", "two", "three", "four", "five")
	if err := j.close(); err != nil {
		t.Fatal(err)
	}
	stat := func() map[string]os.FileInfo {
		all := map[string]os.FileInfo{}
		for name := range files(t, dir) {
			st, err := os.Stat(filepath.Join(dir, "journal", name))
			if err != nil {
				t.Fatal(err)
			}
			all[name] = st
		}
		return all
	}
	before, content := stat(), files(t, dir)
	j = openTestJournal(t, dir, 150, 0)
	after := stat()
	want(t, "files", files(t, dir), content)
	for name, st := range before {
		if !os.SameFile(st, after[name]) || !st.ModTime().Equal(after[name].ModTime()) {
			t.Errorf("%s was written again by opening it", name)
		}
	}
	add(t, j, "six")
	text, k := kept(t, dir)
	want(t, "text", text, []string{"one", "two", "three", "four", "five", "six"})
	want(t, "the last number", k.Records[5].Seq, uint64(6))
}

// TestJournalTrimRewritesOneSegment: whole segments go, the one covered in part
// is rewritten, the others are not touched, and a reader in the middle of it all
// goes on.
func TestJournalTrimRewritesOneSegment(t *testing.T) {
	dir := t.TempDir()
	j := openTestJournal(t, dir, 180, 0) // three records a segment
	for i := 1; i <= 9; i++ {
		add(t, j, fmt.Sprintf("body%d", i))
	}
	behind, ahead := j.reader(0), j.reader(6)
	if _, _, _, err := ahead.read(); err != nil { // has the file open that is replaced
		t.Fatal(err)
	}
	names, err := segmentNames(filepath.Join(dir, "journal"))
	if err != nil || len(names) != 3 {
		t.Fatalf("segments %v, %v, want 3", names, err)
	}
	newest := filepath.Join(dir, "journal", names[2])
	before, _ := os.Stat(newest)
	if err := j.trim(5); err != nil {
		t.Fatal(err)
	}
	after, _ := os.Stat(newest)
	if !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) {
		t.Error("a segment the trim does not touch was written again")
	}
	for name, b := range files(t, dir) {
		for i := 1; i <= 5; i++ {
			if strings.Contains(b, fmt.Sprintf("body%d", i)) {
				t.Errorf("%s still holds record %d", name, i)
			}
		}
	}
	add(t, j, "body10")
	_, seqs, gone := readAll(t, behind)
	want(t, "numbers behind the trim", seqs, []uint64{6, 7, 8, 9, 10})
	if len(gone) != 1 || gone[0].Through != 5 || gone[0].Trimmed != 5 || gone[0].Lines != 0 {
		t.Fatalf("gone = %+v", gone)
	}
	_, seqs, gone = readAll(t, ahead)
	want(t, "numbers ahead of the trim", seqs, []uint64{7, 8, 9, 10})
	want(t, "drops ahead of the trim", len(gone), 0)

	// All of it: the count does not start again, not even after another open.
	if err := j.trim(10); err != nil {
		t.Fatal(err)
	}
	if names, _ := segmentNames(filepath.Join(dir, "journal")); len(names) != 0 {
		t.Fatalf("left %v", names)
	}
	if err := j.trim(11); err == nil {
		t.Fatal("a trim past the last record was taken")
	}
	_ = j.close()
	j = openTestJournal(t, dir, 180, 0)
	add(t, j, "body11")
	_, seqs, _ = readAll(t, j.reader(0))
	want(t, "numbers after everything was trimmed", seqs, []uint64{11})
}

// segmentBytes is what the bound counts: every byte of every segment.
func segmentBytes(t *testing.T, dir string) (size int64) {
	t.Helper()
	for name, b := range files(t, dir) {
		if name != "floor" {
			size += int64(len(b))
		}
	}
	return size
}

// TestJournalBoundCountsTheHeader: a record that opens a segment needs room for
// the segment's header too, and one that joins the open segment does not. The
// time is fixed, so every record here is the same length.
func TestJournalBoundCountsTheHeader(t *testing.T) {
	const at, body = "2000-01-01T00:00:00Z", "0123456789"
	rec, err := encodeRecord(Frame{K: kOut, S: 1, T: at}, []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	r, h := int64(len(rec)), int64(len(segmentHeader))
	for _, c := range []struct {
		name    string
		seg     int64 // a segment this long is full
		before  int   // records there when the bound is set
		bound   int64
		through uint64 // what the next record drops
	}{
		{"a new segment, room for the record alone", 1, 2, 2*(h+r) + r, 1},
		{"a new segment, one byte short of the header", 1, 2, 3*(h+r) - 1, 1},
		{"a new segment, room for both", 1, 2, 3 * (h + r), 0},
		{"the open segment, room for the record", h + 2*r, 3, (h + 2*r) + (h + r) + r, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			j := openTestJournal(t, dir, c.seg, 0)
			j.stamp = func() string { return at }
			for i := 0; i < c.before; i++ {
				add(t, j, body)
			}
			j.bound = c.bound
			add(t, j, body)
			if size := segmentBytes(t, dir); size > c.bound {
				t.Errorf("the journal is %d bytes, over its bound of %d", size, c.bound)
			}
			want(t, "dropped through", j.floorNow().Through, c.through)
		})
	}
}

// TestJournalBound: whole oldest segments go, counted, and any number of drops
// read as one.
func TestJournalBound(t *testing.T) {
	dir := t.TempDir()
	j := openTestJournal(t, dir, 1, 600) // one record a segment
	slow := j.reader(1)
	add(t, j, "0123456789")
	if _, _, _, err := slow.read(); err != nil {
		t.Fatal(err)
	}
	if _, err := j.append(kSent, Frame{Of: 1}, nil); err != nil { // not a line
		t.Fatal(err)
	}
	for i := 0; i < 20; i++ {
		add(t, j, "0123456789")
	}
	if size := segmentBytes(t, dir); size > 600 {
		t.Fatalf("the journal is %d bytes, over its bound", size)
	}
	_, seqs, gone := readAll(t, slow)
	if len(gone) != 1 {
		t.Fatalf("a reader the bound overtook was told %d times: %+v", len(gone), gone)
	}
	fl := gone[0]
	if fl.Trimmed != 0 || fl.Lines != int64(fl.Through)-1 || fl.Bytes != 10*fl.Lines {
		t.Fatalf("floor = %+v: every record but one is a line of 10 bytes", fl)
	}
	want(t, "the first number after the drop", seqs[0], fl.Through+1)
	want(t, "the last number", seqs[len(seqs)-1], uint64(22))
	_, k := kept(t, dir)
	if k.Through != fl.Through || k.Lines != fl.Lines || k.Records[0].Seq != fl.Through+1 {
		t.Fatalf("read without a keeper: %+v, want what the floor says: %+v", k, fl)
	}
	// By trimming, the service has accounted for the drop.
	if err := j.trim(fl.Through - 1); err != nil {
		t.Fatal(err)
	}
	now := j.floorNow()
	if now.Through != fl.Through || now.Trimmed != fl.Through-1 || now.Lines != fl.Lines {
		t.Fatalf("floor after a trim below it = %+v, was %+v", now, fl)
	}
}

// TestJournalTorn: the newest segment is cut at its first bad record, whatever is
// wrong with it. Anywhere else it is refused.
func TestJournalTorn(t *testing.T) {
	good, err := encodeRecord(Frame{K: kOut, S: 2, T: "t"}, []byte("two"))
	if err != nil {
		t.Fatal(err)
	}
	flipped := bytes.Replace(good, []byte("two"), []byte("tvo"), 1)
	for name, tail := range map[string][]byte{
		"half a head": good[:10],
		"half a body": good[:len(good)-2],
		"no last LF":  good[:len(good)-1],
		"a wrong sum": append(flipped, good...),
		"zeros":       make([]byte, 500),
		"no number":   []byte(`{"k":"out"}` + "\n"),
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			j := openTestJournal(t, dir, 0, 0)
			add(t, j, "one")
			_ = j.close()
			path := filepath.Join(dir, "journal", "0000000000000001.j")
			whole, _ := os.ReadFile(path)
			if err := os.WriteFile(path, append(whole, tail...), 0o600); err != nil {
				t.Fatal(err)
			}
			text, _ := kept(t, dir)
			want(t, "read without a keeper", text, []string{"one"})
			j = openTestJournal(t, dir, 0, 0)
			want(t, "the file", files(t, dir)["0000000000000001.j"], string(whole))
			add(t, j, "next")
			text, k := kept(t, dir)
			want(t, "text", text, []string{"one", "next"})
			want(t, "the number", k.Records[1].Seq, uint64(2))
			_ = j.close()

			// The same damage with a segment after it.
			if err := os.WriteFile(path, append(whole, tail...), 0o600); err != nil {
				t.Fatal(err)
			}
			later := filepath.Join(dir, "journal", "0000000000000009.j")
			if err := os.WriteFile(later, []byte(segmentHeader), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := openJournal(filepath.Join(dir, "journal"), 0, 0); !errors.Is(err, ErrJournalCorrupt) {
				t.Fatalf("damage in the middle = %v, want ErrJournalCorrupt", err)
			}
			if _, err := OpenJournal(dir); !errors.Is(err, ErrJournalCorrupt) {
				t.Fatalf("read without a keeper = %v, want ErrJournalCorrupt", err)
			}
		})
	}
	// A segment that was only being created holds nothing.
	for _, b := range []string{"", `{"jour`} {
		dir := t.TempDir()
		j := openTestJournal(t, dir, 1, 0)
		add(t, j, "one")
		_ = j.close()
		if err := os.WriteFile(filepath.Join(dir, "journal", "0000000000000002.j"), []byte(b), 0o600); err != nil {
			t.Fatal(err)
		}
		j = openTestJournal(t, dir, 1, 0)
		add(t, j, "two")
		text, _ := kept(t, dir)
		want(t, "text", text, []string{"one", "two"})
	}
	// A segment missing from the middle is not a shorter journal.
	dir := t.TempDir()
	j := openTestJournal(t, dir, 1, 0)
	add(t, j, "one", "two", "three")
	_ = j.close()
	if err := os.Remove(filepath.Join(dir, "journal", "0000000000000002.j")); err != nil {
		t.Fatal(err)
	}
	if _, err := openJournal(filepath.Join(dir, "journal"), 1, 0); !errors.Is(err, ErrJournalCorrupt) {
		t.Fatalf("a missing segment = %v, want ErrJournalCorrupt", err)
	}
}

// TestJournalCrash stops the work at every step of a trim and of a bound, the way
// a crash would, and opens the journal again. Nothing that was to stay is lost or
// doubled, nothing that was to go is left, and no temporary file stays.
func TestJournalCrash(t *testing.T) {
	crash := errors.New("crash")
	for _, step := range []string{"floor", "delete", "rewrite", "rename"} {
		t.Run(step, func(t *testing.T) {
			dir := t.TempDir()
			j := openTestJournal(t, dir, 180, 0)
			for i := 1; i <= 8; i++ {
				add(t, j, fmt.Sprintf("body%d", i))
			}
			hit := false
			j.fault = func(s string) error {
				if s == step {
					hit = true
					return crash
				}
				return nil
			}
			if err := j.trim(5); !errors.Is(err, crash) || !hit {
				t.Fatalf("trim = %v, the step was reached: %v", err, hit)
			}
			// What a reader without a keeper sees is right already.
			text, _ := kept(t, dir)
			want(t, "right after the crash", text, []string{"body6", "body7", "body8"})

			j = openTestJournal(t, dir, 180, 0)
			for name, b := range files(t, dir) {
				if strings.HasPrefix(name, tmpPrefix) {
					t.Errorf("%s was left behind", name)
				}
				if strings.Contains(b, "body5") || strings.Contains(b, "body1") {
					t.Errorf("%s holds what was trimmed", name)
				}
			}
			add(t, j, "body9")
			text, k := kept(t, dir)
			want(t, "after the next open", text, []string{"body6", "body7", "body8", "body9"})
			want(t, "the number", k.Records[3].Seq, uint64(9))
		})
	}
}

// TestJournalFailedTrimCanBeRepeated: the service is answered `journal` and sends
// the same trim again.
func TestJournalFailedTrimCanBeRepeated(t *testing.T) {
	dir := t.TempDir()
	j := openTestJournal(t, dir, 0, 0)
	add(t, j, "secret one", "two")
	full := errors.New("disk full")
	j.fault = func(s string) error {
		if s == "rewrite" {
			return full
		}
		return nil
	}
	if err := j.trim(1); !errors.Is(err, full) {
		t.Fatalf("trim = %v", err)
	}
	add(t, j, "three") // the trim's trouble is not the next line's
	j.fault = nil
	if err := j.trim(1); err != nil {
		t.Fatal(err)
	}
	if b := files(t, dir)["0000000000000001.j"]; strings.Contains(b, "secret one") {
		t.Fatalf("still there: %q", b)
	}
	text, _ := kept(t, dir)
	want(t, "text", text, []string{"two", "three"})
}

// TestJournalFailedWrite: a write that got half way uses up no number and leaves
// nothing in the file for the next record to follow.
func TestJournalFailedWrite(t *testing.T) {
	dir := t.TempDir()
	j := openTestJournal(t, dir, 0, 0)
	add(t, j, "one")
	full := errors.New("disk full")
	j.fault = func(s string) error {
		if s == "write" {
			return full
		}
		return nil
	}
	long := bytes.Repeat([]byte("long"), 1000)
	r := j.reader(0)
	for i := 0; i < 3; i++ {
		if _, err := j.append(kOut, Frame{}, long); !errors.Is(err, full) {
			t.Fatalf("append = %v", err)
		}
	}
	text, _, _ := readAll(t, r)
	want(t, "read meanwhile", text, []string{"one"})
	j.fault = nil
	add(t, j, "two") // shorter than what the failed write left
	_ = j.close()
	text, k := kept(t, dir)
	want(t, "text", text, []string{"one", "two"})
	want(t, "the number", k.Records[1].Seq, uint64(2))
	if b := files(t, dir)["0000000000000001.j"]; strings.Contains(b, "long") {
		t.Fatal("a part of the failed record is still in the file")
	}
	j = openTestJournal(t, dir, 0, 0)
	want(t, "the last number after another open", j.last(), uint64(2))
	// A body no reader would take is refused before anything is written.
	if _, err := j.append(kOut, Frame{}, make([]byte, maxFrameBody+1)); !errors.Is(err, errBodyTooLarge) {
		t.Fatalf("append of a body over the limit = %v", err)
	}
	want(t, "the last number", j.last(), uint64(2))
}

// TestJournalKeepsWhatItCannotRead: fields and kinds of a later version of the
// same format are there, byte for byte, after a rewrite and for the service.
func TestJournalKeepsWhatItCannotRead(t *testing.T) {
	dir := t.TempDir()
	jdir := filepath.Join(dir, "journal")
	if err := os.Mkdir(jdir, 0o700); err != nil {
		t.Fatal(err)
	}
	const header = `{"journal":1,"later":"a field"}` + "\n"
	const first = `{"k":"out","s":1,"t":"t"}` + "\n"
	rest := `{"k":"future","s":2,"t":"t","x":{"y":[1, 2]}}` + "\n" +
		`{"k":"out","later":7,"s":3,"t":"t","n":2,"c":3633523372}` + "\nhi\n"
	if err := os.WriteFile(filepath.Join(jdir, "0000000000000001.j"), []byte(header+first+rest), 0o600); err != nil {
		t.Fatal(err)
	}
	j := openTestJournal(t, dir, 0, 0)
	if err := j.trim(1); err != nil {
		t.Fatal(err)
	}
	want(t, "the file after a rewrite", files(t, dir)["0000000000000001.j"], header+rest)
	var sent string
	for r := j.reader(2); ; {
		_, raw, _, err := r.read()
		if err != nil {
			break
		}
		sent += string(raw)
	}
	want(t, "what a service is sent", sent, rest)
	add(t, j, "next")
	text, _ := kept(t, dir)
	want(t, "text", text, []string{"", "hi", "next"})
}

func TestJournalNewerIsLeftAlone(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "journal"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(floorPath(filepath.Join(dir, "journal")), []byte(`{"journal":2,"through":"other"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	before := files(t, dir)
	if _, err := openJournal(filepath.Join(dir, "journal"), 0, 0); !errors.Is(err, ErrJournalNewer) {
		t.Fatalf("a newer floor = %v", err)
	}
	want(t, "the files", files(t, dir), before)
}

// TestJournalIsNotHeldInMemory: a full journal costs what an empty one does.
func TestJournalIsNotHeldInMemory(t *testing.T) {
	dir := t.TempDir()
	heap := func() int64 {
		var m runtime.MemStats
		runtime.GC()
		runtime.GC()
		runtime.ReadMemStats(&m)
		return int64(m.HeapAlloc)
	}
	line := strings.Repeat("0123456789abcdef", 256) // 4 KiB
	before := heap()
	j := openTestJournal(t, dir, 1<<20, 0)
	for i := 0; i < 8192; i++ { // 32 MiB
		add(t, j, line)
	}
	if grown := heap() - before; grown > 2<<20 {
		t.Errorf("writing 32 MiB grew the heap by %d bytes", grown)
	}
	_ = j.close()
	j = openTestJournal(t, dir, 1<<20, 0)
	if grown := heap() - before; grown > 2<<20 {
		t.Errorf("opening 32 MiB grew the heap by %d bytes", grown)
	}
	runtime.KeepAlive(j)
}

// numbers reads the records from to to, and what of them is gone.
func numbers(t *testing.T, dir string, from, to uint64, each func(Record)) (seqs []uint64, through uint64) {
	t.Helper()
	through, err := ReadJournal(dir, from, to, func(r Record) error {
		if want := fmt.Sprintf("record %d", r.Seq); string(r.Body) != want {
			t.Errorf("record %d holds %q", r.Seq, r.Body)
		}
		seqs = append(seqs, r.Seq)
		if each != nil {
			each(r)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return seqs, through
}

func upTo(from, to uint64) (out []uint64) {
	for ; from <= to; from++ {
		out = append(out, from)
	}
	return out
}

func TestReadJournal(t *testing.T) {
	dir := t.TempDir()
	if seqs, through := numbers(t, dir, 1, 9, nil); seqs != nil || through != 0 {
		t.Fatalf("no journal reads as %v, through %d", seqs, through)
	}
	j := openTestJournal(t, dir, 200, 0) // a few records a segment
	for n := 1; n <= 40; n++ {
		add(t, j, fmt.Sprintf("record %d", n))
	}
	if n := len(files(t, dir)); n < 8 {
		t.Fatalf("the journal is in %d files", n)
	}
	for _, r := range [][2]uint64{{1, 40}, {1, 1}, {7, 23}, {40, 40}, {38, 99}, {12, 12}} {
		seqs, through := numbers(t, dir, r[0], r[1], nil)
		want(t, fmt.Sprint(r), seqs, upTo(r[0], min(r[1], 40)))
		want(t, "through", through, uint64(0))
	}
	if seqs, _ := numbers(t, dir, 5, 4, nil); seqs != nil {
		t.Errorf("an empty range reads as %v", seqs)
	}
	if err := j.trim(10); err != nil {
		t.Fatal(err)
	}
	seqs, through := numbers(t, dir, 1, 15, nil)
	want(t, "after a trim", seqs, upTo(11, 15))
	want(t, "through", through, uint64(10))

	// The floor moves before the files do, so a read can meet records that are gone.
	fl := j.floorNow()
	fl.Trimmed, fl.Through = 13, 13
	j.mu.Lock()
	err := j.setFloorLocked(fl)
	j.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	seqs, through = numbers(t, dir, 1, 15, nil)
	want(t, "between the floor and the files", seqs, upTo(14, 15))
	want(t, "through", through, uint64(13))

	stop := errors.New("stop")
	if _, err := ReadJournal(dir, 1, 40, func(Record) error { return stop }); !errors.Is(err, stop) {
		t.Errorf("an error of the caller's is answered %v", err)
	}
}

// The keeper goes on writing: each read has every record that was whole when it began, in
// order, and never half of one.
func TestReadJournal_WhileTheKeeperWrites(t *testing.T) {
	dir := t.TempDir()
	j := openTestJournal(t, dir, 400, 0)
	const all = 600
	failed := make(chan error, 1)
	go func() {
		defer close(failed)
		for n := 1; n <= all; n++ {
			if _, err := j.append(kOut, Frame{}, fmt.Appendf(nil, "record %d", n)); err != nil {
				failed <- err
				return
			}
		}
	}()
	for have := uint64(0); have < all; {
		before := j.last()
		seqs, _ := numbers(t, dir, 1, 1<<40, nil)
		if have = uint64(len(seqs)); have < before {
			t.Fatalf("a read that began at record %d has %d", before, have)
		}
		want(t, "the records", seqs, upTo(1, have))
	}
	if err := <-failed; err != nil {
		t.Fatal(err)
	}
}

// The keeper drops segments during the read: what is missing is said to be gone.
func TestReadJournal_WhileSegmentsGo(t *testing.T) {
	dir := t.TempDir()
	j := openTestJournal(t, dir, 200, 2000)
	next := 0
	write := func() {
		next++
		add(t, j, fmt.Sprintf("record %d", next))
	}
	for range 20 {
		write()
	}
	if j.floorNow().Through != 0 {
		t.Fatal("the bound is passed already")
	}
	last := j.last()
	seqs, through := numbers(t, dir, 1, last, func(r Record) {
		if r.Seq == 1 {
			for j.floorNow().Through < 10 {
				write()
			}
		}
	})
	if through < 10 || seqs[0] != 1 || slices.Contains(seqs, 9) {
		t.Fatalf("read %v, through %d", seqs, through)
	}
	above := slices.IndexFunc(seqs, func(n uint64) bool { return n > through })
	want(t, "all that is kept", seqs[above:], upTo(through+1, last))
}
