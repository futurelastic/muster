// Package sessioncred mints and remembers the credential a session uses to
// act as itself (muster #637).
//
// # What a session credential is
//
// A session credential is a bearer token minted for one session, handed to the
// session's own process through a file named by MUSTER_SESSION_TOKEN_FILE, and
// limited to the few routes the service's session gate names, listing sessions and
// sending input first among them. It sits BESIDE the per-agent token and never
// replaces it (binding ruling of 2026-12-21).
//
// # Why the token is a file and not a value
//
// A token in an environment value is printed by every tool shell with `env`; a
// token in argv is in the process table of every user on the machine. The
// variable therefore carries the PATH of an owner-only file holding the token,
// written with internal/privfs. Only the path leaves this package.
//
// # Why a record keeps a hash
//
// The state document is world-readable in the sense that an operator reads it
// during an incident; it must never hold a usable token. A record therefore
// keeps the SHA-256 of the token, and Lookup hashes the presented bearer before
// comparing. The token itself lives only in the owner-only file.
//
// # A record is identified by its file
//
// Two records may hold one (runtime, id) for a while — a create is minted before
// the multiplexer accepts the name, and an earlier holder of that name may have
// died with no captured exit. A record is therefore never keyed by (runtime, id);
// it is identified by its own file name, and the ownership rules below decide
// which holder is live.
//
// # Ownership rules (the lifetime design; built exactly)
//
//  1. An OPEN record (bound, its create still running) belongs to its create.
//     Only Keep, Leave and Drop change it. End, Rename and Retain skip it.
//     Lookup accepts it, because the new process may call before Keep runs.
//  2. Keep settles the record, sets the claim time, and ends every other SETTLED
//     record at (runtime, id): the multiplexer just accepted the name, so no
//     earlier holder is alive.
//  3. End(rt, id, at) ends settled records at (rt, id) whose claim time is not
//     after at.
//  4. Rename(rt, from, to, at) moves settled records at from whose claim time is
//     not after at. at chooses WHICH records move; it is read before the driver
//     renames, so the claim time is set to the time of this bookkeeping instead —
//     later than at — or a listing that runs inside that window would move the
//     record back to the old id. Only when it moved one does it also end the
//     other settled records at to claimed no later than at.
//  5. Retain looks only at settled records claimed no later than listedAt:
//     first, over all of them: an id live with a different start time is ended;
//     an id live whose record has no start time is backfilled from the row. Then
//     each orphan (an id not live): no start time, or no live row with its start
//     time, is ended. Exactly one such orphan AND exactly one live row with that
//     start time holding no record: the record is moved to that row. Anything
//     else is left for a later listing.
//  6. PathFor returns the settled record with the newest claim time.
//
// A record loaded from disk counts as settled.
package sessioncred

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/privfs"
	"github.com/futurelastic/muster/internal/state"
)

// EnvName is the variable a session reads for the PATH of its token file. Its
// value is a path, never a token.
const EnvName = "MUSTER_SESSION_TOKEN_FILE"

// stateName is this store's document in the state directory.
const stateName = "session-credentials"

// tokenDirName is the subdirectory of the state directory that holds the token
// files.
const tokenDirName = "session-tokens"

// tokenPrefix starts every session token. Its presence lets the service skip the
// store for ordinary tokens; a prefixed token that is not found falls through to
// today's path and is refused there.
const tokenPrefix = "mstr-sess-"

// IsToken reports whether a bearer could be a session credential. It is a cheap
// test the service runs before consulting the store.
func IsToken(token string) bool { return strings.HasPrefix(token, tokenPrefix) }

// Store remembers the credentials this machine has minted.
//
// A nil *Store is a valid no-op: Mint returns a nil *Pending, every other method
// does nothing. A driver built without WithSessionCredentials therefore behaves
// exactly as before.
type Store struct {
	mu sync.Mutex
	st *state.Store
	// dir is where token files live: <state>/session-tokens.
	dir string
	// recs is every record this machine holds, in no particular order.
	recs []*record
	// unbound holds the hashes of tokens minted and not yet bound to a session
	// (muster #639): a runtime that only names its session after its process is
	// up reads the token before Bind has run. In memory only; a create that did
	// not survive a restart has no credential to keep.
	unbound map[string]struct{}
}

