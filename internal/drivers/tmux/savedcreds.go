package tmux

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/accountfolder"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/sandbox"
	"github.com/futurelastic/muster/internal/sessionenv"
)

// Saved credential files (muster #628): tokens kept in files that belong to no
// account of this machine, listed and removed by digest.
//
// # Where it looks
//
// Only where the machine's own configuration leads: the file each sessionEnv
// entry hands this runtime a key or a token from, and the plain files directly
// beside it. A file beside it counts only when its whole content is one token of
// a shape the runtime's provider issues; its name is never read for meaning. A
// declared file is listed whatever its shape.
//
// The account folders, the default folder's sign-in and the service's own state
// directory are never looked at: an account is removed by its own action (#796),
// and removing its file here would be that action without its checks. The stores
// of other programs are not read either.
//
// # What never leaves
//
// No value and no path. A token is named by the digest a session started on it
// has (credential.go), and an error from the file system, which would spell the
// path, is never passed on.
//
// # Removal
//
// Removing revokes nothing. Every file known to hold the token is read again and
// matched just before it is removed, so one that changed in between is kept. The
// few system calls between that read and the removal are a window a rotation
// could still fall into.

const (
	savedFoldersMax = 16   // folders looked in
	savedEntriesMax = 1000 // names read from one folder
	savedFileMax    = 4096 // bytes of one token file
	savedTokenMin   = 20   // shorter than any issued token
)

var _ driver.SavedCredentialManager = (*Driver)(nil)

// savedFile is one file holding a token.
type savedFile struct {
	path     string
	info     os.FileInfo // of what the path leads to
	variable string      // the variable of the entry naming it, or ""
}

// savedToken is one token and the files holding it.
type savedToken struct {
	value  string // held only for the life of one scan
	files  []savedFile
	links  []savedFile // declared paths that are links
	digest string
	kind   fleet.SavedCredentialKind
	refs   []fleet.CredentialReference
}

// copies are the files a removal has to remove: every plain one, and a link's
// target only when no plain one is it.
func (t *savedToken) copies() []savedFile {
	out := slices.Clone(t.files)
	for _, l := range t.links {
		if !slices.ContainsFunc(out, func(f savedFile) bool { return os.SameFile(f.info, l.info) }) {
			out = append(out, l)
		}
	}
	return out
}

// savedScan is one reading of the places.
type savedScan struct {
	d       *Driver
	byValue map[string]*savedToken
	seen    map[string]bool // paths already read
	reasons []string        // why the reading is not complete
}

func (s *savedScan) incomplete(why string) {
	if !slices.Contains(s.reasons, why) {
		s.reasons = append(s.reasons, why)
	}
}

const (
	savedUnreadable = "a file or folder could not be read"
	savedTooMany    = "there are more folders or files than are looked at"
	savedTemplated  = "an entry names a folder by the agent, so its files are not looked for"
	savedNoValue    = "a declared file does not hold a single value"
)

// tokenShape is the kind of token value looks like, or "" for none the service
// recognises.
func tokenShape(value string) fleet.SavedCredentialKind {
	v := strings.TrimSpace(value)
	if len(v) < savedTokenMin {
		return ""
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return ""
		}
	}
	switch {
	case strings.HasPrefix(v, "sk-ant-oat"):
		return fleet.SavedLongLivedToken
	case strings.HasPrefix(v, "sk-ant-api"):
		return fleet.SavedAPIKey
	}
	return ""
}

// resolveDir is dir with its links followed, or dir as written when that cannot
// be done.
func resolveDir(dir string) string {
	if r, err := filepath.EvalSymlinks(dir); err == nil {
		return r
	}
	return filepath.Clean(dir)
}

// excluded reports whether dir is a place this never looks in.
func (s *savedScan) excluded(dir string) bool {
	d := s.d
	if d.accounts != nil {
		if _, ok, err := d.accounts.Folder(dir); ok || err != nil {
			return true
		}
	}
	return d.store != nil && d.store.Dir() != "" && sandbox.CoversHome(resolveDir(d.store.Dir()), dir)
}

// ownSignIn reports whether info is the default folder's sign-in file, which
// belongs to a listed account.
func (s *savedScan) ownSignIn(info os.FileInfo) bool {
	cfg := s.d.accounts.ConfigDir()
	if cfg == "" {
		return false
	}
	own, err := os.Stat(accountfolder.SignInFileIn(cfg))
	return err == nil && os.SameFile(own, info)
}

