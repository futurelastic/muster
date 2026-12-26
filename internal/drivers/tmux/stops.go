package tmux

// What became of the turn that took a message (muster #718, docs/adr/718): this
// driver's half.
//
// Two things are read, and neither is the screen's word that a turn is over.
// The transcript says what the session was given and what the model answered.
// The session's own `Stop` hook (internal/nextturn) says that a turn ended and
// how many helpers it left running. The hook's record is written before the row
// that closes the turn, and a failed or interrupted turn has none.
//
// What the engine writes, measured with testdata/stops:
//
//   - a message that opens a turn is a `user` row, also one that was queued while
//     the last answer was being written. One that joins a running turn is a
//     `queued_command` attachment, whose time is when it was queued;
//   - a helper that ends opens a turn by itself, with a `user` row of origin
//     `task-notification`;
//   - a refused request is an assistant row marked as an API error;
//   - two messages that were both queued are two rows and get one answer.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
	"github.com/futurelastic/muster/internal/nextturn"
)

var _ driver.StopPoller = (*Driver)(nil)

const (
	// stopStartGrace is how long a new session may take to run its first hook
	// before its hooks count as switched off.
	stopStartGrace = time.Minute
	// stopReadLimit is the most of a transcript one pass reads for one message;
	// the next pass goes on from there.
	stopReadLimit = 64 << 20
	// stopRowsKept is how many row ids are remembered, to know a row that is
	// written twice (muster #851).
	stopRowsKept = 32
)

// Why a message's turn has no answer to give.
const (
	noAnswerShared    = "the session's answer was also for a message of somebody else"
	noAnswerJoined    = "the message joined a turn that was already working on something else"
	noAnswerHelper    = "another turn began before the session was done with this one"
	noAnswerNoText    = "the session wrote no answer"
	noAnswerFailed    = "the turn failed"
	noAnswerReplaced  = "the conversation was replaced before the session answered"
	noAnswerLimited   = "the turn is stopped at a usage limit"
	noStopHook        = "this session was started without the hook that says when a turn ends (before this service had it, or not by this service): only its close is told"
	noStopHookRan     = "hooks are switched off in this session's settings, so nothing says when a turn ends: only its close is told"
	noStopTranscript  = "this session keeps no transcript this service can read: only its close is told"
	noStopHookSetting = "this service has no binary for a session's hooks to run, or no state directory: only a session's close is told"
)

// stopOutcome is how the newest request to the model in a window went.
type stopOutcome string

const (
	outcomeAnswer stopOutcome = "answer"
	outcomeFailed stopOutcome = "failed"
	outcomeLimit  stopOutcome = "limit"
)

// stopScan is a watch's place in a transcript and what it has seen there. It is
// kept by the service between passes.
type stopScan struct {
	// Run is the run of the session this was read under. When another one takes
	// over, the helpers of the last are gone: Restarted is when that was seen.
	Run       string    `json:"run,omitempty"`
	Restarted time.Time `json:"restarted,omitzero"`
	Path      string    `json:"path,omitempty"`
	Offset    int64     `json:"offset,omitempty"`
	// Next is another transcript the session was on at the last pass.
	Next string   `json:"next,omitempty"`
	Rows []string `json:"rows,omitempty"`

	// Group is what the session was given since the model last answered.
	Group stopGroup `json:"group,omitzero"`
	// Model is the time of that answer.
	Model time.Time `json:"model,omitzero"`

	// Seen is that the message is in the conversation, and Outcome, empty until the
	// model or a refusal answered it, the newest one in its window, at At.
	Seen    bool        `json:"seen,omitempty"`
	Outcome stopOutcome `json:"outcome,omitempty"`
	At      time.Time   `json:"at,omitzero"`
	Limited bool        `json:"limited,omitempty"`
	// Asks is that this answer called a tool, so the turn goes on, and Over that
	// the row that closes a turn followed it.
	Asks bool `json:"asks,omitempty"`
	Over bool `json:"over,omitempty"`
	// Closed is when the window ended, before the turn did or after.
	Closed time.Time `json:"closed,omitzero"`
	// Lost is that the conversation was replaced with the message unanswered.
	Lost bool `json:"lost,omitempty"`

	// Text is the last model text in the window, of the message TextOf, and
	// None why it may not be given to the sender.
	Text   string `json:"text,omitempty"`
	Cut    bool   `json:"cut,omitempty"`
	TextOf string `json:"textOf,omitempty"`
	None   string `json:"none,omitempty"`
}