// record is one minted token. It is persisted as-is; the open flag is
// deliberately unexported so a record reloaded from disk is always settled.
type record struct {
	Runtime   fleet.RuntimeId  `json:"runtime,omitempty"`
	ID        string           `json:"id"`
	StartedAt *fleet.Timestamp `json:"startedAt,omitempty"`
	// Hash is the SHA-256 (hex) of the token. The token itself is only in the
	// file named below.
	Hash string `json:"hash"`
	// File is the base name, under dir, of the owner-only file holding the
	// token. It derives from neither the token nor the id, so a rename leaves
	// the path valid.
	File string `json:"file"`
	// ClaimedAt is when this record last took or confirmed its name. It decides
	// what a later End, Rename or Retain may end.
	ClaimedAt time.Time `json:"claimedAt"`
	// UpdatedAt is when this record last changed on this machine's clock.
	UpdatedAt time.Time `json:"updatedAt"`

	// Tool is what the session was given of the messaging tool (muster #640),
	// nil on a record made without saying. It lasts as long as the record, so it
	// follows a rename and survives a restart.
	Tool *ToolMark `json:"tool,omitempty"`

	// open is true until Keep or Leave settles the record. It is never stored:
	// a record loaded from disk is settled.
	open bool
}

// ToolMark is what a record keeps of the messaging tool (muster #640). It holds
// no credential.
type ToolMark struct {
	// URL is where the session was told to reach the tool, "" when it was given
	// none.
	URL string `json:"url,omitempty"`
	// Absent is why it was given none.
	Absent string `json:"absent,omitempty"`
	// Connected is set once the tool endpoint has had the handshake of a client
	// holding this record's token.
	Connected bool `json:"connected,omitempty"`
}

// pendingDoc is the serialized state: an ordered list so the file is stable to
// read.
type pendingDoc = []*record

// Identity is what a presented token resolves to.
type Identity struct {
	Runtime fleet.RuntimeId
	ID      string
	// Handle names the record itself (muster #638): a random value that stays
	// the same across a rename and a restart and ends with the session. It is
	// how one exact session is remembered, where an id is only a name a later
	// session may take.
	Handle string
	// StartedAt is when the run this record is of started (muster #938), nil
	// while no listing has said. Resolve alone fills it in, in the same look that
	// answers the id, so the two are of one record.
	StartedAt *fleet.Timestamp
	// Open is set by Resolve alone: the create that minted this credential has
	// not finished, so nothing recorded under its id is known to be this run.
	Open bool
}

// Open prepares the store under st's directory: it loads the state document and
// removes any token file no record claims (a Mint whose Bind never happened).
//
// A nil state.Store disables the feature and returns a nil *Store.
func Open(st *state.Store) (*Store, error) {
	if st == nil {
		return nil, nil
	}
	dir := filepath.Join(st.Dir(), tokenDirName)
	if err := privfs.MkdirAll(dir); err != nil {
		return nil, fmt.Errorf("sessioncred: %w", err)
	}
	s := &Store{st: st, dir: dir}

	var recs pendingDoc
	found, err := st.Load(stateName, &recs)
	if err != nil {
		return nil, err
	}
	claimed := map[string]struct{}{}
	if found {
		for _, r := range recs {
			if r == nil || r.File == "" || r.Hash == "" {
				continue
			}
			r.open = false
			s.recs = append(s.recs, r)
			claimed[r.File] = struct{}{}
		}
	}

	// Remove orphan files: a token file with no record. Either the process
	// stopped between Mint and Bind, or the record was already dropped.
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("sessioncred: %w", err)
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if _, ok := claimed[e.Name()]; ok {
			continue
		}
		_ = os.Remove(filepath.Join(dir, e.Name()))
	}
	return s, nil
}

// Purge drops every record and removes every token file for a machine that has
// turned the feature off. It is not an error to purge an empty store.
func Purge(st *state.Store) error {
	if st == nil {
		return nil
	}
	dir := filepath.Join(st.Dir(), tokenDirName)
	if err := privfs.RemoveAll(dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("sessioncred: %w", err)
	}
	return st.Save(stateName, pendingDoc{})
}

// CheckCallerEnv refuses a caller-supplied environment that names the reserved
// variable, case-insensitively, so a session cannot be told to read another
// session's token file. The message names the variable, never a value.
func CheckCallerEnv(env map[string]string) error {
	for k := range env {
		if strings.EqualFold(k, EnvName) {
			return fmt.Errorf("environment variable %s is reserved by muster", EnvName)
		}
	}
	return nil
}

