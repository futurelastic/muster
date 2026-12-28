package codex

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/keeper"
)

// The view alone, on every system: frames in, and what they say out.

const (
	mainThread  = "thread-main"
	otherThread = "thread-of-a-sub-agent"
)

// aJournal is a list of frames, numbered from 1 and a second apart.
type aJournal struct {
	frames []keeper.Frame
	bodies []string
}

func (j *aJournal) add(kind, body string) {
	n := len(j.frames) + 1
	j.frames = append(j.frames, keeper.Frame{S: uint64(n), K: kind, T: time.Date(2026, 1, 2, 3, 4, n, 0, time.UTC).Format(time.RFC3339Nano)})
	j.bodies = append(j.bodies, body)
}

func (j *aJournal) in(format string, args ...any)  { j.add(frameIn, fmt.Sprintf(format, args...)) }
func (j *aJournal) out(format string, args ...any) { j.add(frameOut, fmt.Sprintf(format, args...)) }

func (j *aJournal) turn(method, thread, turn, status string) {
	j.out(`{"method":%q,"params":{"threadId":%q,"turn":{"id":%q,"status":%q,"error":null}}}`, method, thread, turn, status)
}

func (j *aJournal) start(req int, id, text string) {
	j.in(`{"id":%d,"method":"turn/start","params":{"threadId":%q,"clientUserMessageId":%q,"input":[{"type":"text","text":%q}]}}`, req, mainThread, id, text)
}

func (j *aJournal) steer(req int, turn, id, text string) {
	j.in(`{"id":%d,"method":"turn/steer","params":{"threadId":%q,"expectedTurnId":%q,"clientUserMessageId":%q,"input":[{"type":"text","text":%q}]}}`,
		req, mainThread, turn, id, text)
}

func (j *aJournal) read(thread, turn, id string) {
	j.out(`{"method":"item/started","params":{"threadId":%q,"turnId":%q,"item":{"type":"userMessage","id":"i","clientId":%q}}}`, thread, turn, id)
}

// view folds the frames into v, a new one when nil.
func (j *aJournal) view(v *view) *view {
	if v == nil {
		v = &view{Run: "run", Thread: mainThread}
	}
	for i, f := range j.frames {
		v.apply(f, []byte(j.bodies[i]))
	}
	return v
}

func messageID(n int, text string) string {
	return fmt.Sprintf("%s%016x-%s", messagePrefix, n, textDigest(text))
}

// probed is the journal of a session that has just been started.
func probed() *aJournal {
	j := &aJournal{}
	j.in(`{"id":1,"method":"turn/start","params":{"threadId":%q,"input":[{"type":"text","text":"GUARD-PROBE 1"}]}}`, mainThread)
	j.out(`{"id":1,"result":{"turn":{"id":"probe","status":"inProgress"}}}`)
	j.turn("turn/started", mainThread, "probe", "inProgress")
	j.turn("turn/completed", mainThread, "probe", "completed")
	return j
}

func TestView_TheProbeIsNoTurn(t *testing.T) {
	for name, order := range map[string][]int{"the answer first": {0, 1, 2, 3}, "the notice first": {0, 2, 1, 3}} {
		j, v := probed(), &view{Thread: mainThread}
		for n, i := range order {
			f := j.frames[i]
			f.S = uint64(n + 1)
			v.apply(f, []byte(j.bodies[i]))
			if st := v.state(); st.Status != fleet.StatusIdle || st.LastTurn != nil {
				t.Errorf("%s: after frame %d the state is %+v", name, n, st)
			}
		}
		if !v.quiet() || v.Last != nil || v.Probe != "probe" {
			t.Errorf("%s: %+v", name, v)
		}
	}
}

