package tmux

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/nextturn"
)

// Locating the runtime's own record of a conversation.
//
// # Why this is the first source here that is not an echo
//
// Everything else this driver reports comes, in the end, from the screen the
// runtime chose to paint. When the runtime is the thing that is wrong, every
// one of those readings is wrong together and none of them disagrees — 51 of 52
// sessions read healthy on a machine whose account was refusing all work.
//
// The runtime writes a conversation record for its own purposes, unasked. That
// makes it an independent witness, and being able to say WHICH record belongs
// to a session is worth having before anything ever opens one.
//
// # What the store looks like, measured rather than assumed
//
// One directory per working directory, one file per conversation, the file
// named for the identifier the runtime filed it under. Measured across 545
// records in 58 directories: 518 carry a title record and 516 carry it as the
// very first line. The title's value is the session NAME — the string this
// driver itself passed on the command line at creation (see naming.go and
// claudeCodeCommand). So for anything this service created, matching is not
// inference about the world; it is reading our own input back out of a file
// somebody else wrote.
//
// # Why the name is not enough on its own
//
// Session names are REUSED here by convention: the same name is given to the
// same kind of work every time it starts. In the same measurement, 39
// (directory, name) pairs appeared more than once and one name appeared on 27
// records. A name match alone would confidently return the wrong conversation,
// increasingly often as the store grows.
//
// The tiebreak is not a heuristic. A conversation runs INSIDE the session, so a
// record created before the session existed cannot be that session's — those
// candidates are impossible, not merely unlikely. Measured over 13 live
// sessions: 11 names were unique, 2 were ambiguous with three candidates each,
// and after eliminating the impossible, 12 resolved and one refused. No wrong
// answers.
//
// What is deliberately NOT done is breaking a remaining tie by taking the most
// recently written record. It would have been right in both ambiguous cases
// above, and it is exactly the move this work exists to prevent: a guess shaped
// like a reading, right often enough that nobody checks it.
//
// # Dates come from the record's content, never from the filesystem
//
// The first timestamped line in a file was measured equal to that file's
// creation on every sample, INCLUDING resumed conversations — a resume opens a
// new record and does not copy older timestamps into it. Reading the date out
// of the content rather than out of file metadata also survives any copy,
// restore or file-sync that rewrites mtimes, which is the same reason
// SessionEnvironment records what it read instead of pointing at a file.
//
// # A create that opts out of remote control is unresolvable BY NAME, permanently
//
// claudeCodeCommand passes the session name to the runtime only inside the
// remote-control branch. A session created with remote control explicitly
// disabled is given no name, writes no title record, and can never be found by
// a name-keyed lookup — not "not yet", ever. That coupling is load-bearing
// here. Changing it changes what a create does, which belongs with capturing
// the identifier at creation rather than with reading it afterwards.
//
// # An answer is remembered for one run of the pane's process (#202)
//
// A pane outlives the process in it. A relaunch inside the same multiplexer
// session leaves the pane, its creation time and the session's name as they
// were, so a memo keyed on those alone served the previous process's
// conversation for as long as the service ran — with evidence still claiming a
// "verified same process generation" for a pid that no longer existed. The memo
// now carries the process it was established against (processGeneration) and is
// dropped when a read presents a different one.
//
// Dropping it is not enough by itself: the name still points at the record the
// session's FIRST process titled, so the fallback derivation would read the same
// id straight back one listing later. The ids that replaced runs held are kept
// (conversationMemo.retired) and a name-derived answer that names one of them is
// set aside; the new process's own record then answers, or, until it exists, no
// one does and the answer is unknown.
//
// The limit, stated because it is real: what is kept is in memory. A replacement
// that happened before the service started was never observed, has nothing to
// retire, and is answered as a session that was never replaced would be.
//
// # ...and for one conversation inside that run (#203)
//
// The process is not the only thing that changes under a pane. The runtime can
// start a new conversation inside the SAME process (`/clear`): the pid and its
// start time stay exactly as they were, so nothing above can notice, and only the
// `sessionId` in the runtime's per-process record moves. A memo hit therefore
// reads that record (regeneratedUnderSameProcess) — a file read, no `ps` — and
// treats a record that carries the start time the memo was established against
// and names another conversation as the answer having ended, the same as a
// replaced process: the id is retired and the lookup answers afresh.
//
// The choice this makes, since it was a choice: one small file open per session
// per listing, against accepting a bounded staleness. A listing is still a
// constant number of subprocess spawns; what it gains is one file read per
// session, and an answer that is wrong for no longer than one listing.
//
// The limit: an answer established without a start time (from the name alone,
// while the record was unusable) was never tied to a process instant, so the
// check has nothing to corroborate a changed record against and leaves it be.
//
// # Two cases the name cannot answer, and what answers them (#182)
//
// A RESUMED session continues a record that began before the session did, so
// the date rule above rules out exactly the right record. And a session with no
// name has no title to match. Both are answered by the runtime's own
// per-process record instead (conversationprocess.go), corroborated by process
// start time. This derivation stays as the fallback, and is still asked when a
// per-process record is usable, because two sources that disagree are reported
// rather than reconciled by choosing one.

