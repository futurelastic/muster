// Package accountfolder prepares one configuration folder per account for the
// agent runtime, and keeps the answers a person gives once in step between them
// (muster #790).
//
// # The shape, as measured
//
// The runtime keeps its sign-in, its state file and its per-process session
// records inside one configuration folder, and pointing it at a second folder
// is a second account (muster #719). Everything that is not the sign-in or the
// state file is the same person's and is shared with the default folder as
// links:
//
//	<root>/<name>/projects        -> the record root the service reads
//	<root>/<name>/sessions        -> the per-process record root the service reads
//	<root>/<name>/settings.json   -> the default folder's, and so on
//	<root>/<name>/.claude.json    a copy, without the first account's identity
//	<root>/<name>/.credentials.json  the account's own; never linked, never copied
//
// The per-process records are shared because the service, and any delivery
// module it runs, read them from the default folder: a session whose record is
// elsewhere is never found and nothing is delivered to it.
//
// # The state file
//
// The runtime remembers one-time answers (a trusted folder, an approved
// external import, a question it asked once) in its state file, which is per
// folder. Sync copies the answers between the default state file and every
// account's. It only ever adds: an answer is never removed, a "no" the person
// gave is never turned into "yes", and where two folders answered the same
// question differently neither answer is carried. Running sessions rewrite these
// files whole, so Sync reads and writes them under the runtime's own lock of
// each (muster #981), and still abandons a write when the file has changed since
// it was read.
//
// # Who may write a folder
//
// What an account folder holds decides what the next session on it, and through
// the answers every account, is allowed to do. So a confined session is never
// granted a folder to write, and a state file is read only when it is a plain
// file.
package accountfolder

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/futurelastic/muster/internal/sandbox"
	"github.com/futurelastic/muster/internal/trustseed"
)

// stateFileName is the runtime's state file inside a configuration folder, and
// credentialsName the file it keeps a sign-in in where it keeps one in a file.
const (
	stateFileName   = ".claude.json"
	credentialsName = ".credentials.json"
)

// Entries of a configuration folder that are shared with the default folder.
// sharedRequired hold history and the per-process records: a folder that holds
// its own, non-empty copy would split them silently, so it is refused. The
// others are the person's own configuration; a real entry in their place is
// left as it is.
var (
	sharedRequired = []string{"projects", "sessions"}
	sharedConfig   = []string{
		"settings.json", "settings.local.json", "CLAUDE.md",
		"agents", "commands", "skills", "rules", "plugins", "hooks",
	}
	sharedDirs = []string{"agents", "commands", "skills", "rules", "plugins", "hooks"}
)

// private are names of a configuration folder that an instruction file's import
// can never make shared: the sign-in, the state file and what belongs to one
// account or one run.
var private = map[string]bool{
	"cache": true, "backups": true, "state": true, "statsig": true, "telemetry": true,
	"history.jsonl": true, "file-history": true, "session-env": true, "shell-snapshots": true,
	"todos": true, "daemon": true, "downloads": true, "paste-cache": true, "plans": true,
	"ide": true, "logs": true,
}

// Options says where the folders are and what they share.
type Options struct {
	// Root is the directory holding one folder per account.
	Root string
	// ConfigDir is the default configuration folder the entries link to.
	ConfigDir string
	// StateFile is the default folder's state file.
	StateFile string
	// ProjectsDir is the transcript directory the service reads.
	ProjectsDir string
	// SessionsDir is the per-process record directory the service reads; empty
	// means it reads none, and no link is made.
	SessionsDir string
}

// Folders prepares account folders and keeps their answers in step. A nil one is
// valid and does nothing, so a driver that was not configured never branches.
type Folders struct {
	o Options

	// mu serialises this value's own preparations and syncs.
	mu sync.Mutex
	// synced is the state files' size and time as the last completed Sync left
	// them, so an unchanged set costs one stat each.
	synced string

	counters   sync.Mutex
	counterMap map[string]int64

	// afterRead is a test hook: called once a Sync has read every file, so a test
	// can change one in the window the lost-race check exists for.
	afterRead func()
}

// Counter names.
const (
	CounterPrepared = "account_folder.prepared"
	CounterUnshared = "account_folder.unshared"
	CounterSynced   = "account_folder.answers_synced"
	CounterLostRace = "account_folder.lost_race"
)

// New returns nil when there is nowhere to keep folders or nothing to share.
func New(o Options) *Folders {
	if o.Root == "" || o.ConfigDir == "" || o.ProjectsDir == "" {
		return nil
	}
	o.Root = filepath.Clean(o.Root)
	o.ConfigDir = filepath.Clean(o.ConfigDir)
	return &Folders{o: o, counterMap: map[string]int64{}}
}

// Root is the directory holding the account folders, or "".
func (f *Folders) Root() string {
	if f == nil {
		return ""
	}
	return f.o.Root
}

// Counters returns a snapshot of the counts.
func (f *Folders) Counters() map[string]int64 {
	if f == nil {
		return nil
	}
	f.counters.Lock()
	defer f.counters.Unlock()
	out := make(map[string]int64, len(f.counterMap))
	for k, v := range f.counterMap {
		out[k] = v
	}
	return out
}

