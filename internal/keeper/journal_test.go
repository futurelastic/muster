package keeper

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func openTestJournal(t *testing.T, dir string, seg, bound int64) *Journal {
	t.Helper()
	j, err := openJournal(filepath.Join(dir, "journal"), seg, bound)
	if err != nil {
		t.Fatal(err)
	}
	return j
}

// TestJournalAppendSince checks records come back in order and the sequence
// never restarts.
func TestJournalAppendSince(t *testing.T) {
	dir := t.TempDir()
	j := openTestJournal(t, dir, 0, 0)
	a := j.append(kOut, Frame{}, []byte("a"))
	b := j.append(kOut, Frame{}, []byte("b"))
	c := j.append(kIn, Frame{ID: "x"}, []byte("c"))
	if a != 1 || b != 2 || c != 3 {
		t.Fatalf("seqs = %d,%d,%d, want 1,2,3", a, b, c)
	}
	recs, gap := j.since(0)
	if gap {
		t.Fatal("unexpected gap")
	}
	if len(recs) != 3 || string(recs[0].Body) != "a" || string(recs[2].Body) != "c" {
		t.Fatalf("recs = %+v", recs)
	}
	recs, gap = j.since(2)
	if len(recs) != 2 || recs[0].Seq != 2 || gap {
		t.Fatalf("since(2) = %+v gap=%v", recs, gap)
	}
}

// TestJournalReopen checks the sequence continues after a reopen, not from one.
func TestJournalReopen(t *testing.T) {
	dir := t.TempDir()
	j := openTestJournal(t, dir, 0, 0)
	j.append(kOut, Frame{}, []byte("a"))
	j.append(kOut, Frame{}, []byte("b"))
	if err := j.close(); err != nil {
		t.Fatal(err)
	}
	j2 := openTestJournal(t, dir, 0, 0)
	if got := j2.append(kOut, Frame{}, []byte("c")); got != 3 {
		t.Fatalf("next seq = %d, want 3", got)
	}
	recs, _ := j2.since(0)
	if len(recs) != 3 {
		t.Fatalf("reopened with %d records, want 3", len(recs))
	}
}

// TestJournalTrim checks a trim rewrites files and that nothing numbered at or
// below the trim survives on disk.
func TestJournalTrim(t *testing.T) {
	dir := t.TempDir()
	j := openTestJournal(t, dir, 0, 0)
	j.append(kOut, Frame{}, []byte("a"))
	j.append(kOut, Frame{}, []byte("b"))
	j.append(kOut, Frame{}, []byte("c"))
	if err := j.trim(2); err != nil {
		t.Fatal(err)
	}
	onDisk, err := OpenJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range onDisk {
		if r.Seq <= 2 {
			t.Fatalf("record %d survived a trim through 2", r.Seq)
		}
	}
	if len(onDisk) != 1 || onDisk[0].Seq != 3 {
		t.Fatalf("on disk = %+v", onDisk)
	}
}

// TestJournalBound checks whole segments are dropped and the floor records it.
func TestJournalBound(t *testing.T) {
	dir := t.TempDir()
	// One record per segment, and a bound that holds about two.
	j := openTestJournal(t, dir, 64, 260)
	for i := 0; i < 20; i++ {
		j.append(kOut, Frame{}, []byte("0123456789"))
	}
	fl := j.floorSnapshot()
	if fl.Through == 0 {
		t.Fatal("bound dropped nothing")
	}
	if fl.Lines == 0 {
		t.Fatal("floor did not count dropped lines")
	}
	recs, gap := j.since(1)
	if !gap {
		t.Fatal("expected a gap for a reader at the dropped floor")
	}
	if len(recs) == 0 {
		t.Fatal("nothing kept")
	}
	// Reopen and confirm the floor is honoured and files match memory.
	j2 := openTestJournal(t, dir, 64, 260)
	recs2, _ := j2.since(0)
	if len(recs2) != len(recs) {
		t.Fatalf("reopen kept %d, want %d", len(recs2), len(recs))
	}
}