const (
	// recordScanLines bounds how far into a record this driver reads. The
	// title is the first line and the first timestamp lands within a
	// handful; a bound keeps a huge conversation from being parsed to find
	// two fields near its top.
	recordScanLines = 64

	// recordLineLimit bounds one line. A single record can carry a whole
	// pasted file, and an unbounded reader here would pull it into memory on
	// a path that runs on every listing.
	recordLineLimit = 1 << 20

	// recordDateSlack absorbs the disagreement between the multiplexer's
	// second-granularity creation time and the runtime's own millisecond
	// stamp. Deliberately small: it only has to cover rounding, and every
	// millisecond of it is a millisecond in which an impossible candidate is
	// treated as possible.
	recordDateSlack = 2 * time.Second
)

// recordEntry is what one record file says about itself near its top.
type recordEntry struct {
	// id is the runtime's identifier, taken from the record's own content
	// rather than from the file name — the same content-over-metadata rule
	// the dates follow. A file that carries no identifier is not a
	// candidate for anything.
	id string
	// title is the session name the runtime recorded for this conversation.
	title string
	// began is the first timestamp in the file; zero when it carries none,
	// which means the record cannot be dated and therefore cannot be ruled
	// out — and, on its own, cannot be told apart from any other record, so
	// it never resolves (#671). The runtime writes the title lines first and
	// the first dated line later, so entryFor does NOT keep an entry whose
	// began is zero as the file's final answer: it remembers what the read was
	// taken from and repeats it once the file changes, so the date is picked
	// up as soon as it is written without re-reading an unchanged file (#691).
	began time.Time
}

// usable reports whether this entry can name a candidate at all: it carries the
// identifier and the title. The date is deliberately not required — a record
// with a title but no dated line yet is a candidate before the line arrives
// (#671) — but on its own it is undated and cannot resolve (derive).
func (e recordEntry) usable() bool { return e.id != "" && e.title != "" }

// conversationKey identifies a session for memoisation purposes.
//
// Keyed on the PANE and its creation time, never on the session name: a rename
// changes the name while the title already written into the record is immutable
// history, so a name-keyed memo would lose an identifier it had already
// established at exactly the moment the name changed. Creation time is in the
// key because pane ids reset when the multiplexer restarts, and §5.4's rule
// that an id alone is not identity applies to our own cache first.
type conversationKey struct {
	pane    string
	created time.Time
}

// processGeneration is which run of which process a conversation answer was
// established against (#202). The key above names the PANE, and a pane outlives
// the process in it: a recovery tool that relaunches the runtime inside the same
// multiplexer session leaves the pane, its creation time and the session name
// exactly as they were while the conversation changes underneath them. The pid
// is what the multiplexer reports about the pane's process on every read, at no
// cost; startedAt is what tells a recycled pid from the same process, and costs
// a `ps` — so it is carried only when some caller already paid for it.
type processGeneration struct {
	pid       int
	startedAt time.Time // zero when nobody measured it
}