func TestView_ATurnFromItsStartToItsEnd(t *testing.T) {
	j, id := probed(), messageID(1, "hello")
	j.start(2, id, "hello")
	if v := j.view(nil); v.quiet() {
		t.Error("a message that has no answer leaves nothing outstanding")
	}
	j.out(`{"id":2,"result":{"turn":{"id":"t1","status":"inProgress"}}}`)
	if v := j.view(nil); v.Turn != "t1" || v.state().Status != fleet.StatusWorking || v.message(id).seen {
		t.Errorf("after the answer: %+v", v)
	}
	j.turn("turn/started", mainThread, "t1", "inProgress")
	j.read(mainThread, "t1", id)
	j.out(`{"method":"item/started","params":{"threadId":%q,"turnId":"t1","item":{"type":"commandExecution","id":"call-1"}}}`, mainThread)
	j.out(`{"method":"item/completed","params":{"threadId":%q,"turnId":"t1","item":{"type":"commandExecution","id":"call-1"}}}`, mainThread)
	if v := j.view(nil); !v.message(id).seen || v.quiet() || v.CommandsOf != "t1" || !reflect.DeepEqual(v.Commands, []string{"call-1"}) {
		t.Errorf("while it runs: %+v", v)
	}
	j.turn("turn/completed", mainThread, "t1", "completed")
	v := j.view(nil)
	st := v.state()
	if !v.quiet() || st.Status != fleet.StatusIdle || st.LastTurn != nil || v.Last.Outcome != "completed" ||
		st.Since == nil || !st.Since.Equal(time.Date(2026, 1, 2, 3, 4, len(j.frames), 0, time.UTC)) {
		t.Errorf("after it: %+v, %+v", v, st)
	}
}

// A sub-agent has a thread of its own, and its turns are not the session's.
func TestView_AnotherThread(t *testing.T) {
	j := probed()
	j.turn("turn/started", otherThread, "sub", "inProgress")
	if v := j.view(nil); v.Turn != "" || v.state().Status != fleet.StatusWorking {
		t.Errorf("a sub-agent's turn made the session %+v", v)
	}
	id := messageID(1, "hello")
	j.start(2, id, "hello")
	j.out(`{"id":2,"result":{"turn":{"id":"t1"}}}`)
	j.turn("turn/completed", otherThread, "sub", "failed")
	j.read(otherThread, "sub", id)
	j.out(`{"method":"item/started","params":{"threadId":%q,"turnId":"sub","item":{"type":"commandExecution","id":"theirs"}}}`, otherThread)
	j.out(`{"method":"thread/settings/updated","params":{"threadId":%q,"threadSettings":{"model":"theirs","effort":"low"}}}`, otherThread)
	v := j.view(nil)
	if m := v.message(id); v.Turn != "t1" || v.Last != nil || m.seen || m.over || !m.touched || v.Commands != nil || v.Model != "" {
		t.Errorf("another thread changed the session's: %+v, %+v", v, m)
	}
}

// The session works while a turn of a sub-agent runs, and what that turn started is
// kept after its end, for an interrupt that ends it then.
func TestView_ASubAgentWorks(t *testing.T) {
	j := probed()
	j.turn("turn/started", mainThread, "t1", "inProgress")
	j.turn("turn/started", otherThread, "a", "inProgress")
	j.turn("turn/started", "thread-of-a-second", "b", "inProgress")
	j.out(`{"method":"item/started","params":{"threadId":%q,"turnId":"a","item":{"type":"commandExecution","id":"call-a"}}}`, otherThread)
	j.turn("turn/completed", mainThread, "t1", "completed")
	v := j.view(nil)
	if st := v.state(); st.Status != fleet.StatusWorking || !strings.Contains(st.Evidence, "sub-agent") || st.Since == nil || v.quiet() {
		t.Fatalf("while two of them work: %+v", st)
	}
	if got := v.running(); !reflect.DeepEqual(got, []turnRef{{otherThread, "a"}, {"thread-of-a-second", "b"}}) {
		t.Errorf("running are %v", got)
	}
	j.turn("turn/completed", otherThread, "older", "completed") // of the thread, and not the one that runs
	j.turn("turn/completed", "thread-of-a-second", "b", "failed")
	if v = j.view(nil); v.state().Status != fleet.StatusWorking {
		t.Fatalf("while one of them works: %+v", v.state())
	}
	j.turn("turn/completed", otherThread, "a", "interrupted")
	v = j.view(nil)
	last := time.Date(2026, 1, 2, 3, 4, len(j.frames), 0, time.UTC)
	if st := v.state(); st.Status != fleet.StatusIdle || !v.quiet() || st.Since == nil || !st.Since.Equal(last) {
		t.Errorf("after the last one: %+v", st)
	}
	if items, unnamed := v.commandsOf(turnRef{otherThread, "a"}); !reflect.DeepEqual(items, []string{"call-a"}) || unnamed {
		t.Errorf("its commands are %v, %v", items, unnamed)
	}
	if saved := v.atRest(); len(saved.subs) != 0 || !saved.Tracked {
		t.Errorf("the saved view holds %+v", saved)
	}
}

