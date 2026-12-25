package tmux

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"

	fleet "github.com/futurelastic/muster"
)

// Session naming, owned by this driver.
//
// # Why the rules live here rather than in a client
//
// They were previously applied by the on-machine launcher and by nothing else.
// A session created through the API took `spec.Name` verbatim, so three things
// diverged at once: a name the launcher would have rewritten was accepted
// as-is, a name that collided was a hard failure where the launcher would have
// numbered it, and the result carried no type marker, so tooling that keys on
// one saw a different shape.
//
// Rules applied by whichever client got there first are not rules; they are a
// convention that holds until a second client exists. This driver is the one
// place every creation path passes through, so it is where they belong. A
// client MAY pre-sanitize — it will get the same answer, because these
// functions are idempotent — but it is no longer the only thing standing
// between a bad name and the multiplexer.
//
// # The invariant that matters most
//
// The resolved name is used for the multiplexer session, for the remote-control
// binding, and for the agent's own name — the SAME string in all three places,
// from birth. Those three drifting apart is what makes a session unreachable
// from a remote client while still looking healthy locally, and it is not
// something a caller can repair afterwards.

// isNameBody reports whether r belongs to the body of a name, as opposed to
// the decoration trailing it: a letter or a number in ANY script, or one of the
// separators '.', '_' and '-'.
//
// Not an ASCII set. A name is typed by a person, in the language they work in,
// so its last character is as likely to be 'ý', 'ь' or '章' as 'h'. Treating
// every non-ASCII rune as decoration read such a name as already marked: the
// caller's marker was silently dropped, and a counter was inserted inside the
// last word (#360). Markers are symbols and emoji, which are neither letters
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
// presentation of, so that a marker like "⚙️" is carried whole and not split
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

// sanitizeName removes what the multiplexer cannot hold, and nothing else.
//
// A denylist rather than an allowlist, which is safe here for a specific
// reason: names reach the multiplexer and the agent bound as ARGV, never
// spliced into a shell command string (see loginWrap), so an arbitrary
// printable byte is not an injection risk on the create path. Narrowing to an
// allowlist would instead break every name carrying a non-ASCII marker, which
// is most of them.
//
// Each removal has a cause:
//
//   - control characters: unrepresentable, and they corrupt the field-separated
//     enumeration this driver parses.
//   - ':' — the multiplexer's own target separator, so a name containing one
//     addresses something else.
//   - '.' becomes '-', because the multiplexer silently mangles '.' to '_' and
//     a name that changes underneath you is worse than one you chose.
//   - a LEADING '-', which any argv parser downstream reads as a flag.
func sanitizeName(raw string) string {
	var b strings.Builder
	for _, r := range raw {
		switch {
		case r < 0x20 || r == 0x7f:
			// dropped
		case r == ':':
			// dropped
		case r == '.':
			b.WriteRune('-')
		default:
			b.WriteRune(r)
		}
	}
	return strings.TrimLeft(b.String(), "-")
}

