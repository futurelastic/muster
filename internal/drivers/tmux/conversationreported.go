package tmux

import (
	"context"
	"path/filepath"
	"time"

	"github.com/futurelastic/muster/internal/nextturn"
)

// Reading the runtime's own hook report of a session's conversation (#1020).
//
// A session this driver starts has `SessionStart` and `Stop` hooks that run
// this service's binary with the session's own directory, and a sandboxed
// session may write that directory's box. The hook input carries the runtime's
// session id, so nextturn records `{first, current, ended, at}` in the box.
// This file is the driver side: find the session's hook directory from its
// start command (the same sessionDirsFor sandbox discovery uses, which survives
// a rename and a restart), read the report, and check every id before it is
// believed.
//
// The box is the confined session's to write, so it may name any UUID. An id
// is accepted only when it is UUID-shaped and names a record inside this
// session's own working-directory record folder (recordPathWithin). The one
// new effect is that such a report could make the address lookup list a session
// as holding another conversation from the same directory; that session can
// already read and write that directory, so it is accepted and stated here.

// hookReportSource labels an answer the session's own hook report gave, in the
// evidence of a ConversationRef. The wire Source stays `derived` (a closed set
// older peers decode strictly, conversationprocess.go says why).
const hookReportSource = "the session's own hook report"

// maxReportedEnded is how many ended ids from a report are kept. nextturn keeps
// the last 16; this bound also protects the reader from a box written by hand.
const maxReportedEnded = 16

// conversationReport is a validated hook report.
type conversationReport struct {
	first   string
	current string
	ended   []string
	at      time.Time
}

// supersedes reports whether r, whose current conversation is different from
// id, says id is one the session has left behind.
func (r conversationReport) supersedes(id string) bool {
	return r.current != "" && id != "" && id != r.current &&
		(id == r.first || containsString(r.ended, id))
}

// reportAllowed reports whether a validated report may be believed for a
// retired conversation id. For a conversation retired when the pane's process
// was replaced, the report belongs to the process now running only when its
// time is not before that process's start time; when the start time cannot be
// measured, the report is refused until it is newer than the moment the
// replacement was noticed. A same-process move refuses a report at or before
// the event that retired the conversation.
func (s *conversationStore) reportAllowed(r conversationReport, retired []string, retiredAt map[string]conversationRetirement, process processGeneration) bool {
	if !containsString(retired, r.current) {
		return true
	}
	ret, known := retiredAt[r.current]
	if !known || ret.at.IsZero() {
		return true
	}
	if ret.replaced {
		if start, ok := s.currentProcessStart(process); ok {
			return !r.at.Before(start)
		}
	}
	return r.at.After(ret.at)
}

// currentProcessStart is the start time of the process now in the pane, using
// one already measured or asking the OS only now, when a report names a retired
// conversation (#1020). ok is false when no start time can be measured.
func (s *conversationStore) currentProcessStart(process processGeneration) (time.Time, bool) {
	if !process.startedAt.IsZero() {
		return process.startedAt, true
	}
	if s.processStarted == nil || process.pid <= 0 {
		return time.Time{}, false
	}
	at, err := s.processStarted(process.pid)
	if err != nil || at.IsZero() {
		return time.Time{}, false
	}
	return at, true
}

// readConversationReport reads the session's own hook report and validates
// every id in it. ok is false when there is no source, no readable report, or
// the report's current id is not a UUID naming a file inside this session's
// record folder.
func (s *conversationStore) readConversationReport(key conversationKey, cwd, name string, pid int) (conversationReport, bool) {
	if s == nil || s.reported == nil {
		return conversationReport{}, false
	}
	raw, ok := s.reported(key, cwd, name, pid)
	if !ok {
		return conversationReport{}, false
	}
	if !uuidShaped(raw.Current) {
		return conversationReport{}, false
	}
	if _, ok := s.recordPathWithin(cwd, raw.Current); !ok {
		return conversationReport{}, false
	}
	rep := conversationReport{current: raw.Current, at: raw.At}
	valid := func(id string) bool {
		if !uuidShaped(id) {
			return false
		}
		_, ok := s.recordPathWithin(cwd, id)
		return ok
	}
	if valid(raw.First) {
		rep.first = raw.First
	}
	for _, id := range raw.Ended {
		if id == raw.Current || !valid(id) || containsString(rep.ended, id) {
			continue
		}
		rep.ended = append(rep.ended, id)
	}
	if len(rep.ended) > maxReportedEnded {
		rep.ended = rep.ended[len(rep.ended)-maxReportedEnded:]
	}
	return rep, true
}

// reportedConversation locates the session's hook directory through its start
// command and reads its report. A run not seen before may run the multiplexer,
// so the caller gives it a bounded context and never holds d.mu or d.sandboxMu.
// The directory is keyed on the pane and checked against the run's created
// time and pid in sessionDirsFor, so a replacement in the same pane is a new
// run.
func (d *Driver) reportedConversation(ctx context.Context, key conversationKey, cwd, name string, pid int) (nextturn.ConversationReport, bool) {
	root := d.nextTurnRoot()
	if root == "" {
		return nextturn.ConversationReport{}, false
	}
	row := paneRow{session: name, name: name, paneID: key.pane, cwd: cwd, pid: pid, created: key.created}
	dirs := d.sessionDirsFor(ctx, []paneRow{row}, nil)
	m, known := dirs[key.pane]
	if !known {
		return nextturn.ConversationReport{}, false
	}
	for _, id := range m.hooked {
		if rep, ok := (nextturn.Spool{Dir: filepath.Join(root, id)}).Conversation(); ok {
			return rep, true
		}
	}
	return nextturn.ConversationReport{}, false
}

// attachReportedConversation wires the driver's own hook-report reader into the
// conversation store after options are applied.
func (d *Driver) attachReportedConversation() {
	if d.conversations == nil {
		return
	}
	d.conversations.now = d.now
	d.conversations.processStarted = func(pid int) (time.Time, error) {
		ctx, cancel := d.bounded(context.Background())
		defer cancel()
		return d.processStartedAt(ctx, pid)
	}
	d.conversations.reported = func(key conversationKey, cwd, name string, pid int) (nextturn.ConversationReport, bool) {
		ctx, cancel := d.bounded(context.Background())
		defer cancel()
		return d.reportedConversation(ctx, key, cwd, name, pid)
	}
}

// reportedConversationFor is the validated report for one session, for the
// intent overlays that must not contradict a /clear the report saw.
func (d *Driver) reportedConversationFor(key conversationKey, cwd, name string, pid int) (conversationReport, bool) {
	if d.conversations == nil {
		return conversationReport{}, false
	}
	return d.conversations.readConversationReport(key, cwd, name, pid)
}