// After a gap, only a turn whose start was not read may have commands that cannot be
// named. One that starts later names each, and what its thread left running goes on.
func TestView_CommandsAfterAGap(t *testing.T) {
	v := probed().view(nil)
	v.apply(keeper.Frame{K: frameDrop, Through: v.Seq + 1}, nil)
	next := func(body string, args ...any) {
		v.apply(keeper.Frame{S: v.Seq + 1, K: frameOut}, fmt.Appendf(nil, body, args...))
	}
	next(`{"method":"item/started","params":{"threadId":%q,"turnId":"old","item":{"type":"commandExecution","id":"c1"}}}`, otherThread)
	if items, unnamed := v.commandsOf(turnRef{otherThread, "old"}); len(items) != 1 || !unnamed {
		t.Errorf("of a turn that began in the gap: %v, %v", items, unnamed)
	}
	next(`{"method":"turn/completed","params":{"threadId":%q,"turn":{"id":"old","status":"completed"}}}`, otherThread)
	next(`{"method":"turn/started","params":{"threadId":%q,"turn":{"id":"new"}}}`, otherThread)
	if items, unnamed := v.commandsOf(turnRef{otherThread, "new"}); len(items) != 0 || unnamed {
		t.Errorf("of a turn that began after it: %v, %v", items, unnamed)
	}
}

// Until the session's own thread is named, a turn of any thread can be its own.
func TestView_NoSubAgentBeforeTheThread(t *testing.T) {
	j := &aJournal{}
	j.turn("turn/started", mainThread, "probe", "inProgress")
	if v := j.view(&view{Run: "run"}); len(v.subs) != 0 {
		t.Errorf("the probe is taken for a sub-agent's: %+v", v.subs[0])
	}
}

// After a gap the server says which sub-agents work, and the journal is newer where it has
// spoken since.
func TestView_AListAndTheRecords(t *testing.T) {
	gap := func(v *view) {
		v.apply(keeper.Frame{K: frameDrop, Through: v.Seq + 1}, nil)
		v.found("", time.Now())
	}
	next := func(v *view, body string, args ...any) {
		v.apply(keeper.Frame{S: v.Seq + 1, K: frameOut}, fmt.Appendf(nil, body, args...))
	}
	list := []turnRef{{otherThread, "a"}}

	v := probed().view(nil)
	gap(v)
	if st := v.state(); st.Status != fleet.StatusUnknown || v.quiet() {
		t.Fatalf("before the server said it: %+v", st)
	}
	v.listed(list, true, v.gaps, time.Now())
	if items, unnamed := v.commandsOf(list[0]); v.state().Status != fleet.StatusWorking || len(items) != 0 || !unnamed {
		t.Errorf("after the list: %+v, and its commands are %v, %v", v.state(), items, unnamed)
	}

	v = probed().view(nil)
	gap(v)
	next(v, `{"method":"turn/completed","params":{"threadId":%q,"turn":{"id":"a","status":"completed"}}}`, otherThread)
	v.listed(list, true, v.gaps, time.Now()) // older than the record
	if st := v.state(); st.Status != fleet.StatusIdle || !v.quiet() {
		t.Errorf("an end that was read is undone: %+v", st)
	}

	v = probed().view(nil)
	gap(v)
	asked := v.gaps
	gap(v)
	v.listed(nil, true, asked, time.Now())
	if st := v.state(); st.Status != fleet.StatusUnknown {
		t.Errorf("an answer from before a gap was taken: %+v", st)
	}
	v.listed(nil, false, v.gaps, time.Now()) // one of them reads active with no turn
	if st := v.state(); st.Status != fleet.StatusUnknown {
		t.Errorf("an answer that is not complete was taken for one: %+v", st)
	}
}

