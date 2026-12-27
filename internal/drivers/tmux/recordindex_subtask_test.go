package tmux

import (
	"bufio"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The offset index of a session's sub-task files (muster #898). Every fixture
// here is SYNTHETIC: the line shapes follow the runtime's writer, the words were
// made up, and no test reads a real transcript.

// subPerfSpec shapes a conversation with delegated sub-tasks: each sub-task file
// holds a prompt and `rounds` rounds of a call, its large result and one large
// line that is not part of the conversation, which is what real sub-task files
// are mostly made of. A file with few rounds and large lines holds far fewer
// entries than a page.
type subPerfSpec struct {
	mainRounds int
	subs       int
	rounds     int
	resultKB   int
	blobKB     int
	// together: every sub-task runs over the same span, so a page draws from all
	// of them at once.
	together bool
}

// writeSubPerfRecord writes the spec and returns the conversation path and the
// total bytes of the sub-task files. Each sub-task runs for 100 s; sub-task i
// starts 20 s after sub-task i-1, so neighbours overlap, unless they run
// together. The conversation has entries across the whole span.
func writeSubPerfRecord(t *testing.T, spec subPerfSpec) (string, int64) {
	t.Helper()
	base := time.Date(2026, 10, 4, 10, 0, 0, 0, time.UTC)
	stamp := func(at time.Duration) string {
		return base.Add(at).Format("2006-01-02T15:04:05.000Z")
	}
	dir := t.TempDir()
	conv := filepath.Join(dir, "conv-1.jsonl")
	gap := 20 * time.Second
	if spec.together {
		gap = 0
	}
	span := time.Duration(spec.subs)*gap + 100*time.Second

	write := func(path string, fill func(w *bufio.Writer)) int64 {
		f, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		w := bufio.NewWriterSize(f, 1<<20)
		fill(w)
		if err := w.Flush(); err != nil {
			t.Fatal(err)
		}
		fi, err := f.Stat()
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		return fi.Size()
	}

	big := strings.Repeat("y", spec.resultKB<<10)
	blob := strings.Repeat("z", spec.blobKB<<10)

	write(conv, func(w *bufio.Writer) {
		for i := 0; i < spec.mainRounds; i++ {
			at := span * time.Duration(i) / time.Duration(spec.mainRounds)
			fmt.Fprintf(w, `{"type":"assistant","uuid":"m-%06d","timestamp":%q,"isSidechain":false,"message":{"role":"assistant","model":"model-x","content":[{"type":"text","text":"main %d %s"}]}}`+"\n",
				i, stamp(at), i, strings.Repeat("lorem ipsum ", 80))
		}
	})

	if err := os.MkdirAll(subTaskDir(conv), 0o700); err != nil {
		t.Fatal(err)
	}
	var total int64
	for s := 0; s < spec.subs; s++ {
		agent := fmt.Sprintf("a%03d", s)
		start := time.Duration(s) * gap
		step := 100 * time.Second / time.Duration(spec.rounds+1)
		path := filepath.Join(subTaskDir(conv), "agent-"+agent+".jsonl")
		common := fmt.Sprintf(`"isSidechain":true,"agentId":%q,"sessionId":"conv-1"`, agent)
		total += write(path, func(w *bufio.Writer) {
			fmt.Fprintf(w, `{"type":"user","uuid":"%s-p",%s,"timestamp":%q,"message":{"role":"user","content":"prompt %d"}}`+"\n",
				agent, common, stamp(start), s)
			for r := 0; r < spec.rounds; r++ {
				at := start + time.Duration(r+1)*step
				call := fmt.Sprintf("%s-c%04d", agent, r)
				fmt.Fprintf(w, `{"type":"assistant","uuid":"%s-a",%s,"timestamp":%q,"message":{"role":"assistant","model":"model-y","content":[{"type":"tool_use","id":%q,"name":"Bash","input":{"command":"make check-%d"}}]}}`+"\n",
					call, common, stamp(at), call, r)
				fmt.Fprintf(w, `{"type":"user","uuid":"%s-r",%s,"timestamp":%q,"toolUseResult":{"ok":true},"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":%q,"content":"%s"}]}}`+"\n",
					call, common, stamp(at+time.Millisecond), call, big)
				fmt.Fprintf(w, `{"type":"api-request-blob",%s,"timestamp":%q,"data":"%s"}`+"\n",
					common, stamp(at+2*time.Millisecond), blob)
			}
		})
		meta := fmt.Sprintf(`{"toolUseId":"parent-%s","finished":true,"agentType":"Explore","spawnDepth":1}`, agent)
		if err := os.WriteFile(filepath.Join(subTaskDir(conv), "agent-"+agent+".meta.json"), []byte(meta), 0o600); err != nil {
			t.Fatal(err)
		}
		mtime := base.Add(start + 100*time.Second)
		if err := os.Chtimes(path, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}
	return conv, total
}

// The timings muster #898 is held to, on a fixture of its shape: 34 sub-task
// files totalling about 300 MB, each holding fewer entries than a page. It
// builds 300 MB at a time, so it runs only when asked for:
// MUSTER_RECORD_PERF=1. The cost the timing stands for is held on every run by
// the byte-count test below.
func TestSubTaskIndex_Timing(t *testing.T) {
	if os.Getenv("MUSTER_RECORD_PERF") == "" {
		t.Skip("set MUSTER_RECORD_PERF=1 to build the 300 MB fixtures")
	}
	for _, tc := range []struct {
		name string
		spec subPerfSpec
	}{
		{"overlapping", subPerfSpec{mainRounds: 9000, subs: 34, rounds: 60, resultKB: 68, blobKB: 84}},
		// Every sub-task at once and the conversation all but idle: the page is
		// taken from all 34 files.
		{"all at once", subPerfSpec{mainRounds: 20, subs: 34, rounds: 60, resultKB: 68, blobKB: 84, together: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, total := writeSubPerfRecord(t, tc.spec)
			now := time.Date(2026, 10, 6, 0, 0, 0, 0, time.UTC)
			ix := newIndexStore(t)
			const limit = 100

			start := time.Now()
			cold, err := readRecordAtIdx(p, "", limit, now, "conv-1", ix)
			coldFor := time.Since(start)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("sub-task files %d bytes, cold newest page %v", total, coldFor)

			best := func(f func()) time.Duration {
				var min time.Duration
				for i := 0; i < 5; i++ {
					start := time.Now()
					f()
					if d := time.Since(start); i == 0 || d < min {
						min = d
					}
				}
				return min
			}
			newestFor := best(func() {
				if _, err := readRecordAtIdx(p, "", limit, now, "conv-1", ix); err != nil {
					t.Fatal(err)
				}
			})
			beforeFor := best(func() {
				if _, err := readRecordBeforeIdx(p, cold.Prev, limit, "conv-1", ix); err != nil {
					t.Fatal(err)
				}
			})
			t.Logf("warm newest page %v, warm before page %v (best of 5)", newestFor, beforeFor)
			if newestFor > 50*time.Millisecond {
				t.Errorf("warm newest page took %v, want under 50ms", newestFor)
			}
		})
	}
}

// randomRecordFile is one file's lines: every shape the index counts, with calls
// paired across gaps, running calls, orphan results, absorbed (queued)
// messages, lines that are no entry, a row written twice under one uuid, equal
// times and a time that goes back. agent is empty for the conversation file.
// clock is the second the file starts at; it returns the lines and the latest
// second any of them carries.
func randomRecordFile(t *testing.T, r *rand.Rand, agent string, clock, lines int) ([]string, int) {
	t.Helper()
	var out []string
	var open []string
	latest := clock
	name := agent
	if name == "" {
		name = "main"
	}
	emit := func(m map[string]any, at, row int) {
		m["timestamp"] = time.Date(2026, 10, 4, 10, 0, 0, 0, time.UTC).Add(time.Duration(at) * time.Second).Format("2006-01-02T15:04:05.000Z")
		m["uuid"] = fmt.Sprintf("%s-%d", name, row)
		if agent == "" {
			m["isSidechain"] = false
		} else {
			m["isSidechain"], m["agentId"], m["sessionId"] = true, agent, "conv-1"
		}
		out = append(out, jsonLine(t, m))
		latest = max(latest, at)
	}
	said := func(role string, content any) map[string]any {
		return map[string]any{"type": role, "message": map[string]any{"role": role, "model": "model-x", "content": content}}
	}
	step := []int{1, 1, 3, 9, 40}[r.IntN(5)]
	for i := 0; i < lines; i++ {
		clock += r.IntN(step + 1) // zero: a tie with the line before, or with another file
		at := clock
		if r.IntN(15) == 0 {
			at = max(0, clock-r.IntN(20))
		}
		switch k := r.IntN(12); k {
		case 0, 1:
			emit(said("assistant", []map[string]any{textBlock(fmt.Sprintf("%s says %d", name, i))}), at, i)
		case 2:
			emit(said("user", fmt.Sprintf("%s is told %d", name, i)), at, i)
		case 3, 4:
			id := fmt.Sprintf("%s-t%d", name, i)
			open = append(open, id)
			blocks := []map[string]any{{"type": "tool_use", "id": id, "name": "Bash", "input": map[string]any{"command": "true"}}}
			if k == 4 {
				blocks = append([]map[string]any{textBlock("first")}, blocks...)
			}
			emit(said("assistant", blocks), at, i)
		case 5, 6, 7:
			if len(open) == 0 {
				continue
			}
			n := r.IntN(len(open))
			id := open[n]
			open = append(open[:n], open[n+1:]...)
			emit(said("user", []map[string]any{{"type": "tool_result", "tool_use_id": id, "content": "done " + id}}), at, i)
		case 8:
			emit(said("user", []map[string]any{{"type": "tool_result", "tool_use_id": fmt.Sprintf("%s-gone%d", name, i), "content": "orphan"}}), at, i)
		case 9:
			emit(map[string]any{"type": "attachment", "attachment": map[string]any{"type": "queued_command", "content": fmt.Sprintf("%s queued %d", name, i)}}, at, i)
		case 10:
			emit(map[string]any{"type": "progress", "data": "not an entry"}, at, i)
		case 11:
			if len(out) > 0 && r.IntN(2) == 0 {
				out = append(out, out[len(out)-1])
			}
		}
	}
	if len(out) == 0 {
		emit(map[string]any{"type": "progress", "data": "nothing here"}, clock, lines)
	}
	return out, latest
}

// walkIndexAndPlain reads a record newest page first back to its start both
// ways and fails on the first page that differs.
func walkIndexAndPlain(t *testing.T, what, p string, ix *recIndexStore, limit int, now time.Time) {
	t.Helper()
	plain := readBack(t, p, limit, now)
	idx := walkIndexBack(t, p, "conv-1", ix, limit, now)
	for i := range min(len(plain), len(idx)) {
		if got, want := pageKey(idx[i]), pageKey(plain[i]); got != want {
			t.Fatalf("%s, limit %d: page %d (newest first)\n plain: %s\n index: %s", what, limit, i, want, got)
		}
	}
	if len(plain) != len(idx) {
		t.Fatalf("%s, limit %d: plain read %d pages, index read %d", what, limit, len(plain), len(idx))
	}
}

// Across a conversation and several sub-tasks, a newest page and every before=
// page read through the indexes are the pages the plain reader reads: the same
// entries, hasOlder and cursors (muster #898). The files overlap in time, start
// at different moments and hold from nothing to more than a page.
func TestSubTaskIndex_MatchesPlainReader(t *testing.T) {
	cases := 120
	if testing.Short() {
		cases = 20
	}
	now := mustUTC("2026-10-06T00:00:00.000Z")
	for seed := range cases {
		r := rand.New(rand.NewPCG(uint64(seed), 898))
		main, _ := randomRecordFile(t, r, "", r.IntN(100), r.IntN(40))
		p := writeTurnsRecord(t, main...)
		for s := range 1 + r.IntN(5) {
			agent := fmt.Sprintf("a%d", s)
			lines, latest := randomRecordFile(t, r, agent, r.IntN(400), r.IntN(30))
			// A file's time is when its last line was written.
			writeSub(t, p, agent, "call-"+agent, r.IntN(2) == 0,
				mustUTC("2026-10-04T10:00:00.000Z").Add(time.Duration(latest)*time.Second), lines...)
		}
		ix := newIndexStore(t)
		for _, limit := range []int{1, 2, 3, 5, 9, 25, 200} {
			walkIndexAndPlain(t, fmt.Sprintf("seed %d", seed), p, ix, limit, now)
		}
	}
}

// The same over longer records, and over records larger than the plain reader's
// first window, which is where the window decides what a page holds. The seeds
// named are ones an earlier index read differently: a call whose result lies
// past the cursor (1017), and a page whose whole window is dropped, which must
// still move the cursor back (1257).
func TestSubTaskIndex_MatchesPlainReaderPastTheFirstWindow(t *testing.T) {
	if testing.Short() {
		t.Skip("walks many records page by page")
	}
	now := mustUTC("2026-10-06T00:00:00.000Z")
	for _, tc := range []struct {
		window int64
		seeds  []int
	}{
		{turnsTailStart, []int{1001, 1005, 1013, 1017, 1033}},
		{2000, []int{1001, 1005, 1038, 1048, 1165, 1257}},
	} {
		t.Run(fmt.Sprintf("window %d", tc.window), func(t *testing.T) {
			saved := turnsTailStart
			t.Cleanup(func() { turnsTailStart = saved })
			turnsTailStart = tc.window
			for _, seed := range tc.seeds {
				r := rand.New(rand.NewPCG(uint64(seed), 898))
				main, _ := randomRecordFile(t, r, "", r.IntN(100), r.IntN(60))
				p := writeTurnsRecord(t, main...)
				for s := range r.IntN(7) {
					agent := fmt.Sprintf("a%d", s)
					lines, latest := randomRecordFile(t, r, agent, r.IntN(400), r.IntN(60))
					writeSub(t, p, agent, "call-"+agent, r.IntN(2) == 0,
						mustUTC("2026-10-04T10:00:00.000Z").Add(time.Duration(latest)*time.Second), lines...)
				}
				ix := newIndexStore(t)
				for _, limit := range []int{1, 2, 4, 9, 30} {
					walkIndexAndPlain(t, fmt.Sprintf("seed %d", seed), p, ix, limit, now)
				}
			}
		})
	}
}

// subRecordPath is one sub-task file of a fixture.
func subRecordPath(conv, agent string) string {
	return filepath.Join(subTaskDir(conv), "agent-"+agent+".jsonl")
}

// A sub-task file that was cut or replaced rebuilds its index: the page is the
// one the plain reader gives, with nothing of the old file (muster #898).
func TestSubTaskIndex_RebuildsOnTruncationAndReplacement(t *testing.T) {
	now := mustUTC("2026-10-04T10:59:00.000Z")
	lines := func(word string, n int) []string {
		var out []string
		for i := range n {
			out = append(out, subAssistant(t, "a1", 2+i, textBlock(fmt.Sprintf("%s %d", word, i))))
		}
		return out
	}
	for _, tc := range []struct {
		name string
		next []string
		gone string
	}{
		{"truncated", lines("alpha", 3), "alpha 3"},
		{"replaced by a shorter file", lines("beta", 2), "alpha"},
		{"replaced by a longer file", lines("beta", 12), "alpha"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := writeTurnsRecord(t, user(t, 1, "start", nil))
			writeSub(t, p, "a1", "call-1", true, time.Time{}, lines("alpha", 6)...)
			ix := newIndexStore(t)
			if _, err := readRecordAtIdx(p, "", 4, now, "conv-1", ix); err != nil {
				t.Fatal(err)
			}
			if n := len(ix.get("conv-1", "a1").Entries); n != 6 {
				t.Fatalf("the sub-task index holds %d entries, want 6", n)
			}
			if err := os.WriteFile(subRecordPath(p, "a1"), []byte(strings.Join(tc.next, "\n")+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := readRecordAtIdx(p, "", 100, now, "conv-1", ix)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(recs(got), tc.gone) {
				t.Fatalf("entries of the old file: %s", recs(got))
			}
			if n := len(ix.get("conv-1", "a1").Entries); n != len(tc.next) {
				t.Fatalf("the rebuilt index holds %d entries, want %d", n, len(tc.next))
			}
			walkIndexAndPlain(t, tc.name, p, ix, 2, now)
		})
	}
}

// A sub-task's index is on disk beside its session's, is loaded again after a
// restart, and goes when the session's does: on a close and on a sweep (muster
// #898).
func TestSubTaskIndex_GoesWithItsSession(t *testing.T) {
	now := mustUTC("2026-10-04T10:59:00.000Z")
	p := writeTurnsRecord(t, user(t, 1, "one", nil))
	writeSub(t, p, "a1", "call-1", true, time.Time{}, subAssistant(t, "a1", 2, textBlock("sub")))
	ix := newIndexStore(t)
	read := func(store *recIndexStore, session string) {
		t.Helper()
		page, err := readRecordAtIdx(p, "", 10, now, session, store)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(recs(page), "sub") {
			t.Fatalf("the sub-task's entry is missing: %s", recs(page))
		}
	}
	read(ix, "gone")
	read(ix, "live")
	files := func(session string) (string, string) {
		return recordIndexPathFor(ix.dir, session), recordSubIndexPathFor(ix.dir, session, "a1")
	}
	goneMain, goneSub := files("gone")
	liveMain, liveSub := files("live")
	old := now.Add(-2 * recordIndexGrace)
	for _, path := range []string{goneMain, goneSub, liveMain, liveSub} {
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatalf("the index was not written: %v", err)
		}
	}
	restarted := &recIndexStore{dir: ix.dir, mem: map[string]*recIndex{}}
	read(restarted, "live")
	if d, ok := restarted.readDisk("live", "a1"); !ok || d.Sub != "a1" || len(d.Entries) != 1 {
		t.Fatalf("the sub-task's disk index = %+v, %v", d, ok)
	}

	ix.sweep(map[string]bool{liveMain: true}, now)
	for path, want := range map[string]bool{goneMain: false, goneSub: false, liveMain: true, liveSub: true} {
		if _, err := os.Stat(path); (err == nil) != want {
			t.Errorf("after the sweep %s exists=%v, want %v", filepath.Base(path), err == nil, want)
		}
	}
	for key, x := range ix.mem {
		if x.Session != "live" {
			t.Errorf("the sweep left %q in memory", key)
		}
	}

	ix.drop("live")
	for _, path := range []string{liveMain, liveSub} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("the drop left %s on disk: %v", filepath.Base(path), err)
		}
	}
	if len(ix.mem) != 0 {
		t.Errorf("the drop left %d indexes in memory", len(ix.mem))
	}
}