func (f *Folders) add(name string, n int) {
	if n <= 0 {
		return
	}
	f.counters.Lock()
	defer f.counters.Unlock()
	f.counterMap[name] += int64(n)
}

// Folder says whether dir names an account folder. ok is false, with no error,
// for a directory outside the root: that one is the caller's own and is left
// alone. A directory inside the root that is not one folder with a usable name
// is an error, since preparing it, or not preparing it, would both be guesses.
func (f *Folders) Folder(dir string) (path string, ok bool, err error) {
	if f == nil || dir == "" || !filepath.IsAbs(dir) {
		return "", false, nil
	}
	dir = filepath.Clean(dir)
	parent := filepath.Dir(dir)
	root := resolve(f.o.Root)
	switch {
	case parent == f.o.Root || same(resolve(parent), root):
	case dir == f.o.Root || covers(f.o.Root, dir) || covers(root, resolve(dir)):
		return "", false, fmt.Errorf("%q is inside the account folders but is not one of them; an account folder is a direct child of %q", dir, f.o.Root)
	default:
		return "", false, nil
	}
	name := filepath.Base(dir)
	if !validName(name) {
		return "", false, fmt.Errorf("%q is not a usable account folder name (letters, digits, dot, dash and underscore, starting with a letter or digit, at most 64)", name)
	}
	return filepath.Join(f.o.Root, f.spelled(name)), true, nil
}

// spelled is the name the folder is listed under when name reaches an existing
// one by another letter case, so one account has one path.
func (f *Folders) spelled(name string) string {
	info, err := os.Lstat(filepath.Join(f.o.Root, name))
	if err != nil {
		return name
	}
	entries, err := os.ReadDir(f.o.Root)
	if err != nil {
		return name
	}
	for _, e := range entries {
		if e.Name() == name {
			return name
		}
	}
	for _, e := range entries {
		if other, err := e.Info(); err == nil && os.SameFile(info, other) {
			return e.Name()
		}
	}
	return name
}

func validName(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for i, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case i > 0 && (r == '.' || r == '-' || r == '_'):
		default:
			return false
		}
	}
	return true
}

// Forbidden says why a session on own (an account folder, or "" for any other
// configuration folder) may not be granted path to read: a grant that takes in
// the account folders, or one inside another account's, would give it a sign-in
// that is not its own. Directories are compared as directories, not as
// spellings, so neither a link nor another letter case gets past.
func (f *Folders) Forbidden(path, own string) string {
	if f == nil {
		return ""
	}
	p, root := resolve(path), resolve(f.o.Root)
	if covers(p, root) {
		return "it takes in the account folders"
	}
	if !covers(root, p) {
		return ""
	}
	if own != "" && covers(resolve(own), p) {
		return ""
	}
	return "it is inside another account's folder"
}

// ForbiddenWrite says why no session may be granted path to write: it takes in
// the account folders, or lies in one of them, the session's own included.
func (f *Folders) ForbiddenWrite(path string) string {
	if f == nil {
		return ""
	}
	p, root := resolve(path), resolve(f.o.Root)
	if covers(p, root) {
		return "it takes in the account folders"
	}
	if covers(root, p) {
		return "it is inside an account folder, which a sandboxed session may not write"
	}
	return ""
}

// maxNarrowed bounds what one narrowed grant is split into, so a crowded
// directory on the way cannot make a policy too large to load.
const maxNarrowed = 1000

// Narrow stands in for a grant of path that the driver itself wants to make,
// leaving out the whole state directory, which holds the account folders and the
// service's own files. A path that does not take it in stands as it is, unless it
// reaches an account, which cannot be narrowed away. Otherwise the answer is the
// directories beside the way down to it, level by level; what a session needs
// inside it is granted by name.
//
// Only directories are listed. A file can be renamed away between the listing
// and the launch, and a sandbox that opens what it grants then refuses to start.
// A directory that cannot be listed, or a name that cannot be written into a
// policy, is left out: less is granted, and the session still starts.
//
// links are the links met on the way. None is followed into a grant, since what
// a link leads to was never part of path; the ones that reach no account are
// returned for a sandbox that has to be told a link to let a program follow it.
func (f *Folders) Narrow(path, own string) (grants, links []string, err error) {
	if f == nil {
		return []string{path}, nil, nil
	}
	p := resolve(path)
	hidden := []string{resolve(filepath.Dir(f.o.Root)), resolve(f.o.Root)}
	takesIn := func(dir string) bool { return covers(dir, hidden[0]) || covers(dir, hidden[1]) }
	isHidden := func(dir string) bool { return same(dir, hidden[0]) || same(dir, hidden[1]) }
	if !takesIn(p) {
		if f.Forbidden(path, own) != "" {
			return nil, nil, fmt.Errorf("%q lies in the account folders", path)
		}
		return []string{path}, nil, nil
	}
	var walk func(dir string)
	walk = func(dir string) {
		if isHidden(dir) {
			return
		}
		// What a partly read directory did return is still granted.
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if !writable(e.Name()) {
				continue
			}
			child := filepath.Join(dir, e.Name())
			switch {
			case e.Type()&fs.ModeSymlink != 0:
				if len(links) < maxNarrowed && f.Forbidden(child, own) == "" {
					links = append(links, child)
				}
			case !e.IsDir():
			case takesIn(child):
				walk(child)
			case len(grants) < maxNarrowed:
				grants = append(grants, child)
			}
		}
	}
	walk(p)
	return grants, links, nil
}

