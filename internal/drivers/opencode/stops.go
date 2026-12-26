package opencode

// What became of the turn that took a message (muster #718, docs/adr/718): this
// driver's half.
//
// Everything is read from the session's own messages, from the watched one on. No
// screen, no timing. What the two lines of the runtime write differs, measured
// with testdata/stops:
//
//   - 1.x runs a helper inside the turn that started it: the session stays busy.
//     2.x hands a sub-task or a background shell its id and lets the turn end; the
//     session then reads idle. A later message says the helper ended and starts a
//     turn by itself. A sub-task whose own sub-task still runs says so only in
//     that message's text;
//   - 2.x closes a turn with an `idle` message, unless a prompt that waited starts
//     the next one at once. The finish reason of the last answer is there on both
//     lines: anything but `tool-calls` ends the turn;
//   - a provider that says "too many requests" is asked again and again, on both
//     lines. 1.x says so in its status, 2.x in its events alone. Aborting that
//     leaves a message with nothing in it;
//   - on 2.x a plan that is used up is not retried: the turn fails with an error
//     type of its own.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/driver"
)

const (
	// stopQuotaError is the error type 2.x gives a turn a used-up plan refused.
	stopQuotaError = "provider.quota"
	// stopFollowFor is how long a session's events are followed after the last
	// pass that asked: longer than the longest pause between two.
	stopFollowFor = 3 * time.Minute
	// stopListRaw is the messages of a 2.x session as the runtime gives them. The
	// 1.x view of them has no place for the ones that end a turn or a helper.
	stopListRaw = "/message/raw"
)

// stopTails are how many of the newest messages are read to find the watched one,
// one after the other. 0 is all.
var stopTails = []int{32, 128, 512, 0}

var _ driver.StopPoller = (*Driver)(nil)

func init() {
	registerWire2Route("GET", "/session/:id"+stopListRaw, wire2Route{
		toRequest: func(method, path string, body any) (string, any) {
			p, q := splitPath(path)
			return wire2MessageListRequest(method, strings.TrimSuffix(p, stopListRaw)+"/message"+querySuffix(q), body)
		},
		pages: wire2MessagePages,
	})
}

// stopScan is what a watch keeps between passes. The turn is read from the record
// each time; this is what the record does not say.
type stopScan struct {
	// Message is the runtime's id of the watched message, once found.
	Message string `json:"message,omitempty"`
	// Going is that its turn was running at the last pass.
	Going   bool `json:"going,omitempty"`
	Limited bool `json:"limited,omitempty"`
	// Refused is when the provider was last seen to refuse over and over.
	Refused time.Time `json:"refused,omitzero"`
	// Started is when the session's server started, kept for one that a later
	// service takes over.
	Started time.Time `json:"started,omitzero"`
	// Report is a helper's report that no turn had followed at the last pass.
	Report string `json:"report,omitempty"`
	// Answered is the window of a turn that ended with helpers still running:
	// they are gone when the server is.
	Answered *driver.StopWindow `json:"answered,omitempty"`
}

type stopKind int

const (
	stopOther stopKind = iota
	stopGiven
	stopReply
	stopHelperEnd
	stopIdle
)

// stopMessage is one message of a session, of either line.
type stopMessage struct {
	kind     stopKind
	id       string
	text     string
	at, done time.Time
	// The rest is a reply's: its finish reason, whether it failed and of what,
	// whether it holds anything, and the helpers it left running.
	finish          string
	failed, quota   bool
	empty           bool
	provider, model string
	helpers         []string
	// helper is the one a stopHelperEnd is about, and more that it reported while
	// something it started still runs.
	helper string
	more   bool
}

func msTime(ms int64) time.Time {
	if ms <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms)
}

// stopWire1 is one entry of the 1.x message list.
type stopWire1 struct {
	Info struct {
		ID      string `json:"id"`
		Role    string `json:"role"`
		Finish  string `json:"finish"`
		Summary any    `json:"summary"`
		Time    struct {
			Created   int64 `json:"created"`
			Completed int64 `json:"completed"`
		} `json:"time"`
		Error      *wireAssistantError `json:"error"`
		ProviderID string              `json:"providerID"`
		ModelID    string              `json:"modelID"`
	} `json:"info"`
	Parts []struct {
		Type      string `json:"type"`
		Text      string `json:"text"`
		Synthetic bool   `json:"synthetic"`
	} `json:"parts"`
}