// read takes the file at path into the scan. variable is that of the entry
// naming it, "" for a file that only lies beside one: that one is kept only for
// a token the service recognises.
func (s *savedScan) read(path, variable string) {
	if s.seen[path] {
		return
	}
	declared := variable != ""
	lst, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return
	case err != nil:
		s.incomplete(savedUnreadable)
		return
	}
	link := lst.Mode()&fs.ModeSymlink != 0
	if !declared && !lst.Mode().IsRegular() {
		return
	}
	if link {
		target, err := filepath.EvalSymlinks(path)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				s.incomplete(savedUnreadable)
			}
			return
		}
		if s.excluded(filepath.Dir(target)) {
			return
		}
	}
	raw, info, err := accountfolder.ReadBounded(path, link, savedFileMax)
	defer zeroBytes(raw)
	switch {
	case errors.Is(err, accountfolder.ErrTooLarge):
		if declared {
			s.incomplete(savedNoValue)
		}
		return
	case errors.Is(err, fs.ErrNotExist):
		return
	case err != nil:
		s.incomplete(savedUnreadable)
		return
	}
	s.seen[path] = true
	if s.ownSignIn(info) {
		return
	}
	// The value as a create would hand it over (sessionenv), so its digest is
	// the one such a session has.
	value := strings.TrimRight(string(raw), "\r\n")
	switch {
	case value == "":
		return
	case declared && strings.ContainsAny(value, "\n\x00"):
		s.incomplete(savedNoValue)
		return
	case !declared && tokenShape(value) == "":
		return
	}
	t := s.byValue[value]
	if t == nil {
		t = &savedToken{value: value}
		s.byValue[value] = t
	}
	f := savedFile{path: path, info: info, variable: variable}
	if link {
		t.links = append(t.links, f)
	} else {
		t.files = append(t.files, f)
	}
}

// templatePattern matches the paths a templated fromFile can resolve to.
func templatePattern(fromFile string) *regexp.Regexp {
	if dir := filepath.Dir(fromFile); !sessionenv.TemplatedFromFile(dir) {
		fromFile = filepath.Join(resolveDir(dir), filepath.Base(fromFile))
	}
	parts := strings.Split(fromFile, sessionenv.AgentPlaceholder)
	for i := range parts {
		parts[i] = regexp.QuoteMeta(parts[i])
	}
	return regexp.MustCompile("^" + strings.Join(parts, `([A-Za-z0-9][A-Za-z0-9._-]*)`) + "$")
}

// namedBy reports whether a create resolving pattern could read path: one agent
// name, safe to substitute, in every place the pattern has one.
func namedBy(pattern *regexp.Regexp, path string) bool {
	m := pattern.FindStringSubmatch(path)
	if m == nil {
		return false
	}
	for _, agent := range m[1:] {
		if agent != m[1] || !sessionenv.SafeAgentName(agent) {
			return false
		}
	}
	return true
}

// scanSavedCredentials reads the places and groups what they hold by token.
func (d *Driver) scanSavedCredentials(ctx context.Context) (*savedScan, error) {
	s := &savedScan{d: d, byValue: map[string]*savedToken{}, seen: map[string]bool{}}

	// The declared files first, so a crowded folder cannot push one out.
	var folders []string
	patterns := map[string][]struct {
		variable string
		pattern  *regexp.Regexp
	}{}
	for _, e := range d.sessionEnv {
		if e.FromFile == "" || !slices.Contains(tokenVars, e.Name) || !e.AppliesTo.ReachesRuntime(d.runtime) {
			continue
		}
		written := filepath.Dir(e.FromFile)
		if sessionenv.TemplatedFromFile(written) {
			s.incomplete(savedTemplated)
			continue
		}
		dir := resolveDir(written)
		if s.excluded(dir) {
			continue
		}
		if !slices.Contains(folders, dir) {
			if len(folders) == savedFoldersMax {
				s.incomplete(savedTooMany)
				continue
			}
			folders = append(folders, dir)
		}
		if sessionenv.TemplatedFromFile(e.FromFile) {
			patterns[dir] = append(patterns[dir], struct {
				variable string
				pattern  *regexp.Regexp
			}{e.Name, templatePattern(e.FromFile)})
			continue
		}
		s.read(filepath.Join(dir, filepath.Base(e.FromFile)), e.Name)
	}
	for _, dir := range folders {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		handle, err := os.Open(dir)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				s.incomplete(savedUnreadable)
			}
			continue
		}
		entries, err := handle.ReadDir(savedEntriesMax + 1)
		handle.Close()
		if err != nil && !errors.Is(err, io.EOF) {
			// What was returned is still read; the rest was not.
			s.incomplete(savedUnreadable)
		}
		if len(entries) > savedEntriesMax {
			s.incomplete(savedTooMany)
			entries = entries[:savedEntriesMax]
		}
		for _, entry := range entries {
			path := filepath.Join(dir, entry.Name())
			variable := ""
			for _, p := range patterns[dir] {
				if namedBy(p.pattern, path) {
					variable = p.variable
					break
				}
			}
			s.read(path, variable)
		}
	}
	for _, t := range s.byValue {
		d.nameSavedToken(t)
		t.refs = d.referencesTo(t)
	}
	return s, nil
}

