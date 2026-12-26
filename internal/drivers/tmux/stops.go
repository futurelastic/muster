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
	"slices"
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

// Why no turn fact can be told of a session at all.
const (
	noStopHook        = "this session was started without the hook that says when a turn ends (before this service had it, or not by this service): only its close is told"
	noStopHookRan     = "hooks are switched off in this session's settings, so nothing says when a turn ends: only its close is told"
	noStopTranscript  = "this session keeps no transcript this service can read: only its close is told"
	noStopHookSetting = "this service has no binary for a session's hooks to run, or no state directory: only a session's close is told"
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

	driver.StopWindow
	// Model is the time of the model's last answer, in the window or not, and
	// Command that of a slash command it has not answered: it may yet turn out to
	// be the engine's own.
	Model   time.Time `json:"model,omitzero"`
	Command time.Time `json:"command,omitzero"`
	// Over is that the row that closes a turn followed the window's last answer.
	Over bool `json:"over,omitempty"`
	// Lost is that the conversation was replaced with the message unanswered.
	Lost bool `json:"lost,omitempty"`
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

// stopReading reads one watch's transcript.
type stopReading struct {
	*stopScan
	watch driver.StopWatch
	stops []nextturn.StopRecord
}

// given notes a message the session was given.
func (r *stopReading) given(text string, at time.Time, opens bool) {
	if at := pastedContentOpenTag.FindStringIndex(text); at != nil && strings.TrimSpace(text[:at[0]]) == "" {
		text = strings.TrimSpace(text[at[1]:]) // a long message is kept in a wrapper
	}
	r.Given(r.watch, text, at, false, opens)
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
			r.answered(row.Timestamp, driver.OutcomeLimit, false)
		case row.IsAPIErrorMessage:
			r.answered(row.Timestamp, driver.OutcomeFailed, false)
		case row.Message.Model != "" && row.Message.Model != "<synthetic>":
			r.answered(row.Timestamp, driver.OutcomeAnswer, tool)
			r.Say(row.Message.ID, text)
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
		r.Command = time.Time{}
	case strings.HasPrefix(text, "<command-"):
		r.Command = row.Timestamp
	case strings.HasPrefix(text, "[Request interrupted by user"),
		strings.HasPrefix(text, "<system-reminder>"), strings.HasPrefix(text, "<user-prompt-submit-hook>"):
	default:
		r.given(text, row.Timestamp, true)
	}
}

// answered takes an answer of the model, or a refusal, at at.
func (r *stopReading) answered(at time.Time, outcome driver.StopOutcome, asks bool) {
	if !r.Command.IsZero() {
		r.Given(r.watch, "", r.Command, false, true)
		r.Command = time.Time{}
	}
	ended := !r.Model.IsZero() && r.ended(r.Model, at)
	r.Model, r.Over = at, false
	r.Answered(at, outcome, asks, ended, r.done)
}

// ended reports whether a turn ended from from on and before to.
func (r *stopReading) ended(from, to time.Time) bool {
	return slices.ContainsFunc(r.stops, func(s nextturn.StopRecord) bool {
		return !s.At.Before(from) && s.At.Before(to) && !s.Handover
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
	res := driver.StopResult{Number: r.watch.Number, Limited: r.Limited}
	switch {
	case r.Lost:
		res.State, res.NoAnswer = driver.StopFailed, driver.NoAnswerReplaced
	case r.Outcome == "":
		res.State = driver.StopWaiting
	case r.Outcome == driver.OutcomeLimit:
		res.State = driver.StopUsageLimit
	case r.Outcome == driver.OutcomeFailed:
		res.State, res.NoAnswer = driver.StopFailed, driver.NoAnswerFailed
	case !r.done(endOfTime), r.Closed.IsZero() && (r.Asks || !r.Over && !idle()):
		res.State = driver.StopRunning
	default:
		res.State = driver.StopFinished
		res.Answer, res.NoAnswer = r.Finished()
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
		*r.stopScan = *r.anew(r.Path)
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

// anew is a reading of path from its start.
func (s *stopScan) anew(path string) *stopScan {
	return &stopScan{Run: s.Run, Restarted: s.Restarted, Path: path, StopWindow: driver.StopWindow{Limited: s.Limited}}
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
	there := stopReading{watch: r.watch, stopScan: r.anew(path)}
	if err := there.read(records); err != nil {
		return err
	}
	switch {
	case !r.Seen, there.Outcome != "", there.Seen && r.Outcome == "":
		*r = there
	case r.Outcome == "":
		r.Lost = true
	case r.Outcome == driver.OutcomeAnswer:
		r.Close(now, r.done)
		if !r.Over && r.None == "" {
			r.None = driver.NoAnswerReplaced // it was cut off, or cannot be told to have ended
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
		r := stopReading{stopScan: &stopScan{}, watch: w}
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