// A view that an earlier build saved says nothing of the sub-agents, so they are asked for.
func TestView_ARecordThatDidNotFollowSubAgents(t *testing.T) {
	old := newSession("k", record{ID: mainThread, View: &view{Run: "run"}})
	if !old.view.unlisted {
		t.Error("an earlier build's view is taken to have no sub-agent at work")
	}
	saved := probed().view(nil).atRest()
	if s := newSession("k", record{ID: mainThread, View: saved}); s.view.unlisted {
		t.Error("this build's view is asked about")
	}
}

// A thread that is read from its beginning, from a saved view, or with frames that come
// twice, says one and the same.
func TestView_TheSameFramesTwice(t *testing.T) {
	j := probed()
	one, two := messageID(1, "one"), messageID(2, "two")
	j.start(2, one, "one")
	j.out(`{"id":2,"result":{"turn":{"id":"t1"}}}`)
	j.read(mainThread, "t1", one)
	j.turn("turn/completed", mainThread, "t1", "completed")
	rest := len(j.frames)
	j.start(3, two, "two")
	j.out(`{"id":3,"result":{"turn":{"id":"t2"}}}`)
	j.out(`{"id":"ask","method":"item/tool/call","params":{}}`)
	j.steer(4, "t2", messageID(3, "three"), "three")
	j.out(`{"id":4,"result":{"turnId":"t2"}}`)

	whole := j.view(nil)
	twice := j.view(j.view(nil))
	if !reflect.DeepEqual(whole, twice) {
		t.Errorf("read twice\n%+v\nand once\n%+v", twice, whole)
	}
	if m := twice.message(messageID(3, "three")); m.writes != 1 || len(twice.Asks) != 1 {
		t.Errorf("a frame that came twice counts twice: %+v", m)
	}

	saved := &view{Run: "run", Thread: mainThread}
	for i := range rest {
		saved.apply(j.frames[i], []byte(j.bodies[i]))
	}
	if !saved.quiet() {
		t.Fatalf("the view is not at rest: %+v", saved)
	}
	raw, err := json.Marshal(saved.atRest())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), textDigest("one")) {
		t.Errorf("the saved view names a message: %s", raw)
	}
	var back view
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	got := j.view(&back)
	whole.sent = whole.sent[1:] // the settled one is not saved
	whole.Tracked = true        // and a saved view says that it follows the sub-agents
	if !reflect.DeepEqual(got, whole) {
		t.Errorf("from the saved view\n%+v\nfrom the beginning\n%+v", got, whole)
	}
	back.startRun("another")
	if back.Seq != 0 || back.Turn != "" || back.Thread != mainThread {
		t.Errorf("another keeper run goes on from %+v", back)
	}
	if back.Last == nil || back.Last.ID != "t1" {
		t.Errorf("another keeper run forgot the last turn: %+v", back.Last)
	}
}

