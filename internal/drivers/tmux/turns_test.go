package tmux

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	fleet "github.com/futurelastic/muster"
)

// Every fixture here is SYNTHETIC: the entry shapes were read off the runtime's
// own writer, the words were made up for this file. A real record is somebody's
// conversation and does not belong in a public repository's history.

func tsAt(i int) string { return fmt.Sprintf("2026-10-04T10:%02d:%02d.000Z", i/60, i%60) }

func jsonLine(t *testing.T, v map[string]any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func assistant(t *testing.T, i int, blocks ...map[string]any) string {
	return jsonLine(t, map[string]any{
		"type": "assistant", "timestamp": tsAt(i), "isSidechain": false,
		"message": map[string]any{"role": "assistant", "model": "model-x", "content": blocks},
	})
}

func textBlock(s string) map[string]any { return map[string]any{"type": "text", "text": s} }

func writeTurnsRecord(t *testing.T, lines ...string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "conv-1.jsonl")
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func textsOf(p fleet.TurnsPage) []string {
	out := make([]string, 0, len(p.Turns))
	for _, tr := range p.Turns {
		out = append(out, tr.Text)
	}
	return out
}

// assistantID is an assistant text line carrying its own uuid (muster #851).
func assistantID(t *testing.T, i int, id string, blocks ...map[string]any) string {
	t.Helper()
	return withID(t, assistant(t, i, blocks...), id)
}

// One uuid is one turn (muster #851): a repeated assistant row reads as one
// turn, in the place of the first copy with the content of the last; rows
// without a uuid and equal texts under two ids stay as they are.
func TestReadTurns_OneUUIDIsOneTurn(t *testing.T) {
	for _, tc := range []struct {
		name  string
		lines []string
		want  []string
	}{
		{"a row written twice",
			[]string{assistantID(t, 1, "a1", textBlock("reply one")), assistantID(t, 1, "a1", textBlock("reply one"))},
			[]string{"reply one"}},
		{"last copy's content at the first copy's place",
			[]string{
				assistantID(t, 1, "a1", textBlock("first")),
				assistantID(t, 2, "a2", textBlock("middle")),
				assistantID(t, 3, "a1", textBlock("last")),
			},
			[]string{"last", "middle"}},
		{"equal texts under two ids",
			[]string{assistantID(t, 1, "a1", textBlock("same")), assistantID(t, 2, "a2", textBlock("same"))},
			[]string{"same", "same"}},
		{"rows without a uuid",
			[]string{assistant(t, 1, textBlock("plain")), assistant(t, 2, textBlock("plain"))},
			[]string{"plain", "plain"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			page, err := readTurns(writeTurnsRecord(t, tc.lines...), "", 10)
			if err != nil {
				t.Fatal(err)
			}
			got := textsOf(page)
			if strings.Join(got, "|") != strings.Join(tc.want, "|") {
				t.Fatalf("turns = %q, want %q", got, tc.want)
			}
		})
	}
}

// A since read that starts between the two copies of an assistant row does not
// serve the turn again (muster #851), including through the index when the first
// copy lies beyond the plain look-back.
func TestReadTurns_RepeatedRowAfterTheCursorIsNotServedAgain(t *testing.T) {
	line := assistantID(t, 1, "a1", textBlock("reply one"))
	for _, tc := range []struct {
		name string
		ix   bool
		pad  bool
	}{
		{"plain", false, false},
		{"indexed, first copy beyond the plain look-back", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var ix *recIndexStore
			if tc.ix {
				ix = newIndexStore(t)
			}
			lines := []string{line}
			if tc.pad {
				lines = append(lines, padBeyondLookback(t))
			}
			p := writeTurnsRecord(t, lines...)
			read := func(since string) fleet.TurnsPage {
				t.Helper()
				page, err := readTurnsIdx(p, since, 10, "conv-1", ix)
				if err != nil {
					t.Fatal(err)
				}
				return page
			}
			first := read("")
			if got := textsOf(first); strings.Join(got, "|") != "reply one" {
				t.Fatalf("first page = %q", got)
			}
			appendLines(t, p, line)
			repeat := read(first.Next)
			if got := textsOf(repeat); len(got) != 0 {
				t.Fatalf("a poll after a repeat sent %q, want nothing", got)
			}
			appendLines(t, p, line, assistantID(t, 2, "a2", textBlock("reply two")))
			next := read(repeat.Next)
			if got := textsOf(next); strings.Join(got, "|") != "reply two" {
				t.Fatalf("after the repeats = %q, want [reply two]", got)
			}
		})
	}
}

