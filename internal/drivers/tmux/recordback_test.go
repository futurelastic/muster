package tmux

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
)

// Every fixture is SYNTHETIC, like record_test.go's.

// readBack walks a record from its newest page back to its first entry, at a
// page size, and returns the pages newest first.
func readBack(t *testing.T, p string, limit int, now time.Time) []fleet.RecordPage {
	t.Helper()
	var pages []fleet.RecordPage
	pg, err := readRecordAt(p, "", limit, now)
	if err != nil {
		t.Fatalf("limit %d: newest page: %v", limit, err)
	}
	for n := 0; ; n++ {
		if n > 500 {
			t.Fatalf("limit %d: backward paging does not end", limit)
		}
		if len(pg.Messages) > limit {
			t.Fatalf("limit %d: page holds %d messages", limit, len(pg.Messages))
		}
		if pg.HasOlder == nil {
			t.Fatalf("limit %d: page %d states no hasOlder", limit, n)
		}
		pages = append(pages, pg)
		if !*pg.HasOlder {
			if pg.Prev != "" {
				t.Fatalf("limit %d: the last page offers a prev cursor", limit)
			}
			return pages
		}
		if pg.Prev == "" {
			t.Fatalf("limit %d: hasOlder without a prev cursor", limit)
		}
		var err error
		if pg, err = readRecordBefore(p, pg.Prev, limit); err != nil {
			t.Fatalf("limit %d: before page %d: %v", limit, n, err)
		}
		if pg.Next != "" {
			t.Fatalf("limit %d: a backward page carries a next cursor", limit)
		}
	}
}

// keysOf lists what pages show, oldest page first, each page in its own order.
func backKeys(pagesNewestFirst []fleet.RecordPage) []string {
	var out []string
	for i := len(pagesNewestFirst) - 1; i >= 0; i-- {
		for _, m := range pagesNewestFirst[i].Messages {
			k := rec(m)
			if m.Tool != nil {
				k += "=" + m.Tool.Result
			}
			out = append(out, k)
		}
	}
	return out
}

// Pages read backward show every entry of the record once: nothing lost, nothing
// twice, and no tool message that a newer page completed is shown again running.
func TestReadRecordBefore_NoLossNoDuplicateAtAnyLimit(t *testing.T) {
	img := pngData()
	p := writeTurnsRecord(t,
		user(t, 1, "start", nil),
		toolUse(t, 2, "t1", "Bash", map[string]any{"c": 1}),
		toolUse(t, 3, "task-1", "Task", map[string]any{"p": 1}),
		assistant(t, 4, textBlock("two calls out")),
		toolResult(t, 9, "t1", "r1", false),
		userBlocks(t, 10, nil, textBlock("pic"), imageBlockOf("image/png", img), imageBlockOf("image/png", img)),
		toolUse(t, 11, "t2", "Read", map[string]any{}),
		toolResult(t, 12, "t2", []map[string]any{{"type": "text", "text": "r2"}, imageBlockOf("image/png", img)}, true),
		toolResult(t, 20, "task-1", "sub done", false),
		assistant(t, 21, textBlock("end")),
	)
	writeSub(t, p, "a1", "task-1", true, time.Time{},
		subUser(t, "a1", 5, "go"),
		subAssistant(t, "a1", 6, map[string]any{"type": "tool_use", "id": "in-1", "name": "G", "input": map[string]any{}}),
		subToolResult(t, "a1", 7, "in-1", "found"),
		subAssistant(t, "a1", 8, textBlock("sub text")),
		subAssistant(t, "a1", 15, textBlock("sub later")))

	now := mustUTC(tsAt(100))
	whole, err := readRecordAt(p, "", 100, now)
	if err != nil {
		t.Fatal(err)
	}
	if whole.HasOlder == nil || *whole.HasOlder || whole.Prev != "" {
		t.Fatalf("a read of the whole record says something lies behind it: %+v", whole)
	}
	want := backKeys([]fleet.RecordPage{whole})
	if len(want) != 14 {
		t.Fatalf("the whole record has %d entries, want 14: %v", len(want), want)
	}
	sort.Strings(want)

	for limit := 1; limit <= 15; limit++ {
		pages := readBack(t, p, limit, now)
		got := backKeys(pages)
		ids := map[string]int{}
		for _, pg := range pages {
			for _, m := range pg.Messages {
				if m.Tool != nil {
					ids[m.Tool.ID]++
					if ids[m.Tool.ID] > 1 {
						t.Fatalf("limit %d: tool call %s is shown twice:\n %s", limit, m.Tool.ID, strings.Join(got, "\n "))
					}
				}
			}
		}
		sort.Strings(got)
		// A call shown with its result on a newer page may show as the completed
		// call, so compare on what identifies the entry, not its final status.
		if strings.Join(norm(got), "\n") != strings.Join(norm(want), "\n") {
			t.Fatalf("limit %d: backward pages show\n %s\nthe whole record shows\n %s", limit, strings.Join(got, "\n "), strings.Join(want, "\n "))
		}
	}
}

// norm drops the status of a tool entry: the same call read at a page that holds
// its result and at one that holds only the call is still the one entry.
func norm(keys []string) []string {
	out := make([]string, len(keys))
	for i, k := range keys {
		if strings.HasPrefix(k, "tool:") {
			parts := strings.SplitN(k, "/", 2)
			rest := ""
			if len(parts) == 2 {
				if _, after, ok := strings.Cut(parts[1], "="); ok {
					rest = after
				}
			}
			k = parts[0] + "=" + rest
		}
		out[i] = k
	}
	sort.Strings(out)
	return out
}