// With warm indexes a newest page and a before= page read the entries they take,
// not the sub-task files: each of these files holds fewer entries than a page,
// which the plain reader answers by reading all of it (muster #898).
func TestSubTaskIndex_WarmPagesDoNotRereadSubTasks(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a 40 MB fixture")
	}
	p, total := writeSubPerfRecord(t, subPerfSpec{mainRounds: 2000, subs: 34, rounds: 20, resultKB: 30, blobKB: 30})
	now := mustUTC("2026-10-06T00:00:00.000Z")
	ix := newIndexStore(t)
	const limit = 100
	first, err := readRecordAtIdx(p, "", limit, now, "conv-1", ix)
	if err != nil {
		t.Fatal(err)
	}

	// Each file's fingerprint is 64 KiB of its head, and the page's own lines
	// come on top.
	budget := int64(34)*recIndexHeadBytes + 4<<20
	before := procRchar(t)
	newest, err := readRecordAtIdx(p, "", limit, now, "conv-1", ix)
	newestRead := procRchar(t) - before
	if err != nil {
		t.Fatal(err)
	}
	before = procRchar(t)
	older, err := readRecordBeforeIdx(p, first.Prev, limit, "conv-1", ix)
	olderRead := procRchar(t) - before
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("sub-task files %d bytes; newest page read %d, before page read %d", total, newestRead, olderRead)
	if newestRead > budget || olderRead > budget {
		t.Errorf("a warm newest page read %d bytes and a before page %d, want at most %d each", newestRead, olderRead, budget)
	}

	plain, err := readRecordAt(p, "", limit, now)
	if err != nil {
		t.Fatal(err)
	}
	plainOlder, err := readRecordBefore(p, first.Prev, limit)
	if err != nil {
		t.Fatal(err)
	}
	if pageKey(newest) != pageKey(plain) || pageKey(older) != pageKey(plainOlder) {
		t.Error("a page read through the indexes differs from the plain reader's")
	}
}