// replacedBy reports whether now is provably a different process than g. Where
// either side is unknown it is not: a pid the multiplexer could not report, or a
// start time nobody measured, is an absence of evidence and never a change —
// treating it as one would blank a sound answer every time a read came back thin.
func (g processGeneration) replacedBy(now processGeneration) bool {
	if g.pid <= 0 || now.pid <= 0 {
		return false
	}
	if g.pid != now.pid {
		return true
	}
	return !g.startedAt.IsZero() && !now.startedAt.IsZero() && !g.startedAt.Equal(now.startedAt)
}

// conversationMemo is everything the store remembers about one pane's session.
type conversationMemo struct {
	// process is the run ref was established against.
	process processGeneration
	// ref is the last SUCCESS, nil when there is none for the current run.
	ref *fleet.ConversationRef
	// retired lists the conversations that runs since replaced held. The
	// name-and-date derivation reads the record the session's FIRST process
	// titled, and after a replacement that record still exists, still carries
	// the session's name and still looks like the only candidate — it is the
	// previous run's answer, not this one's, and reading it back would re-serve
	// the very id the memo was just dropped for, one listing later.
	retired []string
	// retiredAt is the time a report naming that conversation would have to
	// be newer than to bring it back for a replacement process. An id with no
	// entry has no known retirement moment and a report for it is believed;
	// that is the same stated limit as a process replaced while the service
	// was down.
	retiredAt map[string]time.Time
	// reportedAt is the time of the hook report last believed for ref. It is
	// the baseline a replacement process's retirement is set against, so a
	// report the new process wrote at start is not refused for arriving
	// before the read that noticed the replacement.
	reportedAt time.Time
}

// recordFingerprint is what an incomplete read is remembered against: the size
// and modification time of the file when it was read. The runtime only appends,
// so either one moving means the file changed under the read; neither moving
// means reading it again could only find the same top lines, so the miss is
// reused without opening anything (#691).
type recordFingerprint struct {
	size    int64
	modTime time.Time
}

// recordScan is one read of a record file's top, with what it was read from and
// how far it got.
type recordScan struct {
	entry recordEntry
	// from is the fingerprint of the file this read started from.
	from recordFingerprint
	// atLineBound is true when the scan stopped because it had read
	// recordScanLines lines rather than because the file ended. The runtime
	// writes the title first and only appends, so those lines never change: an
	// incomplete read at the line bound can never be completed by growth and is
	// the file's answer for the life of the store (#691).
	atLineBound bool
}

// complete reports whether the read found everything the scan looks for —
// identifier, title and first date — so the entry cannot change and is kept
// whatever the file does.
func (r recordScan) complete() bool { return r.entry.usable() && !r.entry.began.IsZero() }

// settled reports whether this read is the file's final answer and must never be
// repeated: it is complete, or it consumed the whole scan window without
// completing, which appending cannot undo because the title is written first
// (#691).
func (r recordScan) settled() bool { return r.complete() || r.atLineBound }

// cachedEntry is one remembered read of a record file.
type cachedEntry struct {
	entry recordEntry
	// settled is true when the read is the file's final answer and is never
	// repeated — see recordScan.settled. It says nothing about whether the
	// entry is usable; a settled miss carries the zero entry.
	settled bool
	// from is where an unsettled read was taken from, so it is repeated only
	// once the file no longer matches it (#671). Zero for a settled read.
	from recordFingerprint
}

// recordDirFor encodes a working directory the way the runtime's store does:
// every character that is not a letter or a digit becomes a separator.
//
// The encoding is lossy and this driver never inverts it — it only ever asks
// "which directory would this working directory be recorded in". If the
// runtime's own encoding ever drifts from this one, the failure is a lookup
// that finds no directory and says so, not a lookup that finds the wrong one.
func recordDirFor(cwd string) string {
	var b strings.Builder
	for _, r := range cwd {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			b.WriteRune('-')
		}
	}
	return b.String()
}

