package keeper

import (
	"bytes"
	"sort"
)

// Secrets (ADR 890 § 4). The driver says which values are secret; the keeper
// compares bytes and nothing else. Both the journal and what the service is sent
// come out of here, because the service reads from the journal.

// keepCut is how much of an oversize line, and of the agent's standard error, is
// kept.
const keepCut = 4 << 10

// span is one stretch of bytes that holds a secret. name is that of the longest
// value in it.
type span struct {
	from, to int
	name     string
	length   int
}

// secretSpans finds every occurrence of every mask of minMaskLen bytes or more.
// Occurrences that overlap are one span: replacing one of them and leaving what
// sticks out of the other would leave a part of a value.
func secretSpans(b []byte, masks []Mask) []span {
	var found []span
	for _, m := range masks {
		if len(m.Value) < minMaskLen {
			continue
		}
		v := []byte(m.Value)
		own := len(found) // a value can overlap itself, many times over
		for at := 0; ; {
			i := bytes.Index(b[at:], v)
			if i < 0 {
				break
			}
			from := at + i
			if n := len(found); n > own && from < found[n-1].to {
				found[n-1].to = from + len(v)
			} else {
				found = append(found, span{from: from, to: from + len(v), name: m.Name, length: len(v)})
			}
			at = from + 1
		}
	}
	if len(found) < 2 {
		return found
	}
	sort.SliceStable(found, func(i, j int) bool { return found[i].from < found[j].from })
	merged := found[:1]
	for _, s := range found[1:] {
		last := &merged[len(merged)-1]
		if s.from >= last.to {
			merged = append(merged, s)
			continue
		}
		last.to = max(last.to, s.to)
		if s.length > last.length {
			last.name, last.length = s.name, s.length
		}
	}
	return merged
}

// maskBytes replaces every registered secret in b with [secret:NAME]. It returns
// b itself when there is nothing to replace.
func maskBytes(b []byte, masks []Mask) []byte {
	return maskWindow(b, masks, 0, len(b))
}

// maskWindow is maskBytes for the part of b between from and to. Secrets are
// looked for in the whole of b, and one that reaches into the window is replaced
// whole.
func maskWindow(b []byte, masks []Mask, from, to int) []byte {
	if from >= to {
		return nil
	}
	spans := secretSpans(b, masks)
	if len(spans) == 0 {
		return b[from:to]
	}
	var out []byte
	at := from
	for _, s := range spans {
		if s.to <= from || s.from >= to {
			continue
		}
		if s.from > at {
			out = append(out, b[at:s.from]...)
		}
		out = append(out, "[secret:"+s.name+"]"...)
		at = max(at, s.to)
	}
	if at < to {
		out = append(out, b[at:to]...)
	}
	return out
}

// longestMask is the length of the longest value the keeper replaces, 0 for none.
func longestMask(masks []Mask) int {
	n := 0
	for _, m := range masks {
		if len(m.Value) >= minMaskLen {
			n = max(n, len(m.Value))
		}
	}
	return n
}

// maskHead is the first keepCut bytes of a line, masked. raw is what was held of
// it, and more says the line went on. The last bytes of a raw that was cut may be
// the start of a value whose rest is not there to be recognised; they are left
// out, however much the replacements before them shortened the rest.
func maskHead(raw []byte, more bool, masks []Mask) []byte {
	to := len(raw)
	if more {
		to -= max(0, longestMask(masks)-1)
	}
	out := maskWindow(raw, masks, 0, to)
	return out[:min(len(out), keepCut)]
}

// maskTail is maskHead for the end of a stream whose beginning was let go.
func maskTail(raw []byte, more bool, masks []Mask) []byte {
	from := 0
	if more {
		from = max(0, longestMask(masks)-1)
	}
	out := maskWindow(raw, masks, from, len(raw))
	return out[max(0, len(out)-keepCut):]
}

// holdsSecret reports whether b holds one of the masks' values, whole.
func holdsSecret(b []byte, masks []Mask) bool { return len(secretSpans(b, masks)) > 0 }