// stopGroup is what the session was given between two answers of the model.
type stopGroup struct {
	// Mine is that the watched message is in it, and MineOpens that it opened a
	// turn instead of joining one.
	Mine      bool `json:"mine,omitempty"`
	MineOpens bool `json:"mineOpens,omitempty"`
	// Session and Person are that another session's or a person's message is.
	Session bool `json:"session,omitempty"`
	Person  bool `json:"person,omitempty"`
	// Joined is that a message joined the running turn, the sender's own too.
	Joined bool `json:"joined,omitempty"`
	// Opens is when the first message in it opened a turn, and Command when a
	// slash command did that may yet turn out to be the engine's own.
	Opens   time.Time `json:"opens,omitzero"`
	Command time.Time `json:"command,omitzero"`
}

// stopRow is a transcript line as this reads it.
type stopRow struct {
	Type              string        `json:"type"`
	Subtype           string        `json:"subtype"`
	UUID              string        `json:"uuid"`
	Timestamp         time.Time     `json:"timestamp"`
	IsSidechain       bool          `json:"isSidechain"`
	IsMeta            bool          `json:"isMeta"`
	IsCompactSummary  bool          `json:"isCompactSummary"`
	IsAPIErrorMessage bool          `json:"isApiErrorMessage"`
	Error             string        `json:"error"`
	PromptSource      string        `json:"promptSource"`
	Attachment        recAttachment `json:"attachment"`
	Origin            struct {
		Kind string `json:"kind"`
	} `json:"origin"`
	Message struct {
		ID      string     `json:"id"`
		Model   string     `json:"model"`
		Content recContent `json:"content"`
	} `json:"message"`
}

// text is a row's own text, and tool that it carries a tool's call or result.
func (r *stopRow) text() (text string, tool bool) {
	c := r.Message.Content
	if c.isStr {
		return c.str, false
	}
	var parts []string
	for _, b := range c.blocks {
		switch b.Type {
		case "text":
			if b.Text != "" {
				parts = append(parts, b.Text)
			}
		case "tool_use", "tool_result":
			tool = true
		}
	}
	return strings.Join(parts, "\n\n"), tool
}

// fromLinePattern is the line driver.FromLine opens a session's message with.
var fromLinePattern = regexp.MustCompile(`^\[from(?: #([0-9]{1,18}))?: [^\]\n]*\](?:\n|$)`)

// stopReading reads one watch's transcript.
type stopReading struct {
	*stopScan
	number int
	own    []int
	stops  []nextturn.StopRecord
}

// given notes a message the session was given at at. opens is that it opens a
// turn.
func (r *stopReading) given(text string, at time.Time, opens bool) {
	if at := pastedContentOpenTag.FindStringIndex(text); at != nil && strings.TrimSpace(text[:at[0]]) == "" {
		text = strings.TrimSpace(text[at[1]:]) // a long message is kept in a wrapper
	}
	m := fromLinePattern.FindStringSubmatch(text)
	number := 0
	if m != nil {
		number, _ = strconv.Atoi(m[1])
	}
	g := &r.Group
	switch {
	case number == r.number:
		g.Mine, r.Seen = true, true
		g.MineOpens = g.MineOpens || opens
	case number != 0 && slices.Contains(r.own, number):
	case m != nil:
		g.Session = true
	default:
		g.Person = true
	}
	if !opens {
		g.Joined = true
	} else if g.Opens.IsZero() {
		g.Opens = at
	}
}

// row takes one line of the transcript.
func (r *stopReading) row(line []byte) {
	var row stopRow
	if json.Unmarshal(line, &row) != nil || row.IsSidechain {
		return
	}
	if id := row.UUID; id != "" {
		id = id[:min(8, len(id))]
		if slices.Contains(r.Rows, id) {
			return
		}
		r.Rows = append(r.Rows, id)
		r.Rows = r.Rows[max(0, len(r.Rows)-stopRowsKept):]
	}
	text, tool := row.text()
	switch row.Type {
	case "assistant":
		switch {
		case row.IsAPIErrorMessage && row.Error == "rate_limit":
			r.answered(row.Timestamp, outcomeLimit, false)
		case row.IsAPIErrorMessage:
			r.answered(row.Timestamp, outcomeFailed, false)
		case row.Message.Model != "" && row.Message.Model != "<synthetic>":
			r.answered(row.Timestamp, outcomeAnswer, tool)
			r.say(row.Message.ID, text)
		}
	case "user":
		r.user(&row, text, tool)
	case "attachment":
		a := row.Attachment
		if a.typ == "queued_command" && a.promptOK && a.origin != "task-notification" && a.commandMode != "task-notification" {
			r.given(a.prompt, row.Timestamp, false)
		}
	case "system":
		if row.Subtype == "turn_duration" {
			r.Over = true
		}
	}
}

