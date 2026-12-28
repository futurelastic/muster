package tmux

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

// Which transcript line a delivery became, on this runtime (muster #738).
//
// Nothing can be attached to a message here, so the proof is taken from the line
// that this delivery's own submit produced: the time of its `enqueue` line,
// which the message's entry repeats, or the id of its `user` line when it was
// not queued. The text is never the proof alone: two senders send the same
// words.
//
// The rule every path keeps: no sender is better than a wrong one. A write whose
// line cannot be picked out with certainty stays unproven, and an entry with its
// words reads `unknown`.

var _ driver.DeliveryLinker = (*Driver)(nil)

// SetDeliveryLinks implements driver.DeliveryLinker. Set before the driver takes
// a call; without it nothing is linked and no send behaves differently.
func (d *Driver) SetDeliveryLinks(l driver.DeliveryLinks) { d.links = l }

// linkSendTimeSlack is how far a message's own send time may sit from the
// `enqueue` line it was queued by.
const linkSendTimeSlack = 50 * time.Millisecond

// linkCommandWait is how long proveLink waits for the line of a slash command
// that opens a conversation (see proveLink).
const linkCommandWait = time.Second

// linkText is the hash a link keeps of a text on this runtime: of the form both
// the submit and the read compare.
func linkText(text string) string {
	return driver.LinkTextSHA256(normalizeTranscriptText(text))
}

// linkRun names one run of a session: its pane and that pane's start, which a
// rename keeps.
func linkRun(target *paneRow) string {
	return target.paneID + "@" + strconv.FormatInt(target.created.Unix(), 10)
}

// linkWrite is one write's link while the call that makes it runs. The zero value
// links nothing.
type linkWrite struct {
	link driver.DeliveryLink
	// src is the conversation's transcript and the place in it that was taken
	// before the write; zero when the conversation could not be named.
	src transcriptSource
	// existed says the file was there before the write.
	existed bool
}

// linkSource names the conversation a write goes into. It differs from
// resolveTranscriptSource in one case: a conversation whose file the runtime has
// not written yet, which is every first message of a session and the first after
// a /clear. The live process record still names it, and its place is the start.
func (d *Driver) linkSource(ctx context.Context, ref fleet.SessionRef, target *paneRow) (src transcriptSource, conv string, existed bool) {
	if src, ok := d.resolveTranscriptSource(ctx, ref, target); ok {
		return src, conversationOfPath(src.path), true
	}
	return d.unresolvedLinkSource(ctx, ref, target)
}

// unresolvedLinkSource is linkSource for a session whose transcript did not
// resolve: the file its runtime will write, as its own process names it.
func (d *Driver) unresolvedLinkSource(ctx context.Context, ref fleet.SessionRef, target *paneRow) (src transcriptSource, conv string, existed bool) {
	if d.conversations == nil {
		return transcriptSource{}, "", false
	}
	live, ok := d.resolveLiveProcessSessionID(ctx, ref, target)
	if !ok {
		return transcriptSource{}, "", false
	}
	p, ok := d.conversations.recordPathWithin(target.cwd, live.sessionID)
	if !ok {
		return transcriptSource{}, "", false
	}
	info, err := os.Stat(p)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return transcriptSource{path: p, evidence: live.evidence}, live.sessionID, false
	case err != nil:
		return transcriptSource{}, "", false
	}
	return transcriptSource{path: p, offset: info.Size(), evidence: live.evidence}, live.sessionID, true
}

func conversationOfPath(path string) string {
	return strings.TrimSuffix(filepath.Base(path), ".jsonl")
}

// newLink stores the link of a text about to be written, before it is written.
// delivery is the audit id of the call that asked for it, empty for a write no
// call asked for. The write is in flight until the caller settles it
// (settleLink).
func (d *Driver) newLink(ctx context.Context, ref fleet.SessionRef, target *paneRow, text, delivery string, labelled bool) linkWrite {
	if d.links == nil || target == nil {
		return linkWrite{}
	}
	src, conv, existed := d.linkSource(ctx, ref, target)
	return d.newLinkAt(ref, target, src, conv, existed, text, delivery, labelled)
}

// newLinkAt is newLink for a caller that has already found the file.
func (d *Driver) newLinkAt(ref fleet.SessionRef, target *paneRow, src transcriptSource, conv string, existed bool, text, delivery string, labelled bool) linkWrite {
	if d.links == nil || target == nil {
		return linkWrite{}
	}
	w := linkWrite{src: src, existed: existed, link: driver.DeliveryLink{
		Delivery:     delivery,
		Runtime:      d.runtime,
		Session:      ref.ID,
		Conversation: conv,
		Run:          linkRun(target),
		TextSHA256:   linkText(text),
		Labelled:     labelled,
		Written:      d.now(),
	}}
	w.link.ID = d.links.PutLink(w.link)
	d.trackLink(w)
	return w
}