// The ruling's own test: a record holding all three kinds — agent text, tool
// output, inbound message text — returns the first and none of the others.
func TestReadTurns_ReturnsAssistantTextOnly(t *testing.T) {
	const (
		toolOut   = "TOOL-OUTPUT-MARKER"
		fileBody  = "FILE-CONTENT-MARKER"
		humanIn   = "HUMAN-MESSAGE-MARKER"
		peerIn    = "PEER-SESSION-MARKER"
		hookOut   = "HOOK-OUTPUT-MARKER"
		thought   = "REASONING-MARKER"
		toolInput = "TOOL-INPUT-MARKER"
		subagent  = "SUBAGENT-MARKER"
		apiErr    = "API-ERROR-NOTICE-MARKER"
		stringy   = "PLAIN-STRING-CONTENT-MARKER"
		meta      = "META-MARKER"
	)
	p := writeTurnsRecord(t,
		jsonLine(t, map[string]any{"type": "user", "timestamp": tsAt(1), "message": map[string]any{"role": "user", "content": humanIn}}),
		jsonLine(t, map[string]any{"type": "user", "timestamp": tsAt(2), "origin": map[string]any{"kind": "peer"},
			"message": map[string]any{"role": "user", "content": []any{textBlock(peerIn)}}}),
		assistant(t, 3, map[string]any{"type": "thinking", "thinking": thought}),
		assistant(t, 4, textBlock("first thing the agent said")),
		assistant(t, 5, map[string]any{"type": "tool_use", "name": "Read", "input": map[string]any{"path": toolInput}}),
		jsonLine(t, map[string]any{"type": "user", "timestamp": tsAt(6), "message": map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "tool_result", "content": toolOut + " " + fileBody}}}}),
		jsonLine(t, map[string]any{"type": "system", "subtype": "hook", "timestamp": tsAt(7), "content": hookOut}),
		jsonLine(t, map[string]any{"type": "attachment", "timestamp": tsAt(8), "attachment": map[string]any{"text": hookOut}}),
		jsonLine(t, map[string]any{"type": "assistant", "timestamp": tsAt(9), "isSidechain": true,
			"message": map[string]any{"role": "assistant", "model": "model-x", "content": []any{textBlock(subagent)}}}),
		jsonLine(t, map[string]any{"type": "assistant", "timestamp": tsAt(10), "isApiErrorMessage": true,
			"message": map[string]any{"role": "assistant", "model": "<synthetic>", "content": []any{textBlock(apiErr)}}}),
		jsonLine(t, map[string]any{"type": "assistant", "timestamp": tsAt(11), "isMeta": true,
			"message": map[string]any{"role": "assistant", "model": "model-x", "content": []any{textBlock(meta)}}}),
		jsonLine(t, map[string]any{"type": "assistant", "timestamp": tsAt(12),
			"message": map[string]any{"role": "assistant", "model": "model-x", "content": stringy}}),
		`{"type":"assistant", this line is not JSON`,
		assistant(t, 13, textBlock("second thing"), textBlock("and a second block of it")),
	)

	page, err := readTurns(p, "", 10)
	if err != nil {
		t.Fatal(err)
	}
	got := textsOf(page)
	want := []string{"first thing the agent said", "second thing\n\nand a second block of it"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("turns = %q, want %q", got, want)
	}
	wire, _ := json.Marshal(page)
	for _, leaked := range []string{toolOut, fileBody, humanIn, peerIn, hookOut, thought, toolInput, subagent, apiErr, stringy, meta} {
		if strings.Contains(string(wire), leaked) {
			t.Errorf("response carries %q, which is not assistant text:\n%s", leaked, wire)
		}
	}
	if page.Turns[0].At.Format("2006-01-02T15:04:05Z") != "2026-10-04T10:00:04Z" {
		t.Errorf("at = %v", page.Turns[0].At)
	}
}