// nameSavedToken gives t its digest and kind: by the variable a declaration
// hands it over in, else by its shape, so that removing the declaration does not
// rename a token the service recognises.
func (d *Driver) nameSavedToken(t *savedToken) {
	shape := tokenShape(t.value)
	variable := ""
	for _, name := range tokenVars {
		named := func(f savedFile) bool { return f.variable == name }
		if slices.ContainsFunc(t.files, named) || slices.ContainsFunc(t.links, named) {
			variable = name
			break
		}
	}
	if variable == "" {
		variable = "CLAUDE_CODE_OAUTH_TOKEN"
		if shape == fleet.SavedAPIKey {
			variable = "ANTHROPIC_API_KEY"
		}
	}
	t.digest = credentialIdentity(map[string]string{variable: t.value})
	t.kind = shape
	if t.kind == "" {
		switch variable {
		case "ANTHROPIC_API_KEY":
			t.kind = fleet.SavedAPIKey
		case "ANTHROPIC_AUTH_TOKEN":
			t.kind = fleet.SavedAuthToken
		default:
			t.kind = fleet.SavedLongLivedToken
		}
	}
}

// referencesTo lists the sessionEnv entries, for any variable and any runtime,
// that point at a file holding t: a create on another runtime would break just
// the same.
func (d *Driver) referencesTo(t *savedToken) []fleet.CredentialReference {
	files := append(slices.Clone(t.files), t.links...)
	var out []fleet.CredentialReference
	for _, e := range d.sessionEnv {
		if e.FromFile == "" {
			continue
		}
		points := func(f savedFile) bool {
			if sessionenv.TemplatedFromFile(e.FromFile) {
				return namedBy(templatePattern(e.FromFile), f.path)
			}
			info, err := os.Stat(e.FromFile)
			return err == nil && os.SameFile(info, f.info)
		}
		ref := fleet.CredentialReference{Variable: e.Name, Required: e.Required}
		if slices.ContainsFunc(files, points) && !slices.Contains(out, ref) {
			out = append(out, ref)
		}
	}
	return out
}

func (s *savedScan) token(digest string) *savedToken {
	for _, t := range s.byValue {
		if t.digest == digest {
			return t
		}
	}
	return nil
}

func (s *savedScan) reason() string { return strings.Join(s.reasons, "; ") }

func (d *Driver) errSavedUnsupported() error {
	return &fleet.Error{Kind: fleet.ErrorUnsupported, Machine: d.machine,
		Message: "this runtime does not run the agent CLI, so it keeps no saved credentials to list"}
}

// SavedCredentials implements driver.SavedCredentialManager.
func (d *Driver) SavedCredentials(ctx context.Context) (fleet.SavedCredentials, error) {
	if !d.buildsClaudeArgv {
		return fleet.SavedCredentials{}, d.errSavedUnsupported()
	}
	s, err := d.scanSavedCredentials(ctx)
	if err != nil {
		return fleet.SavedCredentials{}, d.errSavedUnread()
	}
	out := fleet.SavedCredentials{Credentials: []fleet.SavedCredential{},
		Complete: len(s.reasons) == 0, Reason: s.reason()}
	for _, t := range s.byValue {
		copies := t.copies()
		var newest time.Time
		for _, f := range copies {
			if f.info.ModTime().After(newest) {
				newest = f.info.ModTime()
			}
		}
		out.Credentials = append(out.Credentials, fleet.SavedCredential{Digest: t.digest, Kind: t.kind,
			Copies: len(copies), ModifiedAt: timestampPtr(newest), ReferencedBy: t.refs})
	}
	sort.Slice(out.Credentials, func(i, j int) bool { return out.Credentials[i].Digest < out.Credentials[j].Digest })
	return out, nil
}