// writable reports whether a name can be written into a sandbox policy as it is.
func writable(name string) bool {
	return utf8.ValidString(name) && strings.IndexFunc(name, unicode.IsControl) < 0
}

// MayRead reports whether the driver may grant a session on own the entry name
// of that folder: it leads to somewhere in the folder itself, or, for an entry
// that is shared, to what the default folder holds under the same name. A link
// that leads anywhere else is not followed into a grant.
func (f *Folders) MayRead(own, name string) bool {
	if f == nil || own == "" {
		return true
	}
	target := resolve(filepath.Join(own, name))
	if covers(resolve(own), target) {
		return true
	}
	shared := isShared(name)
	if !shared {
		for _, imported := range f.imports() {
			shared = shared || imported == name
		}
	}
	if !shared {
		return false
	}
	want := filepath.Join(f.o.ConfigDir, name)
	// The record directories are linked to where the service reads them, which
	// need not be inside the default folder.
	switch {
	case name == "projects" && f.o.ProjectsDir != "":
		want = f.o.ProjectsDir
	case name == "sessions" && f.o.SessionsDir != "":
		want = f.o.SessionsDir
	}
	return same(target, resolve(want))
}

// Links are the paths of the links in the folder at path that a sandbox may let
// the program follow.
func (f *Folders) Links(path string) []string {
	if f == nil {
		return nil
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if e.Type()&fs.ModeSymlink != 0 && f.MayRead(path, e.Name()) {
			out = append(out, filepath.Join(path, e.Name()))
		}
	}
	return out
}

// Report is what one Prepare found.
type Report struct {
	// Unshared are configuration entries the folder holds its own real copy of.
	Unshared []string
	// StateCopied is true when this call made the folder's state file.
	StateCopied bool
}

// Prepare makes the folder at path ready for a session: the folder, its links
// and its state file. It is safe to repeat, and it never writes a sign-in, never
// removes a file that holds anything and never overwrites a state file.
func (f *Folders) Prepare(path string) (Report, error) {
	var rep Report
	if f == nil {
		return rep, errors.New("account folders are not configured")
	}
	f.mu.Lock()
	defer f.mu.Unlock()

	if err := os.MkdirAll(f.o.Root, 0o700); err != nil {
		return rep, fmt.Errorf("making the account folders: %w", err)
	}
	switch info, err := os.Lstat(path); {
	case errors.Is(err, fs.ErrNotExist):
		if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return rep, fmt.Errorf("making the account folder: %w", err)
		}
	case err != nil:
		return rep, fmt.Errorf("account folder: %w", err)
	case !info.IsDir():
		return rep, fmt.Errorf("%q is a link or a file, not an account folder", path)
	}
	// A linked sign-in would let a sign-in for this account overwrite the one it
	// points at; a linked state file would let answers given here be written
	// into another file; anything else that is not a file can block a read.
	for _, own := range []struct{ name, what string }{
		{credentialsName, "sign-in"},
		{stateFileName, "state file"},
	} {
		info, err := os.Lstat(filepath.Join(path, own.name))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return rep, fmt.Errorf("account folder: %w", err)
		}
		if !info.Mode().IsRegular() {
			return rep, fmt.Errorf("the %s in %q is a link or not a plain file; an account folder holds its own, so remove it", own.what, path)
		}
	}

	for _, name := range sharedRequired {
		target := f.o.ProjectsDir
		if name == "sessions" {
			target = f.o.SessionsDir
		}
		if target == "" {
			continue
		}
		if err := os.MkdirAll(target, 0o700); err != nil {
			return rep, fmt.Errorf("making the shared %s directory: %w", name, err)
		}
		shared, err := link(filepath.Join(path, name), target)
		if err != nil {
			return rep, fmt.Errorf("linking %s: %w", name, err)
		}
		if !shared {
			return rep, fmt.Errorf("%q holds its own %s (a directory with content, or a link elsewhere), so sessions on it would not be found; move its contents into the default folder's and remove it", path, name)
		}
	}
	// The shared directories are made in the default folder when it has none, so
	// what is added under either account afterwards lands in one place.
	for _, name := range sharedDirs {
		if err := os.MkdirAll(filepath.Join(f.o.ConfigDir, name), 0o700); err != nil {
			return rep, fmt.Errorf("making the shared %s directory: %w", name, err)
		}
	}
	for _, name := range append(append([]string(nil), sharedConfig...), f.imports()...) {
		target := filepath.Join(f.o.ConfigDir, name)
		if _, err := os.Lstat(target); err != nil {
			continue // a file there is nothing to share yet; a later Prepare links it
		}
		shared, err := link(filepath.Join(path, name), target)
		if err != nil {
			return rep, fmt.Errorf("linking %s: %w", name, err)
		}
		if !shared {
			rep.Unshared = append(rep.Unshared, name)
		}
	}

	copied, err := f.copyState(filepath.Join(path, stateFileName))
	if err != nil {
		return rep, fmt.Errorf("preparing the state file: %w", err)
	}
	rep.StateCopied = copied
	f.add(CounterPrepared, 1)
	f.add(CounterUnshared, len(rep.Unshared))
	return rep, nil
}