func (w *stopWire1) message() stopMessage {
	m := stopMessage{id: w.Info.ID, at: msTime(w.Info.Time.Created), done: msTime(w.Info.Time.Completed), empty: true}
	var texts []string
	own := len(w.Parts) > 0
	for _, p := range w.Parts {
		switch p.Type {
		case "text":
			m.empty = m.empty && p.Text == ""
			if !p.Synthetic {
				own = false
				if p.Text != "" {
					texts = append(texts, p.Text)
				}
			}
		case "tool", "reasoning":
			m.empty = false
		case "compaction":
		default:
			own = own && w.Info.Role != "user"
		}
	}
	m.text = strings.Join(texts, "\n\n")
	switch w.Info.Role {
	case "user":
		// One with nothing but the runtime's own words is its own doing: a
		// compaction, and the prompt to go on after it.
		if !own {
			m.kind = stopGiven
		}
	case "assistant":
		if w.Info.Summary == true {
			break // the text of a compaction, no answer
		}
		m.kind, m.finish, m.failed = stopReply, w.Info.Finish, w.Info.Error != nil
		m.provider, m.model = w.Info.ProviderID, w.Info.ModelID
	}
	return m
}

// stopWire2 is one entry of the 2.x message list.
type stopWire2 struct {
	ID     string `json:"id"`
	Type   string `json:"type"`
	Text   string `json:"text"`
	Finish string `json:"finish"`
	Time   struct {
		Created   int64 `json:"created"`
		Completed int64 `json:"completed"`
	} `json:"time"`
	Error *struct {
		Type string `json:"type"`
	} `json:"error"`
	Model struct {
		ID         string `json:"id"`
		ProviderID string `json:"providerID"`
	} `json:"model"`
	Metadata struct {
		Source  string `json:"source"`
		State   string `json:"state"`
		ChildID string `json:"childID"`
		ShellID string `json:"shellID"`
	} `json:"metadata"`
	Content []struct {
		Type  string `json:"type"`
		Text  string `json:"text"`
		State struct {
			Metadata struct {
				Status    string `json:"status"`
				SessionID string `json:"sessionID"`
				ShellID   string `json:"shellID"`
			} `json:"metadata"`
		} `json:"state"`
	} `json:"content"`
}

// helperState is the state in a helper's report: `<background-result kind="…"
// state="running" …>`.
var helperState = regexp.MustCompile(`^\s*<background-result\s[^>]*?\bstate="([a-z-]+)"`)

func (w *stopWire2) message() stopMessage {
	m := stopMessage{id: w.ID, text: w.Text, at: msTime(w.Time.Created), done: msTime(w.Time.Completed)}
	switch w.Type {
	case "user":
		m.kind = stopGiven
	case "idle":
		m.kind = stopIdle
	case "synthetic":
		if m.helper = w.Metadata.ChildID + w.Metadata.ShellID; m.helper == "" {
			break
		}
		state := w.Metadata.State
		// The text is the one that is right about a helper's own helpers.
		if said := helperState.FindStringSubmatch(w.Text); said != nil {
			state = said[1]
		}
		m.kind, m.more = stopHelperEnd, state == "running"
	case "assistant":
		m.kind, m.finish, m.empty = stopReply, w.Finish, len(w.Content) == 0
		m.failed = w.Error != nil
		m.quota = m.failed && w.Error.Type == stopQuotaError
		m.provider, m.model = w.Model.ProviderID, w.Model.ID
		var texts []string
		for _, c := range w.Content {
			switch c.Type {
			case "text":
				texts = append(texts, c.Text)
			case "tool":
				if helper := c.State.Metadata; helper.Status == "running" && helper.SessionID+helper.ShellID != "" {
					m.helpers = append(m.helpers, helper.SessionID+helper.ShellID)
				}
			}
		}
		m.text = strings.Join(texts, "\n\n")
	}
	return m
}

// stopTail reads the newest limit messages of a session, all of them for 0, oldest
// first. whole is that there are no more.
func (d *Driver) stopTail(ctx context.Context, srv *server, id string, limit int) (msgs []stopMessage, whole bool, err error) {
	path, query := "/session/"+url.PathEscape(id), ""
	if limit > 0 {
		query = "?limit=" + strconv.Itoa(limit)
	}
	if srv.wire != wire2 {
		var list []stopWire1
		if err := d.do(ctx, srv, "GET", path+"/message"+query, nil, &list); err != nil {
			return nil, false, err
		}
		for i := range list {
			msgs = append(msgs, list[i].message())
		}
		return msgs, limit == 0 || len(list) < limit, nil
	}
	var list struct {
		Data []stopWire2 `json:"data"`
	}
	if err := d.do(ctx, srv, "GET", path+stopListRaw+query, nil, &list); err != nil {
		return nil, false, err
	}
	counted := 0
	for i := len(list.Data) - 1; i >= 0; i-- {
		if t := list.Data[i].Type; t == "user" || t == "assistant" {
			counted++ // what a limit counts (wire2MessagePages)
		}
		msgs = append(msgs, list.Data[i].message())
	}
	return msgs, limit == 0 || counted < limit, nil
}