// Entries of one instant in the conversation and in sub-tasks are cut at the same
// place whichever side of the page boundary a read starts from.
func TestReadRecordBefore_TiesAcrossSourcesAreNotLostOrRepeated(t *testing.T) {
	var main []string
	for i := 1; i <= 12; i++ {
		main = append(main, assistant(t, i, textBlock(fmt.Sprintf("main %d", i))))
	}
	p := writeTurnsRecord(t, main...)
	for _, a := range []string{"a1", "a2"} {
		var lines []string
		for i := 1; i <= 12; i++ {
			lines = append(lines, subAssistant(t, a, i, textBlock(fmt.Sprintf("%s %d", a, i))))
		}
		writeSub(t, p, a, "task-"+a, true, time.Time{}, lines...)
	}
	now := mustUTC(tsAt(100))
	for limit := 1; limit <= 9; limit++ {
		pages := readBack(t, p, limit, now)
		got := backKeys(pages)
		if len(got) != 36 {
			t.Fatalf("limit %d: %d entries, want 36: %v", limit, len(got), got)
		}
		seen := map[string]bool{}
		for _, k := range got {
			if seen[k] {
				t.Fatalf("limit %d: %q is shown twice", limit, k)
			}
			seen[k] = true
		}
	}
}

// A record far larger than one scan window pages back page by page to its first
// entry, in order.
func TestReadRecordBefore_ALongRecordIsReadBackInOrder(t *testing.T) {
	pad := strings.Repeat("x", 300)
	const n = 3000 // ~1 MiB: several windows deep
	var lines []string
	for i := 0; i < n; i++ {
		lines = append(lines, jsonLine(t, map[string]any{
			"type": "assistant", "timestamp": time.Date(2026, 10, 4, 10, 0, 0, 0, time.UTC).Add(time.Duration(i) * time.Second).Format(time.RFC3339Nano),
			"message": map[string]any{"role": "assistant", "model": "m", "content": []map[string]any{textBlock(fmt.Sprintf("e%05d %s", i, pad))}},
		}))
	}
	p := writeTurnsRecord(t, lines...)
	pages := readBack(t, p, 100, mustUTC(tsAt(100)).Add(24*time.Hour))
	if len(pages) != 30 {
		t.Fatalf("%d pages, want 30", len(pages))
	}
	i := 0
	for pi := len(pages) - 1; pi >= 0; pi-- {
		for _, m := range pages[pi].Messages {
			if !strings.HasPrefix(m.Text, fmt.Sprintf("e%05d ", i)) {
				t.Fatalf("entry %d is %.12q", i, m.Text)
			}
			i++
		}
	}
	if i != n {
		t.Fatalf("%d entries read, want %d", i, n)
	}
}

func TestReadRecordBefore_CursorsAreNotInterchangeable(t *testing.T) {
	var lines []string
	for i := 1; i <= 6; i++ {
		lines = append(lines, assistant(t, i, textBlock(fmt.Sprintf("m%d", i))))
	}
	p := writeTurnsRecord(t, lines...)
	now := mustUTC(tsAt(100))
	newest, err := readRecordAt(p, "", 2, now)
	if err != nil || newest.HasOlder == nil || !*newest.HasOlder || newest.Prev == "" {
		t.Fatalf("newest page %+v err %v", newest, err)
	}
	// a forward cursor is not a before cursor, and the other way round
	if _, err := readRecordBefore(p, newest.Next, 2); err == nil || errors.Is(err, fleet.ErrAmbiguousTarget) {
		t.Fatalf("a next cursor given as before: %v", err)
	}
	if _, err := readRecordAt(p, newest.Prev, 2, now); !errors.Is(err, errInvalidRecordCursor) {
		t.Fatalf("a prev cursor given as since: %v", err)
	}
	if _, err := readRecordBefore(p, "!!!", 2); err == nil {
		t.Fatal("garbage accepted as a before cursor")
	}
	// a cursor of another conversation is a conflict
	other := filepath.Join(t.TempDir(), "conv-2.jsonl")
	if err := os.WriteFile(other, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readRecordBefore(other, newest.Prev, 2); !errors.Is(err, fleet.ErrAmbiguousTarget) {
		t.Fatalf("a prev cursor of another conversation: %v", err)
	}
	// a read forward says nothing of what lies behind it
	fwd, err := readRecordAt(p, newest.Next, 2, now)
	if err != nil || fwd.HasOlder != nil || fwd.Prev != "" {
		t.Fatalf("a forward page speaks of older entries: %+v err %v", fwd, err)
	}
}

// A result whose call is before the page boundary reads as the completed call at
// the result's place, and the call is not read a second time, running, on the page
// behind it.
func TestReadRecordBefore_AToolPairSplitByAPageIsOneMessage(t *testing.T) {
	p := writeTurnsRecord(t,
		user(t, 1, "go", nil),
		toolUse(t, 2, "t1", "Bash", map[string]any{}),
		assistant(t, 3, textBlock("waiting")),
		toolResult(t, 4, "t1", "done", false),
		assistant(t, 5, textBlock("ok")),
	)
	now := mustUTC(tsAt(100))
	pages := readBack(t, p, 2, now)
	var seen int
	for _, pg := range pages {
		for _, m := range pg.Messages {
			if m.Tool != nil && m.Tool.ID == "t1" {
				seen++
				if m.Tool.Status != fleet.RecordToolCompleted {
					t.Fatalf("t1 read as %s", m.Tool.Status)
				}
			}
		}
	}
	if seen != 1 {
		t.Fatalf("t1 is shown %d times, want once: %v", seen, backKeys(pages))
	}
}