// The journal goes on over a server that is started again, also after one whose keeper
// was killed and wrote no exit.
func TestView_TheNextServerOfTheJournal(t *testing.T) {
	for _, exit := range []bool{true, false} {
		j := probed()
		j.start(2, messageID(1, "one"), "one")
		j.out(`{"id":2,"result":{"turn":{"id":"t1"}}}`)
		j.out(`{"id":"ask","method":"item/tool/call","params":{}}`)
		if exit {
			j.add(frameExit, `{"code":0}`)
			if v := j.view(nil); !v.Exited || v.Turn != "" {
				t.Errorf("after the exit: %+v", v)
			}
		}
		j.add(frameStart, `{"run":"next"}`)
		v := j.view(nil)
		if v.Exited || v.Turn != "" || len(v.Asks) != 0 || v.Probe != "" || v.Last == nil || v.Last.ID != "t1" || v.Last.Outcome != "interrupted" {
			t.Errorf("exit written %v: the next server starts from %+v", exit, v)
		}
		if m := v.message(messageID(1, "one")); m == nil || !m.over || m.seen {
			t.Errorf("exit written %v: the message reads %+v", exit, m)
		}
		// The next server is proved like the first one, and its probe is no turn either.
		j.in(`{"id":5,"method":"turn/start","params":{"threadId":%q,"input":[{"type":"text","text":"GUARD-PROBE 2"}]}}`, mainThread)
		j.out(`{"id":5,"result":{"turn":{"id":"probe-2","status":"inProgress"}}}`)
		j.turn("turn/completed", mainThread, "probe-2", "completed")
		if v := j.view(nil); !v.quiet() || v.Last.ID != "t1" || v.state().LastTurn == nil {
			t.Errorf("exit written %v: after the next probe %+v", exit, v)
		}
	}
}

// What a saved view says of the session outlives the keeper run it was saved in: a service
// that ends while the next server is started finds it again.
func TestView_TheSavedOneOfAnEarlierRun(t *testing.T) {
	last := &turnEnd{ID: "t1", Outcome: "failed", Cause: "usageLimitExceeded"}
	s := newSession("key", record{ID: mainThread, Run: "next", View: &view{Run: "first", Seq: 9, Last: last, Model: "old"}})
	if s.view.Last == nil || s.view.Last.ID != "t1" || s.view.Run != "first" {
		t.Errorf("the session starts from %+v", s.view)
	}
	s.view.startRun("next")
	if v := s.view; v.Run != "next" || v.Seq != 0 || v.Model != "" || v.Thread != mainThread || v.Last == nil || v.Last.ID != "t1" {
		t.Errorf("in the next run it is %+v", v)
	}
}

