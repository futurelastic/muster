package tmux

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/logtext"
)

// muster #755: the private directories of a session (sandbox, agent definition,
// status line relay, and the hooks that deliver a waiting message, muster #749).
//
// # They belong to a start command, not to a name
//
// A create names its directories under one id, and every directory the session
// uses is named in the command it was started with: TMPDIR, --plugin-dir,
// --settings. That command stays through a rename and a restart of this service,
// so it is what says which directories are a live session's. Nothing is ever
// moved: a running agent holds the paths it was started with.
//
// The id is a hash of the name when that is free, as it always was, so an older
// build still finds the directories of a session that was never renamed. When it
// is not free (a renamed session, or one that ended, left directories there) it
// is random, and no create touches what an earlier one left.
//
// Nothing here removes a directory on the strength of a name, and nothing
// removes one while the start commands cannot be read.
//
// A sweep and a close decide on an id before they remove it, and run the
// multiplexer in between, so both hold it (dirsHeld, as a create does) and no
// create is given it again in the middle. The sweep holds from before it asks
// what names an id. A close holds only after its read, and may because it
// removes nothing unless its kill then ends the very session it read, by that
// session's own id (killCorroborated): until then that session named the
// directories, so nothing else could take them.

const (
	dirIDPrefix = "s-"
	dirIDDigits = 24

	// closeReadTimeout bounds the read of start commands a close makes before it
	// kills the session. A close that cannot read in time kills anyway and
	// leaves the directories to the sweep: the kill names the session by its own
	// id, so it cannot reach another one however long the read took.
	closeReadTimeout = 2 * time.Second
)

// nameDirID is the id a create takes for a session called name, when it is free.
func nameDirID(name string) string {
	sum := sha256.Sum256([]byte(name))
	return dirIDPrefix + hex.EncodeToString(sum[:])[:dirIDDigits]
}

