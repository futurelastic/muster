package acp

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	fleet "github.com/futurelastic/muster"
)

// The lines below have the shape opencode 1.19.6 writes: a call is told of, then
// asked about, and the request repeats only a part of it.

func toldOf(session, kind, fields string) string {
	return `{"method":"session/update","params":{"sessionId":"` + session + `","update":{"sessionUpdate":"` + kind + `",` + fields + `}}}`
}

const offered = `[{"optionId":"once","kind":"allow_once","name":"Allow once"},` +
	`{"optionId":"always","kind":"allow_always","name":"Always allow"},{"optionId":"reject","kind":"reject_once","name":"Reject"}]`

func asks(id int, toolCall, options string) string {
	return fmt.Sprintf(`{"id":%d,"method":"session/request_permission","params":{"sessionId":"s1","toolCall":%s,"options":%s}}`,
		id, toolCall, options)
}

// turnIn is a journal with a turn running.
func turnIn() *journal {
	j := &journal{v: view{Session: "s1", Run: "run-1"}}
	j.add(frameIn, prompt)
	return j
}

func promptOf(t *testing.T, v *view) *fleet.SessionPrompt {
	t.Helper()
	st := v.state()
	if st.Status != fleet.StatusWaitingInput || st.WaitingOn != fleet.WaitingPrompt || st.Prompt == nil {
		t.Fatalf("the state is %+v", st)
	}
	p := st.Prompt
	if p.Kind != fleet.PromptToolPermission || p.Selected != 0 || p.Nonce == "" {
		t.Errorf("the prompt is %+v", p)
	}
	return p
}

func TestPermissionView_TheQuestion(t *testing.T) {
	long := strings.Repeat("x", inputMax) + "the end"
	for name, c := range map[string]struct {
		before   []string
		toolCall string
		wants    []string
		never    []string
	}{
		"said in the request": {
			toolCall: `{"toolCallId":"c1","title":"make test","kind":"execute","rawInput":{"command":"make test"}}`,
			wants:    []string{"a call (kind execute):", "    make test", "Its input:", `      "command": "make test"`},
		},
		"only the call is named": {
			before: []string{toldOf("s1", "tool_call", `"toolCallId":"c1","title":"bash","kind":"execute","rawInput":{"cwd":"/w"}`),
				toldOf("s1", "tool_call_update", `"toolCallId":"c1","title":"echo hi","rawInput":{"command":"echo hi","cwd":"/w"}`),
				toldOf("s1", "tool_call_update", `"toolCallId":"c1","status":"in_progress"`)},
			toolCall: `{"toolCallId":"c1"}`,
			wants:    []string{"a call (kind execute):", "    echo hi", `"command": "echo hi"`},
		},
		"the request says over what was told": {
			before:   []string{toldOf("s1", "tool_call", `"toolCallId":"c1","title":"bash","kind":"execute","rawInput":{"command":"old"}`)},
			toolCall: `{"toolCallId":"c1","rawInput":{"command":"new"}}`,
			wants:    []string{"    bash", `"command": "new"`},
			never:    []string{"old"},
		},
		"the request repeats only a part": {
			before:   []string{toldOf("s1", "tool_call_update", `"toolCallId":"c1","rawInput":{"command":"ls","cwd":"/w"}`)},
			toolCall: `{"toolCallId":"c1","title":"ls","rawInput":{"command":"ls"}}`,
			wants:    []string{`"command": "ls"`, `"cwd": "/w"`},
		},
		"another session's call of the same id is not it": {
			before:   []string{toldOf("s2", "tool_call", `"toolCallId":"c1","title":"not this","kind":"execute"`)},
			toolCall: `{"toolCallId":"c1"}`,
			wants:    []string{"described nothing about call c1."},
			never:    []string{"not this"},
		},
		"nothing is described": {
			toolCall: `{"toolCallId":"c9","rawInput":{}}`,
			wants:    []string{"The agent asks for permission and described nothing about call c9."},
		},
		"a title alone, over two lines": {
			toolCall: `{"toolCallId":"c1","title":"one\ntwo\u202e"}`,
			wants:    []string{"    one", `    two\u{202e}`},
		},
		"an input longer than the bound": {
			toolCall: `{"toolCallId":"c1","title":"write","rawInput":"` + long + `"}`,
			wants:    []string{"characters are not shown here", "the end", "Not all of the call is shown here."},
		},
		"a part of another type": {
			toolCall: `{"toolCallId":"c1","kind":7,"title":"still read"}`,
			wants:    []string{"    still read"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			j := turnIn()
			for _, line := range c.before {
				j.add(frameOut, line)
			}
			j.add(frameOut, asks(0, c.toolCall, offered))
			p := promptOf(t, &j.v)
			all := strings.Join(p.QuestionLines, "\n")
			for _, want := range c.wants {
				if !strings.Contains(all, want) {
					t.Errorf("the question has no %q:\n%s", want, all)
				}
			}
			for _, never := range c.never {
				if strings.Contains(all, never) {
					t.Errorf("the question says %q:\n%s", never, all)
				}
			}
			if p.Question != strings.Join(p.QuestionLines, " ") {
				t.Errorf("the question is %q", p.Question)
			}
			if !slices.Equal(p.Options, []string{"Allow once", "Always allow", "Reject"}) {
				t.Errorf("the options are %q", p.Options)
			}
		})
	}
}

