package driver

import (
	"context"
	"strconv"
	"strings"
	"unicode"
)

// Names a create may not take (muster #926).
//
// A driver owns the name of the session it starts: it sanitizes it, marks it and
// numbers it against its own sessions (ADR 870). It cannot see the names that
// sessions of other runtimes answer to, which the service holds. So the service
// puts a claim on the create's context, and the driver asks it about each name
// before it uses it.
//
// The claim travels on the context the way NoteNameMoved does, and a context with
// none grants every name, so a driver called without a service behaves as before.
//
// A granted claim holds the name for the create until the service has recorded
// the session, so two creates, or a create and a rename, cannot take one name.
// The function must only read and write memory: a driver may call it under its
// own lock.

type nameClaimKey struct{}

// WithNameClaim returns ctx carrying claim, which reports whether this create may
// take a name and, when it may, holds it. A nil claim leaves ctx unchanged.
func WithNameClaim(ctx context.Context, claim func(name string) bool) context.Context {
	if claim == nil {
		return ctx
	}
	return context.WithValue(ctx, nameClaimKey{}, claim)
}

// ClaimName asks to take name, which must be the final string the session will
// carry. It is true when ctx carries no claim.
func ClaimName(ctx context.Context, name string) bool {
	claim, ok := ctx.Value(nameClaimKey{}).(func(string) bool)
	return !ok || claim(name)
}

// MaxNameAttempts bounds the search for a free name. A machine with this many
// same-named sessions has a problem numbering cannot fix, and an unbounded loop
// would spin instead of saying so.
const MaxNameAttempts = 64

// ClaimNumbered takes the first of name, name-2, name-3 … that may be taken. ok
// is false when none of them may.
func ClaimNumbered(ctx context.Context, name string) (claimed string, ok bool) {
	for n := 1; n <= MaxNameAttempts; n++ {
		if candidate := NumberedName(name, n); ClaimName(ctx, candidate) {
			return candidate, true
		}
	}
	return "", false
}

// isNameBody reports whether r belongs to the body of a name, as opposed to
// the decoration trailing it: a letter or a number in ANY script, or one of the
// separators '.', '_' and '-'.
//
// Not an ASCII set. A name is typed by a person, in the language they work in,
// so its last character is as likely to be 'ý', 'ь' or '章' as 'h'. Treating
// every non-ASCII rune as decoration read such a name as already decorated: its
// trailing icon was silently dropped, and a counter was inserted inside the
// last word (#360). Icons are symbols and emoji, which are neither letters
// nor numbers, so they stay decoration.
//
// This classifies a single rune. A combining mark (accent, variation selector)
// has no class of its own; see bodyAt.
func isNameBody(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsNumber(r) || r == '.' || r == '_' || r == '-'
}

// bodyAt reports whether runes[i] belongs to the name body, with a combining
// mark taking the class of the rune it follows.
//
// A mark is neither a letter nor a number, so isNameBody alone would split the
// two halves of a character that is one unit to the eye. Both ways of getting
// it wrong are real: an accent written as base letter plus U+0301 (the form
// text copied from a file path often arrives in) must stay with its letter, and
// the emoji variation selector U+FE0F must stay with the symbol it selects the
// presentation of, so that an icon like "⚙️" is carried whole and not split
// with its selector left behind in the body.
//
// A mark with no base in front of it (the start of the string) has nothing to
// follow and counts as decoration.
func bodyAt(runes []rune, i int) bool {
	for i > 0 && unicode.IsMark(runes[i]) {
		i--
	}
	return !unicode.IsMark(runes[i]) && isNameBody(runes[i])
}

// NameDecoration returns the trailing run of characters that are not part of a
// name's body (isNameBody, bodyAt) — a session's icon, or a suffix some
// other tool wrote.
//
// Stated structurally, WITHOUT naming any particular glyph. Hardcoding a set
// of glyphs here would move the coupling rather than remove it, and a new
// icon would break a driver that has no business knowing the vocabulary. What
// this enforces is the SHAPE of the rule: the icon at the end of the name is
// carried, never stacked (muster #935).
func NameDecoration(name string) string {
	runes := []rune(name)
	i := len(runes)
	for i > 0 && !bodyAt(runes, i-1) {
		i--
	}
	// A name that is ENTIRELY decoration is not a decorated
	// name, it is just a name. Requiring at least one body rune in front is
	// what keeps "everything is decoration" from being the answer.
	if i == 0 {
		return ""
	}
	return string(runes[i:])
}

// NumberedName produces the n-th candidate for a colliding name, inserting the
// counter BEFORE any trailing decoration.
//
// Before, not after, because the decoration is what tooling keys on: an icon
// that has a number after it is no longer a trailing icon, and the session
// stops being recognisable as its own type at exactly the moment there are two
// of them.
//
// This function relies only on NameDecoration to decide where a trailing icon
// sits, and never on strings.HasSuffix with a known glyph. A suffix check cannot
// distinguish an applied ascii-alphabet icon from a name that coincidentally
// ends in the same characters; guessing wrong here doesn't merely skip an
// icon — it actively cuts the name apart and misplaces the counter. See issue #90.
func NumberedName(name string, n int) string {
	if n < 2 {
		return name
	}
	deco := NameDecoration(name)
	base := strings.TrimSuffix(name, deco)
	return base + "-" + strconv.Itoa(n) + deco
}
