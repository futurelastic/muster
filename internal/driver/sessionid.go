package driver

// The id the service makes for a session (muster #873, ADR 870): an opaque
// string, fixed for the session's life and never given to another one. A caller
// must never parse it.

import (
	"context"
	"crypto/rand"
	"time"
)

// SessionIDLength is how long a made id is.
const SessionIDLength = 10

// sessionIDAlphabet is the characters of a made id: lower-case letters and
// digits, so it is safe in a URL as it stands.
const sessionIDAlphabet = "abcdefghijklmnopqrstuvwxyz0123456789"

// sessionIDCut is the largest byte that may be taken modulo the alphabet without
// favouring its first characters.
const sessionIDCut = byte(256 - 256%len(sessionIDAlphabet))

// NewSessionID draws one id from the system's random source. The caller checks
// it against the ids and names already live before using it.
func NewSessionID() (string, error) {
	out := make([]byte, 0, SessionIDLength)
	buf := make([]byte, 2*SessionIDLength)
	for len(out) < SessionIDLength {
		if _, err := rand.Read(buf); err != nil {
			return "", err
		}
		for _, b := range buf {
			if b >= sessionIDCut || len(out) == SessionIDLength {
				continue
			}
			out = append(out, sessionIDAlphabet[int(b)%len(sessionIDAlphabet)])
		}
	}
	return string(out), nil
}

// ValidSessionID reports whether s has the form of a made id.
func ValidSessionID(s string) bool {
	if len(s) != SessionIDLength {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}

// HandleNamer is an OPTIONAL capability (muster #873): a driver some of whose
// sessions have a fixed id apart from the name its runtime holds them under,
// which a rename moves. Its Rename answers such a session with the id that did
// not move (fleet.RenameAck.ID); unlike a FixedIDHolder, it is still the one
// that renames.
type HandleNamer interface {
	// HandleName is the name the runtime holds the session with fixed id under.
	// ok is false for a session whose id is its name.
	HandleName(id string) (name string, ok bool)

	// SessionOfHandle is the other direction: the session with a fixed id the
	// runtime now holds under name, and when it started. A session nothing has
	// listed yet is listed first, so that it can be addressed by its name from
	// the start. ok is false for a name no such session holds.
	SessionOfHandle(ctx context.Context, name string) (id string, startedAt time.Time, ok bool)
}
