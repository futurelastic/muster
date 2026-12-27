package driver

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
)

// Text an agent wrote is shown to the person who is asked to allow what it says, so it
// is shown as it is and bounded: what cannot be seen is written as its number, the
// lines are set apart from the service's own, and what is left out is said.

// QuoteIndent sets an agent's text apart from this service's own.
const QuoteIndent = "    "

// blank are characters that count as printable and show nothing, or only change how the one
// before them looks.
var blank = []*unicode.RangeTable{unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector,
	{R16: []unicode.Range16{{Lo: 0x2800, Hi: 0x2800, Stride: 1}}}} // the empty Braille pattern

// Visible shows a character that would not be seen, or would change how the rest is read,
// as its number. A tab stays: it is only a wide space.
func Visible(s string) string {
	var b strings.Builder
	for _, r := range s {
		if strconv.IsPrint(r) && !unicode.In(r, blank...) || r == '\t' || r == '\u3000' { // the space of Japanese and Chinese text
			b.WriteRune(r)
		} else {
			fmt.Fprintf(&b, `\u{%x}`, r)
		}
	}
	return b.String()
}

// Quoted is text as indented rows of at most limit characters, and reports whether it is
// all there. Of one that is too long the middle is left out, and a row says so: its end
// can matter as much as its start.
func Quoted(text string, limit int) (rows []string, whole bool) {
	add := func(part string) {
		for _, line := range strings.Split(part, "\n") {
			rows = append(rows, QuoteIndent+Visible(line))
		}
	}
	all := []rune(text)
	if len(all) <= limit {
		add(text)
		return rows, true
	}
	add(string(all[:limit/2]))
	rows = append(rows, fmt.Sprintf("(%d characters are not shown here)", len(all)-limit/2*2))
	add(string(all[len(all)-limit/2:]))
	return rows, false
}