// paneLabelAdded reports whether paneLabelled put a label line on text.
func paneLabelAdded(text string, opts driver.SendOptions) bool {
	if driver.FromLine(opts.From, opts.ReplyNumber) != "" {
		return true
	}
	name := driver.PersonName(opts.Person)
	return name != "" && strings.HasPrefix(text, personPrefix+name+"]\n")
}

// linkByID is the stored link of an earlier write into this session run.
func (d *Driver) linkByID(id string, target *paneRow) (driver.DeliveryLink, bool) {
	if d.links == nil || id == "" {
		return driver.DeliveryLink{}, false
	}
	for _, l := range d.links.Links("", linkRun(target)) {
		if l.ID == id {
			return l, true
		}
	}
	return driver.DeliveryLink{}, false
}

// resumeLink is the link of the text a resume is about to submit: the write's
// own, which keeps the sender who made it. Called just before the submit key. A
// resume by another sender makes the link name nobody, for good; a text with no
// link gets none.
func (d *Driver) resumeLink(ctx context.Context, ref fleet.SessionRef, target *paneRow, linkID, delivery string) linkWrite {
	l, ok := d.linkByID(linkID, target)
	if !ok {
		return linkWrite{}
	}
	src, conv, existed := d.linkSource(ctx, ref, target)
	if conv != "" {
		l.Conversation = conv
	}
	if delivery != "" && !d.links.SameSender(l.Delivery, delivery) {
		l.Mixed = true
	}
	d.links.PutLink(l)
	w := linkWrite{link: l, src: src, existed: existed}
	d.trackLink(w)
	return w
}

// dropLink ends a link: its text was discarded or replaced, or nothing was ever
// written.
func (d *Driver) dropLink(id string) {
	if d.links != nil && id != "" {
		d.links.RemoveLink(id)
	}
}

// keepLink notes which link belongs to a text this driver still remembers, so a
// later resume, discard or replace finds it.
func (d *Driver) keepLink(id, cwd, text, linkID string) {
	if linkID == "" {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	changed := false
	if rec, ok := d.stranded[id]; ok && rec.Cwd == cwd && rec.Text == text {
		rec.LinkID, changed = linkID, true
		d.stranded[id] = rec
	}
	for i, t := range d.tombstones[id] {
		if t.Provisional && t.Cwd == cwd && t.Text == text {
			d.tombstones[id][i].LinkID, changed = linkID, true
		}
	}
	if changed {
		d.saveStrandedLocked()
	}
}

// linkShownBy is the link of the text the composer shows, by the same proof that
// lets it be cleared; empty when nothing proves whose it is.
func (d *Driver) linkShownBy(id, cwd, pending string, sc screen) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if rec, ok := d.stranded[id]; ok && rec.Cwd == cwd && recordProves(rec, pending, sc) {
		return rec.LinkID
	}
	if t, ok := d.provingTombstoneLocked(id, cwd, pending, sc); ok {
		return t.LinkID
	}
	return ""
}

// linkLineProof is one transcript line that could be a delivery's own.
type linkLineProof struct {
	message string
	sentAt  time.Time
}

// linkCandidates reads a transcript from offset for the lines that could be the
// one a write produced: a new `enqueue` with its text, or a new `user` line with
// its text that no such `enqueue` explains. A slash command's line is its `user`
// line or, for one the runtime runs itself, the echo (muster #881). since is
// the moment before the write: nothing sent earlier is a candidate, so a message
// somebody queued before the write is not taken for this one.
func linkCandidates(path string, offset int64, sha string, since time.Time) []linkLineProof {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return nil
	}
	since = since.Truncate(time.Millisecond) // the runtime writes milliseconds
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), recordLineLimit)
	var out []linkLineProof
	var queued []time.Time
	for sc.Scan() {
		kind, text, source, ok := extractTranscriptCandidate(sc.Bytes())
		if !ok || linkText(text) != sha {
			continue
		}
		var l struct {
			UUID      json.RawMessage `json:"uuid"`
			Timestamp json.RawMessage `json:"timestamp"`
			SentAtMs  json.RawMessage `json:"sentAtMs"`
			Run       json.RawMessage `json:"commandRun"`
		}
		if json.Unmarshal(sc.Bytes(), &l) != nil {
			continue
		}
		// The result of a command the runtime ran names it too, and the record
		// serves the echo alone: counted, it would be a second fitting line.
		if kind == "command" && !jsonAbsent(l.Run) {
			continue
		}
		at := rawTime(l.Timestamp)
		if at.IsZero() || at.Before(since) {
			continue
		}
		if kind == "queue-operation" {
			queued = append(queued, at)
			out = append(out, linkLineProof{sentAt: at})
			continue
		}
		sent := rawMillis(l.SentAtMs)
		switch {
		case sent.IsZero() && source == "queued":
			continue // out of the queue, and nothing says when it went in
		case !sent.IsZero() && (sent.Before(since) || nearAny(sent, queued)):
			continue // queued before this write, or the enqueue already counted
		}
		out = append(out, linkLineProof{message: rawString(l.UUID)})
	}
	if sc.Err() != nil {
		return nil // could not read it all: nothing is certain
	}
	return out
}

