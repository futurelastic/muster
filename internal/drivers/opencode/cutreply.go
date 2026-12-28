package opencode

import (
	"context"
	"net/url"
	"time"

	fleet "github.com/futurelastic/muster"
)

// muster #992: a turn that was cut because the service ended without a clean stop.
//
// A 1.x runtime that is still being asked about its tool servers (messagingPending)
// writes MessageAbortedError on the turn it is in when that question is cut. A clean
// stop ends such a runtime first, so it writes nothing (muster #840). A crash or a
// kill leaves no moment to: the kernel closes the connection and a runtime that
// outlives the service writes the error. A caller's own abort writes the same bytes
// (measured on 1.19.6), so the message cannot say which it was. The record says it:
//
//   - while the runtime is pending, the record keeps what was asked of it (Asked):
//     the reply that had already ended when it started, and the caller's abort,
//     written BEFORE the abort is sent;
//   - the start that replaces the runtime judges the newest reply once, and records
//     the one it found cut (CutReply), in the same write that drops the pending mark,
//     so later reads and later starts answer the same.
//
// Where the record cannot tell, the turn reads as the runtime stored it.

// abortedErrorName is the error a 1.x runtime stores on a turn that was aborted.
const abortedErrorName = "MessageAbortedError"

// abortPlaceTimeout bounds the read that places a caller's abort; the abort itself
// waits for it.
const abortPlaceTimeout = 2 * time.Second

// askedRecord is what is known of the turns under a runtime recorded as still being
// asked about its tool servers. Absent means not known, never "no abort".
type askedRecord struct {
	// EndedReply is the newest reply when the runtime started, if it had ended by
	// then: nothing this runtime's end does can have cut it.
	EndedReply string `json:"endedReply,omitempty"`
	// Abort is the caller's latest abort. Only the newest reply is ever judged, so
	// an earlier one never needs keeping.
	Abort *recordedAbort `json:"abort,omitempty"`
}

// recordedAbort is which turn a caller's abort ended: the reply that was running,
// and the message of the caller's that the turn answers. Both empty is an abort
// whose turn could not be told.
type recordedAbort struct {
	Reply string `json:"reply,omitempty"`
	Turn  string `json:"turn,omitempty"`
}

// explains reports whether the abort can be why reply n is aborted. It says yes
// wherever it cannot tell, which leaves the turn reading as the runtime stored it.
func (a *recordedAbort) explains(n wireMessageInfo) bool {
	if a == nil {
		return false
	}
	if a.Reply == "" && a.Turn == "" {
		return true
	}
	// A turn can be several replies, and the abort ends whichever is running.
	return n.ParentID == "" || a.Reply == n.ID || a.Turn == n.ParentID
}

// unfinishedReply is a reply the runtime never finished.
func unfinishedReply(n wireMessageInfo) bool {
	return n.Role == "assistant" && n.Error == nil && n.Time.Completed == 0
}

// abortStored is a reply the runtime ended as aborted, whoever asked.
func abortStored(n wireMessageInfo) bool {
	return n.Role == "assistant" && n.Error != nil && n.Error.Name == abortedErrorName
}

// cutByRestart reports whether n, the newest message as a new runtime for rec's
// session holds it, is a reply the end of the service cut. rec is as the earlier
// runtime left it.
func cutByRestart(rec *sessionRecord, n wireMessageInfo) bool {
	// Unfinished already reads interrupted; marking it keeps that true if the
	// error reaches the store later.
	if n.ID == "" || !(unfinishedReply(n) || abortStored(n)) {
		return false
	}
	if n.ID == rec.CutReply {
		return true // an earlier start judged it
	}
	a := rec.Asked
	return a != nil && n.ID != a.EndedReply && !a.Abort.explains(n)
}

