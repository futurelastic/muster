package humanproof

import (
	"os"
	"sync"
	"time"
)

// FileStatus is what the last read of one trust file found, for `doctor`.
type FileStatus struct {
	Path string
	// Keys is how many usable keys the file holds. Zero with a nil Err means the
	// file is readable but trusts nothing.
	Keys int
	// Err is why the file trusts nothing: missing or unreadable. A file that
	// parses to nothing has no Err and zero Keys.
	Err error
}

type trustFile struct {
	mtime time.Time
	size  int64
	keys  KeyList
	err   error
	read  bool
}

// Trust is the set of key-list files an operator trusts. Each is re-read when it
// changes (checked on every use, by its modification time and size), so rotating
// a key is a file edit, not a restart. A file that is missing or unreadable
// contributes nothing: the safe direction is that fewer proofs verify.
type Trust struct {
	mu    sync.Mutex
	paths []string
	files map[string]*trustFile
}

// NewTrust trusts the key lists at paths.
func NewTrust(paths []string) *Trust {
	return &Trust{paths: append([]string(nil), paths...), files: map[string]*trustFile{}}
}

// Paths are the configured files.
func (t *Trust) Paths() []string { return append([]string(nil), t.paths...) }

// Keys is every trusted key, merged across the files.
func (t *Trust) Keys() KeyList {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := KeyList{}
	for _, p := range t.paths {
		for fp, k := range t.refreshLocked(p).keys {
			out[fp] = k
		}
	}
	return out
}

// Status reports each file as the last read left it, reading it first if it
// changed.
func (t *Trust) Status() []FileStatus {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]FileStatus, 0, len(t.paths))
	for _, p := range t.paths {
		f := t.refreshLocked(p)
		out = append(out, FileStatus{Path: p, Keys: len(f.keys), Err: f.err})
	}
	return out
}

func (t *Trust) refreshLocked(path string) *trustFile {
	f := t.files[path]
	if f == nil {
		f = &trustFile{}
		t.files[path] = f
	}
	st, err := os.Stat(path)
	if err != nil {
		f.keys, f.err, f.read = KeyList{}, err, true
		f.mtime, f.size = time.Time{}, 0
		return f
	}
	if f.read && f.err == nil && st.ModTime().Equal(f.mtime) && st.Size() == f.size {
		return f
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		f.keys, f.err, f.read = KeyList{}, err, true
		f.mtime, f.size = time.Time{}, 0
		return f
	}
	f.keys, f.err, f.read = ParseKeyList(raw), nil, true
	f.mtime, f.size = st.ModTime(), st.Size()
	return f
}

// Replay remembers the ids of accepted proofs until they could no longer verify.
// It is bounded and fails closed: with no room left, a proof is refused rather
// than an id forgotten.
type Replay struct {
	mu   sync.Mutex
	ids  map[string]int64 // id -> remembered until (ms)
	max  int
	last int64
}

// DefaultReplayCapacity is far above what one person typing can reach in the 65
// seconds an id is remembered.
const DefaultReplayCapacity = 4096

// NewReplay returns a cache holding at most max live ids.
func NewReplay(max int) *Replay {
	if max <= 0 {
		max = DefaultReplayCapacity
	}
	return &Replay{ids: map[string]int64{}, max: max}
}

// Seen reports whether id was accepted and is still remembered.
func (r *Replay) Seen(id string, nowMs int64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	until, ok := r.ids[id]
	return ok && nowMs < until
}

// Claim remembers id until expMs + SkewMs. It reports false when id is already
// remembered (a replay, including the second of two racing copies) or, with full
// true, when there is no room to remember it.
func (r *Replay) Claim(id string, expMs, nowMs int64) (ok, full bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if until, seen := r.ids[id]; seen && nowMs < until {
		return false, false
	}
	if len(r.ids) >= r.max {
		for k, until := range r.ids {
			if nowMs >= until {
				delete(r.ids, k)
			}
		}
		if len(r.ids) >= r.max {
			return false, true
		}
	}
	r.ids[id] = expMs + SkewMs
	return true, false
}

// Verifier is a Trust and a Replay together: what a service holds.
type Verifier struct {
	Trust  *Trust
	Replay *Replay
}

// NewVerifier trusts the key lists at paths.
func NewVerifier(paths []string) *Verifier {
	return &Verifier{Trust: NewTrust(paths), Replay: NewReplay(0)}
}

// Verify checks proof for this call and, when it passes, spends its id. The
// second return is "" on success, else the refusal code.
func (v *Verifier) Verify(proof string, in Input) (Claims, string) {
	c, code := Verify(proof, v.Trust.Keys(), in, func(id string) bool { return v.Replay.Seen(id, in.NowMs) })
	if code != "" {
		return Claims{}, code
	}
	ok, full := v.Replay.Claim(c.ID, c.ExpMs, in.NowMs)
	switch {
	case full:
		return Claims{}, CodeCacheFull
	case !ok:
		return Claims{}, CodeReplayed
	}
	return c, ""
}