func TestView_ALostSteer(t *testing.T) {
	id := messageID(1, "more")
	running := func() *aJournal {
		j := probed()
		j.turn("turn/started", mainThread, "t1", "inProgress")
		return j
	}
	end := func(j *aJournal) { j.turn("turn/completed", mainThread, "t1", "interrupted") }
	for name, tc := range map[string]struct {
		then func(*aJournal)
		lost bool // it can be written again
	}{
		"answered, and the turn ends":       {func(j *aJournal) { j.out(`{"id":2,"result":{"turnId":"t1"}}`); end(j) }, true},
		"the turn ends, and it is answered": {func(j *aJournal) { end(j); j.out(`{"id":2,"result":{"turnId":"t1"}}`) }, true},
		"never answered":                    {end, false},
		"read":                              {func(j *aJournal) { j.out(`{"id":2,"result":{"turnId":"t1"}}`); j.read(mainThread, "t1", id); end(j) }, false},
		"its id was seen elsewhere": {func(j *aJournal) {
			j.out(`{"id":2,"result":{"turnId":"t1"}}`)
			j.out(`{"method":"another/notice","params":{"id":%q}}`, id)
			end(j)
		}, false},
		"another turn runs already": {func(j *aJournal) {
			j.out(`{"id":2,"result":{"turnId":"t1"}}`)
			j.turn("turn/started", mainThread, "t2", "inProgress")
		}, true},
		"refused in unknown words": {func(j *aJournal) { j.out(`{"id":2,"error":{"code":1,"message":"who knows"}}`); end(j) }, false},
		"refused, so not taken":    {func(j *aJournal) { j.out(`{"id":2,"error":{"code":1,"message":"no active turn to steer"}}`); end(j) }, false},
		"written twice": {func(j *aJournal) {
			j.out(`{"id":2,"result":{"turnId":"t1"}}`)
			end(j)
			j.turn("turn/started", mainThread, "t2", "inProgress")
			j.steer(3, "t2", id, "more")
			j.out(`{"id":3,"result":{"turnId":"t2"}}`)
			j.turn("turn/completed", mainThread, "t2", "completed")
		}, false},
		"the second write was refused": {func(j *aJournal) {
			j.out(`{"id":2,"result":{"turnId":"t1"}}`)
			end(j)
			j.steer(3, "t2", id, "more")
			j.out(`{"id":3,"error":{"code":1,"message":"expected active turn id t2 but found t3"}}`)
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			j := running()
			j.steer(2, "t1", id, "more")
			tc.then(j)
			if m := j.view(nil).message(id); m.again() != tc.lost {
				t.Errorf("may be written again: %v; %+v", m.again(), m)
			}
		})
	}
	// A mask has changed the text, so what the journal has is not what was sent.
	j := running()
	j.steer(2, "t1", id, "[secret:env]")
	j.out(`{"id":2,"result":{"turnId":"t1"}}`)
	end(j)
	if m := j.view(nil).message(id); m.again() || !m.lost() {
		t.Errorf("a text that a mask changed may be written again: %+v", m)
	}
}

func TestView_AGapAndAnEnd(t *testing.T) {
	id := messageID(1, "hello")
	j := probed()
	j.start(2, id, "hello")
	j.out(`{"id":2,"result":{"turn":{"id":"t1"}}}`)
	j.out(`{"id":"ask","method":"x","params":{}}`)
	v := j.view(nil)
	v.apply(keeper.Frame{K: frameDrop, Through: v.Seq}, nil) // of frames it has had
	if v.Blind {
		t.Error("frames that were taken are missed")
	}
	v.apply(keeper.Frame{K: frameDrop, Through: v.Seq + 5}, nil)
	if m := v.message(id); !v.Blind || v.Turn != "" || !m.unsure || len(v.Asks) != 0 || v.quiet() || v.state().Status != fleet.StatusUnknown {
		t.Errorf("after a gap: %+v", v)
	}
	seen := *v
	seen.found("t9", time.Now())
	if seen.state().Status != fleet.StatusWorking {
		t.Errorf("after the server said that a turn runs: %+v", seen)
	}
	f := keeper.Frame{S: v.Seq + 1, K: frameOut, T: time.Now().UTC().Format(time.RFC3339Nano)}
	v.apply(f, []byte(`{"method":"turn/completed","params":{"threadId":"`+mainThread+`","turn":{"id":"t1","status":"completed"}}}`))
	v.found("t1", time.Now()) // older than the record
	v.listed(nil, true, v.gaps, time.Now())
	if v.Blind || v.Turn != "" {
		t.Errorf("an answer older than a record was taken: %+v", v)
	}

	// What was lost can be a sub-agent's request, which no end of the session's own turn ends.
	lost := func(v *view) bool { return strings.Contains(v.state().Evidence, "may have been lost") }
	if v.state().Status != fleet.StatusIdle || !lost(v) {
		t.Errorf("after the turn's end the state is %+v", v.state())
	}
	idle := func() *view {
		v := probed().view(nil)
		v.apply(keeper.Frame{K: frameDrop, Through: v.Seq + 1}, nil)
		v.found("", time.Now())
		v.listed(nil, true, v.gaps, time.Now())
		return v
	}
	if v := idle(); v.state().Status != fleet.StatusIdle || !lost(v) || !v.quiet() || !lost(v.atRest()) {
		t.Errorf("after a gap with no turn: %+v", v.state())
	}
	next := func(v *view, k string, body string, args ...any) {
		v.apply(keeper.Frame{S: v.Seq + 1, K: k}, fmt.Appendf(nil, body, args...))
	}
	v = idle()
	next(v, frameOut, `{"method":"turn/started","params":{"threadId":%q,"turn":{"id":"sub"}}}`, otherThread)
	if !lost(v) {
		t.Error("a sub-agent's turn ended the notice")
	}
	next(v, frameOut, `{"method":"turn/started","params":{"threadId":%q,"turn":{"id":"t2"}}}`, mainThread)
	if v.Turn != "t2" || lost(v) {
		t.Errorf("after the next turn's start: %+v", v.state())
	}
	v = idle() // the answer can come before the notice
	next(v, frameIn, `{"id":5,"method":"turn/start","params":{"threadId":%q,"clientUserMessageId":%q,"input":[{"type":"text","text":"more"}]}}`, mainThread, messageID(2, "more"))
	next(v, frameOut, `{"id":5,"result":{"turn":{"id":"t2"}}}`)
	if v.Turn != "t2" || lost(v) {
		t.Errorf("after the answer to the next turn's start: %+v", v.state())
	}

	v = j.view(nil)
	v.apply(keeper.Frame{S: v.Seq + 1, K: frameExit}, nil)
	if !v.Exited || v.Turn != "" || v.Last.Outcome != "interrupted" || len(v.Asks) != 0 || !v.message(id).unsure {
		t.Errorf("after the server's end: %+v", v)
	}
}