// stopTurn is what a session's messages say about one watched message.
type stopTurn struct {
	driver.StopWindow
	// message is its id, and helpers what the window started that has not ended.
	message string
	helpers map[string]bool
	// rested is that the runtime closed the turn after the window's last answer, and
	// report the helper's report after it that starts another.
	rested bool
	report string
}

// readStop goes through msgs, oldest first. They start before the turn the watched
// message came into, or at the start of the record.
func (d *Driver) readStop(msgs []stopMessage, w driver.StopWatch, scan *stopScan) *stopTurn {
	t := &stopTurn{helpers: map[string]bool{}}
	over, quiet := true, false // the last turn is over; no helper ran when the next began
	for _, m := range msgs {
		switch m.kind {
		case stopGiven:
			mine := m.id != "" && m.id == scan.Message
			if number, _ := driver.LabelNumber(m.text); mine || number == w.Number {
				t.message = m.id
			}
			if t.Group.Opens.IsZero() {
				quiet = len(t.helpers) == 0
			}
			t.Given(w, m.text, m.at, mine, over)
		case stopHelperEnd:
			if !m.more {
				delete(t.helpers, m.helper)
			}
			if t.Outcome != "" && m.at.After(scan.Started) {
				t.report = m.id
			}
		case stopIdle:
			over = true
			t.rested = t.rested || t.Outcome != ""
		case stopReply:
			outcome := d.stopOutcomeOf(&m, scan)
			asks := outcome == driver.OutcomeAnswer && m.finish == "tool-calls"
			t.Answered(m.at, outcome, asks, over, func(time.Time) bool { return quiet })
			over = !m.done.IsZero() && !asks
			if t.Outcome == "" || !t.Closed.IsZero() {
				continue
			}
			t.rested, t.report = false, ""
			// Refused over and over before it went through is a limit all the same.
			t.Limited = t.Limited || refusedDuring(&m, scan.Refused)
			if outcome == driver.OutcomeAnswer {
				t.Say("", m.text)
			}
			if m.at.After(scan.Started) { // one started before is gone with its server
				for _, h := range m.helpers {
					t.helpers[h] = true
				}
			}
		}
	}
	return t
}

func refusedDuring(m *stopMessage, refused time.Time) bool {
	return !refused.IsZero() && !refused.Before(m.at) && (m.done.IsZero() || !refused.After(m.done))
}

func (d *Driver) stopOutcomeOf(m *stopMessage, scan *stopScan) driver.StopOutcome {
	switch {
	case m.quota, m.empty && refusedDuring(m, scan.Refused):
		return driver.OutcomeLimit
	case m.failed:
		return driver.OutcomeFailed
	case m.done.IsZero() && !m.at.After(scan.Started):
		return driver.OutcomeFailed // the server it ran on is gone
	case m.done.IsZero():
		return driver.OutcomeGoing
	case m.empty && m.finish == "":
		return driver.OutcomeFailed // aborted before the model said anything
	}
	if _, off := d.offPolicyTurn(m.provider, m.model); off {
		return driver.OutcomeFailed
	}
	return driver.OutcomeAnswer
}

// StopCheck implements driver.StopPoller. The runtime never uses a session id
// twice, so a watch names no run.
func (d *Driver) StopCheck(_ context.Context, ref fleet.SessionRef) (driver.StopCheck, string, error) {
	if _, ok := d.wasSeen(ref.ID); !ok {
		return driver.StopCheck{}, "", fmt.Errorf("%w: %q", fleet.ErrNoSuchSession, ref.ID)
	}
	return driver.StopCheck{}, "", nil
}