// link makes at a link to target. shared is false when an entry of the person's
// own is already there, which is left as it is: a directory that holds
// something, a file, or a link that leads elsewhere. An empty directory is
// replaced.
func link(at, target string) (shared bool, err error) {
	info, err := os.Lstat(at)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return false, err
	case info.Mode()&fs.ModeSymlink != 0:
		return leadsTo(at, target), nil
	case info.IsDir():
		// Remove fails on a directory that holds anything.
		if err := os.Remove(at); err != nil {
			return false, nil
		}
	default:
		return false, nil
	}
	if err := os.Symlink(target, at); err != nil {
		if errors.Is(err, fs.ErrExist) && leadsTo(at, target) {
			return true, nil
		}
		return false, err
	}
	return true, nil
}

// leadsTo reports whether the link at reaches target, in any spelling.
func leadsTo(at, target string) bool {
	if have, err := os.Readlink(at); err == nil && have == target {
		return true
	}
	a, aerr := os.Stat(at)
	b, berr := os.Stat(target)
	return aerr == nil && berr == nil && os.SameFile(a, b)
}

// imports are the top-level entries of the default folder that its instruction
// file imports by a relative path, directly or through another imported file.
func (f *Folders) imports() []string {
	found := map[string]bool{}
	seen := map[string]bool{}
	var walk func(file string, depth int)
	walk = func(file string, depth int) {
		if depth > 5 || seen[file] {
			return
		}
		seen[file] = true
		info, err := os.Stat(file)
		if err != nil || !info.Mode().IsRegular() || info.Size() > 1<<20 {
			return
		}
		b, err := os.ReadFile(file)
		if err != nil {
			return
		}
		for _, ref := range importRefs(string(b)) {
			if filepath.IsAbs(ref) || strings.HasPrefix(ref, "~") {
				continue // names the same file from any folder
			}
			target := filepath.Join(filepath.Dir(file), ref)
			rel, err := filepath.Rel(f.o.ConfigDir, target)
			if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				continue
			}
			top, _, _ := strings.Cut(rel, string(filepath.Separator))
			if strings.HasPrefix(top, ".") || private[top] || isShared(top) {
				continue
			}
			if _, err := os.Stat(target); err != nil {
				continue
			}
			found[top] = true
			walk(target, depth+1)
		}
	}
	walk(filepath.Join(f.o.ConfigDir, "CLAUDE.md"), 0)
	out := make([]string, 0, len(found))
	for name := range found {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func isShared(name string) bool {
	for _, list := range [][]string{sharedRequired, sharedConfig} {
		for _, s := range list {
			if s == name {
				return true
			}
		}
	}
	return false
}

// importRefs are the "@path" references of an instruction file, outside code.
func importRefs(text string) []string {
	var out []string
	fenced := false
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			fenced = !fenced
			continue
		}
		if fenced {
			continue
		}
		// Every other piece between backticks is a code span.
		for i, part := range strings.Split(line, "`") {
			if i%2 == 1 {
				continue
			}
			for _, word := range strings.Fields(part) {
				if ref, ok := strings.CutPrefix(word, "@"); ok {
					if ref = strings.TrimRight(ref, ".,;:)]"); ref != "" {
						out = append(out, ref)
					}
				}
			}
		}
	}
	return out
}

// accountScoped says whether a top-level key of the state file belongs to the
// account that signed in: its identity, or something cached about it.
func accountScoped(key string) bool {
	switch key {
	case "oauthAccount", "userID", "knownAccounts", "approvedAccountMoves", "primaryApiKey",
		"claudeCodeFirstTokenDate", "claudeAiMcpEverConnected", "hasAvailableSubscription",
		"hasOpusPlanDefault", "recommendedSubscription", "subscriptionNoticeCount", "hasVisitedPasses":
		return true
	}
	return strings.HasPrefix(key, "cached") || strings.HasPrefix(key, "passes") || strings.Contains(key, "Cache")
}

// identifiers are the values that name the account a state file is signed in
// as, for the check that none of them is copied.
func identifiers(top map[string]json.RawMessage) [][]byte {
	var out [][]byte
	add := func(raw json.RawMessage) {
		var s string
		if json.Unmarshal(raw, &s) == nil && len(s) >= 8 {
			out = append(out, []byte(s))
		}
	}
	add(top["userID"])
	var account map[string]json.RawMessage
	if json.Unmarshal(top["oauthAccount"], &account) == nil {
		add(account["accountUuid"])
		add(account["organizationUuid"])
		add(account["emailAddress"])
	}
	return out
}

func carries(raw []byte, ids [][]byte) bool {
	for _, id := range ids {
		if bytes.Contains(raw, id) {
			return true
		}
	}
	return false
}

