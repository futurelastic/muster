package nextturn

import (
	"time"
)

// The runtime's own statement of which conversation a session is in (#1020).
//
// A session this service starts already carries `SessionStart` and `Stop`
// hooks that run this binary with the session's own directory, and a sandboxed
// session is granted the box it writes. The hook input names the runtime's
// session id, so the hook can write down what the runtime says it is doing:
// started in A, cleared to B, resumed at A. This is the runtime describing
// itself, not this service inferring a conversation from a title or a date.
//
// The file is written through the box's os.Root with the same atomic replace
// every other spool document uses, so a reader never sees a half-written one.
// It is also the sandbox's to write, like the rest of the box: the reader
// treats every id in it as a name to check, never as a path to trust.

const (
	conversationName     = boxName + "/conversation"
	maxConversationBytes = 8 << 10
	// maxConversationEnded is how many conversations left behind are kept, the
	// newest last. Enough to recognise a recent one after a `/clear` or two,
	// and small enough that a listing reads a known amount of text.
	maxConversationEnded = 16
)

// ConversationReport is what the session's own hooks last reported about its
// conversation. `At` is the time of the report.
type ConversationReport struct {
	First   string    `json:"first"`
	Current string    `json:"current"`
	Ended   []string  `json:"ended,omitempty"`
	At      time.Time `json:"at"`
}

// recordConversation writes the report a `SessionStart` or `Stop` hook carries.
// A sub-agent's context is not the session's, and no session id is no report.
// A malformed earlier report is replaced by this one; the file is advisory and
// this write is the freshest statement the runtime made.
func (s Spool) recordConversation(in HookInput, now time.Time) {
	if (in.Event != "SessionStart" && in.Event != "Stop") || in.AgentID != "" || in.SessionID == "" {
		return
	}
	r, err := s.open()
	if err != nil {
		return
	}
	defer r.Close()
	var rep ConversationReport
	_ = readJSON(r, conversationName, maxConversationBytes, &rep)
	id := in.SessionID
	if rep.First == "" {
		rep.First = id
	}
	if rep.Current != id {
		if rep.Current != "" && !containsID(rep.Ended, rep.Current) {
			rep.Ended = append(rep.Ended, rep.Current)
		}
		rep.Ended = removeID(rep.Ended, id)
		rep.Current = id
	}
	if len(rep.Ended) > maxConversationEnded {
		rep.Ended = rep.Ended[len(rep.Ended)-maxConversationEnded:]
	}
	rep.At = now.UTC()
	_ = writeJSON(r, conversationName, rep)
}

// Conversation is the report the session's hooks last wrote. ok is false when
// there is none that can be read; the reader validates its ids.
func (s Spool) Conversation() (ConversationReport, bool) {
	r, err := s.open()
	if err != nil {
		return ConversationReport{}, false
	}
	defer r.Close()
	var rep ConversationReport
	if err := readJSON(r, conversationName, maxConversationBytes, &rep); err != nil {
		return ConversationReport{}, false
	}
	if rep.Current == "" {
		return ConversationReport{}, false
	}
	return rep, true
}

func containsID(list []string, id string) bool {
	for _, x := range list {
		if x == id {
			return true
		}
	}
	return false
}

func removeID(list []string, id string) []string {
	out := list[:0]
	for _, x := range list {
		if x != id {
			out = append(out, x)
		}
	}
	return out
}