// TestJournalTornTail checks a half-written last record is cut off at the next
// open, not refused.
func TestJournalTornTail(t *testing.T) {
	dir := t.TempDir()
	j := openTestJournal(t, dir, 0, 0)
	j.append(kOut, Frame{}, []byte("good"))
	if err := j.close(); err != nil {
		t.Fatal(err)
	}
	// Append a torn record: a head with no body and no LF.
	names, _ := readSegmentNames(filepath.Join(dir, "journal"))
	seg := filepath.Join(dir, "journal", names[len(names)-1])
	f, err := os.OpenFile(seg, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"k":"out","s":2,"t":"x"`); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	j2 := openTestJournal(t, dir, 0, 0)
	recs, _ := j2.since(0)
	if len(recs) != 1 {
		t.Fatalf("kept %d records, want 1 (the torn one cut)", len(recs))
	}
	// The next sequence continues after the good record.
	if got := j2.append(kOut, Frame{}, []byte("next")); got != 2 {
		t.Fatalf("next seq = %d, want 2", got)
	}
}

// TestJournalNewerRefused checks a higher version is refused with no change.
func TestJournalNewerRefused(t *testing.T) {
	dir := t.TempDir()
	jdir := filepath.Join(dir, "journal")
	if err := os.MkdirAll(jdir, 0o700); err != nil {
		t.Fatal(err)
	}
	seg := filepath.Join(jdir, "0000000000000001.j")
	if err := os.WriteFile(seg, []byte(`{"journal":2}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(seg)
	_, err := openJournal(jdir, 0, 0)
	if !errors.Is(err, ErrJournalNewer) {
		t.Fatalf("err = %v, want ErrJournalNewer", err)
	}
	after, _ := os.ReadFile(seg)
	if !bytes.Equal(before, after) {
		t.Fatal("a newer journal was changed")
	}
}

// TestJournalSegmentHeader checks every segment opens with the version line.
func TestJournalSegmentHeader(t *testing.T) {
	dir := t.TempDir()
	j := openTestJournal(t, dir, 64, 0)
	for i := 0; i < 5; i++ {
		j.append(kOut, Frame{}, []byte("0123456789"))
	}
	names, _ := readSegmentNames(filepath.Join(dir, "journal"))
	if len(names) < 2 {
		t.Fatalf("expected several segments, got %v", names)
	}
	for _, n := range names {
		b, err := os.ReadFile(filepath.Join(dir, "journal", n))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.HasPrefix(b, []byte(`{"journal":1}`+"\n")) {
			t.Fatalf("segment %s has no header: %q", n, b[:min(20, len(b))])
		}
	}
}

// writeFloorFile drops a floor file with the given through, as a keeper would
// have left it before a crash.
func writeFloorFile(t *testing.T, jdir string, through uint64) {
	t.Helper()
	if err := os.MkdirAll(jdir, 0o700); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(floor{Journal: segmentVersion, Through: through})
	if err := os.WriteFile(filepath.Join(jdir, "floor"), append(b, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestJournalRecoversFloorAheadOfFiles covers oracle 9's crash between the floor
// file and the delete, and during a rewrite: the floor already records records
// gone while the segment files still hold them. The next open drops them and
// rewrites the files to match memory.
func TestJournalRecoversFloorAheadOfFiles(t *testing.T) {
	dir := t.TempDir()
	jdir := filepath.Join(dir, "journal")
	writeFloorFile(t, jdir, 2)

	var seg []byte
	seg = append(seg, `{"journal":1}`+"\n"...)
	seg = append(seg, encodeRecord(Record{Kind: kOut, Seq: 1, T: "t", Body: []byte("one")})...)
	seg = append(seg, encodeRecord(Record{Kind: kOut, Seq: 2, T: "t", Body: []byte("two")})...)
	seg = append(seg, encodeRecord(Record{Kind: kOut, Seq: 3, T: "t", Body: []byte("three")})...)
	if err := os.WriteFile(filepath.Join(jdir, "0000000000000001.j"), seg, 0o600); err != nil {
		t.Fatal(err)
	}

	j := openTestJournal(t, dir, 0, 0)
	recs, _ := j.since(0)
	if len(recs) != 1 || recs[0].Seq != 3 {
		t.Fatalf("kept %+v, want only seq 3", recs)
	}
	// The files were rewritten to match memory: nothing at or below the floor.
	onDisk, err := OpenJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(onDisk) != 1 || onDisk[0].Seq != 3 {
		t.Fatalf("on disk = %+v, want only seq 3", onDisk)
	}
	// The next sequence continues above the floor, not from one.
	if got := j.append(kOut, Frame{}, []byte("four")); got != 4 {
		t.Fatalf("next seq = %d, want 4", got)
	}
}

// TestJournalEmptiedContinuesSequence covers oracle 9's emptied journal: with a
// floor but no records, the next sequence is one above the floor, so the count
// never restarts in a directory.
func TestJournalEmptiedContinuesSequence(t *testing.T) {
	dir := t.TempDir()
	writeFloorFile(t, filepath.Join(dir, "journal"), 5)

	j := openTestJournal(t, dir, 0, 0)
	if got := j.append(kOut, Frame{}, []byte("x")); got != 6 {
		t.Fatalf("next seq = %d, want 6", got)
	}
}

// TestJournalUnknownKindSurvivesRewrite covers oracle 8's forward compatibility:
// a record kind this build does not know is kept, and a trim's rewrite does not
// drop it.
func TestJournalUnknownKindSurvivesRewrite(t *testing.T) {
	dir := t.TempDir()
	jdir := filepath.Join(dir, "journal")
	if err := os.MkdirAll(jdir, 0o700); err != nil {
		t.Fatal(err)
	}
	var seg []byte
	seg = append(seg, `{"journal":1}`+"\n"...)
	seg = append(seg, encodeRecord(Record{Kind: kOut, Seq: 1, T: "t", Body: []byte("a")})...)
	seg = append(seg, `{"k":"future","s":2,"t":"t"}`+"\n"...)
	seg = append(seg, encodeRecord(Record{Kind: kOut, Seq: 3, T: "t", Body: []byte("c")})...)
	if err := os.WriteFile(filepath.Join(jdir, "0000000000000001.j"), seg, 0o600); err != nil {
		t.Fatal(err)
	}

	j := openTestJournal(t, dir, 0, 0)
	recs, _ := j.since(0)
	if len(recs) != 3 || recs[1].Kind != "future" || recs[1].Seq != 2 {
		t.Fatalf("parsed %+v, want the unknown record kept", recs)
	}
	// Trim below it: the rewrite must keep it, not drop it as unreadable.
	if err := j.trim(1); err != nil {
		t.Fatal(err)
	}
	onDisk, err := OpenJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	var sawFuture bool
	for _, r := range onDisk {
		if r.Seq == 1 {
			t.Fatalf("seq 1 survived a trim through 1")
		}
		if r.Kind == "future" && r.Seq == 2 {
			sawFuture = true
		}
	}
	if !sawFuture {
		t.Fatalf("unknown record kind did not survive the rewrite: %+v", onDisk)
	}
}