func (r *stopReading) user(row *stopRow, text string, tool bool) {
	switch {
	case row.IsMeta:
		if batch, ok := nextturn.HandedOver(text); ok {
			for _, msg := range batch {
				r.given(msg, row.Timestamp, true)
			}
		}
	case tool, row.IsCompactSummary, row.Origin.Kind == "task-notification", row.PromptSource == "system":
		// The session's own doing.
	case strings.HasPrefix(text, "<local-command-"):
		// What a command of the engine's own printed: it asks the model nothing.
		r.Group.Command = time.Time{}
	case strings.HasPrefix(text, "<command-"):
		r.Group.Command = row.Timestamp
	case strings.HasPrefix(text, "[Request interrupted by user"),
		strings.HasPrefix(text, "<system-reminder>"), strings.HasPrefix(text, "<user-prompt-submit-hook>"):
	default:
		r.given(text, row.Timestamp, true)
	}
}

// answered takes an answer of the model, or a refusal, at at: what the session was
// given before it now has its place, in the window, at its start or after it.
// asks is that the answer calls a tool.
func (r *stopReading) answered(at time.Time, outcome stopOutcome, asks bool) {
	g, last := r.Group, r.Model
	r.Group, r.Model = stopGroup{}, at
	if g.Opens.IsZero() && !g.Command.IsZero() {
		g.Opens, g.Person = g.Command, true
	}
	if g.Opens.IsZero() && g.Joined && !last.IsZero() && r.ended(last, at, false) {
		// The turn had ended, so it joined none.
		g.Opens, g.MineOpens = at, g.Mine
	}
	opens := !g.Opens.IsZero()
	switch {
	case r.Outcome == "" && !g.Mine:
		return
	case !r.Closed.IsZero():
		return
	case r.Outcome == "" && (g.Session || g.Person):
		r.None = noAnswerShared
	case r.Outcome == "" && !g.MineOpens:
		r.None = noAnswerJoined
	case r.Outcome == "":
	case opens && r.Outcome != outcomeLimit:
		r.close(g.Opens)
		return
	case g.Session, g.Person && !opens:
		r.None = noAnswerShared
	}
	r.Outcome, r.At, r.Asks, r.Over = outcome, at, asks, false
	r.Limited = r.Limited || outcome == outcomeLimit
}

// say keeps text as the window's last. The engine writes one message in several
// rows, one for each of its blocks.
func (r *stopReading) say(message, text string) {
	if text == "" || r.Outcome == "" || !r.Closed.IsZero() {
		return
	}
	if message != "" && message == r.TextOf {
		if r.Cut {
			return
		}
		text = r.Text + "\n\n" + text
	}
	a := driver.NewStopAnswer(text)
	r.Text, r.Cut, r.TextOf = a.Text, a.Truncated, message
}

// close ends the window at at. Its answer stands when the turn had ended by then
// with no helper running.
func (r *stopReading) close(at time.Time) {
	r.Closed = at
	if r.None == "" && r.Outcome == outcomeAnswer && (r.Asks || !r.done(at)) {
		r.None = noAnswerHelper
	}
}

// ended reports whether a turn ended from from on and before to, all of it or,
// with handover, up to messages it was then handed.
func (r *stopReading) ended(from, to time.Time, handover bool) bool {
	return slices.ContainsFunc(r.stops, func(s nextturn.StopRecord) bool {
		return !s.At.Before(from) && s.At.Before(to) && (handover || !s.Handover)
	})
}

// done reports whether the session said, after the window's last answer and by to,
// that no helper of its was running. An engine that does not list them never does.
func (r *stopReading) done(to time.Time) bool {
	return slices.ContainsFunc(r.stops, func(s nextturn.StopRecord) bool {
		return s.TasksKnown && s.Running == 0 && !s.At.Before(r.At) && !s.At.After(to) &&
			(!s.Handover || !r.Closed.IsZero())
	})
}