// decoration returns the trailing run of characters that are not part of a
// name's body (isNameBody, bodyAt) — the session-type marker, or a suffix some
// other tool wrote.
//
// Stated structurally, WITHOUT naming any particular marker. Hardcoding a set
// of glyphs here would move the coupling rather than remove it, and a new
// session type would break a driver that has no business knowing the
// vocabulary. What this driver enforces is the SHAPE of the rule: a marker is
// carried, never stacked.
func decoration(name string) string {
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

// markerState is muster #96's answer to "does name already carry
// marker" — exact when a session record is available to answer from,
// honest about not knowing when one is not.
//
// # Why a tri-state, not a bool
//
// The question has three real answers, not two. applyMarker used to
// collapse "confirmed absent" and "no idea, guess from the string" into one
// path, because a string is all it had. A session record (reconcile.go's
// sessionRecord) can now say which of the two it actually is, for any
// session THIS driver resolved a name for — and for one it did not (an
// adopted session, a foreign one, a cold store), markerUnknown falls back
// to exactly the string heuristic this driver already had.
type markerState int

const (
	// markerUnknown means no record answers the question: fall back to the
	// suffix heuristic (decoration/HasSuffix) — today's behaviour,
	// unchanged, for a name this driver has no record of having resolved
	// itself.
	markerUnknown markerState = iota
	// markerApplied means a session record says THIS driver already
	// appended marker to name. Exact for any alphabet — no string
	// comparison needed or made.
	markerApplied
	// markerAbsent means a session record says THIS driver resolved name
	// WITHOUT appending marker. Also exact: append unconditionally, even
	// if name happens to end in the same characters as marker — the
	// record, not the string, is what answers "already applied" now.
	markerAbsent
)

// applyMarker appends the caller's session-type marker, deciding whether it
// is already there the way known says to.
//
// known == markerUnknown reproduces the original heuristic byte-for-byte:
// unless the name already ends in that marker OR already carries any
// trailing decoration from an earlier type. Both conditions are "carry,
// never stack": the first catches a marker drawn only from the same
// alphabet as the name body, which decoration() alone cannot see; the
// second preserves the older rule that a name already ending in decoration
// is left alone. This is the ambiguous case #90 could not close
// from the string alone (see numberedName's own comment) — a record
// resolves it exactly instead; see markerState.
func applyMarker(name, marker string, known markerState) string {
	if marker == "" {
		return name
	}
	switch known {
	case markerApplied:
		return name
	case markerAbsent:
		return name + marker
	default: // markerUnknown
		if decoration(name) != "" || strings.HasSuffix(name, marker) {
			return name
		}
		return name + marker
	}
}

// numberedName produces the n-th candidate for a colliding name, inserting the
// counter BEFORE any trailing decoration.
//
// Before, not after, because the decoration is what tooling keys on: a marker
// that has a number after it is no longer a trailing marker, and the session
// stops being recognisable as its own type at exactly the moment there are two
// of them.
//
// This function relies only on decoration() to decide where a trailing marker
// sits, and never on strings.HasSuffix(name, marker). A suffix check cannot
// distinguish an applied ascii-alphabet marker from a name that coincidentally
// ends in the same characters; guessing wrong here doesn't merely skip a
// marker — it actively cuts the name apart and misplaces the counter. See issue #90.
func numberedName(name string, n int) string {
	if n < 2 {
		return name
	}
	deco := decoration(name)
	base := strings.TrimSuffix(name, deco)
	return base + "-" + strconv.Itoa(n) + deco
}

// liveNames lists the multiplexer's current session names.
//
// One subprocess, not one per candidate. The alternative — probing each
// candidate with has-session — costs a spawn per collision and needs the exact
// -t "=NAME" pin to be correct, because an unpinned target resolves by prefix
// and an AMBIGUOUS prefix reports "no such session" rather than a hit. That
// reads as "the name is free" and hands the multiplexer a name it will refuse.
// Enumerating sidesteps the whole trap.
//
// listed is false when a server that may hold sessions could not be read, so a
// name missing from names is not known to be free. The names that were read are
// still returned, and still taken. A server that is not running holds none,
// which is an answer.
func (d *Driver) liveNames(ctx context.Context) (names map[string]bool, listed bool) {
	names, listed = map[string]bool{}, true
	read := func(ctx context.Context) bool {
		ctx, cancel := defaultReadContext(ctx)
		defer cancel()
		out, err := d.run(ctx, d.bin, "list-sessions", "-F", "#{session_name}")
		if err != nil {
			if !noSessionsListed(err) {
				listed = false
				return false
			}
			return true
		}
		for _, line := range strings.Split(string(out), "\n") {
			if line = strings.TrimSpace(line); line != "" {
				names[line] = true
			}
		}
		return true
	}
	read(ctx)
	if d.server != "" && !d.def.drained.Load() {
		// muster #545: a name held on the default server is taken too, or a new
		// session could share it and one name would route to two servers.
		if !read(withServerTag(ctx, tagDefault)) {
			d.addDefaultNamesLastSeen(names)
		}
	}
	return names, listed
}

// addDefaultNamesLastSeen keeps taken the names the default server was last
// seen holding, when it cannot be asked (muster #857): a new session under one
// of them would be one name on two servers, and a command by name would then
// reach the old one. After a restart only the saved records remember them: those
// not known to be on the service's own server.
func (d *Driver) addDefaultNamesLastSeen(names map[string]bool) {
	if seen := d.def.names.Load(); seen != nil {
		for name := range *seen {
			names[name] = true
		}
	}
	for name, rec := range d.loadRecords() {
		if !rec.OwnServer {
			names[name] = true
		}
	}
}

// maxNameAttempts bounds the collision search. A machine with this many
// same-named sessions has a problem numbering cannot fix, and an unbounded
// loop here would spin instead of saying so.
const maxNameAttempts = 64

// reservedSignInName reports whether a name is one of the service's own
// scratch sign-in sessions (credlogin.go, muster #617). Caller-supplied names
// resolving to the prefix are refused, and such rows are dropped from listings.
func reservedSignInName(name string) bool {
	return strings.HasPrefix(name, reservedSignInPrefix)
}

// dropReservedRows removes the service's scratch sign-in sessions from a
// parsed listing, so no reader, cache or event ever sees one (muster #617).
func dropReservedRows(rows []paneRow) []paneRow {
	kept := rows[:0]
	for _, r := range rows {
		if reservedSignInName(r.session) {
			continue
		}
		kept = append(kept, r)
	}
	return kept
}

// resolveName turns a requested name into the one canonical string this
// session will carry everywhere.
//
// Order matters and is not arbitrary: sanitize, then mark, then number. A
// number applied before the marker would be swallowed by the marker guard, and
// a marker applied after numbering would sit behind the counter where nothing
// keying on a trailing marker can see it.
//
// The second return, applied, reports whether THIS call appended marker —
// muster #96/#97's fact for the caller (Create) to hand to
// noteAssertedName, so the NEXT resolveName for this same string can answer
// markerStateFor exactly instead of guessing again.
func (d *Driver) resolveName(ctx context.Context, requested, marker string) (name string, applied bool, ok bool) {
	live, _ := d.liveNames(ctx)
	return d.pickName(requested, marker, live, nil)
}

// pickName is resolveName's decision over names already read: live is what the
// multiplexer holds, as far as it could be read, and held is what creates have
// claimed. Either makes a name taken.
func (d *Driver) pickName(requested, marker string, live, held map[string]bool) (name string, applied bool, ok bool) {
	marker = sanitizeName(marker)
	sanitized := sanitizeName(requested)
	known := d.markerStateFor(sanitized, marker)
	name = applyMarker(sanitized, marker, known)
	applied = marker != "" && name != sanitized
	if name == "" {
		return "", false, false
	}
	for n := 1; n <= maxNameAttempts; n++ {
		candidate := numberedName(name, n)
		if !live[candidate] && !held[candidate] {
			return candidate, applied, true
		}
	}
	return "", false, false
}

// nameClaim is the name one create holds until it ends.
type nameClaim struct {
	name          string
	markerApplied bool
	// listed is whether the live names were read. When false, nothing says the
	// name is free.
	listed bool
}

// claimName is resolveName for a create: the name it returns is held until
// release is called, so a second create asking meanwhile numbers around it
// (muster #717).
//
// Reading the live names holds nothing, so two creates could resolve one name
// before either had started its session. Every directory this driver keeps for a
// session is named after it: the second create rewrote the first one's, the
// sandbox profile it launches under included, and removed them when the
// multiplexer refused the duplicate.
//
// nameMu is never held while the names are being read: a multiplexer that does
// not answer one create must not make another wait past its own deadline. A name
// let go during a read stays taken for that read instead, because the listing
// may be from before its session started.
func (d *Driver) claimName(ctx context.Context, requested, marker string) (claim nameClaim, release func(), ok bool) {
	letGo := &nameRead{names: map[string]bool{}}
	d.nameMu.Lock()
	if d.nameReads == nil {
		d.nameReads = map[*nameRead]bool{}
	}
	d.nameReads[letGo] = true
	d.nameMu.Unlock()

	live, listed := d.liveNames(ctx)

	d.nameMu.Lock()
	defer d.nameMu.Unlock()
	delete(d.nameReads, letGo)
	taken := letGo.names
	for held := range d.heldNames {
		taken[held] = true
	}
	name, applied, ok := d.pickName(requested, marker, live, taken)
	if !ok {
		return nameClaim{}, nil, false
	}
	if d.heldNames == nil {
		d.heldNames = map[string]bool{}
	}
	d.heldNames[name] = true
	release = func() {
		d.nameMu.Lock()
		defer d.nameMu.Unlock()
		delete(d.heldNames, name)
		for r := range d.nameReads {
			r.names[name] = true
		}
	}
	return nameClaim{name: name, markerApplied: applied, listed: listed}, release, true
}

// nameRead is one listing of the live names in progress: what was let go while
// it ran (claimName).
type nameRead struct{ names map[string]bool }

// checkNameFree refuses a create when the names could not be read and the name
// may be a live session's (muster #717): a create that keeps files acts on things
// kept by name before the multiplexer can refuse a duplicate, and a session of
// that name on the other server is one it would not refuse at all (#545). A
// create that keeps none looks only when something is left under the name.
//
// listed is nameClaim.listed. It removes nothing: a create's directories are its
// own (claimDirID, muster #755).
func (d *Driver) checkNameFree(ctx context.Context, name string, listed, keepsFiles bool) error {
	if listed || !keepsFiles && !d.hasNameLeftovers(name) {
		return nil
	}
	live, err := d.sessionLive(ctx, name)
	if err != nil {
		return &fleet.Error{
			Kind: fleet.ErrorUnreachable,
			Message: fmt.Sprintf("create: the session names could not be read, so %q is not known to be free; "+
				"refusing rather than act on what a live session may be using: %v", name, err),
			Machine:   d.machine,
			Retryable: true,
		}
	}
	if live {
		return &fleet.Error{
			Kind:    fleet.ErrorConflict,
			Message: fmt.Sprintf("create: a session named %q is already running", name),
			Machine: d.machine,
		}
	}
	return nil
}

// hasNameLeftovers is whether any directory may exist under name's own id. A
// stat that fails for another reason than absence counts as one: unknown is not
// "nothing there".
func (d *Driver) hasNameLeftovers(name string) bool {
	for _, root := range d.dirRoots() {
		if _, err := os.Stat(filepath.Join(root, nameDirID(name))); !errors.Is(err, fs.ErrNotExist) {
			return true
		}
	}
	return false
}