func TestReadTurns_TailTakesTheLastLimitInOrder(t *testing.T) {
	var lines []string
	for i := 1; i <= 8; i++ {
		lines = append(lines, assistant(t, i, textBlock(fmt.Sprintf("turn %d", i))))
	}
	page, err := readTurns(writeTurnsRecord(t, lines...), "", 3)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(textsOf(page), ","); got != "turn 6,turn 7,turn 8" {
		t.Fatalf("turns = %s", got)
	}
}

// The cursor walks the record forward with nothing repeated and nothing skipped,
// and what the agent writes AFTER the cursor is exactly what the next read gets.
func TestReadTurns_CursorResumesAfterWhatWasReturned(t *testing.T) {
	var lines []string
	for i := 1; i <= 5; i++ {
		lines = append(lines, assistant(t, i, textBlock(fmt.Sprintf("turn %d", i))))
		lines = append(lines, jsonLine(t, map[string]any{"type": "user", "timestamp": tsAt(i), "message": map[string]any{"role": "user", "content": "noise"}}))
	}
	p := writeTurnsRecord(t, lines...)

	tail, err := readTurns(p, "", 2)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(textsOf(tail), ","); got != "turn 4,turn 5" {
		t.Fatalf("tail = %s", got)
	}
	caughtUp, err := readTurns(p, tail.Next, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(caughtUp.Turns) != 0 || caughtUp.Next != tail.Next {
		t.Fatalf("caught-up read = %+v, want no turns and the same cursor", caughtUp)
	}

	f, _ := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
	fmt.Fprintln(f, assistant(t, 6, textBlock("turn 6")))
	f.Close()
	more, err := readTurns(p, tail.Next, 10)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(textsOf(more), ","); got != "turn 6" {
		t.Fatalf("after append = %s", got)
	}

	// Paging from the very start, two at a time, sees every turn exactly once.
	start := turnsCursor("conv-1", 0)
	var all []string
	for cur, guard := start, 0; guard < 10; guard++ {
		pg, err := readTurns(p, cur, 2)
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, textsOf(pg)...)
		if len(pg.Turns) == 0 {
			break
		}
		cur = pg.Next
	}
	if got := strings.Join(all, ","); got != "turn 1,turn 2,turn 3,turn 4,turn 5,turn 6" {
		t.Fatalf("paged = %s", got)
	}
}

// A line the runtime is still writing is left alone and delivered whole later.
func TestReadTurns_PartialTrailingLineIsNotConsumed(t *testing.T) {
	first := assistant(t, 1, textBlock("whole"))
	second := assistant(t, 2, textBlock("later"))
	p := filepath.Join(t.TempDir(), "conv-1.jsonl")
	os.WriteFile(p, []byte(first+"\n"+second[:len(second)/2]), 0o600)

	page, err := readTurns(p, "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(textsOf(page), ","); got != "whole" {
		t.Fatalf("while half-written = %s", got)
	}
	os.WriteFile(p, []byte(first+"\n"+second+"\n"), 0o600)
	next, err := readTurns(p, page.Next, 10)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(textsOf(next), ","); got != "later" {
		t.Fatalf("after it completed = %s", got)
	}
}