func TestPermissionView_TheOptions(t *testing.T) {
	j := turnIn()
	many := []string{`{"name":"no id"}`, `{"optionId":"a","kind":"allow_once"}`, `{"optionId":"b"}`}
	for n := range optionsMax {
		many = append(many, fmt.Sprintf(`{"optionId":"o%d","name":"n%d"}`, n, n))
	}
	j.add(frameOut, asks(0, `{"toolCallId":"c1","title":"t"}`, "["+strings.Join(many, ",")+"]"))
	p := promptOf(t, &j.v)
	if len(p.Options) != optionsMax || p.Options[0] != "allow_once" || p.Options[1] != "b" || p.Options[2] != "n0" {
		t.Errorf("the options are %q", p.Options)
	}
	if !slices.Contains(p.QuestionLines, "(2 more options of the agent's are not offered here)") {
		t.Errorf("the question is %q", p.QuestionLines)
	}
	// None at all: the request is still shown, to be cancelled.
	j = turnIn()
	j.add(frameOut, asks(0, `{"toolCallId":"c1","title":"t"}`, `[]`))
	p = promptOf(t, &j.v)
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"options":[]`) || !strings.Contains(p.Question, "cancel refuses it") {
		t.Errorf("the prompt is %s", raw)
	}
}

// A restart of the service reads the same journal again, so it says the same
// question under the same nonce; anything that changes what was read changes it.
func TestPermissionView_TheNonce(t *testing.T) {
	ask := func(change func(*journal)) string {
		j := turnIn()
		j.add(frameOut, toldOf("s1", "tool_call", `"toolCallId":"c1","title":"echo hi","kind":"execute"`))
		j.add(frameOut, asks(0, `{"toolCallId":"c1"}`, offered))
		if change != nil {
			change(j)
		}
		return promptOf(t, &j.v).Nonce
	}
	first := ask(nil)
	if again := ask(nil); again != first {
		t.Errorf("the same journal reads %q, then %q", first, again)
	}
	if got := ask(func(j *journal) {
		j.add(frameOut, toldOf("s1", "tool_call_update", `"toolCallId":"c1","status":"in_progress"`))
	}); got != first {
		t.Error("a status alone changed the nonce")
	}
	changed := ask(func(j *journal) {
		j.add(frameOut, toldOf("s1", "tool_call_update", `"toolCallId":"c1","rawInput":{"command":"rm -r x"}`))
	})
	if changed == first {
		t.Error("the call changed while it was asked about, and the nonce did not")
	}
	other := ask(func(j *journal) { j.v.Run = "run-2" })
	if other == first {
		t.Error("another run of the agent has the same nonce")
	}
	// The same request id and words, asked again after an answer.
	again := ask(func(j *journal) {
		j.add(frameIn, `{"id":0,"result":{"outcome":{"outcome":"cancelled"}}}`)
		j.add(frameOut, asks(0, `{"toolCallId":"c1"}`, offered))
	})
	if again == first {
		t.Error("a second request has the nonce of the first")
	}
}

// opencode says the whole input of a call before the request or after it: the
// question is the same.
func TestPermissionView_TheSameWhateverTheOrder(t *testing.T) {
	whole := toldOf("s1", "tool_call_update", `"toolCallId":"c1","rawInput":{"command":"a && b","description":"d","cwd":"/w"}`)
	request := asks(0, `{"toolCallId":"c1","title":"a && b","kind":"execute","rawInput":{"command":"a && b"}}`, offered)
	read := func(lines ...string) string {
		j := turnIn()
		for _, line := range lines {
			j.add(frameOut, line)
		}
		return strings.Join(promptOf(t, &j.v).QuestionLines, "\n")
	}
	before, after := read(whole, request), read(request, whole)
	if before != after || !strings.Contains(before, `"command": "a && b"`) || !strings.Contains(before, `"cwd": "/w"`) {
		t.Errorf("told before:\n%s\ntold after:\n%s", before, after)
	}
}

func TestPermissionView_OneAtATimeOldestFirst(t *testing.T) {
	j := turnIn()
	j.add(frameOut, asks(0, `{"toolCallId":"c1","title":"first"}`, offered))
	seq := j.v.Asks[0].seq
	j.add(frameOut, asks(1, `{"toolCallId":"c2","title":"second"}`, offered))
	if p := promptOf(t, &j.v); !strings.Contains(p.Question, "first") {
		t.Errorf("the question is %q", p.Question)
	}
	line := j.add(frameIn, `{"id":0,"result":{"outcome":{"outcome":"selected","optionId":"once"}}}`)
	if p := promptOf(t, &j.v); !strings.Contains(p.Question, "second") {
		t.Errorf("after the first answer the question is %q", p.Question)
	}
	if j.v.replied.id != int64(seq) || j.v.replied.line != line || j.v.replied.sent {
		t.Errorf("the answer is %+v", j.v.replied)
	}
	j.seq++
	j.v.apply(sentFrame(j.seq, line), nil)
	if !j.v.replied.sent {
		t.Errorf("the answer was not seen to be written: %+v", j.v.replied)
	}
	j.add(frameIn, `{"id":1,"result":{"outcome":{"outcome":"cancelled"}}}`)
	if st := j.v.state(); st.Status != fleet.StatusWorking || st.Prompt != nil {
		t.Errorf("after both answers the state is %+v", st)
	}
}

func TestPermissionView_WhatIsKeptOfCalls(t *testing.T) {
	j := turnIn()
	j.add(frameOut, toldOf("s1", "tool_call", `"toolCallId":"done","title":"t"`))
	j.add(frameOut, toldOf("s1", "tool_call_update", `"toolCallId":"done","status":"completed"`))
	if len(j.v.described) != 0 {
		t.Errorf("an ended call is kept: %+v", j.v.described)
	}
	for n := range callsMax + 5 {
		j.add(frameOut, toldOf("s1", "tool_call", fmt.Sprintf(`"toolCallId":"c%d","title":"t"`, n)))
	}
	if len(j.v.described) != callsMax || j.v.described[0].id != "c5" {
		t.Errorf("%d calls are kept, the oldest %q", len(j.v.described), j.v.described[0].id)
	}
	j.add(frameOut, answer("end_turn"))
	if len(j.v.described) != 0 {
		t.Errorf("after the turn %d calls are kept", len(j.v.described))
	}
}
