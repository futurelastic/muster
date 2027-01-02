package acp

import (
	"encoding/json"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
	"github.com/futurelastic/muster/internal/keeper"
)

// journal is frames of a keeper's journal, numbered as it numbers them.
type journal struct {
	v   view
	seq uint64
}

func sentFrame(seq, of uint64) keeper.Frame { return keeper.Frame{K: frameSent, S: seq, Of: of} }

func (j *journal) add(kind, body string) uint64 {
	j.seq++
	j.v.apply(keeper.Frame{K: kind, S: j.seq, T: "2026-01-02T03:04:05Z"}, []byte(body))
	return j.seq
}

const prompt = `{"jsonrpc":"2.0","id":10,"method":"session/prompt","params":{"sessionId":"s1"}}`

func answer(stop string) string {
	return `{"jsonrpc":"2.0","id":10,"result":{"stopReason":"` + stop + `"}}`
}

func TestView_HowATurnEnds(t *testing.T) {
	chunk := `{"method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"hi"}}}}`
	for name, c := range map[string]struct {
		cancel  bool
		spoke   bool
		line    string
		outcome string
	}{
		"completed":                    {spoke: true, line: answer("end_turn")},
		"refused (the guard ended it)": {line: answer("end_turn"), outcome: "refused"},
		"cancelled":                    {line: answer("cancelled"), outcome: "interrupted"},
		"out of tokens":                {line: answer("max_tokens"), outcome: "failed"},
		"out of requests":              {line: answer("max_turn_requests"), outcome: "failed"},
		"refused by the model":         {line: answer("refusal"), outcome: "failed"},
		"a reason nobody knows":        {line: answer("something_new"), outcome: "failed"},
		"an error":                     {line: `{"id":10,"error":{"code":-32603,"message":"at /private/path"}}`, outcome: "failed"},
		"an error after a cancel":      {cancel: true, line: `{"id":10,"error":{"code":-32603,"message":"x"}}`, outcome: "interrupted"},
		"another request's answer":     {line: `{"id":11,"result":{}}`, outcome: "open"},
		"a request with the same id":   {line: `{"id":10,"method":"fs/read_text_file","params":{}}`, outcome: "open"},
	} {
		t.Run(name, func(t *testing.T) {
			j := &journal{v: view{Session: "s1"}}
			j.add(frameIn, prompt)
			if c.spoke {
				j.add(frameOut, chunk)
			}
			if c.cancel {
				j.add(frameIn, `{"method":"session/cancel","params":{"sessionId":"s1"}}`)
			}
			j.add(frameOut, c.line)
			st := j.v.state()
			switch {
			case c.outcome == "open":
				if j.v.Prompt != 10 {
					t.Errorf("the turn ended: %+v", j.v)
				}
			case c.outcome == "":
				if st.Status != fleet.StatusIdle || st.LastTurn != nil || j.v.Answered != 1 {
					t.Errorf("the state is %+v", st)
				}
			default:
				if st.Status != fleet.StatusIdle || st.LastTurn == nil || st.LastTurn.Outcome != c.outcome ||
					strings.Contains(st.LastTurn.Reason, "private") {
					t.Errorf("the last turn is %+v", st.LastTurn)
				}
			}
		})
	}
}

func TestView_WhatEndsATurnWithNoAnswer(t *testing.T) {
	for name, c := range map[string]struct {
		do      func(j *journal, line uint64)
		outcome string
		check   func(v *view) bool
	}{
		"the agent ends":   {do: func(j *journal, _ uint64) { j.add(frameExit, "") }, outcome: "interrupted", check: func(v *view) bool { return v.Exited }},
		"another run":      {do: func(j *journal, _ uint64) { j.add(frameStart, "") }, outcome: "interrupted", check: func(v *view) bool { return !v.Exited }},
		"the write failed": {do: func(j *journal, line uint64) { j.seq++; j.v.apply(keeper.Frame{K: frameFail, S: j.seq, Of: line}, nil) }, outcome: "failed", check: func(v *view) bool { return v.Broken && v.write.failed }},
	} {
		t.Run(name, func(t *testing.T) {
			j := &journal{v: view{Session: "s1"}}
			line := j.add(frameIn, prompt)
			c.do(j, line)
			if j.v.Prompt != 0 || j.v.Last == nil || j.v.Last.Outcome != c.outcome || !c.check(&j.v) {
				t.Errorf("the view is %+v", j.v)
			}
		})
	}
}

func TestView_ADropIsBlindUntilTheNextRun(t *testing.T) {
	j := &journal{v: view{Session: "s1"}}
	j.add(frameIn, prompt)
	j.v.apply(keeper.Frame{K: frameDrop, Through: 20}, nil)
	if st := j.v.state(); st.Status != fleet.StatusUnknown || j.v.Seq != 20 {
		t.Errorf("after a drop the state is %+v", st)
	}
	j.seq = 20
	j.add(frameStart, "")
	if st := j.v.state(); st.Status != fleet.StatusIdle {
		t.Errorf("after the next run started the state is %+v", st)
	}
}