func (d *Driver) errSavedUnread() error {
	return &fleet.Error{Kind: fleet.ErrorUnreachable, Retryable: true, Machine: d.machine,
		Message: "the saved credential files could not all be read"}
}

// RemoveSavedCredential implements driver.SavedCredentialManager.
func (d *Driver) RemoveSavedCredential(ctx context.Context, digest string, force bool) (fleet.SavedCredentialRemoval, error) {
	var none fleet.SavedCredentialRemoval
	if !d.buildsClaudeArgv {
		return none, d.errSavedUnsupported()
	}
	d.savedMu.Lock()
	defer d.savedMu.Unlock()

	s, err := d.scanSavedCredentials(ctx)
	if err != nil {
		return none, d.errSavedUnread()
	}
	t := s.token(digest)
	switch {
	case t == nil && len(s.reasons) > 0:
		// Not found in part of the places is not "not there".
		return none, d.errSavedUnread()
	case t == nil:
		return none, &fleet.Error{Kind: fleet.ErrorNotFound, Machine: d.machine,
			Message: "no saved credential has that digest; list them again"}
	}
	out := fleet.SavedCredentialRemoval{Digest: t.digest, Kind: t.kind, ReferencedBy: t.refs}
	if len(t.links) > 0 {
		return out, &fleet.Error{Kind: fleet.ErrorConflict, Machine: d.machine,
			Message: "a configured path to this credential is a link, and removing it would leave the token " +
				"where the link leads; nothing was removed"}
	}
	if len(t.refs) > 0 && !force {
		names := make([]string, len(t.refs))
		for i, r := range t.refs {
			names[i] = r.Variable
			if r.Required {
				names[i] += " (required)"
			}
		}
		return out, &fleet.Error{Kind: fleet.ErrorConflict, Reason: fleet.ReasonCredentialReferenced, Machine: d.machine,
			Message: "sessionEnv still points at this credential for " + strings.Join(names, ", ") +
				"; nothing was removed. Ask with force=true to remove it anyway"}
	}
	for _, f := range t.copies() {
		switch removeSavedFile(f, t.value) {
		case savedRemoved:
			out.CopiesRemoved++
		case savedKept:
			out.CopiesLeft++
		}
	}
	out.Removed = out.CopiesLeft == 0
	var notes []string
	if out.CopiesLeft > 0 {
		notes = append(notes, "a file changed since it was read, or could not be removed, and was kept")
	}
	if len(s.reasons) > 0 {
		notes = append(notes, "not every place could be read, so another copy may exist")
	}
	if out.CopiesRemoved > 0 && slices.ContainsFunc(out.ReferencedBy, func(r fleet.CredentialReference) bool { return r.Required }) {
		notes = append(notes, "a required sessionEnv entry has no file now, so creates it applies to are refused "+
			"until one is put there")
	}
	out.Reason = strings.Join(notes, "; ")
	return out, nil
}

type savedRemoval int

const (
	savedRemoved savedRemoval = iota
	savedKept
	savedGone // already not there
)

// removeSavedFile removes the file of f if it still holds value. The folder is
// held open, so the name removed is the name in the folder that was read.
func removeSavedFile(f savedFile, value string) savedRemoval {
	root, err := os.OpenRoot(filepath.Dir(f.path))
	if errors.Is(err, fs.ErrNotExist) {
		return savedGone
	}
	if err != nil {
		return savedKept
	}
	defer root.Close()
	raw, info, err := accountfolder.ReadBounded(f.path, false, savedFileMax)
	defer zeroBytes(raw)
	if errors.Is(err, fs.ErrNotExist) {
		return savedGone
	}
	if err != nil || strings.TrimRight(string(raw), "\r\n") != value {
		return savedKept
	}
	name := filepath.Base(f.path)
	now, err := root.Lstat(name)
	if err != nil || !os.SameFile(now, info) || root.Remove(name) != nil {
		return savedKept
	}
	return savedRemoved
}