func TestReadTurns_StaleCursorIsConflictNotAnotherFilesPage(t *testing.T) {
	p := writeTurnsRecord(t, assistant(t, 1, textBlock("one")))

	_, err := readTurns(p, turnsCursor("some-other-conversation", 0), 10)
	if !errors.Is(err, fleet.ErrAmbiguousTarget) {
		t.Errorf("cursor from another conversation: err = %v, want ErrAmbiguousTarget", err)
	}
	_, err = readTurns(p, turnsCursor("conv-1", 1<<20), 10)
	if !errors.Is(err, fleet.ErrAmbiguousTarget) {
		t.Errorf("cursor past the end: err = %v, want ErrAmbiguousTarget", err)
	}
	for _, bad := range []string{"!!not base64!!", "bm90LWEtY3Vyc29y"} {
		if _, err := readTurns(p, bad, 10); err == nil || errors.Is(err, fleet.ErrAmbiguousTarget) {
			t.Errorf("garbage cursor %q: err = %v, want a plain invalid error", bad, err)
		}
	}
}

func TestReadTurns_BoundsAndHonesty(t *testing.T) {
	huge := strings.Repeat("é", fleet.MaxTurnTextBytes) // 2 bytes each: forces a mid-rune cut point
	big := jsonLine(t, map[string]any{"type": "user", "timestamp": tsAt(1), "message": map[string]any{
		"role": "user", "content": strings.Repeat("x", recordLineLimit+10)}}) // longer than a line may be
	p := writeTurnsRecord(t, big, assistant(t, 2, textBlock(huge)), assistant(t, 3, textBlock("after the monster")))

	page, err := readTurns(p, "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Turns) != 2 {
		t.Fatalf("turns = %d, want 2 (an over-long line is skipped, not fatal)", len(page.Turns))
	}
	if !page.Turns[0].Truncated || len(page.Turns[0].Text) > fleet.MaxTurnTextBytes {
		t.Errorf("long turn: truncated=%v len=%d", page.Turns[0].Truncated, len(page.Turns[0].Text))
	}
	if !strings.HasSuffix(page.Turns[0].Text, "é") {
		t.Error("truncation split a character")
	}
	if page.Turns[1].Truncated {
		t.Error("a short turn is marked truncated")
	}

	empty, err := readTurns(writeTurnsRecord(t, `{"type":"mode"}`), "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if empty.Turns == nil || len(empty.Turns) != 0 || empty.Next == "" {
		t.Errorf("a record with no agent text = %+v, want an empty non-nil list and a cursor", empty)
	}
	if b, _ := json.Marshal(empty); !strings.Contains(string(b), `"turns":[]`) {
		t.Errorf("wire = %s, want turns:[] not null", b)
	}

	if _, err := readTurns(filepath.Join(t.TempDir(), "absent.jsonl"), "", 5); !errors.Is(err, fleet.ErrNoTurnRecord) {
		t.Errorf("missing record: err = %v, want ErrNoTurnRecord", err)
	}
}

// The tail widens past its first window when the last turns are buried under
// bulk the answer must not include.
func TestReadTurns_TailWidensPastBulk(t *testing.T) {
	bulk := jsonLine(t, map[string]any{"type": "user", "timestamp": tsAt(1), "message": map[string]any{
		"role": "user", "content": []any{map[string]any{"type": "tool_result", "content": strings.Repeat("z", 200<<10)}}}})
	p := writeTurnsRecord(t,
		assistant(t, 1, textBlock("old")), bulk, bulk, bulk, assistant(t, 2, textBlock("new")), bulk, bulk)
	page, err := readTurns(p, "", 2)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(textsOf(page), ","); got != "old,new" {
		t.Fatalf("turns = %s, want old,new", got)
	}
}