func isDirID(s string) bool {
	if len(s) != len(dirIDPrefix)+dirIDDigits || !strings.HasPrefix(s, dirIDPrefix) {
		return false
	}
	for _, c := range s[len(dirIDPrefix):] {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// policyFileNames are what a sandbox's launcher is given to read, by mechanism
// (sandbox.Plan.ProfileFileName).
var policyFileNames = []string{"/profile.sb", "/policy.json"}

// dirMentions is the directory ids one session's start commands name.
type dirMentions struct {
	// all is every id named in any way: its directories are in use. Loose on
	// purpose: a working directory inside one counts, and only keeps it.
	all []string
	// confined is the ids whose policy file the command names, which is what
	// running under that sandbox looks like. Nothing less counts: a working
	// directory below another session's private temporary directory names that
	// session's id too.
	confined []string
	// relayed is the ids whose settings file the session was given.
	relayed []string
	// hooked is the same asked exactly, the settings file ending its argument:
	// whose hooks a session runs (muster #749). The relay's file and the hooks'
	// own share the id, so either names it.
	hooked []string
}

// add reads the ids one start command names. Only the directory's own name is
// matched, which is plain hex: the path before it may come back quoted or
// escaped.
func (m *dirMentions) add(command string) {
	const idLen = len(dirIDPrefix) + dirIDDigits
	for from := 0; ; {
		i := strings.Index(command[from:], "/"+dirIDPrefix)
		if i < 0 {
			return
		}
		start := from + i + 1
		from = start
		end := start + idLen
		if end > len(command) || !isDirID(command[start:end]) {
			continue
		}
		if end < len(command) && isNameByte(command[end]) {
			continue
		}
		id, rest := command[start:end], command[end:]
		m.all = appendOnce(m.all, id)
		if namesPolicyFile(rest) {
			m.confined = appendOnce(m.confined, id)
		}
		if strings.HasPrefix(rest, "/settings.json") {
			m.relayed = appendOnce(m.relayed, id)
		}
		if namesFile(rest, "/settings.json") {
			m.hooked = appendOnce(m.hooked, id)
		}
	}
}

// namesPolicyFile is whether rest, what follows a directory id, is a policy file
// that ends its argument.
func namesPolicyFile(rest string) bool {
	for _, name := range policyFileNames {
		if namesFile(rest, name) {
			return true
		}
	}
	return false
}

// namesFile is whether rest is name and ends an argument there: the end of the
// command, a space or a closing quote.
func namesFile(rest, name string) bool {
	after, ok := strings.CutPrefix(rest, name)
	return ok && (after == "" || strings.IndexByte(" \"'\n", after[0]) >= 0)
}

func isNameByte(c byte) bool {
	return c == '-' || c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func appendOnce(list []string, s string) []string {
	for _, have := range list {
		if have == s {
			return list
		}
	}
	return append(list, s)
}

// sessionRun is one run of the pane a listing shows for a session, and the
// directories that session's start commands name. The start time is in whole
// seconds and a pane's process can be replaced, so all three are compared.
type sessionRun struct {
	created time.Time
	pid     int
	dirs    dirMentions
}

func (v sessionRun) is(r paneRow) bool { return v.created.Equal(r.created) && v.pid == r.pid }

// dirRoots are the roots per-session directories are kept under. The sandbox's
// is left out where no sandbox is configured: nothing here put anything there.
func (d *Driver) dirRoots() []string {
	var roots []string
	if d.sandboxCfg != nil {
		if root, why := d.sandboxRoot(); why == "" {
			roots = append(roots, root)
		}
	}
	if root, why := d.agentSpecRoot(); why == "" {
		roots = append(roots, root)
	}
	if root, why := d.statusLineRoot(); why == "" {
		roots = append(roots, root)
	}
	if root := d.nextTurnRoot(); root != "" {
		roots = append(roots, root)
	}
	return roots
}

// anySessionDir is whether any session may have a directory. Without one there
// is nothing a start command could name, so none is read. A root that cannot be
// listed may hold one: only "not there" is none.
func (d *Driver) anySessionDir() bool {
	for _, root := range d.dirRoots() {
		entries, err := os.ReadDir(root)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return true
		}
		for _, e := range entries {
			if e.IsDir() && isDirID(e.Name()) {
				return true
			}
		}
	}
	return false
}

// claimDirID picks the id a create of name keeps its directories under, and
// holds it until release: no sweep takes them before the session is listed, and
// no other create of the same name is given the same id meanwhile.
func (d *Driver) claimDirID(name string) (id string, release func(), err error) {
	d.sandboxMu.Lock()
	defer d.sandboxMu.Unlock()
	id = nameDirID(name)
	if !d.dirIDFreeLocked(id) {
		var b [dirIDDigits / 2]byte
		if _, err := rand.Read(b[:]); err != nil {
			return "", nil, err
		}
		id = dirIDPrefix + hex.EncodeToString(b[:])
	}
	d.holdDirLocked(id)
	return id, func() { d.releaseDirs([]string{id}) }, nil
}

// holdDirLocked takes the hold on id, and is false when another party has it.
// Caller holds d.sandboxMu.
func (d *Driver) holdDirLocked(id string) bool {
	if d.dirsHeld[id] {
		return false
	}
	if d.dirsHeld == nil {
		d.dirsHeld = map[string]bool{}
	}
	d.dirsHeld[id] = true
	return true
}

// releaseDirs gives up the holds the caller took.
func (d *Driver) releaseDirs(ids []string) {
	d.sandboxMu.Lock()
	defer d.sandboxMu.Unlock()
	for _, id := range ids {
		delete(d.dirsHeld, id)
	}
}

// dirIDFreeLocked is whether nothing is kept under id and no session this
// service has read names it. A stat that fails for another reason than absence
// counts as taken: unknown is not "nothing there". Caller holds d.sandboxMu.
func (d *Driver) dirIDFreeLocked(id string) bool {
	if d.dirsHeld[id] {
		return false
	}
	for _, run := range d.sessionRuns {
		for _, have := range run.dirs.all {
			if have == id {
				return false
			}
		}
	}
	for _, root := range d.dirRoots() {
		if _, err := os.Lstat(filepath.Join(root, id)); !errors.Is(err, fs.ErrNotExist) {
			return false
		}
	}
	return true
}

// rowServer is the server a row's pane is on, or zero where there is only one.
func (d *Driver) rowServer(r paneRow) serverTag {
	if d.server == "" {
		return 0
	}
	if strings.HasPrefix(r.paneID, defaultPanePrefix) {
		return tagDefault
	}
	return tagNamed
}

// serverStartCommands is startCommands for one server.
func (d *Driver) serverStartCommands(ctx context.Context, tag serverTag) ([]startedPane, error) {
	if tag != 0 {
		ctx = withServerTag(ctx, tag)
	}
	return d.startCommands(ctx)
}

// allStartCommands lists the panes of every server a session of this machine may
// be on. An error from either is no answer at all.
func (d *Driver) allStartCommands(ctx context.Context) (map[serverTag][]startedPane, error) {
	tags := []serverTag{0}
	if d.server != "" {
		tags = []serverTag{tagNamed}
		if !d.def.drained.Load() {
			tags = append(tags, tagDefault)
		}
	}
	out := map[serverTag][]startedPane{}
	for _, tag := range tags {
		panes, err := d.serverStartCommands(ctx, tag)
		if err != nil {
			return nil, err
		}
		out[tag] = panes
	}
	return out, nil
}

// rememberRun keeps what the panes of r's session name and returns it. found is
// false when they are not of r's session, and then nothing is kept. Every pane
// is read: someone who attaches and opens a window makes another pane the active
// one, and the listing shows that one.
func (d *Driver) rememberRun(r paneRow, panes []startedPane) (m dirMentions, found bool) {
	for _, p := range panes {
		if p.session != r.muxName() || !p.created.Equal(r.created) {
			continue
		}
		found = true
		m.add(p.command)
	}
	if !found {
		return m, false
	}
	d.sandboxMu.Lock()
	defer d.sandboxMu.Unlock()
	if d.sessionRuns == nil {
		d.sessionRuns = map[string]sessionRun{}
	}
	d.sessionRuns[r.paneID] = sessionRun{created: r.created, pid: r.pid, dirs: m}
	return m, true
}

// sessionDirsFor is the directories each row of want is started with, by pane id.
//
// A run not seen before costs a listing of start commands, one per server for
// all such rows together. Where that cannot be read, or shows another session
// than the row's, the row is absent from the answer and nothing is remembered.
// It may run the multiplexer, so d.mu must not be held.
func (d *Driver) sessionDirsFor(ctx context.Context, rows []paneRow, want paneSelect) map[string]dirMentions {
	if !d.anySessionDir() {
		return nil
	}
	out := map[string]dirMentions{}
	ask := map[serverTag][]paneRow{}
	for _, r := range rows {
		if !want.selects(r) {
			continue
		}
		d.sandboxMu.Lock()
		v, seen := d.sessionRuns[r.paneID]
		d.sandboxMu.Unlock()
		if seen && v.is(r) {
			out[r.paneID] = v.dirs
			continue
		}
		tag := d.rowServer(r)
		ask[tag] = append(ask[tag], r)
	}
	for tag, unread := range ask {
		panes, err := d.serverStartCommands(ctx, tag)
		if err != nil {
			log.Printf("tmux: sandbox: the start commands could not be read, so %d session(s) are not listed as confined this time: %s",
				len(unread), logtext.Text(err.Error(), logErrorMax))
			continue
		}
		for _, r := range unread {
			if m, found := d.rememberRun(r, panes); found {
				out[r.paneID] = m
			}
		}
	}
	return out
}

// relayedDirs is the relay directories the run of this pane was started with, as
// last read by sessionDirsFor.
func (d *Driver) relayedDirs(paneID string, created time.Time, pid int) []string {
	d.sandboxMu.Lock()
	defer d.sandboxMu.Unlock()
	v, seen := d.sessionRuns[paneID]
	if !seen || !v.is(paneRow{created: created, pid: pid}) {
		return nil
	}
	return v.dirs.relayed
}

// sweepSessionDirs removes directories no live session is started with: one that
// ended without Close (its process exited and was reaped by another path, the
// service was down), or a create whose outcome was never learned and that turns
// out not to have started one (muster #717). rows is the whole listing.
//
// A directory is kept for a grace period, so a session created a moment ago and
// not yet listed is not swept from under its own launch. Past that it goes only
// when every server's start commands were read, every listed session was among
// them, and none names it. Anything less keeps everything.
func (d *Driver) sweepSessionDirs(ctx context.Context, rows []paneRow) {
	now := d.now()
	d.sandboxMu.Lock()
	if now.Sub(d.dirsSwept) < sandboxSweepEvery {
		d.sandboxMu.Unlock()
		return
	}
	d.dirsSwept = now
	d.sandboxMu.Unlock()

	sandboxRoot := ""
	if d.sandboxCfg != nil {
		if root, why := d.sandboxRoot(); why == "" {
			sandboxRoot = root
		}
	}
	listed := make(map[string]paneRow, len(rows))
	for _, r := range rows {
		listed[r.paneID] = r
	}
	old := map[string][]string{} // id -> its directories past the grace period
	var probes, mine []string
	// muster #749: asked before the lock: a create whose id is recorded after
	// this holds it, and its directory is young.
	awaited := d.awaitedStartDirs()
	// Read under the lock a create claims its id under: a directory seen as old
	// here is not one a create makes after this.
	d.sandboxMu.Lock()
	for _, root := range d.dirRoots() {
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			probe := root == sandboxRoot && strings.HasPrefix(e.Name(), "probe-")
			if !probe && !isDirID(e.Name()) {
				continue
			}
			grace := sandboxDirGrace
			if probe {
				grace = sandboxProbeDirGrace
			}
			info, err := e.Info()
			if err != nil || now.Sub(info.ModTime()) < grace {
				continue
			}
			dir := filepath.Join(root, e.Name())
			if probe {
				probes = append(probes, dir)
				continue
			}
			old[e.Name()] = append(old[e.Name()], dir)
		}
	}
	for pane, run := range d.sessionRuns {
		if r, ok := listed[pane]; !ok || !run.is(r) {
			delete(d.sessionRuns, pane)
			continue
		}
		for _, id := range run.dirs.all {
			delete(old, id)
		}
	}
	// muster #749: a start still awaited is in no start command.
	for id := range awaited {
		delete(old, id)
	}
	// What is left may be removed, so it is held until it has been: a close
	// leaves a held id, and a create is not given one.
	for id := range old {
		if !d.holdDirLocked(id) {
			delete(old, id)
			continue
		}
		mine = append(mine, id)
	}
	d.sandboxMu.Unlock()
	defer d.releaseDirs(mine)
	for _, dir := range probes {
		_ = os.RemoveAll(dir) // no session is ever started in one
	}
	if len(old) == 0 {
		return
	}

	all, err := d.allStartCommands(ctx)
	if err != nil {
		log.Printf("tmux: the start commands could not be read, so no session directory is removed this time: %s",
			logtext.Text(err.Error(), logErrorMax))
		return
	}
	// A listed session the read does not show was cut off, renamed or ended in
	// between: the next sweep sees which.
	for _, r := range rows {
		if _, found := d.rememberRun(r, all[d.rowServer(r)]); !found {
			return
		}
	}
	var m dirMentions
	for _, panes := range all {
		for _, p := range panes {
			m.add(p.command)
		}
	}
	for _, id := range m.all {
		delete(old, id)
	}
	for id, dirs := range old {
		for _, dir := range dirs {
			d.removeSessionDir(dir)
		}
		d.forgetDirID(id)
	}
}

// forgetDirID drops what is remembered about an id whose directories are gone.
func (d *Driver) forgetDirID(id string) {
	d.sandboxMu.Lock()
	defer d.sandboxMu.Unlock()
	delete(d.sandboxReports, id)
	for pane, run := range d.sessionRuns {
		for _, have := range run.dirs.all {
			if have == id {
				delete(d.sessionRuns, pane)
				break
			}
		}
	}
}

// closingDirs is the ids only the session about to be closed is started with,
// held: the caller releases them once it has removed them (releaseDirs). It is
// read BEFORE the kill, so a create that takes the name right after cannot have
// its own directories removed. An id another party holds is left to it. Empty
// when the start commands cannot be read.
//
// The read also shows who has the name now. It refuses the close, with nothing
// killed, when that is a session with another start time than row's (muster
// #856: ErrAmbiguousTarget), or nobody (ErrNoSuchSession).
func (d *Driver) closingDirs(ctx context.Context, row paneRow) ([]string, error) {
	if !d.anySessionDir() {
		return nil, nil
	}
	rctx, cancel := context.WithTimeout(ctx, closeReadTimeout)
	defer cancel()
	all, err := d.allStartCommands(rctx)
	if err != nil {
		log.Printf("tmux: close %q: the start commands could not be read, so its directories are left to the sweep: %s",
			row.session, logtext.Text(err.Error(), logErrorMax))
		return nil, nil
	}
	target := d.rowServer(row)
	_, targetRead := all[target]
	shown := false
	var mine, others dirMentions
	for tag, panes := range all {
		for _, p := range panes {
			// Another session naming the same directory (a grouped view of
			// this one, or a session of the same name on the other server)
			// keeps it.
			if tag != target || p.session != row.muxName() {
				others.add(p.command)
				continue
			}
			if !p.created.Equal(row.created) {
				return nil, fmt.Errorf(
					"%w: id %q now holds a session started at %s; the one being closed started at %s",
					ErrAmbiguousTarget, row.session, p.created.Format(time.RFC3339), row.created.Format(time.RFC3339))
			}
			shown = true
			mine.add(p.command)
		}
	}
	if targetRead && !shown {
		return nil, fmt.Errorf("%w: %q", fleet.ErrNoSuchSession, row.session)
	}
	d.sandboxMu.Lock()
	defer d.sandboxMu.Unlock()
	var ids []string
	for _, id := range mine.all {
		if len(appendOnce(others.all, id)) != len(others.all) && d.holdDirLocked(id) {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// removeSessionDirs removes every directory kept under ids.
func (d *Driver) removeSessionDirs(ids []string) {
	for _, id := range ids {
		for _, root := range d.dirRoots() {
			d.removeSessionDir(filepath.Join(root, id))
		}
		d.forgetDirID(id)
	}
}

// makeSessionDir makes one create's directory under root. It must not exist:
// nothing left by an earlier create is ever written over.
func makeSessionDir(root, id string) (string, error) {
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", err
	}
	dir := filepath.Join(root, id)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return "", err
	}
	return dir, nil
}