// judgeRestart records what a start found: the reply that was cut, and, when the
// new runtime is itself pending, what a later start will judge it by. newest is nil
// for a session with no message. Call it after stampProcess, which says whether the
// new runtime is pending, and before the record is written.
func judgeRestart(rec *sessionRecord, newest *wireMessageInfo) {
	cut := ""
	if newest != nil && cutByRestart(rec, *newest) {
		cut = newest.ID
	}
	rec.CutReply, rec.Asked = cut, nil
	if !rec.toolPending() {
		return
	}
	rec.Asked = &askedRecord{}
	if newest != nil && newest.Role == "assistant" && !unfinishedReply(*newest) {
		rec.Asked.EndedReply = newest.ID
	}
}

// toolPending reports whether the record's runtime had not yet said whether the
// messaging tool connected.
func (r *sessionRecord) toolPending() bool {
	return r.MessagingTool != nil && r.MessagingTool.Reason == messagingPending
}

// newestMessage is the newest message the runtime holds of the session, nil when
// it holds none.
func (d *Driver) newestMessage(ctx context.Context, srv *server, id string) (*wireMessageInfo, error) {
	var msgs []wireMessage
	if err := d.do(ctx, srv, "GET", newestMessagePath(id), nil, &msgs); err != nil || len(msgs) == 0 {
		return nil, err
	}
	return &msgs[0].Info, nil
}

func newestMessagePath(id string) string {
	return "/session/" + url.PathEscape(id) + "/message?limit=1"
}

// cutTurnEnd is how a turn that stopped with the service reads.
func cutTurnEnd() *fleet.TurnEnd {
	return &fleet.TurnEnd{
		Outcome:   "interrupted",
		Reason:    "the service stopped while a turn was running; that turn did not finish",
		Retryable: true,
	}
}

// turnCut is the interrupted turn a just-started (or just-adopted) runtime shows in
// its newest message: the caller's message with no answer, an answer the runtime
// never finished, or the one the record says the restart cut. Nil otherwise.
func turnCut(newest *wireMessageInfo, cutReply string) *fleet.TurnEnd {
	if newest == nil {
		return nil
	}
	if newest.Role == "user" || unfinishedReply(*newest) || (newest.ID == cutReply && abortStored(*newest)) {
		return cutTurnEnd()
	}
	return nil
}

// recordAbort notes which turn a caller's abort is about to end, BEFORE it is sent,
// while the session's runtime is one a later start would judge. A service that ends
// between the two reads it as the caller's abort: they did ask for it.
//
// The caller holds the session's lifecycle lock. Nothing here stops the abort: a
// turn is ended whether or not it can be labelled.
func (d *Driver) recordAbort(ctx context.Context, srv *server, id string) {
	if d.store == nil || d.shared != nil {
		return
	}
	rec := d.store.load(id)
	if rec == nil {
		d.say("opencode: session %s: its record could not be read before an abort; if the service ends without a clean stop, "+
			"the aborted turn may read as cut by the restart", id)
		return
	}
	if rec.Asked == nil {
		return
	}
	// A read of its own, not one shared with a reader that asked earlier. A reply
	// that has already finished stays unplaced: a prompt on the wire may not be in
	// the list yet, and the abort may be ending its turn.
	abort := &recordedAbort{}
	rctx, cancel := context.WithTimeout(ctx, abortPlaceTimeout)
	defer cancel()
	var msgs []wireMessage
	if err := d.exchangeBounded(rctx, srv, "GET", newestMessagePath(id), nil, &msgs, false); err != nil {
		d.say("opencode: session %s: which turn an abort ends could not be read: %v", id, err)
	} else if len(msgs) > 0 {
		switch n := msgs[0].Info; {
		case n.Role == "user":
			abort.Turn = n.ID
		case unfinishedReply(n):
			abort.Reply, abort.Turn = n.ID, n.ParentID
		}
	}
	rec.Asked.Abort = abort
	if err := d.store.write(rec); err != nil {
		d.say("opencode: session %s: could not record that the caller ended its turn: %v; if the service ends without a clean stop, "+
			"that turn may read as cut by the restart", id, err)
	}
}
