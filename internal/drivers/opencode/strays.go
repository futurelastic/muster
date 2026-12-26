package opencode

import (
	"errors"
	"path/filepath"
	"regexp"
	"sort"
)

// Processes a session started that outlived it (muster #405).
//
// Stopping a server stops its process group (process.go), and #398 finds a server
// the group stop did not reach. Neither reaches a process that LEFT the group: a
// tool the session ran can start a browser, a language server or a watcher in a
// session of its own (setsid), and that process is then reparented to init, keeps
// running, and has nothing left to name it — measured as headless browsers that
// burned CPU for over an hour after the session that started them was gone.
//
// What names such a process anyway is where it lives. Every session runs inside
// one scoped directory (env.go) that nothing else uses, and a process the session
// started is tied to it by one of three facts a caller cannot change after the
// fact:
//
//   - executable: its command line begins with a path inside the directory (a
//     browser a tool installed under the session's own temp area);
//   - profile: its command line carries --user-data-dir= with a path inside the
//     directory (a browser started with a profile there);
//   - environment: its TMPDIR is the directory's tmp — the variable the server was
//     started with, which every process the server's tools start inherits.
//
// The rule decides what gets killed, so it is deliberately narrow: each fact is
// matched on the WHOLE path (the session root, the scoped name's pattern and a
// separator), so a sibling directory, another root, or a directory whose name
// merely begins with the same digits does not match. It is only ever applied at a
// moment the directory's session is already over (a close, a shutdown, the
// start-up before anything is resumed), never to a live session.
//
// The environment of a process can hold its credentials. It is matched in memory
// and dropped at once, never returned, wrapped into an error or logged; a log line
// carries a count and the directory's NAME.

// strayBy names which fact tied a process to its directory, for the log.
type strayBy string

const (
	strayByExecutable  strayBy = "executable"
	strayByProfile     strayBy = "profile"
	strayByEnvironment strayBy = "environment"
	// strayByDescendant names a process found by its parent, not by its directory
	// (muster #763): a tool server that ignores its closed input and whose
	// environment the sweep cannot read is still a child of the engine that
	// started it, and the parent link is what names it at a stop.
	strayByDescendant strayBy = "descendant"
)

// strayProc is one process, in any process group, that belongs to a scoped
// directory.
type strayProc struct {
	pid int
	// dir is the scoped directory's name (muster-opencode-<digits>), never its path.
	dir string
	by  strayBy
}

// procEntry is one process in a snapshot of the process table, holding only what
// the descendant walk needs (muster #763). It carries no command line and no
// environment: unlike the stray rule, this rule is by parent alone, so nothing
// that could hold a credential is read.
type procEntry struct {
	pid, ppid, uid int
	// start is the process's start time as its platform shows it, compared as
	// text: Linux /proc's starttime (clock ticks since boot), macOS ps's lstart
	// (one-second grain). Two readings differ when the pid has been reused, so a
	// signal is sent only when the recorded text still matches.
	start string
	// zombie is a process that has exited but not been reaped. It answers a
	// signal without being a running process, so it counts as gone.
	zombie bool
}

// descendantsOf returns every process in table that descends from one of roots.
// The walk follows parent ids, never process groups: a process that shares a
// group with a descendant but whose parent chain does not reach a root is not
// one (the rule stopStrays already follows). Roots themselves are not returned.
//
// A process is only reached when every step from a root to it is an entry of the
// same uid that is neither a zombie nor in skip; a parent that is absent,
// another user's, a zombie, or in skip ends the branch there. A zombie is never
// walked through because a process that has exited has had its children
// re-parented away. The answer is sorted by pid, so a caller's log and merge are
// stable.
func descendantsOf(table map[int]procEntry, uid int, skip map[int]bool, roots ...int) []procEntry {
	if len(table) == 0 || len(roots) == 0 {
		return nil
	}
	root := map[int]bool{}
	for _, r := range roots {
		if r > 1 {
			root[r] = true
		}
	}
	var out []procEntry
	for pid, e := range table {
		if pid <= 1 || root[pid] || skip[pid] || e.uid != uid || e.zombie {
			continue
		}
		seen := map[int]bool{pid: true}
		for cur := e.ppid; cur > 1; {
			if root[cur] {
				out = append(out, e)
				break
			}
			p, ok := table[cur]
			if !ok || p.uid != uid || p.zombie || skip[cur] || seen[cur] {
				break
			}
			seen[cur] = true
			cur = p.ppid
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].pid < out[j].pid })
	return out
}

// listedProc is one descendant of an engine, recorded before the engine is
// stopped (muster #763): the process, its start time as the platform showed it,
// and the scoped directory the engine owns, so a stop can report it like any
// other process the session started. Platform-independent, so the stop path
// compiles everywhere; only unix fills it in.
type listedProc struct {
	pid int
	// start is the process's start time as read when it was listed; a later read
	// that differs names a different process on the same pid.
	start string
	// dir is the scoped directory's name (muster-opencode-<digits>), never its path.
	dir string
}

// strayMatcher decides, for one command line (followed by the environment where it
// could be read), which scoped directory under one root the process belongs to.
// It is built once per scan: compiling the patterns for every line of a machine's
// process table would be most of the scan's cost.
type strayMatcher struct {
	exe, profile, tmp *regexp.Regexp
}