func TestView_RequestsOfTheServer(t *testing.T) {
	j := probed()
	j.out(`{"id":7,"method":"item/tool/requestUserInput","params":{"threadId":%q}}`, mainThread)
	j.out(`{"id":"8","method":"mcpServer/elicitation/request","params":{"threadId":%q}}`, otherThread)
	j.out(`{"id":9,"method":"x","params":{}}`)
	if v := j.view(nil); len(v.Asks) != 3 || v.quiet() || v.state().Status != fleet.StatusIdle {
		t.Errorf("open are %+v", v.Asks)
	}
	j.in(`{"id":7,"result":{"decision":"decline"}}`)
	j.out(`{"method":"serverRequest/resolved","params":{"threadId":%q,"requestId":"8"}}`, otherThread)
	if v := j.view(nil); len(v.Asks) != 1 || string(v.Asks[0].ID) != "9" {
		t.Errorf("open are %+v", v.Asks)
	}
}

// What is said of a failed turn is this service's own sentence: the server's can hold an
// address.
func TestView_AFailedTurn(t *testing.T) {
	for info, want := range map[string]struct {
		cause string
		again bool
	}{
		`"unauthorized"`:     {causeUnauthorized, false},
		`"serverOverloaded"`: {"serverOverloaded", true},
		`{"httpConnectionFailed":{"httpStatusCode":503}}`: {"httpConnectionFailed", true},
		`"somethingNew"`: {"", false},
		`null`:           {"", false},
	} {
		j := probed()
		j.turn("turn/started", mainThread, "t1", "inProgress")
		j.out(`{"method":"turn/completed","params":{"threadId":%q,"turn":{"id":"t1","status":"failed","error":{"message":"see https://api.example.test/x","codexErrorInfo":%s}}}}`, mainThread, info)
		v := j.view(nil)
		got := v.state().LastTurn
		if got == nil || got.Outcome != "failed" || got.Retryable != want.again || v.Last.Cause != want.cause || got.Reason == "" || strings.Contains(got.Reason, "example") {
			t.Errorf("%s reads %+v", info, got)
		}
		if v.unauthorized() != (want.cause == causeUnauthorized) {
			t.Errorf("%s: a lost sign-in: %v", info, v.unauthorized())
		}
	}
}