// The driver method end to end over the fake multiplexer: the session is found
// by id, corroborated against startedAt, its record located the way sends locate
// it, and the cursor it hands back resumes after what it returned.
func TestDriverTurns_ResolvesTheSessionsOwnRecord(t *testing.T) {
	d, _, ref, _, conv := titleSyncSession(t)
	ctx := t.Context()
	appendLine(t, conv, assistant(t, 1, textBlock("hello from alpha")))
	appendLine(t, conv, jsonLine(t, map[string]any{"type": "user", "timestamp": tsAt(2), "message": map[string]any{"role": "user", "content": "a human line"}}))

	page, err := d.Turns(ctx, fleet.Request{}, ref, fleet.TurnsQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(textsOf(page), ","); got != "hello from alpha" {
		t.Fatalf("turns = %s", got)
	}

	appendLine(t, conv, assistant(t, 3, textBlock("and later")))
	later, err := d.Turns(ctx, fleet.Request{}, ref, fleet.TurnsQuery{Since: page.Next})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(textsOf(later), ","); got != "and later" {
		t.Fatalf("after the cursor = %s", got)
	}

	// Corroborated: the right start time reads; a recycled id is refused before
	// anything is read.
	if _, err := d.Turns(ctx, withStartedAt(fleet.Request{}, startedAtFixture()), ref, fleet.TurnsQuery{}); err != nil {
		t.Errorf("matching startedAt: %v", err)
	}
	_, err = d.Turns(ctx, withStartedAt(fleet.Request{}, startedAtFixture().Add(time.Hour)), ref, fleet.TurnsQuery{})
	if !errors.Is(err, fleet.ErrAmbiguousTarget) {
		t.Errorf("recycled id: err = %v, want ErrAmbiguousTarget", err)
	}

	_, err = d.Turns(ctx, fleet.Request{}, fleet.SessionRef{Machine: "testbox", ID: "nobody"}, fleet.TurnsQuery{})
	if !errors.Is(err, fleet.ErrNoSuchSession) {
		t.Errorf("unknown session: err = %v, want ErrNoSuchSession", err)
	}
	// "beta" exists but no record names it: the absence of a source, said so.
	_, err = d.Turns(ctx, fleet.Request{}, fleet.SessionRef{Machine: "testbox", ID: "beta"}, fleet.TurnsQuery{})
	if !errors.Is(err, fleet.ErrNoTurnRecord) {
		t.Errorf("session with no record: err = %v, want ErrNoTurnRecord", err)
	}
	if _, err := d.Turns(ctx, fleet.Request{}, ref, fleet.TurnsQuery{Limit: fleet.MaxTurnsLimit + 1}); err == nil {
		t.Error("an over-cap limit was accepted")
	}
}

// The driver's rest route reconstructs the conversation from the record it
// read (the filename), not from the SessionRef id: those differ on tmux
// (#1019, rework).
func TestDriverTurns_RestReadsACutTurnToTheEnd(t *testing.T) {
	d, _, ref, _, conv := titleSyncSession(t)
	whole := strings.Repeat("é", fleet.MaxTurnTextBytes) + "·tail-visible"
	appendLine(t, conv, assistant(t, 1, textBlock(whole)))

	ctx := t.Context()
	page, err := d.Turns(ctx, fleet.Request{}, ref, fleet.TurnsQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Turns) != 1 || !page.Turns[0].Truncated || page.Turns[0].Rest == "" {
		t.Fatalf("first page = %+v", page)
	}
	var got strings.Builder
	got.WriteString(page.Turns[0].Text)
	cur := page.Turns[0]
	offset := len(cur.Text)
	for guard := 0; cur.Truncated && guard < 10; guard++ {
		next, err := d.Turns(ctx, fleet.Request{}, ref, fleet.TurnsQuery{Rest: cur.Rest})
		if err != nil {
			t.Fatalf("continuation %d: %v", guard, err)
		}
		if len(next.Turns) != 1 || next.Next != "" || next.Pending != nil {
			t.Fatalf("continuation = %+v, want one turn and no next/pending", next)
		}
		cur = next.Turns[0]
		if cur.Offset != offset || len(cur.Text) > fleet.MaxTurnTextBytes {
			t.Fatalf("offset=%d len=%d, want offset=%d", cur.Offset, len(cur.Text), offset)
		}
		got.WriteString(cur.Text)
		offset += len(cur.Text)
	}
	if got.String() != whole || !utf8.ValidString(got.String()) {
		t.Fatalf("stitched %d bytes, want %d", got.Len(), len(whole))
	}
	if _, err := d.Turns(ctx, fleet.Request{}, ref, fleet.TurnsQuery{Rest: page.Next}); err == nil || errors.Is(err, fleet.ErrAmbiguousTarget) {
		t.Errorf("next as rest: err = %v, want a plain invalid error", err)
	}
	if _, err := d.Turns(ctx, fleet.Request{}, ref, fleet.TurnsQuery{Since: page.Turns[0].Rest}); err == nil || errors.Is(err, fleet.ErrAmbiguousTarget) {
		t.Errorf("rest as since: err = %v, want a plain invalid error", err)
	}
}

// A turn cut at MaxTurnTextBytes is read to its end through the rest cursor
// (#1019), with offsets and chunks on rune boundaries, and no screen pending on
// a continuation.
func TestReadTurns_RestReadsACutTurnToTheEnd(t *testing.T) {
	whole := strings.Repeat("é", fleet.MaxTurnTextBytes) + "·tail-visible"
	p := writeTurnsRecord(t, assistant(t, 1, textBlock(whole)))
	page, err := readTurns(p, "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Turns) != 1 || !page.Turns[0].Truncated || page.Turns[0].Rest == "" || page.Turns[0].Offset != 0 {
		t.Fatalf("first page = %+v", page)
	}
	var got strings.Builder
	cur := page.Turns[0]
	got.WriteString(cur.Text)
	offset := len(cur.Text)
	for guard := 0; cur.Truncated && guard < 10; guard++ {
		if cur.Rest == "" {
			t.Fatal("truncated turn has no rest cursor")
		}
		next, err := readTurnsRest(p, cur.Rest, "conv-1")
		if err != nil {
			t.Fatal(err)
		}
		if len(next.Turns) != 1 || next.Next != "" || next.Pending != nil {
			t.Fatalf("continuation page = %+v, want one turn and no next/pending", next)
		}
		cur = next.Turns[0]
		if cur.Offset != offset || len(cur.Text) > fleet.MaxTurnTextBytes {
			t.Fatalf("continuation offset=%d len=%d, want offset=%d and <= %d", cur.Offset, len(cur.Text), offset, fleet.MaxTurnTextBytes)
		}
		got.WriteString(cur.Text)
		offset += len(cur.Text)
	}
	if got.String() != whole {
		t.Fatalf("stitched %d bytes, want %d", got.Len(), len(whole))
	}
	if !strings.HasSuffix(got.String(), "tail-visible") || !utf8.ValidString(got.String()) {
		t.Fatal("the end of the turn is missing or split a character")
	}

	// A rewritten line no longer has the digest the cursor was cut from.
	writeTurnsRecordAt(t, p, assistant(t, 1, textBlock(strings.Replace(whole, "tail", "HEAD", 1))))
	if _, err := readTurnsRest(p, page.Turns[0].Rest, "conv-1"); !errors.Is(err, fleet.ErrAmbiguousTarget) {
		t.Errorf("rewritten turn: err = %v, want ErrAmbiguousTarget", err)
	}
	if _, err := readTurnsRest(p, page.Turns[0].Rest, "another-conv"); !errors.Is(err, fleet.ErrAmbiguousTarget) {
		t.Errorf("other conversation: err = %v, want ErrAmbiguousTarget", err)
	}
	if _, err := readTurnsRest(p, "not-a-cursor", "conv-1"); err == nil || errors.Is(err, fleet.ErrAmbiguousTarget) {
		t.Errorf("malformed rest: err = %v, want a plain invalid error", err)
	}
}

func writeTurnsRecordAt(t *testing.T, path, line string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(line+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A continuation reads the turn it was cut from or is refused (#1019): what the
// runtime appends afterwards changes nothing, and a record that no longer holds
// that line where the cursor says is 409. Every read goes through Driver.Turns.
func TestTurnsRest_TerminalIdentity(t *testing.T) {
	whole := strings.Repeat("é", fleet.MaxTurnTextBytes) + "·tail-visible"

	// cut appends the long turn to a fresh session and reads its first page.
	// lineAt is where the turn's line starts in the record.
	cut := func(t *testing.T) (read func(rest string) (fleet.TurnsPage, error), first fleet.Turn, conv string, lineAt int64) {
		t.Helper()
		d, _, ref, _, conv := titleSyncSession(t)
		info, err := os.Stat(conv)
		if err != nil {
			t.Fatal(err)
		}
		appendLine(t, conv, assistantID(t, 1, "a1", textBlock(whole)))
		read = func(rest string) (fleet.TurnsPage, error) {
			return d.Turns(t.Context(), fleet.Request{}, ref, fleet.TurnsQuery{Rest: rest})
		}
		page, err := read("")
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Turns) != 1 || !page.Turns[0].Truncated || page.Turns[0].Rest == "" {
			t.Fatalf("first page = %+v", page)
		}
		return read, page.Turns[0], conv, info.Size()
	}
	toEnd := func(t *testing.T, read func(string) (fleet.TurnsPage, error), cur fleet.Turn) string {
		t.Helper()
		got := cur.Text
		for guard := 0; cur.Truncated && guard < 10; guard++ {
			next, err := read(cur.Rest)
			if err != nil {
				t.Fatalf("continuation at %d: %v", len(got), err)
			}
			cur = next.Turns[0]
			got += cur.Text
		}
		return got
	}
	conflict := func(t *testing.T, read func(string) (fleet.TurnsPage, error), rest string) {
		t.Helper()
		if page, err := read(rest); !errors.Is(err, fleet.ErrAmbiguousTarget) {
			t.Fatalf("answered %d turns, err = %v, want ErrAmbiguousTarget", len(page.Turns), err)
		}
	}

	t.Run("later turns appended between reads", func(t *testing.T) {
		read, first, conv, _ := cut(t)
		appendLine(t, conv, assistantID(t, 2, "a2", textBlock("a later answer")))
		appendLine(t, conv, assistantID(t, 3, "a3", textBlock(strings.Repeat("z", fleet.MaxTurnTextBytes+1))))
		if got := toEnd(t, read, first); got != whole {
			t.Fatalf("stitched %d bytes, want %d", len(got), len(whole))
		}
	})

	t.Run("a second copy of the uuid with other text", func(t *testing.T) {
		read, first, conv, _ := cut(t)
		other := strings.Repeat("o", fleet.MaxTurnTextBytes+100)
		appendLine(t, conv, assistantID(t, 1, "a1", textBlock(other)))
		// The fixture means something: a fresh page now shows the second copy.
		page, err := read("")
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Turns) != 1 || !strings.HasPrefix(page.Turns[0].Text, "ooo") {
			t.Fatalf("fresh page holds %d turns, want the one second copy", len(page.Turns))
		}
		if got := toEnd(t, read, first); got != whole {
			t.Fatalf("stitched %d bytes, want the %d first served", len(got), len(whole))
		}
	})

	t.Run("a shrunk file", func(t *testing.T) {
		for name, keep := range map[string]int64{"to before the line": 0, "to inside the line": 1000} {
			t.Run(name, func(t *testing.T) {
				read, first, conv, lineAt := cut(t)
				if err := os.Truncate(conv, lineAt+keep); err != nil {
					t.Fatal(err)
				}
				conflict(t, read, first.Rest)
			})
		}
	})

	t.Run("an offset inside a line", func(t *testing.T) {
		read, first, _, lineAt := cut(t)
		cur, err := readTurnRest(first.Rest, "conv-1")
		if err != nil {
			t.Fatal(err)
		}
		if cur.lineOffset != lineAt {
			t.Fatalf("cursor line offset = %d, want %d", cur.lineOffset, lineAt)
		}
		conflict(t, read, turnRestCursor(cur.conv, cur.lineOffset+1, cur.textOffset, whole))
	})
}
