package tmux

import (
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
)

// A slash command a person sends is part of the record (muster #881). The shapes
// are the runtime's own, read off transcripts of a real session; the words are
// made up for this file.

// skillMarkup is a skill command's entry: the message element first.
func skillMarkup(name, args string) string {
	s := "<command-message>" + strings.TrimPrefix(name, "/") + "</command-message>\n<command-name>" + name + "</command-name>"
	if args != "" {
		s += "\n<command-args>" + args + "</command-args>"
	}
	return s
}

// builtinMarkup is a built-in command's entry: the name element first, the
// arguments element written even when empty.
func builtinMarkup(name, args string) string {
	return "<command-name>" + name + "</command-name>\n            <command-message>" + strings.TrimPrefix(name, "/") +
		"</command-message>\n            <command-args>" + args + "</command-args>"
}

// localCommandPair is what the runtime writes for a command it runs itself: the
// echo, then the result.
func localCommandPair(t *testing.T, i int, name, args, stdout string) []string {
	t.Helper()
	line := func(extra map[string]any) string {
		m := map[string]any{"type": "system", "subtype": "local_command", "isMeta": false, "level": "info", "timestamp": tsAt(i)}
		for k, v := range extra {
			m[k] = v
		}
		return jsonLine(t, m)
	}
	return []string{
		line(map[string]any{"content": builtinMarkup(name, args)}),
		line(map[string]any{"content": "<local-command-stdout>" + stdout + "</local-command-stdout>",
			"commandRun": map[string]any{"command": strings.TrimPrefix(name, "/"), "args": args}}),
	}
}

func TestReadRecord_APersonsSlashCommandIsAnEntry(t *testing.T) {
	human := map[string]any{"origin": map[string]any{"kind": "human"}, "turnOrigin": "human"}
	for _, tc := range []struct {
		name  string
		lines []string
		want  []string
	}{
		{"message element first, no arguments",
			[]string{user(t, 1, skillMarkup("/some-skill", ""), human)},
			[]string{"user:/some-skill"}},
		{"message element first, with arguments",
			[]string{user(t, 1, skillMarkup("/some-skill", "one two\nthree"), human)},
			[]string{"user:/some-skill one two\nthree"}},
		{"name element first, empty arguments, no origin",
			[]string{user(t, 1, builtinMarkup("/clear", ""), nil)},
			[]string{"user:/clear"}},
		{"name element first, with arguments",
			[]string{user(t, 1, builtinMarkup("/usage", "weekly"), nil)},
			[]string{"user:/usage weekly"}},
		{"arguments that hold the closing tag",
			[]string{user(t, 1, skillMarkup("/some-skill", "a </command-args> b"), human)},
			[]string{"user:/some-skill a </command-args> b"}},
		{"queued mid-turn",
			[]string{user(t, 1, skillMarkup("/some-skill", ""), map[string]any{"origin": map[string]any{"kind": "human"}, "sentAtMs": 1791111111000})},
			[]string{"user:/some-skill"}},
		{"absorbed mid-turn",
			[]string{jsonLine(t, map[string]any{"type": "attachment", "timestamp": tsAt(1),
				"attachment": map[string]any{"type": "queued_command", "prompt": skillMarkup("/some-skill", "x"),
					"commandMode": "prompt", "origin": map[string]any{"kind": "human"}}})},
			[]string{"user:/some-skill x"}},
		{"as a text block",
			[]string{userBlocks(t, 1, human, textBlock(skillMarkup("/some-skill", "")))},
			[]string{"user:/some-skill"}},
		{"a command the runtime runs itself, served once",
			localCommandPair(t, 1, "/rename", "new name", "Session renamed to: new name"),
			[]string{"user:/rename new name"}},
		{"the same, without arguments",
			localCommandPair(t, 1, "/context", "", "Context usage"),
			[]string{"user:/context"}},
		{"a name without a slash is the model invoking a skill",
			[]string{user(t, 1, skillMarkup("some-skill", ""), nil),
				user(t, 2, "<command-name>some-skill</command-name>", human)},
			nil},
		{"an element this reader does not know",
			[]string{user(t, 1, skillMarkup("/some-skill", "")+"\n<skill-format>true</skill-format>", nil)},
			nil},
		{"text outside the elements, an element never closed, no name",
			[]string{user(t, 1, skillMarkup("/some-skill", "")+" trailing", nil),
				user(t, 2, "<command-name>/some-skill", nil),
				user(t, 3, "<command-message>some-skill</command-message>", nil),
				user(t, 4, "<command-name>/two words</command-name>", nil)},
			nil},
		{"a command nobody at the keyboard sent",
			[]string{user(t, 1, skillMarkup("/some-skill", ""), map[string]any{"isMeta": true}),
				user(t, 2, skillMarkup("/some-skill", ""), map[string]any{"origin": map[string]any{"kind": "peer"}}),
				user(t, 3, skillMarkup("/some-skill", ""), map[string]any{"promptSource": "system"}),
				user(t, 4, skillMarkup("/some-skill", ""), map[string]any{"isSidechain": true}),
				jsonLine(t, map[string]any{"type": "system", "subtype": "local_command", "timestamp": tsAt(5),
					"origin": map[string]any{"kind": "peer"}, "content": builtinMarkup("/rename", "x")}),
				jsonLine(t, map[string]any{"type": "system", "subtype": "informational", "timestamp": tsAt(6),
					"content": builtinMarkup("/rename", "x")})},
			nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			page, err := readRecord(writeTurnsRecord(t, tc.lines...), "", 50)
			if err != nil {
				t.Fatal(err)
			}
			if got := recordTexts(page); strings.Join(got, "|") != strings.Join(tc.want, "|") {
				t.Fatalf("messages = %q, want %q", got, tc.want)
			}
			for _, m := range page.Messages {
				if m.Kind != fleet.RecordKindText {
					t.Errorf("kind = %q, want text", m.Kind)
				}
			}
		})
	}
}