func rawTime(raw json.RawMessage) time.Time {
	t, err := time.Parse(time.RFC3339Nano, rawString(raw))
	if err != nil {
		return time.Time{}
	}
	return t
}

func rawMillis(raw json.RawMessage) time.Time {
	var ms int64
	if json.Unmarshal(raw, &ms) != nil || ms <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms)
}

func nearAny(t time.Time, all []time.Time) bool {
	for _, a := range all {
		if t.Sub(a).Abs() <= linkSendTimeSlack {
			return true
		}
	}
	return false
}

// proveLink looks for the line a submitted write became and, when exactly one can
// be it, keeps it on the link. Called once a write was not rejected: the line is
// the proof, so it is also looked for when the delivery's outcome is unknown. It
// never changes the receipt.
//
// It waits for that line in one case only: the conversation had no file before
// the write, so a submit confirmed by the screen can be ahead of the file. The
// wait holds the session's composer lock, so it ends early for a caller waiting
// with priority, and leaves the receipt time to get back. A slash command is
// waited for more briefly: some write no line at all.
func (d *Driver) proveLink(ctx context.Context, ref fleet.SessionRef, w linkWrite, text string) {
	if w.link.ID == "" || w.link.Conversation == "" || w.link.Mixed {
		return
	}
	found := linkCandidates(w.src.path, w.src.offset, w.link.TextSHA256, w.link.Written)
	if len(found) == 0 && !w.existed {
		wait := submitConfirmWindow
		if leadingCommand(text) != "" {
			wait = linkCommandWait
		}
		end := d.now().Add(wait)
		for len(found) == 0 && d.now().Before(end) && !d.preempted(ref.ID) {
			if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < confirmReserve {
				break
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(submitConfirmInterval):
			}
			found = linkCandidates(w.src.path, w.src.offset, w.link.TextSHA256, w.link.Written)
		}
	}
	if len(found) != 1 {
		return
	}
	// A late copy: an earlier write of the same words that was never pinned to a
	// line may be what has just arrived.
	for _, old := range d.links.Links(w.link.Conversation, w.link.Run) {
		if old.ID != w.link.ID && old.Runtime == d.runtime && !old.Proven() && old.TextSHA256 == w.link.TextSHA256 &&
			w.link.Written.Sub(old.Written) < tombstoneRetention && !d.links.SameSender(old.Delivery, w.link.Delivery) {
			return
		}
	}
	w.link.Message, w.link.SentAt = found[0].message, found[0].sentAt
	d.links.PutLink(w.link)
}

// recLinks is what a record read judges a conversation's user entries by.
type recLinks struct {
	conv, run string
	links     []driver.DeliveryLink
	same      func(a, b string) bool

	// hold says where a read must stop short of size; load reads the links.
	// The read calls hold first and load after it: a send that finishes between
	// the two has stored its proof before the links are read.
	hold func(size int64) (int64, bool)
	load func() []driver.DeliveryLink

	// probe makes this a search for the entry of a write in flight and nothing
	// else; hit is the link it found one for.
	probe []linkFlight
	hit   string
}

// end is how much of a file of size bytes a read may serve.
func (ls *recLinks) end(size int64) int64 {
	if ls != nil && ls.hold != nil {
		if at, held := ls.hold(size); held {
			return at
		}
	}
	return size
}

// read fetches the links, once end has been asked.
func (ls *recLinks) read() {
	if ls != nil && ls.load != nil {
		ls.links = ls.load()
	}
}