// StopPoll implements driver.StopPoller.
func (d *Driver) StopPoll(ctx context.Context, ref fleet.SessionRef, _ string, watches []driver.StopWatch) ([]driver.StopResult, error) {
	k, ok := d.wasSeen(ref.ID)
	if !ok {
		return nil, fmt.Errorf("%w: %q", fleet.ErrNoSuchSession, ref.ID)
	}
	ctx, cancel := d.bounded(ctx)
	defer cancel()
	p := &stopPass{d: d, srv: k.srv, id: ref.ID, phase: d.phaseOf(k.srv)}
	if p.phase == phaseRunning {
		p.refused = d.followRefusals(k.srv, ref.ID)
	}
	out := make([]driver.StopResult, 0, len(watches))
	for _, w := range watches {
		var scan stopScan
		_ = json.Unmarshal([]byte(w.Scan), &scan) // one that does not read starts anew
		res, err := p.poll(ctx, w, &scan)
		if err != nil {
			return nil, err
		}
		scan.Limited = scan.Limited || res.Limited
		raw, _ := json.Marshal(scan)
		res.Number, res.Limited, res.Scan = w.Number, scan.Limited, string(raw)
		out = append(out, res)
	}
	return out, nil
}

// stopPass is one pass over a session's watches.
type stopPass struct {
	d       *Driver
	srv     *server
	id      string
	phase   phase
	refused time.Time
	// What was read, kept for the session's other watches. The status is always
	// read after the messages it is set against: a turn that is over by the status
	// is then over in them.
	msgs   []stopMessage
	tail   int // index in stopTails of what msgs holds, and one more
	whole  bool
	status statusMap
}

func (p *stopPass) widen(ctx context.Context) (err error) {
	if p.msgs, p.whole, err = p.d.stopTail(ctx, p.srv, p.id, stopTails[p.tail]); err != nil {
		return err
	}
	p.tail++
	if p.status, err = p.d.fetchStatus(ctx, p.srv); err != nil {
		return err
	}
	if st := p.status[p.id]; st.Type == "retry" && st.Attempt >= limitAttempt {
		p.refused = p.d.now()
	}
	return nil
}

func (p *stopPass) busy() bool {
	st, ok := p.status[p.id]
	return ok && st.Type != "idle"
}

func (p *stopPass) poll(ctx context.Context, w driver.StopWatch, scan *stopScan) (driver.StopResult, error) {
	switch p.phase {
	case phaseRunning:
	case phaseParked:
		return p.parked(scan), nil
	default:
		return driver.StopResult{State: driver.StopUnknown}, nil
	}
	if scan.Message == "" && w.Delivery != "" && p.d.links != nil {
		for _, l := range p.d.links.Links(p.id, "") {
			if l.Delivery == w.Delivery {
				scan.Message = l.Message
			}
		}
	}
	if p.srv.proc != nil && !p.srv.proc.started.IsZero() {
		scan.Started = p.srv.proc.started
	}
	if p.tail == 0 {
		if err := p.widen(ctx); err != nil {
			return driver.StopResult{}, err
		}
	}
	from := 0
	for {
		var found bool
		if from, found = p.turnOf(w, scan); found || p.whole {
			break
		}
		if scan.Going && p.busy() && p.onlyReplies() {
			// A long turn: nothing was given to the session since, so it goes on.
			return driver.StopResult{State: driver.StopRunning}, nil
		}
		if err := p.widen(ctx); err != nil {
			return driver.StopResult{}, err
		}
	}
	if p.refused.After(scan.Refused) {
		scan.Refused = p.refused
	}
	t := p.d.readStop(p.msgs[from:], w, scan)
	known := scan.Going || scan.Answered != nil || scan.Limited
	if t.message != "" {
		scan.Message = t.message
	}
	res := driver.StopResult{Limited: t.Limited}
	reported := scan.Report
	scan.Going, scan.Answered, scan.Report = false, nil, ""
	switch {
	case !t.Seen && known:
		// It was read before, and is not in the record any more.
		res.State, res.NoAnswer = driver.StopFailed, driver.NoAnswerReplaced
	case t.Outcome == "":
		res.State = driver.StopWaiting
	case t.Outcome == driver.OutcomeLimit:
		res.State = driver.StopUsageLimit
	case t.Outcome == driver.OutcomeFailed:
		res.State, res.NoAnswer = driver.StopFailed, driver.NoAnswerFailed
	case t.Closed.IsZero() && t.Asks && !t.At.After(scan.Started) && !p.busy():
		// Cut off between two steps, when its server went.
		res.State, res.NoAnswer = driver.StopFailed, driver.NoAnswerFailed
	case t.Closed.IsZero() && (t.Outcome == driver.OutcomeGoing || t.Asks || !t.rested && p.busy()):
		res.State, scan.Going = driver.StopRunning, true
	case t.Closed.IsZero() && t.report != "" && (p.busy() || t.report != reported):
		// The turn it starts may not be there yet; one look is not believed.
		res.State, scan.Report, scan.Answered = driver.StopRunning, t.report, &t.StopWindow
	case len(t.helpers) > 0, t.Closed.IsZero() && p.d.childrenRunning(p.status, p.id):
		res.State, scan.Answered = driver.StopRunning, &t.StopWindow
	default:
		res.State = driver.StopFinished
		res.Answer, res.NoAnswer = t.Finished()
	}
	return res, nil
}

