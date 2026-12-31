package driver

import (
	"strings"
	"testing"
	"unicode/utf8"

	fleet "github.com/futurelastic/muster"
)

// The 200 KiB fixture from #1019: 4-byte characters behind 0–3 ASCII bytes,
// cut at 64 KiB on rune boundaries and stitched back byte-for-byte.
func TestTurnChunk_StitchesAFourByteFixture(t *testing.T) {
	for prefix := range 4 {
		whole := strings.Repeat("a", prefix) + strings.Repeat("😀", 52_000) + "·tail"
		if len(whole) < 200<<10 {
			t.Fatalf("fixture is %d bytes, want >= 200 KiB", len(whole))
		}
		// The first cut the drivers make is at MaxTurnTextBytes, backed up to
		// the start of the character it lands inside.
		offset := fleet.MaxTurnTextBytes
		for offset > 0 && !utf8.RuneStart(whole[offset]) {
			offset--
		}
		var got strings.Builder
		got.WriteString(whole[:offset])
		for guard := 0; offset < len(whole) && guard < 10; guard++ {
			chunk, end, ok := TurnChunk(whole, offset)
			if !ok {
				t.Fatalf("prefix %d offset %d: refused", prefix, offset)
			}
			if len(chunk) > fleet.MaxTurnTextBytes || !utf8.ValidString(chunk) {
				t.Fatalf("prefix %d offset %d: chunk len %d valid=%v", prefix, offset, len(chunk), utf8.ValidString(chunk))
			}
			if end <= offset || end > len(whole) {
				t.Fatalf("prefix %d offset %d: end %d", prefix, offset, end)
			}
			got.WriteString(chunk)
			offset = end
		}
		if got.String() != whole {
			t.Fatalf("prefix %d: stitched %d bytes, want %d", prefix, got.Len(), len(whole))
		}
	}
}

func TestTurnChunk_RefusesAnOffsetThatIsNotACharacterStart(t *testing.T) {
	whole := "a😀b"
	for _, offset := range []int{-1, 0, 2, 3, 4, len(whole), len(whole) + 1} {
		if _, _, ok := TurnChunk(whole, offset); ok {
			t.Errorf("offset %d was accepted (rune start=%v)", offset, offset >= 0 && offset < len(whole) && utf8.RuneStart(whole[offset]))
		}
	}
	chunk, end, ok := TurnChunk(whole, 1)
	if !ok || chunk != "😀b" || end != len(whole) {
		t.Fatalf("valid offset: chunk=%q end=%d ok=%v", chunk, end, ok)
	}
}

// The size boundary: exactly MaxTurnTextBytes left is one whole last chunk, and
// one byte more leaves that byte for the next one.
func TestTurnChunk_SizeBoundary(t *testing.T) {
	const at = 1
	exact := "a" + strings.Repeat("b", fleet.MaxTurnTextBytes)
	chunk, end, ok := TurnChunk(exact, at)
	if !ok || len(chunk) != fleet.MaxTurnTextBytes || end != len(exact) {
		t.Fatalf("exactly one chunk left: len=%d end=%d of %d ok=%v", len(chunk), end, len(exact), ok)
	}

	over := exact + "c"
	chunk, end, ok = TurnChunk(over, at)
	if !ok || len(chunk) != fleet.MaxTurnTextBytes || end != len(over)-1 {
		t.Fatalf("one byte over: len=%d end=%d of %d ok=%v", len(chunk), end, len(over), ok)
	}
	chunk, end, ok = TurnChunk(over, end)
	if !ok || chunk != "c" || end != len(over) {
		t.Fatalf("the byte left: chunk=%q end=%d ok=%v", chunk, end, ok)
	}
}