// conversationStore reads and remembers what record files say about themselves.
//
// Its own mutex, not the driver's: this does file I/O, and holding the lock
// that guards every session's observed state while reading a directory would
// make a listing wait on a disk.
type conversationStore struct {
	root string

	// reported is the session's own hook report (#1020), optional like the
	// other sources. Set by the driver; nil is "no such source". It is called
	// outside the lock because locating the session's spool may run the
	// multiplexer.
	reported func(key conversationKey, cwd, name string, pid int) (nextturn.ConversationReport, bool)
	// now is the clock retirement times are recorded from; nil is time.Now.
	now func() time.Time

	mu sync.Mutex
	// entries remembers per FILE what its top lines said and how final that
	// answer is — see cachedEntry. A read that found the identifier, the title
	// and the first date is the file's answer for good: the runtime writes
	// those lines first and only appends, so they never change (#691). A read
	// that did not is kept only against the fingerprint it was taken from, and
	// repeated once the file moves — the title lines arrive before the dated
	// line, so a read landing between them is not the file's final answer and
	// is not kept as one (#671). A read that consumed the whole scan window
	// without those lines never can be completed by growth, so its miss is
	// final too — the thousands of old untitled records #691 names are read
	// once, not on every listing.
	entries map[string]cachedEntry
	// memo remembers per SESSION, and only successes. A failure must be
	// retried: the record for a session created moments ago has not been
	// written yet, and caching "no" would make that permanent. A success is
	// remembered for one run of the pane's process, not for the life of the
	// pane (#202) — see processGeneration.
	memo map[conversationKey]conversationMemo
}

func newConversationStore(root string) *conversationStore {
	return &conversationStore{
		root:    root,
		entries: map[string]cachedEntry{},
		memo:    map[conversationKey]conversationMemo{},
	}
}