// turnOf finds the watched message, and from where msgs are to be read for it: past
// the reply before it, so what else that turn was given is seen and how it ended.
func (p *stopPass) turnOf(w driver.StopWatch, scan *stopScan) (from int, found bool) {
	at := -1
	for i, m := range p.msgs {
		if m.kind != stopGiven {
			continue
		}
		number, _ := driver.LabelNumber(m.text)
		if m.id != "" && m.id == scan.Message || number == w.Number {
			at = i
			break
		}
	}
	if at < 0 {
		return 0, false
	}
	for i := at - 1; i >= 0; i-- {
		if p.msgs[i].kind == stopReply {
			return i, true
		}
	}
	return 0, p.whole
}

func (p *stopPass) onlyReplies() bool {
	for _, m := range p.msgs {
		if m.kind != stopReply && m.kind != stopOther {
			return false
		}
	}
	return true
}

// parked answers for a session whose server is stopped, from what is known:
// nothing is started to ask. Its helpers went with the server.
func (p *stopPass) parked(scan *stopScan) driver.StopResult {
	note := p.srv.park.Load()
	switch {
	case scan.Answered != nil:
		res := driver.StopResult{State: driver.StopFinished}
		res.Answer, res.NoAnswer = scan.Answered.Finished()
		return res
	case scan.Going && note != nil && (note.cause != "" || note.lastTurn != nil && note.lastTurn.Outcome == "interrupted"):
		return driver.StopResult{State: driver.StopFailed, NoAnswer: driver.NoAnswerFailed}
	}
	return driver.StopResult{State: driver.StopUnknown}
}

// stopFollow is a session whose events are followed for the provider's refusals.
type stopFollow struct {
	srv *server
	// cancel ends it, and timer does when nobody asked for a while.
	cancel context.CancelFunc
	timer  *time.Timer
	// dead is that the events could not be had, or ended. refused is when the
	// provider was last seen to refuse over and over.
	dead    bool
	refused time.Time
}

// followRefusals makes sure the session's events are followed while a message to
// it is watched, and returns when they last said its provider refuses over and
// over.
func (d *Driver) followRefusals(srv *server, id string) time.Time {
	d.waitMu.Lock()
	defer d.waitMu.Unlock()
	f := d.stopFollows[id]
	if f != nil && f.srv == srv && !f.dead {
		f.timer.Reset(stopFollowFor)
		return f.refused
	}
	var refused time.Time
	if f != nil {
		refused = f.refused
		f.end()
	}
	if d.waitClosed {
		return refused
	}
	ctx, cancel := context.WithCancel(context.Background())
	f = &stopFollow{srv: srv, cancel: cancel, refused: refused}
	if d.stopFollows == nil {
		d.stopFollows = map[string]*stopFollow{}
	}
	d.stopFollows[id] = f
	f.timer = time.AfterFunc(stopFollowFor, func() {
		d.waitMu.Lock()
		defer d.waitMu.Unlock()
		if d.stopFollows[id] == f {
			delete(d.stopFollows, id)
		}
		f.end()
	})
	sub := &subscription{d: d, ctx: ctx, cancel: cancel, failed: make(chan struct{}), attached: map[*server]*busTap{},
		watch: func(ev busEvent) {
			if attempt := eventRetry(ev, id); attempt >= limitAttempt {
				d.waitMu.Lock()
				f.refused = d.now()
				d.waitMu.Unlock()
			}
		}}
	d.waitWG.Add(1)
	go func() {
		defer d.waitWG.Done()
		if err := sub.attach(srv); err == nil {
			select {
			case <-ctx.Done():
			case <-sub.failed:
			}
		}
		_ = sub.Close()
		d.waitMu.Lock()
		f.dead = true
		d.waitMu.Unlock()
	}()
	return refused
}

func (f *stopFollow) end() {
	f.timer.Stop()
	f.cancel()
}

// eventRetry is the attempt a status event names for session id, 0 for any other
// event.
func eventRetry(ev busEvent, id string) int {
	if ev.Type != "session.status" {
		return 0
	}
	var p busProps
	if json.Unmarshal(ev.Properties, &p) != nil || p.SessionID != id || p.Status == nil || p.Status.Type != "retry" {
		return 0
	}
	return p.Status.Attempt
}