// result is what the transcript and the hook's record say together. idle asks
// whether the session is at rest: another `Stop` hook may still send the turn on,
// and the row that closes one is not always there to say it did not.
func (r *stopReading) result(idle func() bool) driver.StopResult {
	res := driver.StopResult{Number: r.number, Limited: r.Limited}
	switch {
	case r.Lost:
		res.State, res.NoAnswer = driver.StopFailed, noAnswerReplaced
	case r.Outcome == "":
		res.State = driver.StopWaiting
	case r.Outcome == outcomeLimit:
		res.State = driver.StopUsageLimit
	case r.Outcome == outcomeFailed:
		res.State, res.NoAnswer = driver.StopFailed, noAnswerFailed
	case !r.done(endOfTime), r.Closed.IsZero() && (r.Asks || !r.Over && !idle()):
		res.State = driver.StopRunning
	default:
		res.State, res.NoAnswer = driver.StopFinished, r.None
		if r.None == "" {
			if r.Text == "" {
				res.NoAnswer = noAnswerNoText
			} else {
				res.Answer = &driver.StopAnswer{Text: r.Text, Truncated: r.Cut}
			}
		}
	}
	return res
}

// endOfTime is after every record.
var endOfTime = time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)

// errStopBehind is that a pass did not get to the end of a transcript.
var errStopBehind = errors.New("stops: the transcript is longer than one pass reads")

// read goes on in the transcript from where the last pass stopped. records gives
// the hook's record: it is asked for once the end of the reading is settled, so
// that it covers every turn that is read as ended.
func (r *stopReading) read(records func() ([]nextturn.StopRecord, error)) error {
	info, err := os.Stat(r.Path)
	missing := errors.Is(err, fs.ErrNotExist) // not written yet, or removed
	if err != nil && !missing {
		return err
	}
	if !missing && !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a file", r.Path)
	}
	if r.stops, err = records(); err != nil {
		return err
	}
	if !r.Restarted.IsZero() {
		r.stops = append(r.stops, nextturn.StopRecord{At: r.Restarted, TasksKnown: true})
	}
	if missing {
		return nil
	}
	if info.Size() < r.Offset {
		// Written anew: what was read is no longer what it says.
		*r.stopScan = stopScan{Run: r.Run, Restarted: r.Restarted, Path: r.Path, Limited: r.Limited}
	}
	f, err := os.Open(r.Path)
	if err != nil {
		return err
	}
	defer f.Close()
	end := min(info.Size(), r.Offset+stopReadLimit)
	lines := bufio.NewReaderSize(io.NewSectionReader(f, r.Offset, end-r.Offset), 64<<10)
	for {
		line, n, complete, err := readBoundedLine(lines, recordEntryLineLimit)
		if !complete {
			if err != nil && !errors.Is(err, io.EOF) {
				return err
			}
			if end < info.Size() {
				return errStopBehind
			}
			return nil
		}
		r.Offset += int64(n)
		if line != nil {
			r.row(line)
		}
	}
}

// follow reads the transcript the session is on now. A session that moved to
// another conversation, cleared or resumed, is followed there when two passes
// agree on it: the message may be in that one, or may have been left behind.
func (r *stopReading) follow(path string, now time.Time, records func() ([]nextturn.StopRecord, error)) error {
	if r.Lost || !r.Closed.IsZero() {
		var err error
		r.stops, err = records()
		return err
	}
	if r.Path == "" {
		r.Path = path
	}
	if err := r.read(records); err != nil {
		return err
	}
	switch {
	case r.Path == path || !r.Closed.IsZero():
		r.Next = ""
		return nil
	case r.Next != path:
		r.Next = path
		return nil
	}
	there := stopReading{number: r.number, own: r.own,
		stopScan: &stopScan{Run: r.Run, Restarted: r.Restarted, Path: path, Limited: r.Limited}}
	if err := there.read(records); err != nil {
		return err
	}
	switch {
	case !r.Seen, there.Outcome != "", there.Seen && r.Outcome == "":
		*r = there
	case r.Outcome == "":
		r.Lost = true
	case r.Outcome == outcomeAnswer:
		r.close(now)
		if !r.Over && r.None == "" {
			r.None = noAnswerReplaced // it was cut off, or cannot be told to have ended
		}
	}
	return nil
}