// lookup answers for one session, and returns nil only when there is nothing to
// look in — which is "nobody looked", not "nothing was found".
//
// process is the run of the pane's process the caller is asking about, and a
// remembered answer is served only while it is still the run the answer was
// established against (#202). A different run drops the memo and answers afresh:
// the old id is never served for a process that did not exist when it was
// established, and never re-derived from the session's name either, because the
// name still points at the record the previous run titled.
//
// live is the runtime's per-process record as a second source (#182), or the
// zero value when there is none to ask — in which case this is the
// name-and-date derivation alone, exactly as it was before that source existed.
// Its full read (ask) is used only on a cache miss; its cheap one (peek) is used
// on a hit, to notice the runtime starting a new conversation inside the same
// process (#203). Neither is ever called while the store's lock is held.
func (s *conversationStore) lookup(key conversationKey, cwd, name string, started time.Time, process processGeneration, live liveConversationSource) *fleet.ConversationRef {
	if s == nil || s.root == "" {
		return nil
	}
	s.mu.Lock()
	memo := s.memo[key]
	var served *fleet.ConversationRef
	var servedProcess processGeneration
	if memo.ref != nil {
		if !memo.process.replacedBy(process) {
			if memo.process.pid <= 0 && process.pid > 0 {
				// Established when the pane's pid was unknown; adopt the one
				// that is known now, so a later replacement is noticed.
				memo.process = process
				s.memo[key] = memo
			}
			served, servedProcess = memo.ref, memo.process
		} else {
			// Established against a process that is no longer the pane's.
			retireLocked(&memo, memo.ref.ID, memo.reportedAt, time.Time{})
			memo.ref = nil
			memo.reportedAt = time.Time{}
			s.memo[key] = memo
		}
	}
	retired := cloneStrings(memo.retired)
	retiredAt := copyTimes(memo.retiredAt)
	s.mu.Unlock()

	var report conversationReport
	var reportOK, reportTried bool
	loadReport := func() {
		if reportTried {
			return
		}
		reportTried = true
		report, reportOK = s.readConversationReport(key, cwd, name, process.pid)
		if reportOK && !reportAllowed(report, retired, retiredAt) {
			reportOK = false
		}
	}

	if served != nil {
		drop := false
		var dropAt time.Time
		peekedSame := false
		if live.peek != nil && !servedProcess.startedAt.IsZero() {
			if rec, ok := live.peek(); ok && rec.id != "" && rec.startedAt.Equal(servedProcess.startedAt) {
				if rec.id != served.ID {
					drop = true
					dropAt = s.clock()
				} else {
					peekedSame = true
				}
			}
		}
		if !drop && !peekedSame {
			loadReport()
			if reportOK {
				if report.supersedes(served.ID) {
					drop = true
					dropAt = report.at
				} else if report.current == served.ID {
					s.noteReported(key, served, report.at)
				}
			}
		}
		if !drop {
			return served
		}
		// The process is the one the answer was established against and it has
		// moved to another conversation (#203), or the session's own report says
		// it has (#1020). Drop the answer exactly as a replaced process would,
		// unless a concurrent lookup already has: what is dropped is the answer
		// this call saw, never a newer one.
		s.mu.Lock()
		cur := s.memo[key]
		if cur.ref != nil && cur.ref != served {
			newer := cur.ref
			s.mu.Unlock()
			return newer
		}
		if cur.ref == served {
			retireLocked(&cur, served.ID, dropAt, s.clock())
			cur.ref = nil
			cur.reportedAt = time.Time{}
			s.memo[key] = cur
		}
		retired = cloneStrings(cur.retired)
		retiredAt = copyTimes(cur.retiredAt)
		s.mu.Unlock()
		if reportOK && !reportAllowed(report, retired, retiredAt) {
			reportOK = false
		}
	}

	ref := s.derive(cwd, name, started)
	if ref.Known && containsString(retired, ref.ID) {
		ref = fleet.UnresolvedConversation(fmt.Sprintf(
			"the record carrying this session's name is conversation %s, which a process since replaced in this session held; "+
				"it is no evidence about the process running now", ref.ID))
	}
	loadReport()
	if ref.Known && reportOK && report.supersedes(ref.ID) {
		ref = fleet.UnresolvedConversation(fmt.Sprintf(
			"the record carrying this session's name is conversation %s, which the session's own hook reports it has since left for %s",
			ref.ID, report.current))
	}
	var lv liveConversation
	liveAsked := live.ask != nil
	if liveAsked {
		lv = live.ask()
		if lv.id != "" {
			// #180 L5, applied at the point the per-process id is first
			// used: it is about to name a file, so it must name one inside
			// the record root. The reader already refuses anything that is
			// not UUID-shaped; this is the check that does not depend on
			// that one staying in front of it.
			if _, ok := s.recordPathWithin(cwd, lv.id); !ok {
				lv = liveConversation{evidence: "the per-process record's conversation id would resolve to a file outside the record root"}
			}
		}
	}
	reportUsed := false
	if lv.id == "" && reportOK {
		ev := "the session's own hooks last reported this conversation"
		if liveAsked && lv.evidence != "" {
			ev += "; the per-process record was not used: " + lv.evidence
		}
		lv = liveConversation{id: report.current, evidence: ev, source: hookReportSource}
		reportUsed = true
	}
	if liveAsked || reportUsed {
		ref = reconcileConversation(ref, lv)
	}
	if ref != nil && ref.Known {
		if process.startedAt.IsZero() {
			process.startedAt = lv.startedAt
		}
		s.mu.Lock()
		cur := s.memo[key]
		cur.process, cur.ref = process, ref
		cur.reportedAt = time.Time{}
		if reportOK && report.current == ref.ID {
			cur.reportedAt = report.at
			cur.retired = removeString(cur.retired, ref.ID)
			delete(cur.retiredAt, ref.ID)
		}
		s.memo[key] = cur
		s.mu.Unlock()
	}
	return ref
}

// clock is the store's retirement-time clock.
func (s *conversationStore) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// noteReported keeps the time of a report that agreed with a served answer, so
// a later replacement is judged against the report the replaced process had
// already given, not against the moment the replacement was noticed.
func (s *conversationStore) noteReported(key conversationKey, ref *fleet.ConversationRef, at time.Time) {
	if at.IsZero() {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := s.memo[key]
	if cur.ref != ref || !at.After(cur.reportedAt) {
		return
	}
	cur.reportedAt = at
	s.memo[key] = cur
}

// retireLocked records that id is no longer the current conversation. at is
// the report time that retired it; fallback is used when there is none.
// Caller holds s.mu.
func retireLocked(m *conversationMemo, id string, at, fallback time.Time) {
	m.retired = appendUnique(m.retired, id)
	if at.IsZero() {
		at = fallback
	}
	if at.IsZero() {
		return
	}
	if m.retiredAt == nil {
		m.retiredAt = map[string]time.Time{}
	}
	if old, ok := m.retiredAt[id]; !ok || at.After(old) {
		m.retiredAt[id] = at
	}
}

func cloneStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	return append([]string(nil), in...)
}