// Pending is one credential being minted but not yet attached to a session.
//
// A nil *Pending is a valid no-op on every method.
type Pending struct {
	store *Store
	rt    fleet.RuntimeId
	token string
	file  string
	path  string

	rec *record
	// done is true once Keep, Leave or Drop has run; a second Drop is a no-op.
	done bool
}

// Mint writes a new token file for a runtime and returns the pending credential.
// It does not persist a record: Bind does, and a Mint whose Bind never happens
// leaves an orphan file that Open removes.
func (s *Store) Mint(rt fleet.RuntimeId) (*Pending, error) {
	if s == nil {
		return nil, nil
	}
	token, err := newToken()
	if err != nil {
		return nil, fmt.Errorf("sessioncred: minting: %w", err)
	}
	file, err := newFileName()
	if err != nil {
		return nil, fmt.Errorf("sessioncred: minting: %w", err)
	}
	path := filepath.Join(s.dir, file)
	if err := privfs.WriteFile(path, []byte(token)); err != nil {
		return nil, fmt.Errorf("sessioncred: writing token file: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unbound == nil {
		s.unbound = map[string]struct{}{}
	}
	s.unbound[hashToken(token)] = struct{}{}
	return &Pending{store: s, rt: rt, token: token, file: file, path: path}, nil
}

// Unbound reports whether token was minted here and is not yet bound to a
// session (muster #639). Such a token names no session, so it authorises
// nothing that acts on one: the caller may only let it through what is the same
// for every session, the opening handshake of the tool endpoint.
func (s *Store) Unbound(token string) bool {
	if s == nil || !IsToken(token) {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.unbound[hashToken(token)]
	return ok
}

// Path is the owner-only file the session reads. It is empty for a nil Pending.
func (p *Pending) Path() string {
	if p == nil {
		return ""
	}
	return p.path
}

// Bind persists a new record for this credential at (rt, id). It touches no
// other record: an earlier holder of the id keeps its record until Keep proves
// which one the multiplexer accepted.
//
// A write that fails leaves no record behind — an in-memory record a restart
// forgets would accept a credential that is gone the next time the service
// starts — and the error is returned so the create can fail as unreachable.
func (p *Pending) Bind(id string) error {
	if p == nil || p.store == nil || p.done {
		return nil
	}
	now := time.Now()
	r := &record{
		Runtime:   p.rt,
		ID:        id,
		Hash:      hashToken(p.token),
		File:      p.file,
		ClaimedAt: now,
		UpdatedAt: now,
		open:      true,
	}
	p.store.mu.Lock()
	defer p.store.mu.Unlock()
	p.store.recs = append(p.store.recs, r)
	p.rec = r
	if err := p.store.saveLocked(); err != nil {
		p.store.removeRecordLocked(r)
		return fmt.Errorf("sessioncred: saving a record: %w", err)
	}
	delete(p.store.unbound, r.Hash)
	return nil
}

// NoteTool writes on the bound record what the session is given of the
// messaging tool (muster #640). Call it before the session is started, so that a
// client connecting at once finds the record ready to be marked. A write that
// fails is made good by the next save of the store.
func (p *Pending) NoteTool(mark ToolMark) {
	if p == nil || p.store == nil || p.done {
		return
	}
	p.store.mu.Lock()
	defer p.store.mu.Unlock()
	if p.rec == nil {
		return
	}
	p.rec.Tool = &mark
	p.rec.UpdatedAt = time.Now()
	_ = p.store.saveLocked()
}

// ToolConnected records that the client holding token opened the tool endpoint
// (muster #640). Only the first time writes anything, and a record that never
// said it was given the tool is left alone.
func (s *Store) ToolConnected(token string) {
	if s == nil || !IsToken(token) {
		return
	}
	want := hashToken(token)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.recs {
		if subtle.ConstantTimeCompare([]byte(r.Hash), []byte(want)) != 1 {
			continue
		}
		if r.Tool != nil && r.Tool.URL != "" && !r.Tool.Connected {
			r.Tool.Connected = true
			r.UpdatedAt = time.Now()
			_ = s.saveLocked()
		}
		return
	}
}

// ToolOf is what the session at (rt, id) that started at started was given of
// the messaging tool. It reports false when no record of that very session says.
//
// A record with that start time is the session's. Failing one, a create still
// running for the name is the newest holder, and then a settled record no
// listing has yet given a start time. A record with another start time belongs
// to an earlier session of the name and is never read.
func (s *Store) ToolOf(rt fleet.RuntimeId, id string, started time.Time) (ToolMark, bool) {
	if s == nil {
		return ToolMark{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var best *record
	bestRank := 0
	for _, r := range s.recs {
		if r.Runtime != rt || r.ID != id {
			continue
		}
		rank := 0
		switch {
		case r.StartedAt != nil:
			if r.StartedAt.Equal(started) {
				rank = 3
			}
		case r.open:
			rank = 2
		default:
			rank = 1
		}
		if rank > bestRank || (rank == bestRank && rank > 0 && r.ClaimedAt.After(best.ClaimedAt)) {
			best, bestRank = r, rank
		}
	}
	if best == nil || best.Tool == nil {
		return ToolMark{}, false
	}
	return *best.Tool, true
}

// Keep records that the session started: it settles this record, sets its claim
// time, and ends every other settled record at (rt, id).
func (p *Pending) Keep() {
	if p == nil || p.store == nil || p.done {
		return
	}
	p.store.mu.Lock()
	defer p.store.mu.Unlock()
	delete(p.store.unbound, hashToken(p.token))
	now := time.Now()
	if p.rec != nil {
		p.rec.open = false
		p.rec.ClaimedAt = now
		p.rec.UpdatedAt = now
		p.store.endLocked(p.rt, p.rec.ID, now, p.rec)
	}
	p.store.saveLocked()
	p.done = true
}

// Leave records that the create's outcome is unknown: the record is settled with
// its claim time, so a later listing decides, but no other record is ended.
func (p *Pending) Leave() {
	if p == nil || p.store == nil || p.done {
		return
	}
	p.store.mu.Lock()
	defer p.store.mu.Unlock()
	delete(p.store.unbound, hashToken(p.token))
	now := time.Now()
	if p.rec != nil {
		p.rec.open = false
		p.rec.ClaimedAt = now
		p.rec.UpdatedAt = now
	}
	p.store.saveLocked()
	p.done = true
}

// Drop records that the session did not start: this record and its file are
// removed. It is a no-op after Keep or Leave.
func (p *Pending) Drop() {
	if p == nil || p.store == nil || p.done {
		return
	}
	p.store.mu.Lock()
	defer p.store.mu.Unlock()
	delete(p.store.unbound, hashToken(p.token))
	if p.rec != nil {
		p.store.removeRecordLocked(p.rec)
	}
	p.store.saveLocked()
	if p.path != "" {
		_ = os.Remove(p.path)
	}
	p.done = true
}

// Lookup resolves a presented bearer to the session it was minted for. It
// accepts open records too: a process may call before Keep has run. A token that
// is not a session credential, or names no record, is not found.
func (s *Store) Lookup(token string) (Identity, bool) {
	if s == nil || !IsToken(token) {
		return Identity{}, false
	}
	want := hashToken(token)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.recs {
		if subtle.ConstantTimeCompare([]byte(r.Hash), []byte(want)) == 1 {
			return Identity{Runtime: r.Runtime, ID: r.ID, Handle: r.File}, true
		}
	}
	return Identity{}, false
}

// HandleOf returns the handle of the session now at (rt, id): the newest settled
// record, else the newest open one (a create still running). It reports false
// when the session holds no credential.
func (s *Store) HandleOf(rt fleet.RuntimeId, id string) (string, bool) {
	if s == nil {
		return "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var best *record
	for _, r := range s.recs {
		if r.Runtime != rt || r.ID != id {
			continue
		}
		switch {
		case best == nil, best.open && !r.open:
			best = r
		case best.open == r.open && r.ClaimedAt.After(best.ClaimedAt):
			best = r
		}
	}
	if best == nil {
		return "", false
	}
	return best.File, true
}

// HandleAt returns the handle of the session at (rt, id) as it stood at at:
// the newest settled record claimed no later than at, else the newest open one.
// It exists for a caller closing or removing bookkeeping read BEFORE a driver
// acted (muster #750): a create may already have claimed the same name, and
// that session's handle must not be mistaken for the one being ended.
func (s *Store) HandleAt(rt fleet.RuntimeId, id string, at time.Time) (string, bool) {
	if s == nil {
		return "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var best *record
	for _, r := range s.recs {
		if r.Runtime != rt || r.ID != id || r.ClaimedAt.After(at) {
			continue
		}
		switch {
		case best == nil, best.open && !r.open:
			best = r
		case best.open == r.open && r.ClaimedAt.After(best.ClaimedAt):
			best = r
		}
	}
	if best == nil {
		return "", false
	}
	return best.File, true
}

// Resolve returns the session a handle names, with the id it has now. It reports
// false once the record has ended: that session is closed.
func (s *Store) Resolve(handle string) (Identity, bool) {
	if s == nil || handle == "" {
		return Identity{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.recs {
		if r.File == handle {
			out := Identity{Runtime: r.Runtime, ID: r.ID, Handle: r.File, Open: r.open}
			if r.StartedAt != nil {
				started := *r.StartedAt
				out.StartedAt = &started
			}
			return out, true
		}
	}
	return Identity{}, false
}

// Shows reports whether rows hold the very session a handle names: a row under
// the record's id with the record's start time. Such a row is proof that the
// session is open whatever else the listing is missing. A record with no start
// time is shown by no row.
func (s *Store) Shows(handle string, rows []fleet.Session) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.recs {
		if r.File != handle || r.StartedAt == nil {
			continue
		}
		for _, row := range rows {
			if row.ID == r.ID && row.StartedAt != nil && row.StartedAt.Equal(*r.StartedAt) {
				return true
			}
		}
	}
	return false
}

// HasStartTime reports whether a handle's record holds its session's start time,
// which is what lets a later listing follow it through a rename made outside this
// service and end it when another session takes its id. A complete listing fills
// it in (Retain).
func (s *Store) HasStartTime(handle string) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.recs {
		if r.File == handle {
			return r.StartedAt != nil
		}
	}
	return false
}

// PathFor returns the path of the settled record with the newest claim time at
// (rt, id), or "" when there is none. It is how a relaunched session is told its
// own credential again.
func (s *Store) PathFor(rt fleet.RuntimeId, id string) string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var best *record
	for _, r := range s.recs {
		if r.open || r.Runtime != rt || r.ID != id {
			continue
		}
		if best == nil || r.ClaimedAt.After(best.ClaimedAt) {
			best = r
		}
	}
	if best == nil {
		return ""
	}
	return filepath.Join(s.dir, best.File)
}

// End ends the settled records at (rt, id) whose claim time is not after at. A
// record that claimed the name after at belongs to a later session and is
// spared.
func (s *Store) End(rt fleet.RuntimeId, id string, at time.Time) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.endLocked(rt, id, at, nil)
	s.saveLocked()
}

// Rename moves settled records at from to to, choosing them by their claim time
// against at. Only when it moved one does it end the other settled records at to
// claimed no later than at.
//
// The claim time is set to the time of this bookkeeping, not to at: at is read
// before the driver renames, and a listing that runs between the rename and this
// bookkeeping compares claim times against its own start, so a record stamped at
// the earlier at would look older than the listing and be moved back to from.
func (s *Store) Rename(rt fleet.RuntimeId, from, to string, at time.Time) {
	if s == nil || from == to {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	moved := map[*record]struct{}{}
	for _, r := range s.recs {
		if r.open || r.Runtime != rt || r.ID != from {
			continue
		}
		if r.ClaimedAt.After(at) {
			continue
		}
		r.ID = to
		moved[r] = struct{}{}
	}
	if len(moved) > 0 {
		now := time.Now()
		for r := range moved {
			r.ClaimedAt = now
			r.UpdatedAt = now
		}
		// Collect before removing: removeRecordLocked shifts the slice, so
		// removing while ranging would skip the record after a match.
		var doomed []*record
		for _, r := range s.recs {
			if _, ok := moved[r]; ok {
				continue
			}
			if r.open || r.Runtime != rt || r.ID != to {
				continue
			}
			if r.ClaimedAt.After(at) {
				continue
			}
			doomed = append(doomed, r)
		}
		for _, r := range doomed {
			s.removeRecordLocked(r)
		}
	}
	s.saveLocked()
}

// Retain reconciles one runtime against a COMPLETE listing of its live sessions.
// Callers must only pass an unfiltered listing the driver answered with an ok
// source, and must not call it while the service is reconciling. See the
// package comment for exactly what it ends and moves.
func (s *Store) Retain(rt fleet.RuntimeId, live []fleet.Session, listedAt time.Time) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	byID := make(map[string]fleet.Session, len(live))
	for _, ls := range live {
		byID[ls.ID] = ls
	}

	var candidates []*record
	for _, r := range s.recs {
		if r.open || r.Runtime != rt {
			continue
		}
		// A record written or claimed while this listing ran is not missing; it
		// is newer than the snapshot.
		if r.UpdatedAt.After(listedAt) || r.ClaimedAt.After(listedAt) {
			continue
		}
		candidates = append(candidates, r)
	}

	changed := false

	// Pass one: records whose id is live.
	for _, r := range candidates {
		ls, ok := byID[r.ID]
		if !ok {
			continue
		}
		if r.StartedAt != nil && ls.StartedAt != nil && !r.StartedAt.Equal(*ls.StartedAt) {
			// A recycled id: the name now holds a different run, so nothing
			// about the old run describes this one.
			s.removeRecordLocked(r)
			changed = true
			continue
		}
		if r.StartedAt == nil && ls.StartedAt != nil {
			r.StartedAt = ls.StartedAt
			changed = true
		}
	}

	// Pass two: orphans (an id not live), bucketed by start time. Only a
	// start time with exactly one orphan and exactly one live row holding no
	// record is moved.
	type bucket struct {
		start   time.Time
		orphans []*record
	}
	var buckets []*bucket
	bucketFor := func(t time.Time) *bucket {
		for _, b := range buckets {
			if b.start.Equal(t) {
				return b
			}
		}
		b := &bucket{start: t}
		buckets = append(buckets, b)
		return b
	}
	for _, r := range candidates {
		if _, live := byID[r.ID]; live {
			continue
		}
		if r.StartedAt == nil {
			s.removeRecordLocked(r)
			changed = true
			continue
		}
		b := bucketFor(*r.StartedAt)
		b.orphans = append(b.orphans, r)
	}

	for _, b := range buckets {
		var withStart []fleet.Session
		for _, ls := range live {
			if ls.StartedAt != nil && ls.StartedAt.Equal(b.start) {
				withStart = append(withStart, ls)
			}
		}
		if len(withStart) == 0 {
			// No live row carries this start time: the run the record
			// describes is not on this runtime any more.
			for _, r := range b.orphans {
				s.removeRecordLocked(r)
				changed = true
			}
			continue
		}
		var free []fleet.Session
		for _, ls := range withStart {
			if !s.holdsRecordLocked(rt, ls.ID) {
				free = append(free, ls)
			}
		}
		if len(b.orphans) != 1 || len(free) != 1 {
			continue
		}
		r := b.orphans[0]
		dest := free[0]
		r.ID = dest.ID
		r.ClaimedAt = time.Now()
		r.UpdatedAt = r.ClaimedAt
		changed = true
	}

	if changed {
		s.saveLocked()
	}
}

// endLocked ends every settled record at (rt, id) except `except` whose claim
// time is not after at. Callers hold s.mu.
//
// The matches are collected before any is removed: removeRecordLocked shifts
// the slice, so removing while ranging would step over the record after a match
// and leave it holding a token for a session that is gone.
func (s *Store) endLocked(rt fleet.RuntimeId, id string, at time.Time, except *record) {
	var doomed []*record
	for _, r := range s.recs {
		if r == except || r.open || r.Runtime != rt || r.ID != id {
			continue
		}
		if r.ClaimedAt.After(at) {
			continue
		}
		doomed = append(doomed, r)
	}
	for _, r := range doomed {
		s.removeRecordLocked(r)
	}
}

// holdsRecordLocked reports whether any record at (rt, id) exists, open or
// settled. Callers hold s.mu.
func (s *Store) holdsRecordLocked(rt fleet.RuntimeId, id string) bool {
	for _, r := range s.recs {
		if r.Runtime == rt && r.ID == id {
			return true
		}
	}
	return false
}

// removeRecordLocked drops a record and removes its file. Callers hold s.mu.
func (s *Store) removeRecordLocked(r *record) {
	for i, x := range s.recs {
		if x == r {
			s.recs = append(s.recs[:i], s.recs[i+1:]...)
			break
		}
	}
	if r.File != "" {
		_ = os.Remove(filepath.Join(s.dir, r.File))
	}
}

// saveLocked writes the whole document and reports a failure. Callers that
// cannot surface an error ignore it — the records are in force for this process
// either way, and the next successful write carries them. Bind is the exception:
// it must fail the create, because a credential a restart forgets would be
// accepted now and be gone the next time the service starts. Callers hold s.mu.
func (s *Store) saveLocked() error {
	if s.st == nil {
		return nil
	}
	return s.st.Save(stateName, pendingDoc(s.recs))
}

func newToken() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return tokenPrefix + base64.RawURLEncoding.EncodeToString(b[:]), nil
}

func newFileName() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}