func newStrayMatcher(root string) *strayMatcher {
	sep := regexp.QuoteMeta(string(filepath.Separator))
	// The full path of a scoped directory, captured by its name and ended by a
	// separator: the same path scopedDirIn anchors the TMPDIR rule on.
	dir := regexp.QuoteMeta(filepath.Clean(root)) + sep + `(muster-opencode-[0-9]+)` + sep
	return &strayMatcher{
		exe:     regexp.MustCompile(`^` + dir),
		profile: regexp.MustCompile(`(?:^|\s)--user-data-dir=` + dir),
		tmp:     regexp.MustCompile(`(?:^|\s)TMPDIR=` + dir + `tmp(?:\s|$)`),
	}
}

// match reports the scoped directory line belongs to and the fact that says so.
// Command-line facts are tried first: they hold where the environment could not be
// read.
func (m *strayMatcher) match(line string) (dir string, by strayBy, ok bool) {
	if g := m.exe.FindStringSubmatch(line); g != nil {
		return g[1], strayByExecutable, true
	}
	if g := m.profile.FindStringSubmatch(line); g != nil {
		return g[1], strayByProfile, true
	}
	if g := m.tmp.FindStringSubmatch(line); g != nil {
		return g[1], strayByEnvironment, true
	}
	return "", "", false
}

// strayFromLine builds the result for one process from its command line, followed
// by its environment where that could be read. only, when non-empty, narrows the
// answer to one scoped directory's name.
func (m *strayMatcher) strayFromLine(line string, pid int, only string) (strayProc, bool) {
	dir, by, ok := m.match(line)
	if !ok || (only != "" && dir != only) {
		return strayProc{}, false
	}
	return strayProc{pid: pid, dir: dir, by: by}, true
}

// stopStraysIn stops the processes that belong to one session's scoped directory,
// given its path. A path that is not directly a scoped directory by name is not
// one this driver made, and nothing is looked for under it: the rule's anchors
// are built from the root and the name, and a name that does not fit them would
// not be a directory the rule was written for.
func stopStraysIn(dir string) (stopped, left []strayProc) {
	if dir == "" {
		return nil, nil
	}
	name := filepath.Base(dir)
	if !scopedDirName.MatchString(name) {
		return nil, nil
	}
	stopped, left, _ = stopStrays(filepath.Dir(dir), name)
	return stopped, left
}

// mergeStrays combines two lists of the same kind, one entry per pid. An entry
// in extra replaces an entry for the same pid in base, so the caller's second
// source wins; a server's stop passes the descendant walk as base and the
// environment sweep as extra (process.go, muster #763). The answer is sorted by
// pid and nil when there is nothing to report, so two stops that found nothing
// read the same.
func mergeStrays(base, extra []strayProc) []strayProc {
	if len(base) == 0 && len(extra) == 0 {
		return nil
	}
	byPid := make(map[int]strayProc, len(base)+len(extra))
	for _, p := range base {
		byPid[p.pid] = p
	}
	for _, p := range extra {
		byPid[p.pid] = p
	}
	out := make([]strayProc, 0, len(byPid))
	for _, p := range byPid {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].pid < out[j].pid })
	return out
}

// pidsSet maps every pid in procs to true, or nil for an empty list.
func pidsSet(procs []strayProc) map[int]bool {
	if len(procs) == 0 {
		return nil
	}
	m := make(map[int]bool, len(procs))
	for _, p := range procs {
		m[p.pid] = true
	}
	return m
}

// withoutPidsSet drops every process whose pid is in gone. A pid a stop already
// reported as stopped is never also reported as left (muster #763).
func withoutPidsSet(procs []strayProc, gone map[int]bool) []strayProc {
	if len(gone) == 0 {
		return procs
	}
	var out []strayProc
	for _, p := range procs {
		if !gone[p.pid] {
			out = append(out, p)
		}
	}
	return out
}

// sweepOrphanStrays stops, before anything is resumed, every process that belongs
// to a scoped directory under the session root and is not a server — the
// processes an earlier service's sessions started and left behind. At that point
// this driver holds no session, so every one found is one nobody owns; the
// servers themselves were stopped by sweepOrphans just before, and the same rule
// would stop one that survived it.
//
// It runs only with a state directory, for the reason sweepOrphans does: without
// one the root is the OS temp directory, which is not this driver's alone.
func (d *Driver) sweepOrphanStrays() {
	if d.noStartSweep || d.noStraySweep || d.store == nil {
		return
	}
	stopped, left, err := stopStraysSkipping(d.sessionRoot, "", d.spared)
	if err != nil {
		if !errors.Is(err, ErrScanUnsupported) {
			d.say("opencode: the start-up sweep could not list running processes: %v", err)
		}
		return
	}
	d.sayStrays("left running by an earlier service", stopped, left)
}

// sayStrays writes one line per scoped directory for what was stopped and one for
// what would not stop: counts and the directory's name, never a command line.
func (d *Driver) sayStrays(what string, stopped, left []strayProc) {
	for _, g := range groupByDir(stopped) {
		d.say("opencode: stopped %d process(es) a session started that were %s (dir %s)", g.n, what, g.dir)
	}
	for _, g := range groupByDir(left) {
		d.say("opencode: %d process(es) a session started did not stop (dir %s)", g.n, g.dir)
	}
}

type dirCount struct {
	dir string
	n   int
}

// groupByDir counts procs per scoped directory, in name order.
func groupByDir(procs []strayProc) []dirCount {
	counts := map[string]int{}
	for _, p := range procs {
		counts[p.dir]++
	}
	out := make([]dirCount, 0, len(counts))
	for dir, n := range counts {
		out = append(out, dirCount{dir: dir, n: n})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].dir < out[j].dir })
	return out
}