func copyTimes(in map[string]time.Time) map[string]time.Time {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]time.Time, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func removeString(list []string, v string) []string {
	out := list[:0]
	for _, x := range list {
		if x != v {
			out = append(out, x)
		}
	}
	return out
}

// remembered returns the conversation held for key and the start time of the
// process it was established against, when that process is pid and its start
// time was measured (muster #688). Anything less is not remembered: the caller
// asks again. It reads nothing and changes nothing.
func (s *conversationStore) remembered(key conversationKey, pid int) (*fleet.ConversationRef, time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	memo := s.memo[key]
	if memo.ref == nil || memo.process.pid != pid || memo.process.startedAt.IsZero() {
		return nil, time.Time{}, false
	}
	return memo.ref, memo.process.startedAt, true
}

// held is the answer remembered for a session, or nil.
func (s *conversationStore) held(key conversationKey) *fleet.ConversationRef {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.memo[key].ref
}

// noteStart records the start time of the process a held answer belongs to,
// measured by a caller that found the live process naming that same
// conversation (muster #688). An answer derived before the runtime had written
// its per-process record holds none, and a lookup that hits never adds one, so
// without this every later read would pay a `ps` to learn it again.
func (s *conversationStore) noteStart(key conversationKey, ref *fleet.ConversationRef, process processGeneration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	memo := s.memo[key]
	if memo.ref != ref || memo.process.pid != process.pid || !memo.process.startedAt.IsZero() {
		return
	}
	memo.process.startedAt = process.startedAt
	s.memo[key] = memo
}

// regeneratedUnderSameProcess reports whether the runtime has started a new
// conversation inside the process a remembered answer was established against
// (#203) — `/clear` is the ordinary way. The process does not move when that
// happens, so the process comparison in lookup cannot see it: the pid and its
// start time are exactly what they were, and only the `sessionId` in the
// runtime's per-process record changes.
//
// It is a file read and nothing else: no `ps`, no subprocess, so a listing over a
// whole fleet is still a constant number of spawns. What lets it do without the
// OS is that the memo already holds the start time the answer was corroborated
// against and the record carries its own. A record whose start time is that one
// is this process's own record; a record with any other start time was written by
// another process generation, and says nothing about this answer either way.
//
// Everything short of that is absence of evidence and answers "no": no source, no
// start time held (an answer established from the name alone was never tied to a
// process instant, and asking for one costs the `ps` this refuses to spend), a
// record that cannot be read or does not name this session's process. The same
// stance as replacedBy — treating a thin read as a change would trade a stale
// answer for an intermittent unknown one.
func (s *conversationStore) regeneratedUnderSameProcess(held *fleet.ConversationRef, process processGeneration, live liveConversationSource) bool {
	if live.peek == nil || held == nil || process.startedAt.IsZero() {
		return false
	}
	rec, ok := live.peek()
	if !ok || rec.id == "" || rec.id == held.ID {
		return false
	}
	return rec.startedAt.Equal(process.startedAt)
}

func appendUnique(list []string, v string) []string {
	if containsString(list, v) {
		return list
	}
	return append(list, v)
}