// copyState writes the folder's state file from the default one, without the
// default account's identity, when the folder has none. It never replaces one.
func (f *Folders) copyState(dst string) (bool, error) {
	if _, err := os.Lstat(dst); err == nil {
		return false, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	raw, _, err := readPlain(f.o.StateFile, followLinks)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	top, err := object(raw)
	if err != nil {
		return false, fmt.Errorf("the default state file is not the expected object shape: %w", err)
	}
	ids := identifiers(top)
	for key, val := range top {
		switch {
		case accountScoped(key):
			delete(top, key)
		case key == "projects" || key == "mcpServers":
			// The person's own configuration; projects are filtered below.
		case carries(val, ids) || carries([]byte(key), ids):
			delete(top, key)
		}
	}
	if raw, ok := top["projects"]; ok {
		projects, err := object(raw)
		if err != nil {
			return false, fmt.Errorf("the default state file's projects are not the expected object shape: %w", err)
		}
		for dir, entry := range projects {
			fields, err := object(entry)
			if err != nil {
				continue
			}
			for key, val := range fields {
				if key != "mcpServers" && carries(val, ids) {
					delete(fields, key)
				}
			}
			if projects[dir], err = json.Marshal(fields); err != nil {
				return false, err
			}
		}
		if top["projects"], err = json.Marshal(projects); err != nil {
			return false, err
		}
	}
	out, err := json.Marshal(top)
	if err != nil {
		return false, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".state-*.tmp")
	if err != nil {
		return false, err
	}
	defer os.Remove(tmp.Name())
	_, werr := tmp.Write(out)
	if err := errors.Join(werr, tmp.Sync(), tmp.Close()); err != nil {
		return false, err
	}
	// A link, not a rename: it fails when the file appeared meanwhile.
	if err := os.Link(tmp.Name(), dst); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// object decodes a JSON object; a null or anything else is refused or empty.
func object(raw []byte) (map[string]json.RawMessage, error) {
	m := map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	if m == nil {
		m = map[string]json.RawMessage{}
	}
	return m, nil
}

// List are the account folders that exist.
func (f *Folders) List() []string {
	out, _ := f.Existing()
	return out
}

// Existing is List for a caller that has to tell no folders from a root it could
// not read.
func (f *Folders) Existing() ([]string, error) {
	if f == nil {
		return nil, nil
	}
	entries, err := os.ReadDir(f.o.Root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() && validName(e.Name()) {
			out = append(out, filepath.Join(f.o.Root, e.Name()))
		}
	}
	return out, nil
}

// Shares reports whether the account folder at path already shares what a
// session must share, so that a runtime started on it leaves nothing of its own
// there for Prepare to refuse later. Where Prepare makes those links, this only
// reads (muster #985).
func (f *Folders) Shares(path string) bool {
	if f == nil {
		return false
	}
	for _, name := range sharedRequired {
		target := f.o.ProjectsDir
		if name == "sessions" {
			target = f.o.SessionsDir
		}
		if target == "" {
			continue
		}
		info, err := os.Lstat(filepath.Join(path, name))
		if err != nil || info.Mode()&fs.ModeSymlink == 0 || !leadsTo(filepath.Join(path, name), target) {
			return false
		}
	}
	return true
}

// ConfigDir is the default configuration folder, or "".
func (f *Folders) ConfigDir() string {
	if f == nil {
		return ""
	}
	return f.o.ConfigDir
}

// ReadStateFile reads a state file as Sync does: only a plain file, never
// waiting on a pipe. follow says whether a link at path may be followed, which
// is so for the default account's file and never for an account folder's.
func ReadStateFile(path string, follow bool) ([]byte, error) {
	raw, _, err := readPlain(path, follow)
	return raw, err
}

// StateFileIn is where the account folder at dir keeps its state file.
func StateFileIn(dir string) string { return filepath.Join(dir, stateFileName) }

// SignInFileIn is where a configuration folder keeps its sign-in, where the
// runtime keeps it in a file at all.
func SignInFileIn(dir string) string { return filepath.Join(dir, credentialsName) }

// SyncResult is what one Sync did.
type SyncResult struct {
	// Files is how many state files were written.
	Files int
	// LostRace is how many writes were abandoned because the file changed or
	// its lock stayed held.
	LostRace int
	// Unreadable is how many state files could not be read as one.
	Unreadable int
}

type stateDoc struct {
	path     string
	info     os.FileInfo
	top      map[string]json.RawMessage
	projects map[string]json.RawMessage
}

// Sync copies the one-time answers between the default state file and every
// account's. With no account folder it reads nothing.
func (f *Folders) Sync() (SyncResult, error) {
	var res SyncResult
	if f == nil {
		return res, nil
	}
	folders := f.List()
	if len(folders) == 0 {
		return res, nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	// The trust seeder writes the default file too; neither may read it while
	// the other is between its read and its write.
	defer trustseed.LockStateFile(f.o.StateFile)()

	paths := []string{f.o.StateFile}
	for _, dir := range folders {
		paths = append(paths, filepath.Join(dir, stateFileName))
	}
	signature := stamp(paths)
	if signature == f.synced {
		return res, nil
	}

	// The runtime's own lock of each file, held from the read to the write, so
	// that a session saving it cannot write back what it read before this pass
	// (muster #981). A file whose lock cannot be had is read and not written.
	unlocked := map[string]error{}
	deadline := time.Now().Add(trustseed.RuntimeLockWait)
	for _, p := range paths {
		if _, err := os.Stat(p); err != nil {
			continue
		}
		release, err := trustseed.LockRuntimeState(p, time.Until(deadline))
		if err != nil {
			unlocked[p] = err
			continue
		}
		defer release()
	}

	var docs []*stateDoc
	var readErr error
	for _, p := range paths {
		// The default file may be the person's own link to elsewhere; an
		// account folder's may not.
		d, err := readState(p, p == f.o.StateFile)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			res.Unreadable++
			readErr = errors.Join(readErr, err)
			continue
		}
		docs = append(docs, d)
	}
	if f.afterRead != nil {
		f.afterRead()
	}
	if len(docs) < 2 {
		return res, readErr
	}

	answers := collect(docs, f.o.StateFile)
	for _, d := range docs {
		out, changed, err := answers.apply(d, d.path == f.o.StateFile)
		if err != nil {
			readErr = errors.Join(readErr, fmt.Errorf("%s: %w", d.path, err))
			continue
		}
		if !changed {
			continue
		}
		if err := unlocked[d.path]; errors.Is(err, trustseed.ErrLockHeld) {
			res.LostRace++
			continue
		} else if err != nil {
			readErr = errors.Join(readErr, fmt.Errorf("locking %s: %w", d.path, err))
			continue
		}
		err = trustseed.WriteFileIfUnchanged(d.path, out, d.info)
		if errors.Is(err, trustseed.ErrChanged) {
			res.LostRace++
			continue
		}
		if err != nil {
			readErr = errors.Join(readErr, fmt.Errorf("writing %s: %w", d.path, err))
			continue
		}
		res.Files++
	}
	f.add(CounterSynced, res.Files)
	f.add(CounterLostRace, res.LostRace)
	if res.LostRace == 0 && readErr == nil {
		f.synced = stamp(paths)
	} else {
		f.synced = ""
	}
	return res, readErr
}

// stamp is the size and time of every path, for "nothing changed".
func stamp(paths []string) string {
	var b strings.Builder
	for _, p := range paths {
		info, err := os.Stat(p)
		if err != nil {
			fmt.Fprintf(&b, "%s -\n", p)
			continue
		}
		fmt.Fprintf(&b, "%s %d %d\n", p, info.Size(), info.ModTime().UnixNano())
	}
	return b.String()
}

// followLinks has a read follow a link in the last part of its path.
const followLinks = true

// maxStateBytes bounds a state file read; a real one is a few megabytes at most.
const maxStateBytes = 64 << 20

// readPlain reads a state file. Only a plain file is read, opened so that a
// pipe put in its place cannot block the read, or the lock held around it.
func readPlain(path string, follow bool) ([]byte, os.FileInfo, error) {
	return ReadBounded(path, follow, maxStateBytes)
}

// ErrTooLarge is what ReadBounded answers for a file past its bound.
var ErrTooLarge = errors.New("the file is larger than the bound")

// ReadBounded reads a plain file of at most max bytes, never waiting on a pipe,
// and returns what the open file says of itself. follow says whether a link at
// path may be followed. Its errors name the path.
func ReadBounded(path string, follow bool, max int) ([]byte, os.FileInfo, error) {
	file, err := openNonBlocking(path, follow)
	if err != nil {
		return nil, nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%s is not a plain file", path)
	}
	raw, err := io.ReadAll(io.LimitReader(file, int64(max)+1))
	if err != nil {
		return nil, nil, err
	}
	if len(raw) > max {
		return nil, nil, fmt.Errorf("%s is larger than %d bytes: %w", path, max, ErrTooLarge)
	}
	return raw, info, nil
}

func readState(path string, follow bool) (*stateDoc, error) {
	raw, info, err := readPlain(path, follow)
	if err != nil {
		return nil, err
	}
	d := &stateDoc{path: path, info: info, projects: map[string]json.RawMessage{}}
	if d.top, err = object(raw); err != nil {
		return nil, fmt.Errorf("%s is not the expected object shape: %w", path, err)
	}
	if p, ok := d.top["projects"]; ok {
		if d.projects, err = object(p); err != nil {
			return nil, fmt.Errorf("%s#projects is not the expected object shape: %w", path, err)
		}
	}
	return d, nil
}

// The keys of a project entry that record an answer.
const (
	trustKey           = trustseed.TrustKey
	importsApprovedKey = trustseed.ImportsApprovedKey
	importsShownKey    = trustseed.ImportsShownKey
	onboardedKey       = "hasCompletedProjectOnboarding"
	allServersKey      = "enableAllProjectMcpServers"
	enabledKey         = "enabledMcpjsonServers"
	disabledKey        = "disabledMcpjsonServers"
)

var projectFlags = []string{trustKey, importsShownKey, importsApprovedKey, onboardedKey, allServersKey}

// answerKey says whether a true value under a top-level key records that the
// person was asked something once.
func answerKey(key string) bool {
	if accountScoped(key) {
		return false
	}
	if len(key) > 3 && strings.HasPrefix(key, "has") && key[3] >= 'A' && key[3] <= 'Z' {
		return true
	}
	for _, suffix := range []string{"Accepted", "Acknowledged", "Dismissed", "Seen", "Complete", "Completed"} {
		if strings.HasSuffix(key, suffix) {
			return true
		}
	}
	return false
}

// fillKeys are top-level values that are not flags but whose absence brings a
// question back.
var fillKeys = []string{"theme", "lastOnboardingVersion", "remoteControlAtStartup"}

// browserToolsKey holds the yes or no to whether sessions use the person's
// browser, asked at start. "No" is stored as false and is often the only thing
// stored, so the value is carried as it is (muster #887). The default file's
// answer is the one carried; where it holds none, the account folders' answer is
// carried only while they agree.
const browserToolsKey = "claudeInChromeDefaultEnabled"

// apiKeysKey records, for each API key met in the environment, whether the
// person said to use it: two lists of key endings.
const (
	apiKeysKey  = "customApiKeyResponses"
	approvedKey = "approved"
	rejectedKey = "rejected"
)

type projectAnswers struct {
	flags             map[string]bool
	enabled, disabled map[string]bool
}

// mergeChoices adds to the two lists of fields, under yes and no, what another
// file holds. A name this file already lists on either side keeps its side, so
// an answer is never turned into the opposite one.
func mergeChoices(fields map[string]json.RawMessage, yes, no string, addYes, addNo map[string]bool) (bool, error) {
	had, not := names(fields[yes]), names(fields[no])
	changed := false
	for _, l := range []struct {
		key         string
		have, other []string
		want        map[string]bool
	}{
		{yes, had, not, addYes},
		{no, not, had, addNo},
	} {
		merged := append([]string(nil), l.have...)
		for _, n := range sortedKeys(l.want) {
			if !contains(merged, n) && !contains(l.other, n) {
				merged = append(merged, n)
			}
		}
		if len(merged) == len(l.have) {
			continue
		}
		b, err := json.Marshal(merged)
		if err != nil {
			return false, err
		}
		fields[l.key], changed = b, true
	}
	return changed, nil
}

type answerSet struct {
	flags    map[string]bool
	fill     map[string]json.RawMessage
	projects map[string]*projectAnswers
	// servers are the user's own tool servers, from the default file only.
	servers map[string]json.RawMessage
	// useKey and notKey are the API keys answered for.
	useKey, notKey map[string]bool
}

// collect is every answer the files hold, less the ones they disagree about.
// Only the file at defaultPath supplies tool servers.
func collect(docs []*stateDoc, defaultPath string) *answerSet {
	a := &answerSet{flags: map[string]bool{}, fill: map[string]json.RawMessage{}, projects: map[string]*projectAnswers{},
		useKey: map[string]bool{}, notKey: map[string]bool{}}
	// The projects in which some file approved the external imports, and those
	// in which some file declined them.
	approvedImports, declinedImports := map[string]bool{}, map[string]bool{}
	// The default file's answer about the browser tools, and every one given.
	var defaultBrowser json.RawMessage
	browser := map[bool]bool{}
	for _, d := range docs {
		if yes, ok := boolean(d.top[browserToolsKey]); ok {
			browser[yes] = true
			if d.path == defaultPath {
				defaultBrowser = d.top[browserToolsKey]
			}
		}
		for key, val := range d.top {
			if answerKey(key) && isTrue(val) {
				a.flags[key] = true
			}
		}
		for _, key := range fillKeys {
			if val, ok := d.top[key]; ok && a.fill[key] == nil {
				a.fill[key] = val
			}
		}
		if keys, err := object(orEmpty(d.top[apiKeysKey])); err == nil {
			for _, n := range names(keys[approvedKey]) {
				a.useKey[n] = true
			}
			for _, n := range names(keys[rejectedKey]) {
				a.notKey[n] = true
			}
		}
		if d.path == defaultPath {
			if m, err := object(d.top["mcpServers"]); err == nil {
				a.servers = m
			}
		}
		for dir, raw := range d.projects {
			entry, err := object(raw)
			if err != nil {
				continue
			}
			p := a.projects[dir]
			if p == nil {
				p = &projectAnswers{flags: map[string]bool{}, enabled: map[string]bool{}, disabled: map[string]bool{}}
			}
			switch {
			case isTrue(entry[importsApprovedKey]):
				approvedImports[dir] = true
			case isTrue(entry[importsShownKey]):
				declinedImports[dir] = true
			}
			found := false
			for _, key := range projectFlags {
				if isTrue(entry[key]) {
					p.flags[key], found = true, true
				}
			}
			for _, n := range names(entry[enabledKey]) {
				p.enabled[n], found = true, true
			}
			for _, n := range names(entry[disabledKey]) {
				p.disabled[n], found = true, true
			}
			if found {
				a.projects[dir] = p
			}
		}
	}
	switch {
	case defaultBrowser != nil:
		a.fill[browserToolsKey] = defaultBrowser
	case len(browser) == 1:
		for yes := range browser {
			a.fill[browserToolsKey] = json.RawMessage(strconv.FormatBool(yes))
		}
	}
	a.dropConflicts(approvedImports, declinedImports)
	return a
}

// dropConflicts removes every answer that one file gave and another refused, so
// a third is given neither and asks its person.
func (a *answerSet) dropConflicts(approvedImports, declinedImports map[string]bool) {
	dropBoth(a.useKey, a.notKey)
	for dir, p := range a.projects {
		// Enabling every server approves the ones another folder refused.
		if len(p.disabled) > 0 {
			delete(p.flags, allServersKey)
		}
		dropBoth(p.enabled, p.disabled)
		if approvedImports[dir] && declinedImports[dir] {
			delete(p.flags, importsShownKey)
			delete(p.flags, importsApprovedKey)
		}
	}
}

func dropBoth(yes, no map[string]bool) {
	for name := range yes {
		if no[name] {
			delete(yes, name)
			delete(no, name)
		}
	}
}

// apply adds to d every answer it lacks and returns the file to write.
func (a *answerSet) apply(d *stateDoc, isDefault bool) ([]byte, bool, error) {
	changed := false
	for key := range a.flags {
		if !isTrue(d.top[key]) {
			d.top[key], changed = json.RawMessage("true"), true
		}
	}
	for key, val := range a.fill {
		if _, ok := d.top[key]; !ok {
			d.top[key], changed = val, true
		}
	}
	if !isDefault && len(a.servers) > 0 {
		have, err := object(orEmpty(d.top["mcpServers"]))
		if err == nil {
			added := false
			for name, def := range a.servers {
				if _, ok := have[name]; !ok {
					have[name], added = def, true
				}
			}
			if added {
				b, err := json.Marshal(have)
				if err != nil {
					return nil, false, err
				}
				d.top["mcpServers"], changed = b, true
			}
		}
	}

	if len(a.useKey)+len(a.notKey) > 0 {
		keys, err := object(orEmpty(d.top[apiKeysKey]))
		if err == nil {
			added, err := mergeChoices(keys, approvedKey, rejectedKey, a.useKey, a.notKey)
			if err != nil {
				return nil, false, err
			}
			if added {
				b, err := json.Marshal(keys)
				if err != nil {
					return nil, false, err
				}
				d.top[apiKeysKey], changed = b, true
			}
		}
	}

	projectsChanged := false
	for dir, p := range a.projects {
		entry, err := object(orEmpty(d.projects[dir]))
		if err != nil {
			continue // a shape not understood is left alone
		}
		// An entry that was shown the imports question and holds no approval is
		// a "no" the person gave here.
		declined := isTrue(entry[importsShownKey]) && !isTrue(entry[importsApprovedKey])
		entryChanged := false
		for key := range p.flags {
			if isTrue(entry[key]) || (key == importsApprovedKey && declined) {
				continue
			}
			entry[key], entryChanged = json.RawMessage("true"), true
		}
		servers, err := mergeChoices(entry, enabledKey, disabledKey, p.enabled, p.disabled)
		if err != nil {
			return nil, false, err
		}
		entryChanged = entryChanged || servers
		if !entryChanged {
			continue
		}
		b, err := json.Marshal(entry)
		if err != nil {
			return nil, false, err
		}
		d.projects[dir], projectsChanged = b, true
	}
	if projectsChanged {
		b, err := json.Marshal(d.projects)
		if err != nil {
			return nil, false, err
		}
		d.top["projects"], changed = b, true
	}
	if !changed {
		return nil, false, nil
	}
	out, err := json.Marshal(d.top)
	return out, true, err
}

func orEmpty(raw json.RawMessage) []byte {
	if len(raw) == 0 {
		return []byte("{}")
	}
	return raw
}

func isTrue(raw json.RawMessage) bool {
	b, _ := boolean(raw)
	return b
}

// boolean reads a true or a false; ok is false for anything else, null included.
func boolean(raw json.RawMessage) (value, ok bool) {
	var b *bool
	if len(raw) == 0 || json.Unmarshal(raw, &b) != nil || b == nil {
		return false, false
	}
	return *b, true
}

func names(raw json.RawMessage) []string {
	var out []string
	_ = json.Unmarshal(raw, &out)
	return out
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// resolve is p with the links of its nearest existing part followed, so a
// directory that does not exist yet is compared by where it will be.
func resolve(p string) string {
	p = filepath.Clean(p)
	for dir, rest := p, ""; ; {
		if r, err := filepath.EvalSymlinks(dir); err == nil {
			return filepath.Join(r, rest)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return p
		}
		rest = filepath.Join(filepath.Base(dir), rest)
		dir = parent
	}
}

// covers reports whether granting a would include b: the same directory or one
// above it, asked of the directories and not of their spellings. It is the
// question the sandbox asks of the home directory (muster #488).
func covers(a, b string) bool { return sandbox.CoversHome(a, b) }

// same reports whether a and b name one entry.
func same(a, b string) bool { return covers(a, b) && covers(b, a) }