func TestView_AnUpdateSaysSomethingOnlyOfNow(t *testing.T) {
	update := func(session, body string) string {
		return `{"method":"session/update","params":{"sessionId":"` + session + `","update":` + body + `}}`
	}
	usage := func(session, used string) string {
		return update(session, `{"sessionUpdate":"usage_update","used":`+used+`,"size":100}`)
	}
	j := &journal{v: view{Session: "s1", Tool: "tool-ab12"}}
	j.add(frameOut, usage("s1", "7"))
	for _, line := range []string{usage("s1", "0"), usage("another", "9")} {
		j.add(frameOut, line)
	}
	if u := j.v.usage(); u == nil || u.Context.Tokens != 7 {
		t.Fatalf("the usage is %+v", u)
	}
	// What a load replays is the conversation's past.
	j.add(frameIn, `{"id":12,"method":"session/load","params":{"sessionId":"s1"}}`)
	j.add(frameOut, usage("s1", "99"))
	j.add(frameOut, update("s1", `{"sessionUpdate":"tool_call","title":"tool-ab12_send"}`))
	if j.v.usage().Context.Tokens != 7 || j.v.ToolSeen || j.v.MaxID != 12 {
		t.Errorf("a replay changed the view: %+v", j.v)
	}
	j.add(frameOut, `{"id":12,"result":{}}`)
	j.add(frameOut, update("s1", `{"sessionUpdate":"tool_call","title":"another-tool_send"}`))
	if j.v.ToolSeen {
		t.Error("another server's tool says the service's is there")
	}
	j.add(frameOut, update("s1", `{"sessionUpdate":"tool_call","title":"tool-ab12_send"}`))
	if !j.v.ToolSeen {
		t.Error("a call of the tool was not seen")
	}
}

// A frame that was taken already is passed over, so a journal read again from
// further back says the same.
func TestView_AFrameIsTakenOnce(t *testing.T) {
	j := &journal{v: view{Session: "s1"}}
	j.add(frameIn, prompt)
	j.add(frameOut, answer("end_turn"))
	turns := j.v.Turns
	j.v.apply(keeper.Frame{K: frameIn, S: 1}, []byte(prompt))
	if j.v.Prompt != 0 || j.v.Turns != turns || !j.v.quiet() {
		t.Errorf("the view is %+v", j.v)
	}
}

// A view is saved with no prompt open. Folded on from there, it says what one
// fold of the whole journal says.
func TestView_SavedAndFoldedOnSaysTheSame(t *testing.T) {
	line := func(id, method string) string {
		return `{"id":` + id + `,"method":"` + method + `","params":{"sessionId":"s1"}}`
	}
	update := func(body string) string {
		return `{"method":"session/update","params":{"sessionId":"s1","update":` + body + `}}`
	}
	frames := []keeper.Frame{}
	bodies := []string{}
	add := func(f keeper.Frame, body string) {
		f.S, f.T = uint64(len(frames)+1), "2026-01-02T03:04:05Z"
		frames, bodies = append(frames, f), append(bodies, body)
	}
	of := func(kind string) keeper.Frame { return keeper.Frame{K: kind, Of: uint64(len(frames))} }
	add(keeper.Frame{K: frameStart}, "")
	add(keeper.Frame{K: frameIn}, line("9", "session/new"))
	add(keeper.Frame{K: frameOut}, `{"id":9,"result":{"sessionId":"s1"}}`)
	add(keeper.Frame{K: frameIn}, line("10", "session/prompt"))
	add(of(frameSent), "")
	add(keeper.Frame{K: frameOut}, update(`{"sessionUpdate":"usage_update","used":7,"size":100}`))
	add(keeper.Frame{K: frameOut}, update(`{"sessionUpdate":"tool_call","title":"tool_send"}`))
	add(keeper.Frame{K: frameOut}, `{"id":0,"method":"session/request_permission","params":{}}`)
	add(keeper.Frame{K: frameIn}, `{"method":"session/cancel","params":{"sessionId":"s1"}}`)
	add(keeper.Frame{K: frameIn}, `{"id":0,"result":{"outcome":{"outcome":"cancelled"}}}`)
	add(keeper.Frame{K: frameOut}, `{"id":10,"result":{"stopReason":"cancelled"}}`)
	add(keeper.Frame{K: frameIn}, line("11", "session/prompt"))
	add(of(frameFail), "")
	add(keeper.Frame{K: frameExit}, "")
	add(keeper.Frame{K: frameStart}, "")
	add(keeper.Frame{K: frameIn}, line("12", "session/load"))
	add(keeper.Frame{K: frameOut}, update(`{"sessionUpdate":"usage_update","used":99,"size":100}`))
	add(keeper.Frame{K: frameOut}, `{"id":12,"result":{}}`)
	add(keeper.Frame{K: frameIn}, line("13", "session/prompt"))
	add(keeper.Frame{K: frameOut}, `{"id":13,"result":{"stopReason":"end_turn"}}`)

	fold := func(v *view, from, to int) {
		v.Session, v.Tool = "s1", "tool"
		for i := from; i < to; i++ {
			v.apply(frames[i], []byte(bodies[i]))
		}
	}
	said := func(v *view) string {
		raw, err := json.Marshal([]any{v.atRest(), v.state()})
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	var whole view
	fold(&whole, 0, len(frames))
	saved := 0
	for cut := range len(frames) + 1 {
		var first view
		fold(&first, 0, cut)
		if first.Prompt != 0 {
			continue
		}
		saved++
		var again view
		raw, err := json.Marshal(first.atRest())
		if err == nil {
			err = json.Unmarshal(raw, &again)
		}
		if err != nil {
			t.Fatal(err)
		}
		fold(&again, cut, len(frames))
		if said(&again) != said(&whole) {
			t.Errorf("saved after %d frames it says %s, want %s", cut, said(&again), said(&whole))
		}
	}
	if saved < 10 || whole.Turns != 3 || !whole.ToolSeen {
		t.Fatalf("the frames do not say enough: saved %d times, %s", saved, said(&whole))
	}
}