// Paging in both directions across command entries, at every page size, with and
// without the index: each entry once, none skipped.
func TestReadRecord_PagingAcrossACommandNeitherSkipsNorRepeats(t *testing.T) {
	lines := []string{user(t, 1, "a", nil), assistant(t, 2, textBlock("b")), user(t, 3, skillMarkup("/some-skill", "x"), nil)}
	lines = append(lines, localCommandPair(t, 4, "/context", "", "out")...)
	lines = append(lines, localCommandPair(t, 5, "/rename", "n", "out")...)
	lines = append(lines, user(t, 6, "<local-command-stdout>out</local-command-stdout>", nil), assistant(t, 7, textBlock("c")))
	want := "user:a|assistant:b|user:/some-skill x|user:/context|user:/rename n|assistant:c"
	p := writeTurnsRecord(t, lines...)
	now := mustUTC(tsAt(60))
	for _, indexed := range []bool{false, true} {
		var ix *recIndexStore
		if indexed {
			ix = newIndexStore(t)
		}
		for limit := 1; limit <= 7; limit++ {
			pg, err := readRecordAtIdx(p, "", limit, now, "conv-1", ix)
			if err != nil {
				t.Fatal(err)
			}
			got := recordTexts(pg)
			for n := 0; pg.HasOlder != nil && *pg.HasOlder; n++ {
				if n > 20 {
					t.Fatalf("limit %d: backward paging does not end", limit)
				}
				if pg, err = readRecordBeforeIdx(p, pg.Prev, limit, "conv-1", ix); err != nil {
					t.Fatal(err)
				}
				got = append(recordTexts(pg), got...)
			}
			if strings.Join(got, "|") != want {
				t.Fatalf("indexed %v, limit %d: read backward = %q", indexed, limit, got)
			}
		}
	}
	// Forward: a poller that reads after each line is appended.
	for limit := 1; limit <= 3; limit++ {
		fp := writeTurnsRecord(t, lines[0])
		first, err := readRecord(fp, "", 10)
		if err != nil {
			t.Fatal(err)
		}
		got, next := recordTexts(first), first.Next
		for _, l := range lines[1:] {
			appendLines(t, fp, l)
			pg, err := readRecord(fp, next, limit)
			if err != nil {
				t.Fatal(err)
			}
			got, next = append(got, recordTexts(pg)...), pg.Next
		}
		if strings.Join(got, "|") != want {
			t.Fatalf("limit %d: polled = %q", limit, got)
		}
		// And the whole of it from the first cursor, in pages of limit.
		got, next = recordTexts(first), first.Next
		for n := 0; n <= len(lines); n++ {
			pg, err := readRecord(fp, next, limit)
			if err != nil {
				t.Fatal(err)
			}
			got, next = append(got, recordTexts(pg)...), pg.Next
		}
		if strings.Join(got, "|") != want {
			t.Fatalf("limit %d: paged forward = %q", limit, got)
		}
	}
}