func containsString(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func (s *conversationStore) derive(cwd, name string, started time.Time) *fleet.ConversationRef {
	dir := filepath.Join(s.root, recordDirFor(cwd))
	files, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return fleet.UnresolvedConversation(
				"the runtime has recorded nothing for this session's working directory")
		}
		// A directory that exists and cannot be read is a different fact
		// from one that does not exist, and flattening the two would tell a
		// caller a session has no record when in truth nobody could look.
		return fleet.UnresolvedConversation(
			fmt.Sprintf("the record directory for this session's working directory could not be read: %v", err))
	}

	var candidates []recordEntry
	for _, f := range files {
		if f.IsDir() || !strings.HasSuffix(f.Name(), ".jsonl") {
			continue
		}
		entry, ok := s.entryFor(filepath.Join(dir, f.Name()))
		if !ok || entry.title != name {
			continue
		}
		candidates = append(candidates, entry)
	}
	if len(candidates) == 0 {
		return fleet.UnresolvedConversation(
			"no record in this session's working directory carries this session's name; " +
				"a record not written yet, and one written under another name, read the same from here")
	}

	// Eliminate the impossible: a conversation runs inside the session, so a
	// record that existed before the session did belongs to something else.
	// A record carrying no timestamp cannot be dated and so cannot be ruled
	// out — being unable to date it is not evidence against it, and it stays
	// a candidate so that an ambiguity is counted rather than hidden. What it
	// must NOT do is win: undated means it cannot be told apart from any other
	// record, so a lone undated candidate is unknown, never a resolution
	// (#671).
	var possible []recordEntry
	for _, c := range candidates {
		if c.began.IsZero() || !c.began.Before(started.Add(-recordDateSlack)) {
			possible = append(possible, c)
		}
	}
	ruledOut := len(candidates) - len(possible)

	switch {
	case len(possible) == 0:
		return fleet.UnresolvedConversation(fmt.Sprintf(
			"all %d records carrying this session's name were created before this session existed, "+
				"so none of them can be its own", len(candidates)))
	case len(possible) > 1:
		return fleet.UnresolvedConversation(fmt.Sprintf(
			"%d records carrying this session's name could each be this conversation; "+
				"choosing one of them would be a guess, and a guess is what this field exists to avoid",
			len(possible)))
	case possible[0].began.IsZero():
		return fleet.UnresolvedConversation(
			"the only record carrying this session's name carries no date, so it cannot be told apart " +
				"from any other record this session could have written; an undated record is unknown, not this session's")
	case ruledOut > 0:
		return fleet.ResolvedConversation(possible[0].id, fleet.ConversationDerived, fmt.Sprintf(
			"the only record carrying this session's name that the session could have written; "+
				"%d others were ruled out as older than the session itself", ruledOut))
	default:
		return fleet.ResolvedConversation(possible[0].id, fleet.ConversationDerived,
			"the only record in this session's working directory carrying the name this service gave the session")
	}
}

// recordPath reconstructs the path a resolved conversation identifier lives
// at, without re-walking the directory: every record file this store has
// ever opened was already named for its own `sessionId` (readRecordEntry's
// `entry.id`), so a caller holding a resolved fleet.ConversationRef can ask
// for the same file directly instead of re-deriving it (#56).
func (s *conversationStore) recordPath(cwd, id string) string {
	if p, ok := s.recordPathWithin(cwd, id); ok {
		return p
	}
	// #180 L5: never a path outside the record root, whatever id holds.
	return filepath.Join(s.root, "invalid-record-id.jsonl")
}