// hookedRun is the run of a session whose hooks this driver set up: its row, its
// directory and what names it. ok is false for one that has none.
func (d *Driver) hookedRun(ctx context.Context, def driver.PassReason, ref fleet.SessionRef) (row *paneRow, s nextturn.Spool, instance string, ok bool, err error) {
	rows, err := d.enumerateRowsOf(ctx, def, ref.ID)
	if err != nil {
		return nil, s, "", false, err
	}
	if row = rowOfSession(rows, ref.ID); row == nil {
		return nil, s, "", false, fmt.Errorf("%w: %q", fleet.ErrNoSuchSession, ref.ID)
	}
	instance, known := d.sessionNextTurn(ctx, rows, *row)
	if !known {
		return nil, s, "", false, fmt.Errorf("next turn: the command %q was started with could not be read", ref.ID)
	}
	s, ok, err = d.nextTurnSpool(instance)
	return row, s, instance, ok, err
}

// StopCheck implements driver.StopPoller.
func (d *Driver) StopCheck(ctx context.Context, ref fleet.SessionRef) (driver.StopCheck, string, error) {
	var none driver.StopCheck
	if d.nextTurnRoot() == "" {
		return none, noStopHookSetting, nil
	}
	if d.conversations == nil {
		return none, noStopTranscript, nil
	}
	ctx, cancel := d.bounded(ctx)
	defer cancel()
	row, s, instance, ok, err := d.hookedRun(ctx, driver.PassVerb, ref)
	if err != nil {
		return none, "", err
	}
	if !ok {
		return none, noStopHook, nil
	}
	starting := d.now().Sub(row.created) < stopStartGrace
	if !s.Ready() {
		if starting {
			return none, "", fmt.Errorf("stops: %q has not run its hooks yet", ref.ID)
		}
		return none, noStopHookRan, nil
	}
	scan := stopScan{Run: instance, Model: d.now()}
	src, conv, _ := d.linkSource(ctx, ref, row)
	switch {
	case conv != "":
		scan.Path, scan.Offset = src.path, src.offset
	case starting:
		return none, "", fmt.Errorf("stops: the conversation of %q is not known yet", ref.ID)
	default:
		return none, noStopTranscript, nil
	}
	return driver.StopCheck{Instance: instance, Scan: scan.String()}, "", nil
}

func (s *stopScan) String() string {
	raw, _ := json.Marshal(s)
	return string(raw)
}

// StopPoll implements driver.StopPoller.
func (d *Driver) StopPoll(ctx context.Context, ref fleet.SessionRef, instance string, watches []driver.StopWatch) ([]driver.StopResult, error) {
	ctx, cancel := d.bounded(ctx)
	defer cancel()
	row, s, have, ok, err := d.hookedRun(ctx, driver.PassHold, ref)
	switch {
	case err != nil:
		return nil, err
	case !ok || have != instance || s.Retired():
		return nil, fmt.Errorf("%w: %q", fleet.ErrNoSuchSession, ref.ID)
	}
	src, conv, _ := d.linkSource(ctx, ref, row)
	idle := func() bool {
		st, err := d.State(ctx, fleet.Request{}, ref)
		return err == nil && (st.Status == fleet.StatusIdle || st.Status == fleet.StatusWaitingInput)
	}
	out := make([]driver.StopResult, 0, len(watches))
	for _, w := range watches {
		r := stopReading{stopScan: &stopScan{}, number: w.Number, own: w.Own}
		if w.Scan != "" && json.Unmarshal([]byte(w.Scan), r.stopScan) != nil {
			*r.stopScan = stopScan{} // read from the start again
		}
		if r.Run != "" && r.Run != instance {
			r.Restarted = d.now()
		}
		r.Run = instance
		res := driver.StopResult{Number: w.Number, State: driver.StopUnknown, Limited: r.Limited}
		if conv != "" {
			if err := r.follow(src.path, d.now(), s.Stops); err == nil {
				res = r.result(idle)
			} else if !errors.Is(err, errStopBehind) {
				log.Printf("tmux: the turns of session %q could not be read: %v (#718)", ref.ID, err)
			}
		}
		res.Scan = r.String()
		out = append(out, res)
	}
	return out, nil
}