func (d *Driver) recordLinksOf(path string, target *paneRow) *recLinks {
	if d.links == nil {
		return nil
	}
	ls := &recLinks{conv: conversationOfPath(path), run: linkRun(target), same: d.links.SameSender}
	ls.hold = d.holdAt(path)
	ls.load = func() []driver.DeliveryLink {
		var out []driver.DeliveryLink
		for _, l := range d.links.Links(ls.conv, ls.run) {
			if l.Runtime == d.runtime {
				out = append(out, l)
			}
		}
		return out
	}
	return ls
}

// holdAt is the hold of reads of one conversation file.
func (d *Driver) holdAt(path string) func(int64) (int64, bool) {
	return func(size int64) (int64, bool) { return d.linkHorizon(path, size) }
}

// judge marks the text entry of one user line. ts is the line's own time, which
// for a message the runtime absorbed mid-turn is when it was sent.
func (ls *recLinks) judge(e *recEnvelope, ts time.Time, entries []recEntry) {
	var msg *fleet.RecordMessage
	for i := range entries {
		m := &entries[i].msg
		if entries[i].kind == recMessage && m.Kind == fleet.RecordKindText && m.Role == fleet.RecordRoleUser {
			msg = m
			break
		}
	}
	if msg == nil || (len(ls.links) == 0 && ls.probe == nil) {
		return
	}
	// The text is judged whole, before the entry's own cut.
	var full, uuid string
	var sent time.Time
	switch e.Type {
	case "user":
		full, uuid, sent = userText(e.Message.Content), rawString(e.UUID), rawMillis(e.SentAtMs)
	case "system":
		full, uuid = rawString(e.Content), rawString(e.UUID)
	case "attachment":
		full, sent = e.Attachment.prompt, rawTime(e.Attachment.timestamp)
	default:
		return
	}
	// A slash command is recorded as markup; what was sent is the command.
	if line, ok := typedCommand(full); ok {
		full = line
	}
	sha := linkText(full)

	if ls.probe != nil {
		for _, f := range ls.probe {
			if f.sha == sha && !ts.Before(f.written.Truncate(time.Millisecond)) {
				ls.hit = f.id
				return
			}
		}
		return
	}

	var proven *driver.DeliveryLink
	for i := range ls.links {
		l := &ls.links[i]
		if l.TextSHA256 != sha || !l.Proven() || l.Conversation != ls.conv {
			continue
		}
		byID := l.Message != "" && l.Message == uuid
		byTime := !l.SentAt.IsZero() && !sent.IsZero() && sent.Sub(l.SentAt).Abs() <= linkSendTimeSlack
		if !byID && !byTime {
			continue
		}
		if proven == nil {
			proven = l
			continue
		}
		if !ls.same(proven.Delivery, l.Delivery) {
			msg.Sender = &fleet.RecordSender{Kind: fleet.SenderUnknown}
			return
		}
	}
	if proven != nil {
		if proven.Delivery == "" {
			return // delivered by no call this service recorded
		}
		msg.Delivery = proven.Delivery
		if proven.Labelled {
			msg.LabelLine = labelLineOf(msg.Text)
		}
		return
	}
	for _, l := range ls.links {
		if l.TextSHA256 == sha && !l.Proven() && !ts.Before(l.Written.Truncate(time.Millisecond)) &&
			ts.Sub(l.Written) < tombstoneRetention {
			msg.Sender = &fleet.RecordSender{Kind: fleet.SenderUnknown}
			return
		}
	}
}

// userText is every text block of a user line, whole.
func userText(c recContent) string {
	if c.isStr {
		return c.str
	}
	var parts []string
	for _, b := range c.blocks {
		if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n\n")
}

// labelLineOf is the label line of an entry the service labelled: the first line
// after any empty line and the runtime's paste wrapper.
func labelLineOf(text string) string {
	for {
		text = strings.TrimLeft(text, " \t\r\n")
		loc := pastedContentOpenTag.FindStringIndex(text)
		if loc == nil || loc[0] != 0 {
			break
		}
		text = text[loc[1]:]
	}
	line, _, _ := strings.Cut(text, "\n")
	return strings.TrimRight(line, "\r")
}

// composerMayTake reports whether a send with opts could still write into this
// screen. False only where the composer gate refuses whatever else it knows: a
// menu, a composer that cannot be read whole, or one holding text on a send that
// may neither finish nor replace it.
func composerMayTake(sc screen, opts driver.SendOptions) bool {
	if awaitingSelection(sc) {
		return false
	}
	pending, state := composerText(sc)
	if state == composerClipped {
		return false
	}
	return state != composerFound || pending == "" || opts.ResumeIfStranded || opts.ReplaceIfStranded
}