// recordPathWithin is recordPath that says whether the path it built is one
// this store may open (#182). An identifier is one file's name: it must not
// be empty, must not be a path element that means somewhere else, and must
// not carry a separator that would turn it into a path of its own — which
// would name a file in ANOTHER working directory's records without ever
// leaving the record root, so checking the root alone does not catch it.
func (s *conversationStore) recordPathWithin(cwd, id string) (string, bool) {
	if id == "" || id == "." || id == ".." || strings.ContainsAny(id, `/\`) {
		return "", false
	}
	p := filepath.Join(s.root, recordDirFor(cwd), id+".jsonl")
	if rel, err := filepath.Rel(s.root, p); err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return p, true
}

// entryFor answers what one record file says about itself, remembering the
// answer so a listing does not open a file it has already read.
//
// What is remembered, and for how long, is the whole of #691. The runtime only
// appends, and it writes the title lines first and the first dated line later
// (#671); derive asks this for every record in a working directory, on every
// listing, for every session there. Before #691 an incomplete read was never
// kept, so a directory of records that will never get a title was parsed again
// and again — a start-up reconcile that took 554 s on a machine with 3,605
// untitled records, and held every write off with `reason=reconciling` until it
// finished. A read is kept when reading again cannot change it: it is complete
// (those first lines never change), or it consumed the whole scan window
// without finding them (appending cannot put a title back among lines already
// written). Any other incomplete read is remembered only against the file it
// was taken from and repeated once size or modification time moves, which keeps
// #671's behaviour — a read that landed before the first dated line is picked
// up as soon as that line is written.
func (s *conversationStore) entryFor(path string) (recordEntry, bool) {
	s.mu.Lock()
	hit, cached := s.entries[path]
	s.mu.Unlock()

	if cached && (hit.settled || recordUnchanged(path, hit.from)) {
		return hit.entry, hit.entry.usable()
	}

	read := readRecordEntryAt(path)
	remember := cachedEntry{entry: read.entry}
	if read.settled() {
		remember.settled = true
	} else {
		remember.from = read.from
	}
	s.mu.Lock()
	s.entries[path] = remember
	s.mu.Unlock()
	return read.entry, read.entry.usable()
}

// recordUnchanged reports whether the file is still the one an incomplete read
// was taken from: same size and same modification time. Reading it again could
// only find the same top lines, so a miss matching its fingerprint is reused
// without opening anything (#691).
func recordUnchanged(path string, from recordFingerprint) bool {
	fi, err := os.Stat(path)
	if err != nil {
		return false
	}
	return fi.Size() == from.size && fi.ModTime().Equal(from.modTime)
}

// openConversationRecord opens one record file for reading; a variable so a test
// can count the opens a listing performs (#691), the way openRecord does for
// usage records.
var openConversationRecord = os.Open

// readRecordEntryAt reads the top of one record file, returning what it found,
// the fingerprint it was read from, and whether it stopped at the end of the
// file or at the scan bound.
//
// It reads what the record SAYS — identifier, title, first timestamp — and
// nothing else. No message content is parsed, and none is kept: this whole path
// answers "which record" without ever answering "what is in it".
func readRecordEntryAt(path string) recordScan {
	f, err := openConversationRecord(path)
	if err != nil {
		return recordScan{}
	}
	defer f.Close()

	// The fingerprint comes from the open handle BEFORE any line is read, so it
	// describes the file this read started from. A write landing during the
	// scan leaves a newer size on disk that no longer matches, so the next
	// listing reads again rather than serving a half-read entry as final.
	var from recordFingerprint
	if fi, err := f.Stat(); err == nil {
		from = recordFingerprint{size: fi.Size(), modTime: fi.ModTime()}
	}

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), recordLineLimit)

	var entry recordEntry
	lines := 0
	for ; lines < recordScanLines && sc.Scan(); lines++ {
		var line struct {
			Type        string `json:"type"`
			SessionID   string `json:"sessionId"`
			CustomTitle string `json:"customTitle"`
			Timestamp   string `json:"timestamp"`
		}
		if err := json.Unmarshal(sc.Bytes(), &line); err != nil {
			// A torn or half-written line near the top is not a reason to
			// discard the file: the runtime appends, and the reader may
			// have arrived mid-write.
			continue
		}
		if entry.id == "" && line.SessionID != "" {
			entry.id = line.SessionID
		}
		if entry.title == "" && line.Type == "custom-title" {
			entry.title = line.CustomTitle
		}
		if entry.began.IsZero() && line.Timestamp != "" {
			if ts, err := time.Parse(time.RFC3339Nano, line.Timestamp); err == nil {
				entry.began = ts
			}
		}
		if entry.usable() && !entry.began.IsZero() {
			break
		}
	}
	return recordScan{entry: entry, from: from, atLineBound: lines == recordScanLines}
}

// readRecordEntry is readRecordEntryAt's plain form for a caller that only needs
// the entry and whether it carries the identifier and the title — the compat
// harness's E-NAME check reads a transcript once and has no cache to keep.
func readRecordEntry(path string) (recordEntry, bool) {
	r := readRecordEntryAt(path)
	return r.entry, r.entry.usable()
}
