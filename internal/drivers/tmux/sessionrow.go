package tmux

// The cheap way to one session's record (muster #688).
//
// A content read is polled, and most polls find nothing new, so what finds the
// session is most of what a poll costs. Two things it did are not needed: a
// listing of every session to find one, then a second one to learn the pid the
// first had already reported; and a `ps` to learn a start time this driver had
// already measured for the same process.
//
// Neither shortcut answers "no". A read that cannot use one takes the full path,
// which is the only place "no such session" is said from.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/telemetry"
)

// sessionRow reads the one row a full listing carries for session id, by naming
// it, on the server that holds it. It asks in the order a full listing is
// merged in: the service's own server, then the default one while that still
// holds sessions.
//
// ok=false is not an answer about the session. It means only that this read did
// not produce its row, for any reason, and the caller lists everything.
// defaultUnread says the default server was asked and did not answer, so that
// listing should not wait on it again (muster #857).
func (d *Driver) sessionRow(ctx context.Context, def driver.PassReason, id string) (row paneRow, ok, defaultUnread bool) {
	// ':' splits a target into session and window, and no session name holds
	// one; a reserved name is not a session (muster #617).
	if id == "" || strings.ContainsAny(id, ":\r\n") || reservedSignInName(id) {
		return paneRow{}, false, false
	}
	start := time.Now()
	row, ok, defaultUnread = d.sessionRowByServer(ctx, id)
	if ok {
		// It is a pass, for one row and no screen, filed under who asked (#730).
		took := time.Since(start)
		d.metrics.ObservePanes(telemetry.KindLoop, loopPass, "", took, false, 0)
		d.metrics.ObservePanes(telemetry.KindLoop, loopPassReason, string(driver.PassReasonOf(ctx, def)), took, false, 0)
	}
	return row, ok, defaultUnread
}

func (d *Driver) sessionRowByServer(ctx context.Context, id string) (row paneRow, ok, defaultUnread bool) {
	if d.server == "" {
		row, err := d.sessionRowOn(ctx, id)
		return row, err == nil, false
	}
	row, err := d.sessionRowOn(pinnedToServer(ctx, tagNamed), id)
	if err == nil {
		return row, true, false
	}
	// The default server is asked only when the service's own said it has no
	// such session: a server that did not answer may hold the name, and its
	// session is the one the name means.
	if !noSuchTarget(err) || d.def.drained.Load() {
		return paneRow{}, false, false
	}
	row, err = d.sessionRowOn(pinnedToServer(ctx, tagDefault), id)
	if err != nil {
		return paneRow{}, false, !noSuchTarget(err)
	}
	return row, true, false
}

// errNotThatSession is a targeted read that answered about something else.
var errNotThatSession = errors.New("tmux: the targeted listing did not return the session asked for")

// sessionRowOn is sessionRow on the server ctx is tagged for.
func (d *Driver) sessionRowOn(ctx context.Context, id string) (paneRow, error) {
	nonce := d.nonce()
	sep, end := nonce+"F", nonce+"R"
	listCtx, cancel := defaultReadContext(ctx)
	defer cancel()
	// "=name:" is exactly that session's current window, and the filter its
	// active pane.
	seq := d.idSeq()
	mux := d.muxNameFor(id) // muster #873
	out, err := d.run(listCtx, d.bin, "list-panes", "-t", "="+mux+":", "-f", activePaneOnly, "-F", d.rowFormat(sep, end))
	if err != nil {
		return paneRow{}, err
	}
	rows, err := parseRows(string(out), sep, end)
	if err != nil {
		return paneRow{}, err
	}
	if len(rows) != 1 || rows[0].session != mux {
		return paneRow{}, errNotThatSession
	}
	if serverTagOf(ctx) == tagDefault {
		rows[0].paneID = qualifyDefaultPane(rows[0].paneID)
	}
	// muster #873: a session a listing would first give an id is left to one.
	if d.resolveIDs(ctx, rows, idPass{seq: seq}) || rows[0].session != id {
		return paneRow{}, errNotThatSession
	}
	return rows[0], nil
}

// noSuchTarget reports whether err is the multiplexer saying the server it was
// asked has no session by that name, or no server or session at all.
func noSuchTarget(err error) bool {
	if noSessionsListed(err) {
		return true
	}
	const absent = "can't find session"
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return strings.Contains(string(exitErr.Stderr), absent)
	}
	return strings.Contains(err.Error(), absent)
}

// rememberedSource is resolveTranscriptSource answered from what the driver
// already holds, with no `ps`: the conversation store's answer for this pane,
// established against this process at a start time measured then, which the
// runtime's per-process record still names, under that start time.
//
// It is the rule a listing reports the conversation by (muster #203), and a
// `/clear` — a new conversation id in the same process — is handled as a listing
// handles it: the store drops the old answer and establishes the new one, once.
// Anything it cannot read makes this decline. target must be a row read by this
// same call: its pid is what says the process is still the pane's.
func (d *Driver) rememberedSource(ctx context.Context, ref fleet.SessionRef, target *paneRow) (transcriptSource, bool) {
	if d.conversations == nil || target.dead || target.pid <= 0 {
		return transcriptSource{}, false
	}
	live := d.liveConversationSource(ctx, target.pid, target.cwd)
	if live.peek == nil {
		return transcriptSource{}, false
	}
	key := conversationKey{pane: target.paneID, created: target.created}
	conv, startedAt, ok := d.conversations.remembered(key, target.pid)
	if !ok {
		return transcriptSource{}, false
	}
	rec, ok := live.peek()
	if !ok || !rec.startedAt.Equal(startedAt) {
		return transcriptSource{}, false
	}
	if rec.id != conv.ID {
		d.counters.incr(counterTranscriptCacheStaleAfterClear)
		d.conversations.lookup(key, target.cwd, target.muxName(), target.created, processGeneration{pid: target.pid}, live)
		conv, startedAt, ok = d.conversations.remembered(key, target.pid)
		if !ok || rec.id != conv.ID || !rec.startedAt.Equal(startedAt) {
			return transcriptSource{}, false
		}
	}
	p := d.conversations.recordPath(target.cwd, conv.ID)
	info, err := os.Stat(p)
	if err != nil {
		return transcriptSource{}, false
	}
	return transcriptSource{
		path:     p,
		offset:   info.Size(),
		evidence: fmt.Sprintf("record-root lookup (%s): %s", conv.Source, conv.Evidence),
	}, true
}

// liveProcessSessionOfRow is resolveLiveProcessSessionID for a row this same
// call just listed, so it lists nothing again. The per-process record is read
// first and the OS is asked only when there is one worth corroborating.
func (d *Driver) liveProcessSessionOfRow(ctx context.Context, target *paneRow) (liveProcessIdentity, bool) {
	if d.processSessionsRoot == "" || target.dead {
		return liveProcessIdentity{}, false
	}
	if target.pid <= 0 {
		d.counters.incr(counterProcessIdentityUnresolved)
		return liveProcessIdentity{}, false
	}
	rec, why := d.processRecordFor(target.pid, target.cwd)
	if why != "" {
		return liveProcessIdentity{}, false
	}
	startedAt, err := d.processStartedAt(ctx, target.pid)
	if err != nil {
		d.counters.incr(counterProcessIdentityUnresolved)
		return liveProcessIdentity{}, false
	}
	live, why := corroborateProcessRecord(rec, ProcessIdentity{PID: target.pid, StartedAt: startedAt})
	return live, why == ""
}
